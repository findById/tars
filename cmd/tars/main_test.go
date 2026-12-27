package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tars/internal/tools"
)

func TestInitCreatesWorkspaceAndDoesNotOverwriteExisting(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	wsPath := filepath.Join(tmp, "workspace")

	if err := run([]string{"init", "--config", cfgPath, "--workspace", wsPath}); err != nil {
		t.Fatalf("tars init failed: %v", err)
	}

	for _, rel := range []string{
		"SOUL.md",
		"USER.md",
		filepath.Join("memory", "MEMORY.md"),
		filepath.Join("skills", "document_triage", "SKILL.md"),
	} {
		if _, err := os.Stat(filepath.Join(wsPath, rel)); err != nil {
			t.Fatalf("expected %s to exist after init: %v", rel, err)
		}
	}
	cfgBytes, err := os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(cfgBytes), `"hey tars"`) {
		t.Fatalf("expected config.json with wake_words, got err=%v content=%s", err, string(cfgBytes))
	}

	// Modify SOUL.md and re-run init to verify non-destructive behavior.
	soulPath := filepath.Join(wsPath, "SOUL.md")
	if err := os.WriteFile(soulPath, []byte("CUSTOM_SOUL"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"init", "--config", cfgPath, "--workspace", wsPath}); err != nil {
		t.Fatalf("second init failed: %v", err)
	}
	after, _ := os.ReadFile(soulPath)
	if string(after) != "CUSTOM_SOUL" {
		t.Fatalf("tars init overwrote existing SOUL.md: %q", string(after))
	}
}

func TestChannelAwareConfirmBlocksRemoteAndDaemonFailClosed(t *testing.T) {
	ws := t.TempDir()
	confirmFn := makeChannelAwareConfirm(false, nil)
	reg := tools.NewRegistry(confirmFn, nil)
	tools.RegisterBuiltins(reg, ws, nil)

	// Remote siri channel must be denied immediately without touching stdin.
	if _, err := reg.Execute(context.Background(), "siri:iphone", "write_file", map[string]any{
		"path": "x.txt", "content": "blocked",
	}); err == nil || !strings.Contains(err.Error(), "blocked on remote/daemon channel") {
		t.Fatalf("expected remote channel confirm block, got %v", err)
	}

	// Daemon mode must also deny even for cli: session keys.
	daemonConfirm := makeChannelAwareConfirm(true, nil)
	regDaemon := tools.NewRegistry(daemonConfirm, nil)
	tools.RegisterBuiltins(regDaemon, ws, nil)
	if _, err := regDaemon.Execute(context.Background(), "cli:local", "write_file", map[string]any{
		"path": "x.txt", "content": "blocked",
	}); err == nil || !strings.Contains(err.Error(), "blocked on remote/daemon channel") {
		t.Fatalf("expected daemon confirm block, got %v", err)
	}
}
