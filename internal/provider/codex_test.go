package provider_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"tars/internal/config"
	"tars/internal/provider"
)

func TestCodexCLIClientParsesStructuredToolCallsAndReply(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "fake-codex")
	script := `#!/bin/sh
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then
    shift
    out="$1"
  fi
  shift
done
cat > /dev/null
cat <<'EOF' > "$out"
{"reply":"","tool_calls":[{"name":"todo_add","arguments":"{\"text\":\"dock endurance\"}"}]}
EOF
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default().LLM
	cfg.BaseURL = "codex://" + fakeBin
	client := provider.NewClient(cfg)

	resp, err := client.Chat(context.Background(), provider.ChatRequest{
		Messages: []provider.Message{{Role: "user", Content: "add a todo"}},
	})
	if err != nil {
		t.Fatalf("codex client chat failed: %v", err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != "todo_add" {
		t.Fatalf("unexpected tool calls: %+v", resp.ToolCalls)
	}
	if resp.ToolCalls[0].Function.Arguments != `{"text":"dock endurance"}` {
		t.Fatalf("unexpected arguments: %q", resp.ToolCalls[0].Function.Arguments)
	}
}
