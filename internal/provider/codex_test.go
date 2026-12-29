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
OUT=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then
    OUT="$2"
    shift 2
    continue
  fi
  shift
done
cat >/dev/null
printf '{"reply":"","tool_calls":[{"name":"todo_list","arguments":"{}"}]}' > "$OUT"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cli := provider.NewClient(config.LLMConfig{
		BaseURL:    "codex://" + fakeBin,
		Model:      "codex",
		TimeoutSec: 15,
	})
	resp, err := cli.Chat(context.Background(), provider.ChatRequest{
		Messages: []provider.Message{{Role: "user", Content: "check todos"}},
	})
	if err != nil {
		t.Fatalf("codex client chat failed: %v", err)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Function.Name != "todo_list" {
		t.Fatalf("expected 1 todo_list tool call, got %+v", resp)
	}
}
