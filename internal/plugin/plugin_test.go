package plugin_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tars/internal/core"
	"tars/internal/plugin"
)

func TestPluginDiscoverEnableDisableDoctorAndSkillDisclosure(t *testing.T) {
	root := t.TempDir()

	// 1. Valid MCP + skills plugin.
	haDir := filepath.Join(root, "home-assistant")
	if err := os.MkdirAll(filepath.Join(haDir, "skills", "ha_guide"), 0o755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(haDir, "run.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: ha_guide\ndescription: Control Home Assistant lights safely.\nalways: false\n---\nSECRET_BODY_DO_NOT_LEAK\n"
	if err := os.WriteFile(filepath.Join(haDir, "skills", "ha_guide", "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	manifest := `{
  "name": "home-assistant",
  "version": "0.1.0",
  "kind": "mcp",
  "transport": "stdio",
  "command": "./run.sh",
  "on_demand": true,
  "requires_confirm": false,
  "env_allowlist": ["HA_URL", "HA_TOKEN"],
  "skills_dir": "./skills"
}`
	if err := os.WriteFile(filepath.Join(haDir, "plugin.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Malicious plugin attempting command path traversal outside plugin dir -> rejected.
	badDir := filepath.Join(root, "bad-escape")
	if err := os.MkdirAll(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	badManifest := `{"name":"bad-escape","kind":"mcp","transport":"stdio","command":"../../bin/sh"}`
	if err := os.WriteFile(filepath.Join(badDir, "plugin.json"), []byte(badManifest), 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, errs := plugin.Discover(root)
	if len(loaded) != 1 || loaded[0].Manifest.Name != "home-assistant" {
		t.Fatalf("expected 1 valid plugin, got loaded=%+v errs=%v", loaded, errs)
	}
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "escapes plugin directory") {
		t.Fatalf("expected traversal error for bad-escape, got errs=%v", errs)
	}

	srv, ok := loaded[0].ToMCPServer()
	if !ok || srv.Command != scriptPath || srv.WorkDir != haDir || len(srv.EnvAllowlist) != 2 {
		t.Fatalf("unexpected MCPServerConfig: %+v ok=%v", srv, ok)
	}

	// Verify progressive disclosure of plugin skills_dir via ContextBuilder (summary only, no body leak).
	skillsDir, err := loaded[0].ResolveSkillsDir()
	if err != nil || skillsDir == "" {
		t.Fatalf("ResolveSkillsDir failed: %q err=%v", skillsDir, err)
	}
	ctxPrompt, err := core.NewContextBuilder(t.TempDir(), skillsDir).Build()
	if err != nil {
		t.Fatalf("ContextBuilder.Build: %v", err)
	}
	if !strings.Contains(ctxPrompt, "Control Home Assistant lights safely.") || strings.Contains(ctxPrompt, "SECRET_BODY_DO_NOT_LEAK") {
		t.Fatalf("plugin skill disclosure broken:\n%s", ctxPrompt)
	}

	// Toggle disable -> ToMCPServer returns false; re-enable -> true.
	if err := plugin.SetEnabled(root, "home-assistant", false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	reloaded, _ := plugin.Discover(root)
	if len(reloaded) != 1 || reloaded[0].Manifest.IsEnabled() {
		t.Fatalf("expected disabled plugin after SetEnabled(false): %+v", reloaded)
	}
	if _, ok := reloaded[0].ToMCPServer(); ok {
		t.Fatal("disabled plugin must not convert to active MCP server")
	}

	// Doctor checks report OK for valid plugin and FAIL for bad-escape.
	diags := plugin.Doctor(root)
	if len(diags) != 2 {
		t.Fatalf("expected 2 diagnostics, got %+v", diags)
	}
	foundOK := false
	for _, d := range diags {
		if d.Name == "home-assistant" && d.OK {
			foundOK = true
		}
	}
	if !foundOK {
		t.Fatalf("expected home-assistant doctor OK, got %+v", diags)
	}
}
