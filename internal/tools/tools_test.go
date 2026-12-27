package tools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tars/internal/store"
	"tars/internal/tools"
)

func TestSandboxRejectsTraversalAndSymlinkEscape(t *testing.T) {
	outer := t.TempDir()
	ws := filepath.Join(outer, "workspace")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}

	secretPath := filepath.Join(outer, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("TOP_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink inside workspace pointing outside workspace.
	escapeLink := filepath.Join(ws, "escape.txt")
	if err := os.Symlink(secretPath, escapeLink); err != nil {
		t.Fatal(err)
	}
	// Directory symlink inside workspace pointing outside workspace.
	escapeDir := filepath.Join(ws, "escape_dir")
	if err := os.Symlink(outer, escapeDir); err != nil {
		t.Fatal(err)
	}
	// Legitimate file inside workspace.
	if err := os.WriteFile(filepath.Join(ws, "ok.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	allowAll := func(context.Context, string, string) (bool, error) { return true, nil }
	reg := tools.NewRegistry(allowAll, nil)
	tools.RegisterBuiltins(reg, ws, nil)

	// Legitimate read works.
	out, err := reg.Execute(context.Background(), "cli:test", "read_file", map[string]any{"path": "ok.txt"})
	if err != nil || out != "hello" {
		t.Fatalf("legitimate read failed: out=%q err=%v", out, err)
	}

	// .. traversal rejected.
	for _, bad := range []string{"../secret.txt", "sub/../../secret.txt", "/etc/passwd", "escape.txt", "escape_dir/secret.txt"} {
		if _, err := reg.Execute(context.Background(), "cli:test", "read_file", map[string]any{"path": bad}); err == nil {
			t.Fatalf("read_file should have rejected %q", bad)
		}
		if _, err := reg.Execute(context.Background(), "cli:test", "write_file", map[string]any{"path": bad, "content": "pwn"}); err == nil {
			t.Fatalf("write_file should have rejected %q", bad)
		}
	}

	// Verify outside file untouched.
	after, _ := os.ReadFile(secretPath)
	if string(after) != "TOP_SECRET" {
		t.Fatalf("outside secret was modified: %q", string(after))
	}
}

func TestHighRiskToolBlockedWithoutConfirmation(t *testing.T) {
	ws := t.TempDir()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Case 1: nil confirm handler must fail-closed.
	regNil := tools.NewRegistry(nil, db)
	tools.RegisterBuiltins(regNil, ws, db)
	if _, err := regNil.Execute(context.Background(), "cli:test", "write_file", map[string]any{
		"path": "note.txt", "content": "blocked",
	}); err == nil || !strings.Contains(err.Error(), "requires human confirmation") {
		t.Fatalf("expected fail-closed confirm error, got %v", err)
	}

	// Case 2: confirm handler returns false.
	deny := func(context.Context, string, string) (bool, error) { return false, nil }
	regDeny := tools.NewRegistry(deny, db)
	tools.RegisterBuiltins(regDeny, ws, db)
	if _, err := regDeny.Execute(context.Background(), "cli:test", "write_file", map[string]any{
		"path": "note.txt", "content": "blocked",
	}); err == nil || !strings.Contains(err.Error(), "denied by user") {
		t.Fatalf("expected user-denied error, got %v", err)
	}

	if _, statErr := os.Stat(filepath.Join(ws, "note.txt")); !os.IsNotExist(statErr) {
		t.Fatal("denied write_file must not create file")
	}

	// Case 3: confirm handler returns true -> succeeds.
	allow := func(context.Context, string, string) (bool, error) { return true, nil }
	regAllow := tools.NewRegistry(allow, db)
	tools.RegisterBuiltins(regAllow, ws, db)
	if _, err := regAllow.Execute(context.Background(), "cli:test", "write_file", map[string]any{
		"path": "sub/note.txt", "content": "approved",
	}); err != nil {
		t.Fatalf("approved write_file failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(ws, "sub/note.txt"))
	if err != nil || string(data) != "approved" {
		t.Fatalf("unexpected written file: %q err=%v", string(data), err)
	}

	audits, err := db.ListAudit(10)
	if err != nil || len(audits) != 3 {
		t.Fatalf("expected 3 audit entries, got %d err=%v", len(audits), err)
	}
}

func TestGetCurrentTimeTool(t *testing.T) {
	reg := tools.NewRegistry(nil, nil)
	tools.RegisterBuiltins(reg, t.TempDir(), nil)
	out, err := reg.Execute(context.Background(), "cli:test", "get_current_time", map[string]any{})
	if err != nil {
		t.Fatalf("get_current_time failed: %v", err)
	}
	if !strings.Contains(out, "local_time=") || !strings.Contains(out, "weekday=") {
		t.Fatalf("unexpected time output: %q", out)
	}
}

func TestRememberRecallAndForgetMemoryToolsSyncMarkdown(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "memory"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "memory", "MEMORY.md"), []byte("# Personal Notes\n- Keep this manual line.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Remember & recall work without confirmation (e.g. Siri remote channel).
	regNoConfirm := tools.NewRegistry(nil, db)
	tools.RegisterBuiltins(regNoConfirm, ws, db)

	out, err := regNoConfirm.Execute(context.Background(), "siri:iphone", "remember_fact", map[string]any{
		"category": "preference",
		"content":  "喝美式不加糖不加奶",
		"tags":     "coffee,饮食",
	})
	if err != nil || !strings.Contains(out, "Saved memory #1") {
		t.Fatalf("remember_fact failed: out=%q err=%v", out, err)
	}

	recalled, err := regNoConfirm.Execute(context.Background(), "siri:iphone", "recall_memory", map[string]any{"query": "美式"})
	if err != nil || !strings.Contains(recalled, "喝美式不加糖不加奶") {
		t.Fatalf("recall_memory failed: out=%q err=%v", recalled, err)
	}

	// MEMORY.md preserves manual note and syncs auto-memories block.
	mdBytes, err := os.ReadFile(filepath.Join(ws, "memory", "MEMORY.md"))
	if err != nil {
		t.Fatal(err)
	}
	md := string(mdBytes)
	if !strings.Contains(md, "Keep this manual line.") || !strings.Contains(md, "喝美式不加糖不加奶") {
		t.Fatalf("MEMORY.md sync failed:\n%s", md)
	}

	// forget_memory is destructive and must fail-closed without confirmation.
	if _, err := regNoConfirm.Execute(context.Background(), "siri:iphone", "forget_memory", map[string]any{"id": 1}); err == nil {
		t.Fatal("forget_memory must require confirmation")
	}

	allow := func(context.Context, string, string) (bool, error) { return true, nil }
	regAllow := tools.NewRegistry(allow, db)
	tools.RegisterBuiltins(regAllow, ws, db)
	if _, err := regAllow.Execute(context.Background(), "cli:local", "forget_memory", map[string]any{"id": 1}); err != nil {
		t.Fatalf("approved forget_memory failed: %v", err)
	}
	mdAfter, _ := os.ReadFile(filepath.Join(ws, "memory", "MEMORY.md"))
	if strings.Contains(string(mdAfter), "喝美式不加糖不加奶") || !strings.Contains(string(mdAfter), "Keep this manual line.") {
		t.Fatalf("MEMORY.md after forget_memory unexpected:\n%s", string(mdAfter))
	}
}
