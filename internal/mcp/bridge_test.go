package mcpbridge_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/core"
	mcpbridge "tars/internal/mcp"
	"tars/internal/store"
	"tars/internal/tools"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to resolve caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

func workerPython(t *testing.T, root string) string {
	t.Helper()
	venvPy := filepath.Join(root, "workers", ".venv", "bin", "python")
	if _, err := os.Stat(venvPy); err != nil {
		t.Skipf("worker venv not present at %s: %v", venvPy, err)
	}
	return venvPy
}

func TestStdioOCRWorkerDiscoveryAndExecution(t *testing.T) {
	root := repoRoot(t)
	py := workerPython(t, root)
	script := filepath.Join(root, "workers", "ocr_mcp.py")

	ws := t.TempDir()
	sampleFile := filepath.Join(ws, "invoice.txt")
	if err := os.WriteFile(sampleFile, []byte("TARS MISSION LOG #42"), 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	reg := tools.NewRegistry(nil, db)
	tools.RegisterBuiltins(reg, ws, db)

	bridge := mcpbridge.NewBridge()
	defer bridge.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Exercise on-demand stdio mode (connects for discovery, exits, re-spawns on call).
	srvCfg := config.MCPServerConfig{
		Name:      "ocr",
		Transport: "stdio",
		Command:   py,
		Args:      []string{script, "--dry-run"},
		OnDemand:  true,
	}

	count, err := bridge.MountServer(ctx, srvCfg, reg)
	if err != nil {
		t.Fatalf("mount ocr stdio server: %v", err)
	}
	if count != 1 || bridge.ToolCount() != 1 {
		t.Fatalf("expected 1 discovered MCP tool, got count=%d total=%d", count, bridge.ToolCount())
	}

	// Verify direct tool execution through Registry.
	out, err := reg.Execute(ctx, "cli:test", "mcp_ocr_ocr_extract", map[string]any{"path": sampleFile})
	if err != nil {
		t.Fatalf("execute mcp_ocr_ocr_extract: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("expected JSON from ocr worker, got %q: %v", out, err)
	}
	if parsed["status"] != "dry_run" || !strings.Contains(parsed["text"].(string), "TARS MISSION LOG #42") {
		t.Fatalf("unexpected ocr worker payload: %+v", parsed)
	}

	// Verify Fast-Path /ocr routes cleanly to the mounted MCP worker and records ocr_docs.
	cfg := config.Default()
	cfg.Workspace = ws
	router := core.NewFastPathRouter(cfg, db, reg, bridge.ToolCount, nil)
	reply, handled, err := router.TryHandle(ctx, bus.InboundMessage{
		Channel: "cli", ChatID: "test", Text: "/ocr " + sampleFile,
	})
	if err != nil || !handled || !strings.Contains(reply, "TARS MISSION LOG #42") {
		t.Fatalf("fast-path /ocr failed: handled=%v err=%v reply=%q", handled, err, reply)
	}
	// Verify Fast-Path /ocr rejects paths outside workspace.
	if _, _, err := router.TryHandle(ctx, bus.InboundMessage{
		Channel: "siri", ChatID: "iphone", Text: "/ocr /etc/hosts",
	}); err == nil {
		t.Fatal("expected /ocr /etc/hosts outside workspace to be rejected")
	}
}

func TestStdioTTSAndSTTWorkersDryRun(t *testing.T) {
	root := repoRoot(t)
	py := workerPython(t, root)
	ttsScript := filepath.Join(root, "workers", "tts_mcp.py")
	sttScript := filepath.Join(root, "workers", "stt_mcp.py")
	exampleCfg := filepath.Join(root, "config.example.json")

	reg := tools.NewRegistry(nil, nil)
	bridge := mcpbridge.NewBridge()
	defer bridge.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if _, err := bridge.MountServer(ctx, config.MCPServerConfig{
		Name: "tts", Transport: "stdio", Command: py, Args: []string{ttsScript, "--dry-run"}, OnDemand: true,
	}, reg); err != nil {
		t.Fatalf("mount tts: %v", err)
	}
	if _, err := bridge.MountServer(ctx, config.MCPServerConfig{
		Name: "stt", Transport: "stdio", Command: py, Args: []string{sttScript, "--dry-run", "--config", exampleCfg}, OnDemand: false,
	}, reg); err != nil {
		t.Fatalf("mount stt: %v", err)
	}

	router := core.NewFastPathRouter(config.Default(), nil, reg, bridge.ToolCount, nil)
	sayOut, handled, err := router.TryHandle(ctx, bus.InboundMessage{
		Channel: "cli", ChatID: "test", Text: "/say Humor setting 75 percent",
	})
	if err != nil || !handled || !strings.Contains(sayOut, `"status": "dry_run"`) {
		t.Fatalf("fast-path /say failed: handled=%v err=%v out=%q", handled, err, sayOut)
	}

	kwsOut, err := reg.Execute(ctx, "cli:test", "mcp_stt_kws_check_wake_word", map[string]any{
		"transcript_or_audio": "你好 塔斯，今天天气如何",
	})
	if err != nil {
		t.Fatalf("kws_check_wake_word failed: %v", err)
	}
	if !strings.Contains(kwsOut, `"detected": true`) || !strings.Contains(kwsOut, "hey tars") {
		t.Fatalf("unexpected kws output: %s", kwsOut)
	}

	// Simulate persistent worker drop via Close() and verify automatic reconnect on next call.
	_ = bridge.Close()
	kwsRetry, err := reg.Execute(ctx, "cli:test", "mcp_stt_kws_check_wake_word", map[string]any{
		"transcript_or_audio": "hey tars status",
	})
	if err != nil || !strings.Contains(kwsRetry, `"detected": true`) {
		t.Fatalf("expected persistent MCP auto-reconnect to succeed, got out=%q err=%v", kwsRetry, err)
	}
}
