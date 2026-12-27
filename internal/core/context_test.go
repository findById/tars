package core_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tars/internal/core"
)

func TestContextBuilderProgressiveSkillDisclosureAndMemoryTruncation(t *testing.T) {
	ws := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("SOUL.md", "# TARS\nhonesty: 90%\nhumor: 75%\n")
	mustWrite("USER.md", "Operator prefers terse updates.")
	mustWrite("memory/MEMORY.md", strings.Repeat("M", 9500))
	mustWrite("skills/core_protocol/SKILL.md", "---\nname: core_protocol\ndescription: Core rules\nalways: true\n---\nALWAYS_INJECTED_BODY")
	mustWrite("skills/pdf_ocr/SKILL.md", "---\nname: pdf_ocr\ndescription: Extract text from scanned PDFs\nalways: false\n---\nSECRET_ON_DEMAND_BODY_MUST_NOT_LEAK")

	cb := core.NewContextBuilder(ws)
	prompt, err := cb.Build()
	if err != nil {
		t.Fatalf("build context: %v", err)
	}

	// Always-on skill body MUST be injected.
	if !strings.Contains(prompt, "ALWAYS_INJECTED_BODY") {
		t.Fatal("expected always:true skill body in prompt")
	}

	// Non-always skill MUST only expose a single-line summary + path, NOT its body.
	if strings.Contains(prompt, "SECRET_ON_DEMAND_BODY_MUST_NOT_LEAK") {
		t.Fatal("on-demand skill body leaked into system prompt")
	}
	if !strings.Contains(prompt, "- skills/pdf_ocr/SKILL.md: Extract text from scanned PDFs") {
		t.Fatalf("expected single-line skill summary in prompt, got:\n%s", prompt)
	}

	// MEMORY.md MUST be truncated at 8,000 chars.
	if !strings.Contains(prompt, "truncated at 8000 chars") {
		t.Fatal("expected MEMORY.md truncation notice")
	}
	if strings.Count(prompt, "M") > 8050 {
		t.Fatalf("MEMORY.md was not truncated, M count=%d", strings.Count(prompt, "M"))
	}
}
