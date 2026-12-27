package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"tars/internal/config"
	"tars/internal/provider"
	"tars/internal/store"
)

type Tool interface {
	Name() string
	Description() string
	Parameters() map[string]any
	RequiresConfirm() bool
	Execute(ctx context.Context, args map[string]any) (string, error)
}

type ConfirmFunc func(ctx context.Context, toolName, summary string) (bool, error)
type AuditLogger interface {
	LogAudit(entry store.AuditEntry) error
}

type sessionKeyCtxKey struct{}

// SessionKeyFromContext returns the active session key inside a ConfirmFunc callback.
func SessionKeyFromContext(ctx context.Context) string {
	v, _ := ctx.Value(sessionKeyCtxKey{}).(string)
	return v
}

type Registry struct {
	mu      sync.RWMutex
	tools   map[string]Tool
	confirm ConfirmFunc
	audit   AuditLogger
	secrets []string
}

func NewRegistry(confirm ConfirmFunc, audit AuditLogger, knownSecrets ...string) *Registry {
	return &Registry{tools: make(map[string]Tool), confirm: confirm, audit: audit, secrets: knownSecrets}
}

func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	r.tools[t.Name()] = t
	r.mu.Unlock()
}

func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (r *Registry) Specs() []provider.ToolSpec {
	names := r.Names()
	r.mu.RLock()
	defer r.mu.RUnlock()
	specs := make([]provider.ToolSpec, 0, len(names))
	for _, name := range names {
		t := r.tools[name]
		specs = append(specs, provider.ToolSpec{
			Type:     "function",
			Function: provider.FunctionSpec{Name: t.Name(), Description: t.Description(), Parameters: t.Parameters()},
		})
	}
	return specs
}

func (r *Registry) Execute(ctx context.Context, sessionKey, name string, args map[string]any) (string, error) {
	start := time.Now()
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		r.recordAudit(sessionKey, name, args, "not_found", start)
		return "", fmt.Errorf("unknown tool %q", name)
	}
	if err := validateArgs(t.Parameters(), args); err != nil {
		r.recordAudit(sessionKey, name, args, "invalid_args", start)
		return "", err
	}
	rawArgs, _ := json.Marshal(args)
	redacted := config.Redact(string(rawArgs), r.secrets...)

	if t.RequiresConfirm() {
		if r.confirm == nil {
			r.recordAudit(sessionKey, name, args, "denied_no_confirm", start)
			return "", fmt.Errorf("tool %q requires human confirmation, but no confirmation handler is configured", name)
		}
		confirmCtx := context.WithValue(ctx, sessionKeyCtxKey{}, sessionKey)
		allowed, err := r.confirm(confirmCtx, name, redacted)
		if err != nil {
			r.recordAudit(sessionKey, name, args, "confirm_error", start)
			return "", fmt.Errorf("confirmation failed for %q: %w", name, err)
		}
		if !allowed {
			r.recordAudit(sessionKey, name, args, "denied", start)
			return "", fmt.Errorf("tool %q execution denied by user", name)
		}
	}

	out, err := t.Execute(ctx, args)
	if err != nil {
		r.recordAudit(sessionKey, name, args, "error", start)
		return "", err
	}
	r.recordAudit(sessionKey, name, args, "ok", start)
	return out, nil
}

func (r *Registry) recordAudit(sessionKey, name string, args map[string]any, status string, start time.Time) {
	if r.audit == nil {
		return
	}
	raw, _ := json.Marshal(args)
	_ = r.audit.LogAudit(store.AuditEntry{
		SessionKey: sessionKey, ToolName: name,
		ArgsSummary: config.Redact(string(raw), r.secrets...),
		Status:      status, DurationMS: time.Since(start).Milliseconds(),
	})
}

func validateArgs(schema, args map[string]any) error {
	if len(schema) == 0 {
		return nil
	}
	for _, field := range toStringSlice(schema["required"]) {
		if _, exists := args[field]; !exists {
			return fmt.Errorf("missing required argument %q", field)
		}
	}
	props, _ := schema["properties"].(map[string]any)
	for k, v := range args {
		prop, _ := props[k].(map[string]any)
		if want, _ := prop["type"].(string); want != "" && !matchesJSONType(v, want) {
			return fmt.Errorf("argument %q must be of type %s", k, want)
		}
	}
	return nil
}

func toStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

func matchesJSONType(val any, want string) bool {
	if val == nil {
		return false
	}
	switch want {
	case "string":
		_, ok := val.(string)
		return ok
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "number":
		switch val.(type) {
		case float64, int, int64:
			return true
		}
	case "integer":
		switch n := val.(type) {
		case int, int64:
			return true
		case float64:
			return n == float64(int64(n))
		}
	case "array":
		_, ok := val.([]any)
		return ok
	case "object":
		_, ok := val.(map[string]any)
		return ok
	default:
		return true
	}
	return false
}
