package core_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/core"
	"tars/internal/provider"
)

type stubTools struct {
	calls atomic.Int32
}

func (s *stubTools) Specs() []provider.ToolSpec {
	return []provider.ToolSpec{{
		Type: "function",
		Function: provider.FunctionSpec{
			Name:        "echo_note",
			Description: "echo a note",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{"type": "string"},
				},
				"required": []string{"text"},
			},
		},
	}}
}

func (s *stubTools) Execute(_ context.Context, _, name string, args map[string]any) (string, error) {
	s.calls.Add(1)
	if name != "echo_note" {
		return "", fmt.Errorf("unknown tool %s", name)
	}
	return fmt.Sprintf("saved:%v", args["text"]), nil
}

func TestMultiTurnAndMalformedToolJSONSelfCorrection(t *testing.T) {
	var callNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req provider.ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Temperature == nil || *req.Temperature != 0.2 {
			t.Errorf("expected temperature=0.2, got %v", req.Temperature)
		}

		n := callNum.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			// Turn 1, iter 1: small model emits malformed JSON arguments.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "mock-small",
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":   "tc_1",
							"type": "function",
							"function": map[string]any{
								"name":      "echo_note",
								"arguments": `{"text": "broken`, // malformed JSON
							},
						}},
					},
				}},
			})
		case 2:
			// Turn 1, iter 2: verify runner sent tool error back for self-correction.
			last := req.Messages[len(req.Messages)-1]
			if last.Role != "tool" || !strings.Contains(last.Content, "invalid JSON arguments") {
				t.Errorf("expected tool error feedback, got role=%s content=%q", last.Role, last.Content)
			}
			// Model self-corrects with valid JSON arguments.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "mock-small",
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":   "tc_2",
							"type": "function",
							"function": map[string]any{
								"name":      "echo_note",
								"arguments": `{"text": "hello tars"}`,
							},
						}},
					},
				}},
			})
		case 3:
			// Turn 1, iter 3: verify tool output was passed back.
			last := req.Messages[len(req.Messages)-1]
			if last.Role != "tool" || last.Content != "saved:hello tars" {
				t.Errorf("expected saved:hello tars, got %+v", last)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "mock-small",
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": "Noted: hello tars.",
					},
				}},
			})
		case 4:
			// Turn 2: verify prior turn history is present in context.
			foundPrior := false
			for _, m := range req.Messages {
				if m.Role == "assistant" && m.Content == "Noted: hello tars." {
					foundPrior = true
				}
			}
			if !foundPrior {
				t.Errorf("expected multi-turn history in request, got %+v", req.Messages)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model": "mock-small",
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role":    "assistant",
						"content": "Confirmed from prior turn.",
					},
				}},
			})
		default:
			t.Errorf("unexpected extra LLM call #%d", n)
		}
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.LLM.BaseURL = srv.URL + "/v1"
	cfg.LLM.Model = "mock-small"

	client := provider.NewOpenAIClient(cfg.LLM)
	tools := &stubTools{}
	runner := core.NewAgentRunner(client, tools, cfg.LLM.MaxIterations)
	msgBus := bus.New(8)
	loop := core.NewAgentLoop(msgBus, runner)

	out1 := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "test", SenderID: "local", Text: "remember hello tars",
	})
	if out1.Err != "" {
		t.Fatalf("turn 1 unexpected error: %s", out1.Err)
	}
	if out1.Text != "Noted: hello tars." {
		t.Fatalf("turn 1 got %q, want %q", out1.Text, "Noted: hello tars.")
	}
	if tools.calls.Load() != 1 {
		t.Fatalf("expected 1 successful tool execution after self-correction, got %d", tools.calls.Load())
	}

	out2 := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "test", SenderID: "local", Text: "what did you note?",
	})
	if out2.Err != "" || out2.Text != "Confirmed from prior turn." {
		t.Fatalf("turn 2 got text=%q err=%q", out2.Text, out2.Err)
	}
}

type emptyIDAndHugeToolLLM struct {
	calls int
}

func (m *emptyIDAndHugeToolLLM) Chat(_ context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	m.calls++
	if m.calls == 1 {
		// Emit a tool call with an empty ID (common in some local small models).
		return provider.ChatResponse{
			ToolCalls: []provider.ToolCall{{
				ID:       "",
				Type:     "function",
				Function: provider.FunctionCall{Name: "huge_tool", Arguments: `{}`},
			}},
		}, nil
	}
	// Verify assistant.tool_calls[0].ID was backfilled to match role:"tool" tool_call_id,
	// and oversized output was truncated.
	var asstID, toolID, toolContent string
	for _, msg := range req.Messages {
		if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
			asstID = msg.ToolCalls[0].ID
		}
		if msg.Role == "tool" {
			toolID = msg.ToolCallID
			toolContent = msg.Content
		}
	}
	if asstID == "" || asstID != toolID {
		return provider.ChatResponse{}, fmt.Errorf("mismatched backfilled IDs: asst=%q tool=%q", asstID, toolID)
	}
	if !strings.Contains(toolContent, "tool output truncated at 16000 chars") {
		return provider.ChatResponse{}, fmt.Errorf("expected truncated tool output, got len=%d", len(toolContent))
	}
	return provider.ChatResponse{Content: "OK"}, nil
}

type hugeStubTool struct{}

func (h *hugeStubTool) Specs() []provider.ToolSpec {
	return []provider.ToolSpec{{Type: "function", Function: provider.FunctionSpec{Name: "huge_tool"}}}
}
func (h *hugeStubTool) Execute(_ context.Context, _, _ string, _ map[string]any) (string, error) {
	return strings.Repeat("A", 20000), nil
}

func TestRunnerBackfillsEmptyToolCallIDAndTruncatesHugeOutput(t *testing.T) {
	llm := &emptyIDAndHugeToolLLM{}
	runner := core.NewAgentRunner(llm, &hugeStubTool{}, 4)
	reply, _, err := runner.Run(context.Background(), "cli:test", []provider.Message{{Role: "user", Content: "run"}})
	if err != nil || reply != "OK" {
		t.Fatalf("unexpected runner result: reply=%q err=%v", reply, err)
	}
}
