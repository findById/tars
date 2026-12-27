package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"tars/internal/config"
)

const codexOutputSchema = `{
  "type": "object",
  "properties": {
    "reply": { "type": "string" },
    "tool_calls": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "name": { "type": "string" },
          "arguments": { "type": "string" }
        },
        "required": ["name", "arguments"],
        "additionalProperties": false
      }
    }
  },
  "required": ["reply", "tool_calls"],
  "additionalProperties": false
}`

// NewClient selects CodexCLIClient when base_url starts with "codex://", else OpenAIClient.
func NewClient(cfg config.LLMConfig) Client {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.BaseURL)), "codex://") {
		return NewCodexCLIClient(cfg)
	}
	return NewOpenAIClient(cfg)
}

// CodexCLIClient uses local `codex exec` in ephemeral read-only mode as a reasoning backend
// while keeping all tool execution, sandboxing, and confirmation gates inside TARS.
type CodexCLIClient struct {
	bin     string
	model   string
	timeout time.Duration
	apiKey  string
}

func NewCodexCLIClient(cfg config.LLMConfig) *CodexCLIClient {
	bin := "codex"
	if rest := strings.TrimPrefix(strings.TrimSpace(cfg.BaseURL), "codex://"); rest != "" && rest != "local" {
		bin = rest
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout < 90*time.Second {
		timeout = 90 * time.Second
	}
	return &CodexCLIClient{bin: bin, model: strings.TrimSpace(cfg.Model), timeout: timeout, apiKey: cfg.APIKey}
}

func (c *CodexCLIClient) Chat(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	tmpDir, err := os.MkdirTemp("", "tars-codex-*")
	if err != nil {
		return ChatResponse{}, fmt.Errorf("create codex temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	schemaPath := filepath.Join(tmpDir, "schema.json")
	outPath := filepath.Join(tmpDir, "last_message.json")
	workDir := filepath.Join(tmpDir, "empty")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return ChatResponse{}, err
	}
	if err := os.WriteFile(schemaPath, []byte(codexOutputSchema), 0o600); err != nil {
		return ChatResponse{}, err
	}

	args := []string{
		"exec", "--ephemeral", "--skip-git-repo-check",
		"-s", "read-only", "--color", "never",
		"-C", workDir,
		"--output-schema", schemaPath,
		"-o", outPath,
	}
	model := req.Model
	if model == "" {
		model = c.model
	}
	if model != "" && model != "local-model" && model != "codex" {
		args = append(args, "-m", model)
	}
	args = append(args, "-")

	runCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, c.bin, args...)
	cmd.Stdin = strings.NewReader(buildCodexPrompt(req))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		detail := strings.TrimSpace(config.Redact(stderr.String(), c.apiKey))
		if len(detail) > 400 {
			detail = detail[len(detail)-400:]
		}
		return ChatResponse{}, fmt.Errorf("codex exec failed: %w (%s)", err, detail)
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("read codex output: %w", err)
	}
	var parsed struct {
		Reply     string `json:"reply"`
		ToolCalls []struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &parsed); err != nil {
		return ChatResponse{Content: strings.TrimSpace(string(raw)), RawModel: "codex-cli"}, nil
	}

	calls := make([]ToolCall, 0, len(parsed.ToolCalls))
	for i, tc := range parsed.ToolCalls {
		if strings.TrimSpace(tc.Name) == "" {
			continue
		}
		calls = append(calls, ToolCall{
			ID:       fmt.Sprintf("codex_tc_%d", i+1),
			Type:     "function",
			Function: FunctionCall{Name: tc.Name, Arguments: tc.Arguments},
		})
	}
	return ChatResponse{Content: parsed.Reply, ToolCalls: calls, RawModel: "codex-cli"}, nil
}

func buildCodexPrompt(req ChatRequest) string {
	var sb strings.Builder
	sb.WriteString("You are acting strictly as the pure reasoning backend for TARS.\n")
	sb.WriteString("IMPORTANT: Do NOT run any shell commands or Codex built-in tools. Only output JSON matching the output schema.\n")
	sb.WriteString("- If you need to invoke one or more TARS tools listed below, put them in `tool_calls` (each `arguments` must be a JSON string) and set `reply` to \"\".\n")
	sb.WriteString("- Otherwise, put your final answer in `reply` and set `tool_calls` to [].\n\n")

	if len(req.Tools) > 0 {
		sb.WriteString("## AVAILABLE TARS TOOLS\n")
		if raw, err := json.MarshalIndent(req.Tools, "", "  "); err == nil {
			sb.Write(raw)
			sb.WriteString("\n\n")
		}
	}

	sb.WriteString("## CONVERSATION TRANSCRIPT\n")
	for _, m := range req.Messages {
		fmt.Fprintf(&sb, "[%s", m.Role)
		if m.Name != "" {
			fmt.Fprintf(&sb, " name=%s", m.Name)
		}
		sb.WriteString("]\n")
		if m.Content != "" {
			sb.WriteString(m.Content + "\n")
		}
		if len(m.ToolCalls) > 0 {
			if raw, err := json.Marshal(m.ToolCalls); err == nil {
				sb.WriteString("tool_calls: " + string(raw) + "\n")
			}
		}
		sb.WriteString("\n")
	}
	return sb.String()
}
