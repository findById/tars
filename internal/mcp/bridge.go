package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"tars/internal/config"
	"tars/internal/tools"
)

// Bridge mounts stdio or Streamable HTTP MCP servers into tools.Registry.
type Bridge struct {
	client  *mcp.Client
	mu      sync.Mutex
	handles []*persistentHandle
	count   int
}

type persistentHandle struct {
	bridge  *Bridge
	srv     config.MCPServerConfig
	mu      sync.Mutex
	session *mcp.ClientSession
}

func (h *persistentHandle) call(ctx context.Context, params *mcp.CallToolParams) (*mcp.CallToolResult, error) {
	h.mu.Lock()
	sess := h.session
	if sess == nil {
		var err error
		sess, err = h.bridge.connect(ctx, h.srv)
		if err != nil {
			h.mu.Unlock()
			return nil, fmt.Errorf("connect mcp server %q: %w", h.srv.Name, err)
		}
		h.session = sess
	}
	h.mu.Unlock()

	res, err := sess.CallTool(ctx, params)
	if err == nil || ctx.Err() != nil {
		return res, err
	}

	// Reconnect once when a persistent stdio/HTTP worker crashed or restarted.
	h.mu.Lock()
	if h.session == sess {
		_ = sess.Close()
		h.session = nil
	}
	if h.session == nil {
		reconnected, dialErr := h.bridge.connect(ctx, h.srv)
		if dialErr != nil {
			h.mu.Unlock()
			return nil, fmt.Errorf("mcp tool %s failed (%v) and reconnect failed: %w", params.Name, err, dialErr)
		}
		h.session = reconnected
	}
	retrySess := h.session
	h.mu.Unlock()

	return retrySess.CallTool(ctx, params)
}

func (h *persistentHandle) close() error {
	h.mu.Lock()
	sess := h.session
	h.session = nil
	h.mu.Unlock()
	if sess != nil {
		return sess.Close()
	}
	return nil
}

func NewBridge() *Bridge {
	return &Bridge{
		client: mcp.NewClient(&mcp.Implementation{Name: "tars", Version: "0.1.0"}, nil),
	}
}

func (b *Bridge) ToolCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.count
}

func (b *Bridge) Close() error {
	b.mu.Lock()
	handles := append([]*persistentHandle(nil), b.handles...)
	b.mu.Unlock()

	var firstErr error
	for _, h := range handles {
		if err := h.close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (b *Bridge) MountServer(ctx context.Context, srv config.MCPServerConfig, reg *tools.Registry) (int, error) {
	session, err := b.connect(ctx, srv)
	if err != nil {
		return 0, fmt.Errorf("connect mcp server %q: %w", srv.Name, err)
	}
	listRes, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		_ = session.Close()
		return 0, fmt.Errorf("list tools on %q: %w", srv.Name, err)
	}

	var handle *persistentHandle
	if strings.EqualFold(srv.Transport, "stdio") && srv.OnDemand {
		_ = session.Close() // Release heavy local worker immediately after discovery.
	} else {
		handle = &persistentHandle{bridge: b, srv: srv, session: session}
		b.mu.Lock()
		b.handles = append(b.handles, handle)
		b.mu.Unlock()
	}

	for _, mt := range listRes.Tools {
		reg.Register(&mcpTool{
			bridge: b, srv: srv, persistent: handle,
			remoteName: mt.Name, localName: fmt.Sprintf("mcp_%s_%s", sanitizeName(srv.Name), sanitizeName(mt.Name)),
			description: mt.Description, params: normalizeSchema(mt.InputSchema), requiresConfirm: srv.RequiresConfirm,
		})
	}
	b.mu.Lock()
	b.count += len(listRes.Tools)
	b.mu.Unlock()
	return len(listRes.Tools), nil
}

func (b *Bridge) connect(ctx context.Context, srv config.MCPServerConfig) (*mcp.ClientSession, error) {
	switch strings.ToLower(strings.TrimSpace(srv.Transport)) {
	case "stdio":
		if srv.Command == "" {
			return nil, fmt.Errorf("stdio server %q missing command", srv.Name)
		}
		cmd := exec.Command(srv.Command, srv.Args...)
		if strings.TrimSpace(srv.WorkDir) != "" {
			cmd.Dir = srv.WorkDir
		}
		// Never leak parent secrets (LLM API keys, Siri/Bridge tokens) into MCP subprocesses.
		cmd.Env = config.SanitizedEnv(srv.EnvAllowlist, srv.Env)
		return b.client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	case "http", "streamable_http":
		if srv.URL == "" {
			return nil, fmt.Errorf("http server %q missing url", srv.Name)
		}
		return b.client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL}, nil)
	default:
		return nil, fmt.Errorf("unsupported mcp transport %q", srv.Transport)
	}
}

type mcpTool struct {
	bridge          *Bridge
	srv             config.MCPServerConfig
	persistent      *persistentHandle
	remoteName      string
	localName       string
	description     string
	params          map[string]any
	requiresConfirm bool
}

func (t *mcpTool) Name() string               { return t.localName }
func (t *mcpTool) Description() string        { return t.description }
func (t *mcpTool) Parameters() map[string]any { return t.params }
func (t *mcpTool) RequiresConfirm() bool      { return t.requiresConfirm }

func (t *mcpTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	params := &mcp.CallToolParams{Name: t.remoteName, Arguments: args}
	var (
		res *mcp.CallToolResult
		err error
	)
	if t.persistent != nil {
		res, err = t.persistent.call(ctx, params)
	} else {
		session, dialErr := t.bridge.connect(ctx, t.srv)
		if dialErr != nil {
			return "", fmt.Errorf("start on-demand mcp server %q: %w", t.srv.Name, dialErr)
		}
		defer session.Close()
		res, err = session.CallTool(ctx, params)
	}
	if err != nil {
		return "", fmt.Errorf("mcp tool %s call failed: %w", t.remoteName, err)
	}
	text := formatCallToolResult(res)
	if res.IsError {
		if text == "" {
			text = "remote MCP tool returned error"
		}
		return "", fmt.Errorf("%s", text)
	}
	return text, nil
}

func formatCallToolResult(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		} else if raw, err := json.Marshal(c); err == nil {
			parts = append(parts, string(raw))
		}
	}
	if len(parts) == 0 && res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil {
			return string(raw)
		}
	}
	return strings.Join(parts, "\n")
}

func normalizeSchema(raw any) map[string]any {
	if m, ok := raw.(map[string]any); ok {
		return m
	}
	if b, err := json.Marshal(raw); err == nil {
		var out map[string]any
		if json.Unmarshal(b, &out) == nil && out != nil {
			return out
		}
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}

func sanitizeName(s string) string {
	var sb strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			sb.WriteRune(r)
		} else {
			sb.WriteByte('_')
		}
	}
	return sb.String()
}
