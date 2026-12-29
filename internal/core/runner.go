package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"tars/internal/provider"
)

type ToolExecutor interface {
	Specs() []provider.ToolSpec
	Execute(ctx context.Context, sessionKey, name string, args map[string]any) (string, error)
}

const maxToolOutputRunes = 16000

// AgentRunner executes a single turn: LLM -> tool calls -> tool results -> repeat.
type AgentRunner struct {
	llm           provider.Client
	tools         ToolExecutor
	maxIterations int
}

func NewAgentRunner(llm provider.Client, tools ToolExecutor, maxIterations int) *AgentRunner {
	if maxIterations <= 0 {
		maxIterations = 8
	}
	return &AgentRunner{
		llm:           llm,
		tools:         tools,
		maxIterations: maxIterations,
	}
}

type StreamEvent struct {
	Type string `json:"type"` // "status", "tool", "delta", "done", "error"
	Text string `json:"text,omitempty"`
	Tool string `json:"tool,omitempty"`
}

type EventFunc func(StreamEvent)

func (r *AgentRunner) Run(ctx context.Context, sessionKey string, messages []provider.Message) (string, []provider.Message, error) {
	return r.run(ctx, sessionKey, messages, true, nil)
}

func (r *AgentRunner) RunStream(ctx context.Context, sessionKey string, messages []provider.Message, emit EventFunc) (string, []provider.Message, error) {
	return r.run(ctx, sessionKey, messages, true, emit)
}

// RunWithoutTools executes a pure conversational turn with zero tools exposed to the LLM
// (used by Kids' English Tutor mode so children can never trigger device/file/memory tools).
func (r *AgentRunner) RunWithoutTools(ctx context.Context, sessionKey string, messages []provider.Message) (string, []provider.Message, error) {
	return r.run(ctx, sessionKey, messages, false, nil)
}

func (r *AgentRunner) RunWithoutToolsStream(ctx context.Context, sessionKey string, messages []provider.Message, emit EventFunc) (string, []provider.Message, error) {
	return r.run(ctx, sessionKey, messages, false, emit)
}

func (r *AgentRunner) run(ctx context.Context, sessionKey string, messages []provider.Message, enableTools bool, emit EventFunc) (string, []provider.Message, error) {
	working := make([]provider.Message, len(messages))
	copy(working, messages)

	var specs []provider.ToolSpec
	if enableTools && r.tools != nil {
		specs = r.tools.Specs()
	}

	streamer, canStream := r.llm.(provider.StreamingClient)

	for iter := 0; iter < r.maxIterations; iter++ {
		var (
			resp provider.ChatResponse
			err  error
		)
		req := provider.ChatRequest{
			Messages: working,
			Tools:    specs,
		}
		if emit != nil && canStream {
			resp, err = streamer.ChatStream(ctx, req, func(delta string) {
				emit(StreamEvent{Type: "delta", Text: delta})
			})
		} else {
			resp, err = r.llm.Chat(ctx, req)
			if err == nil && emit != nil && len(resp.ToolCalls) == 0 && resp.Content != "" {
				emit(StreamEvent{Type: "delta", Text: resp.Content})
			}
		}
		if err != nil {
			return "", working, err
		}

		normalizedCalls := make([]provider.ToolCall, len(resp.ToolCalls))
		copy(normalizedCalls, resp.ToolCalls)
		for i := range normalizedCalls {
			if normalizedCalls[i].ID == "" {
				normalizedCalls[i].ID = fmt.Sprintf("call_%d_%d", iter, i)
			}
		}

		assistantMsg := provider.Message{
			Role:             "assistant",
			Content:          resp.Content,
			ReasoningContent: resp.ReasoningContent,
			ToolCalls:        normalizedCalls,
		}
		working = append(working, assistantMsg)

		if len(normalizedCalls) == 0 {
			return resp.Content, working, nil
		}

		for _, tc := range normalizedCalls {
			if emit != nil {
				emit(StreamEvent{Type: "tool", Tool: tc.Function.Name, Text: "调用工具: " + tc.Function.Name})
			}
			toolOut := truncateToolOutput(r.invokeTool(ctx, sessionKey, tc), maxToolOutputRunes)
			working = append(working, provider.Message{
				Role:       "tool",
				Name:       tc.Function.Name,
				ToolCallID: tc.ID,
				Content:    toolOut,
			})
		}
	}

	return "", working, fmt.Errorf("max iterations (%d) reached without final answer", r.maxIterations)
}

func (r *AgentRunner) invokeTool(ctx context.Context, sessionKey string, tc provider.ToolCall) string {
	if r.tools == nil {
		return fmt.Sprintf("tool error: no tools registered (called %q)", tc.Function.Name)
	}
	args, err := parseToolArgs(tc.Function.Arguments)
	if err != nil {
		// Feed malformed JSON back to the LLM instead of failing the whole turn.
		return fmt.Sprintf("tool error: invalid JSON arguments for %s: %v. Please retry with a valid JSON object.", tc.Function.Name, err)
	}
	out, err := r.tools.Execute(ctx, sessionKey, tc.Function.Name, args)
	if err != nil {
		return fmt.Sprintf("tool error: %v", err)
	}
	return out
}

func parseToolArgs(raw string) (map[string]any, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}, nil
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return nil, err
	}
	if args == nil {
		return map[string]any{}, nil
	}
	return args, nil
}

func truncateToolOutput(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return fmt.Sprintf("%s\n...[tool output truncated at %d chars]", string(runes[:maxRunes]), maxRunes)
}
