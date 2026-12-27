package core_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/core"
	"tars/internal/provider"
	"tars/internal/store"
	"tars/internal/tools"
)

type panicLLM struct {
	calls atomic.Int32
}

func (p *panicLLM) Chat(context.Context, provider.ChatRequest) (provider.ChatResponse, error) {
	p.calls.Add(1)
	panic("LLM must not be called for Fast-Path commands")
}

func TestFastPathZeroLLMCalls(t *testing.T) {
	ws := t.TempDir()
	soul := "# SOUL\nhonesty: 90%\nhumor: 75%\n"
	if err := os.WriteFile(filepath.Join(ws, "SOUL.md"), []byte(soul), 0o644); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := config.Default()
	cfg.Workspace = ws
	reg := tools.NewRegistry(nil, db)
	tools.RegisterBuiltins(reg, ws, db)
	router := core.NewFastPathRouter(cfg, db, reg, func() int { return 3 }, nil)

	llm := &panicLLM{}
	loop := core.NewAgentLoop(bus.New(8), core.NewAgentRunner(llm, reg, 8), core.WithFastRouter(router))

	// /status
	outStatus := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "1", SenderID: "local", Text: "/status",
	})
	if outStatus.Err != "" || !strings.Contains(outStatus.Text, "honesty=90%") || !strings.Contains(outStatus.Text, "MCP Tools    : 3") {
		t.Fatalf("unexpected /status output: %+v", outStatus)
	}

	// /todo add, list, done
	outAdd := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "1", SenderID: "local", Text: "/todo add buy fuel",
	})
	if outAdd.Err != "" || !strings.Contains(outAdd.Text, "#1") {
		t.Fatalf("unexpected /todo add: %+v", outAdd)
	}
	outList := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "1", SenderID: "local", Text: "/todo list",
	})
	if outList.Err != "" || !strings.Contains(outList.Text, "buy fuel") {
		t.Fatalf("unexpected /todo list: %+v", outList)
	}
	outDone := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "1", SenderID: "local", Text: "/todo done 1",
	})
	if outDone.Err != "" || !strings.Contains(outDone.Text, "Marked todo #1") {
		t.Fatalf("unexpected /todo done: %+v", outDone)
	}

	if llm.calls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls, got %d", llm.calls.Load())
	}
}

type concurrencyTestLLM struct {
	mu              sync.Mutex
	activeBySession map[string]int
	maxBySession    map[string]int
	sessionABlocked chan struct{}
	releaseSessionA chan struct{}
}

func (c *concurrencyTestLLM) Chat(_ context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	lastUser, _, _ := strings.Cut(req.Messages[len(req.Messages)-1].Content, "\n")
	// Message format: "sess:<name>:<seq>"
	parts := strings.Split(lastUser, ":")
	sess := parts[1]

	c.mu.Lock()
	c.activeBySession[sess]++
	if c.activeBySession[sess] > c.maxBySession[sess] {
		c.maxBySession[sess] = c.activeBySession[sess]
	}
	c.mu.Unlock()

	if sess == "A" && parts[2] == "block" {
		close(c.sessionABlocked)
		<-c.releaseSessionA
	} else {
		time.Sleep(15 * time.Millisecond)
	}

	c.mu.Lock()
	c.activeBySession[sess]--
	c.mu.Unlock()

	return provider.ChatResponse{Content: "ack:" + lastUser}, nil
}

func TestSameSessionSerialAndCrossSessionConcurrent(t *testing.T) {
	ws := t.TempDir()
	ss, err := store.NewFileSessionStore(ws, 20)
	if err != nil {
		t.Fatal(err)
	}

	mockLLM := &concurrencyTestLLM{
		activeBySession: make(map[string]int),
		maxBySession:    make(map[string]int),
		sessionABlocked: make(chan struct{}),
		releaseSessionA: make(chan struct{}),
	}

	msgBus := bus.New(32)
	loop := core.NewAgentLoop(msgBus, core.NewAgentRunner(mockLLM, nil, 8), core.WithSessionStore(ss))

	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = loop.Run(ctx)
	}()

	// 1) Cross-session concurrency: block session A, confirm session B finishes while A is blocked.
	_ = msgBus.PublishInbound(ctx, bus.InboundMessage{Channel: "cli", ChatID: "A", Text: "sess:A:block"})
	<-mockLLM.sessionABlocked

	_ = msgBus.PublishInbound(ctx, bus.InboundMessage{Channel: "cli", ChatID: "B", Text: "sess:B:fast"})
	select {
	case out := <-msgBus.Outbound:
		if out.ChatID != "B" || out.Text != "ack:sess:B:fast" {
			t.Fatalf("expected session B to finish while A is blocked, got %+v", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("session B was blocked by session A")
	}

	close(mockLLM.releaseSessionA)
	outA := <-msgBus.Outbound
	if outA.ChatID != "A" {
		t.Fatalf("expected session A output, got %+v", outA)
	}

	// 2) Same-session serialization under heavy concurrency: 6 messages to session C.
	const n = 6
	for i := 0; i < n; i++ {
		_ = msgBus.PublishInbound(ctx, bus.InboundMessage{Channel: "cli", ChatID: "C", Text: "sess:C:msg"})
	}
	for i := 0; i < n; i++ {
		out := <-msgBus.Outbound
		if out.Err != "" {
			t.Fatalf("unexpected error on session C: %s", out.Err)
		}
	}

	cancel()
	<-loopDone

	mockLLM.mu.Lock()
	maxC := mockLLM.maxBySession["C"]
	mockLLM.mu.Unlock()
	if maxC != 1 {
		t.Fatalf("same-session concurrency violated: max concurrent turns on session C = %d, want 1", maxC)
	}
}

type captureSystemLLM struct {
	lastUser string
}

func (c *captureSystemLLM) Chat(_ context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	if len(req.Messages) > 0 {
		c.lastUser = req.Messages[len(req.Messages)-1].Content
	}
	return provider.ChatResponse{Content: "ok", ReasoningContent: "ephemeral chain of thought"}, nil
}

func TestVoiceLanguageMirroringDirective(t *testing.T) {
	ws := t.TempDir()
	ss, err := store.NewFileSessionStore(ws, 20)
	if err != nil {
		t.Fatal(err)
	}
	llm := &captureSystemLLM{}
	loop := core.NewAgentLoop(bus.New(4), core.NewAgentRunner(llm, nil, 4), core.WithSessionStore(ss))

	loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "lang", SenderID: "voice",
		Text: "今天有什么待办", Metadata: map[string]string{"source": "voice"},
	})
	if !strings.Contains(llm.lastUser, "口语播报模式：请严格仅用 2-3 句自然简洁的简体中文纯文本回复") {
		t.Fatalf("expected Chinese voice suffix, got: %s", llm.lastUser)
	}

	// Stray single CJK character inside an English sentence must still route to English.
	loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "lang", SenderID: "voice",
		Text: "呀 what time is it", Metadata: map[string]string{"source": "voice"},
	})
	if !strings.Contains(llm.lastUser, "Voice mode: Reply strictly in 2-3 natural plain-text English sentences") {
		t.Fatalf("expected English voice suffix, got: %s", llm.lastUser)
	}

	// Persisted history must store clean user text and strip reasoning_content across turns.
	saved, err := ss.Load("cli:lang")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range saved {
		if m.ReasoningContent != "" {
			t.Fatalf("reasoning_content should be stripped from persisted history: %+v", m)
		}
		if strings.Contains(m.Content, "Reply strictly in") || strings.Contains(m.Content, "请严格仅用") {
			t.Fatalf("turn language suffix leaked into saved history: %+v", m)
		}
	}
}
