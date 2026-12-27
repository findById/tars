package core_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/core"
	"tars/internal/store"
	"tars/internal/tools"
)

type fakeInboxOCRTool struct {
	calls atomic.Int32
}

func (f *fakeInboxOCRTool) Name() string          { return "mcp_ocr_ocr_extract" }
func (f *fakeInboxOCRTool) Description() string   { return "mock ocr" }
func (f *fakeInboxOCRTool) RequiresConfirm() bool { return false }
func (f *fakeInboxOCRTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}
}
func (f *fakeInboxOCRTool) Execute(_ context.Context, args map[string]any) (string, error) {
	f.calls.Add(1)
	return "extracted:" + filepath.Base(args["path"].(string)), nil
}

func TestBridgeFastPathsThrottleAndMuteStateSync(t *testing.T) {
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(filepath.Join(ws, "inbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "inbox", "doc1.png"), []byte("img"), 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := store.OpenSQLite(filepath.Join(tmp, "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, _ = db.AddTodo("verify protocol-agnostic bridge")

	cfg := config.Default()
	cfg.Workspace = ws
	cfg.DBPath = filepath.Join(tmp, "tars.db")
	cfg.AutoSpeak = true

	reg := tools.NewRegistry(nil, db)
	tools.RegisterBuiltins(reg, ws, db)
	mockOCR := &fakeInboxOCRTool{}
	reg.Register(mockOCR)

	router := core.NewFastPathRouter(cfg, db, reg, func() int { return 1 }, nil)
	router.SetThrottleWindow(5 * time.Second)

	type syncEvent struct {
		origin string
		muted  bool
	}
	var syncEvents []syncEvent
	router.SetStateSyncer(func(origin string, muted bool) {
		syncEvents = append(syncEvents, syncEvent{origin: origin, muted: muted})
	})

	llm := &panicLLM{}
	loop := core.NewAgentLoop(bus.New(8), core.NewAgentRunner(llm, reg, 4), core.WithFastRouter(router))

	// 1) /briefing zero LLM + throttle.
	out1 := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "bridge", SenderID: "bridge:adapter_a", ChatID: "bridge:default", Text: "/briefing",
		Metadata: map[string]string{"source": "adapter_a"},
	})
	if out1.Err != "" || !strings.Contains(out1.Text, "verify protocol-agnostic bridge") {
		t.Fatalf("unexpected /briefing: %+v", out1)
	}
	out2 := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "bridge", SenderID: "bridge:adapter_a", ChatID: "bridge:default", Text: "/briefing",
	})
	if !strings.Contains(out2.Text, "cooling down") {
		t.Fatalf("expected /briefing cooldown, got %+v", out2)
	}

	// 2) /ocr inbox zero LLM + throttle.
	ocr1 := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "bridge", SenderID: "bridge:adapter_a", ChatID: "bridge:default", Text: "/ocr inbox",
	})
	if ocr1.Err != "" || !strings.Contains(ocr1.Text, "1 processed") || mockOCR.calls.Load() != 1 {
		t.Fatalf("unexpected /ocr inbox: %+v calls=%d", ocr1, mockOCR.calls.Load())
	}
	ocr2 := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "bridge", SenderID: "bridge:adapter_a", ChatID: "bridge:default", Text: "/ocr inbox",
	})
	if !strings.Contains(ocr2.Text, "cooling down") || mockOCR.calls.Load() != 1 {
		t.Fatalf("expected /ocr inbox cooldown, got %+v", ocr2)
	}

	// 3) Mute ON from CLI -> flag created + sync fired once with origin="cli".
	flagPath := filepath.Join(tmp, "runtime", "tts_muted.flag")
	loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", SenderID: "local", ChatID: "local", Text: "/tts mute on",
	})
	if !router.IsMuted() {
		t.Fatal("expected router muted=true")
	}
	if _, err := os.Stat(flagPath); err != nil {
		t.Fatalf("expected tts_muted.flag created: %v", err)
	}

	// Repeating /tts mute on when already muted MUST NOT fire duplicate sync.
	loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", SenderID: "local", ChatID: "local", Text: "/tts mute on",
	})

	// Mute OFF from bridge source "adapter_a" -> flag removed + sync fired with origin="adapter_a".
	loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "bridge", SenderID: "bridge:adapter_a", ChatID: "bridge:default", Text: "/tts mute off",
		Metadata: map[string]string{"source": "adapter_a"},
	})
	if router.IsMuted() {
		t.Fatal("expected router muted=false")
	}
	if _, err := os.Stat(flagPath); !os.IsNotExist(err) {
		t.Fatalf("expected tts_muted.flag removed, err=%v", err)
	}

	if len(syncEvents) != 2 ||
		syncEvents[0] != (syncEvent{origin: "cli", muted: true}) ||
		syncEvents[1] != (syncEvent{origin: "adapter_a", muted: false}) {
		t.Fatalf("unexpected sync events: %+v", syncEvents)
	}
	if llm.calls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls, got %d", llm.calls.Load())
	}
}

func TestMemoryFastPathAndEnhancedBriefing(t *testing.T) {
	tmp := t.TempDir()
	db, err := store.OpenSQLite(filepath.Join(tmp, "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, _ = db.AddTodo("renew TLS cert")
	_, _, _ = db.SaveMemory("home", "快递放在小区东门丰巢柜", "快递,丰巢")
	_, _ = db.UpsertOCRDoc("inbox/invoice.png", "hash-inv-1", "2026年12月电费账单 188元")

	cfg := config.Default()
	cfg.Workspace = filepath.Join(tmp, "ws")
	cfg.DBPath = filepath.Join(tmp, "tars.db")
	reg := tools.NewRegistry(nil, db)
	tools.RegisterBuiltins(reg, cfg.Workspace, db)
	router := core.NewFastPathRouter(cfg, db, reg, func() int { return 0 }, nil)
	llm := &panicLLM{}
	loop := core.NewAgentLoop(bus.New(8), core.NewAgentRunner(llm, reg, 4), core.WithFastRouter(router))

	memOut := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "siri", SenderID: "siri", ChatID: "iphone", Text: "/memory 丰巢",
	})
	if memOut.Err != "" || !strings.Contains(memOut.Text, "快递放在小区东门丰巢柜") {
		t.Fatalf("unexpected /memory output: %+v", memOut)
	}

	briefOut := loop.HandleMessage(context.Background(), bus.InboundMessage{
		Channel: "cli", SenderID: "local", ChatID: "local", Text: "/briefing",
	})
	if briefOut.Err != "" ||
		!strings.Contains(briefOut.Text, "renew TLS cert") ||
		!strings.Contains(briefOut.Text, "快递放在小区东门丰巢柜") ||
		!strings.Contains(briefOut.Text, "invoice.png") {
		t.Fatalf("expected enhanced briefing to include todo, memory, and OCR doc:\n%s", briefOut.Text)
	}
	if llm.calls.Load() != 0 {
		t.Fatalf("expected 0 LLM calls, got %d", llm.calls.Load())
	}
}

func TestOCRSandboxAndInboxHashSkip(t *testing.T) {
	outer := t.TempDir()
	ws := filepath.Join(outer, "ws")
	if err := os.MkdirAll(filepath.Join(ws, "inbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outer, "outside.png")
	if err := os.WriteFile(outsideFile, []byte("secret-img"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(ws, "escape.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "inbox", "same.png"), []byte("same-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := store.OpenSQLite(filepath.Join(outer, "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := config.Default()
	cfg.Workspace = ws
	cfg.DBPath = filepath.Join(outer, "tars.db")
	reg := tools.NewRegistry(nil, db)
	mockOCR := &fakeInboxOCRTool{}
	reg.Register(mockOCR)
	router := core.NewFastPathRouter(cfg, db, reg, func() int { return 1 }, nil)
	router.SetThrottleWindow(0)

	// Reject paths outside workspace (absolute, traversal, symlink escape).
	for _, bad := range []string{outsideFile, "../outside.png", "escape.png"} {
		if _, _, err := router.TryHandle(context.Background(), bus.InboundMessage{
			Channel: "siri", ChatID: "iphone", Text: "/ocr " + bad,
		}); err == nil {
			t.Fatalf("expected /ocr %q outside workspace to be rejected", bad)
		}
	}

	// First /ocr inbox processes 1 file; second /ocr inbox skips unchanged file by byte SHA-256 without invoking OCR again.
	r1, handled, err := router.TryHandle(context.Background(), bus.InboundMessage{
		Channel: "bridge", ChatID: "default", Text: "/ocr inbox",
	})
	if err != nil || !handled || !strings.Contains(r1, "1 processed") || mockOCR.calls.Load() != 1 {
		t.Fatalf("first /ocr inbox unexpected: r1=%q err=%v calls=%d", r1, err, mockOCR.calls.Load())
	}
	r2, handled, err := router.TryHandle(context.Background(), bus.InboundMessage{
		Channel: "bridge", ChatID: "default", Text: "/ocr inbox",
	})
	if err != nil || !handled || !strings.Contains(r2, "1 skipped") || mockOCR.calls.Load() != 1 {
		t.Fatalf("second /ocr inbox should skip unchanged file: r2=%q err=%v calls=%d", r2, err, mockOCR.calls.Load())
	}
}
