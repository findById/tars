package core

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/store"
	"tars/internal/tools"
)

type stubTool struct {
	name string
	out  string
}

func (s stubTool) Name() string        { return s.name }
func (s stubTool) Description() string { return "stub" }
func (s stubTool) Parameters() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (s stubTool) RequiresConfirm() bool { return false }
func (s stubTool) Execute(_ context.Context, _ map[string]any) (string, error) {
	return s.out, nil
}

func TestIngestTextAndSearchTraceableChunks(t *testing.T) {
	ws := t.TempDir()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	reg := tools.NewRegistry(nil, db)
	tools.RegisterBuiltins(reg, ws, db)
	ing := NewIngestor(ws, db, reg)

	inboxDir := filepath.Join(ws, "inbox")
	if err := os.MkdirAll(inboxDir, 0o755); err != nil {
		t.Fatal(err)
	}
	docPath := filepath.Join(inboxDir, "project_plan_2026.md")
	content := "项目交付说明\n\n第一部分：预算上限为 12000 元，验收后 15 日内结清。\n\n第二部分：若延期交付，需提前三天书面说明原因。"
	if err := os.WriteFile(docPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// Backdate mtime so InboxWatcher considers it settled.
	past := time.Now().Add(-3 * time.Second)
	_ = os.Chtimes(docPath, past, past)

	watcher := NewInboxWatcher(ing, time.Second, nil)
	if n := watcher.ScanOnce(context.Background()); n != 1 {
		t.Fatalf("expected 1 ingested file from inbox, got %d", n)
	}
	// Original file should have been archived out of inbox/.
	if _, err := os.Stat(docPath); !os.IsNotExist(err) {
		t.Fatalf("expected inbox file to be moved to archive")
	}

	// Verify Chinese substring search returns traceable locator.
	hits, err := db.SearchKnowledge("延期交付", 5)
	if err != nil {
		t.Fatalf("search knowledge: %v", err)
	}
	if len(hits) == 0 {
		t.Fatalf("expected at least 1 knowledge hit")
	}
	if hits[0].Title != "project_plan_2026.md" || hits[0].Locator == "" || !strings.HasPrefix(hits[0].ArchivePath, "archive/") {
		t.Fatalf("unexpected hit metadata: %+v", hits[0])
	}

	// Verify /kb Fast-Path works with zero LLM calls.
	cfg := config.Default()
	cfg.Workspace = ws
	router := NewFastPathRouter(cfg, db, reg, func() int { return 0 }, nil)
	router.SetIngestor(ing)

	reply, handled, err := router.TryHandle(context.Background(), bus.InboundMessage{
		Channel: "cli", ChatID: "local", Text: "/kb 预算上限",
	})
	if err != nil || !handled {
		t.Fatalf("expected /kb to be handled, err=%v", err)
	}
	if !strings.Contains(reply, "project_plan_2026.md") || !strings.Contains(reply, "12000") {
		t.Fatalf("unexpected /kb reply: %s", reply)
	}

	// Re-dropping identical content should skip idempotently.
	if err := os.WriteFile(docPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ing.IngestFile(context.Background(), "cli:test", filepath.Join("inbox", "project_plan_2026.md"), true)
	if err != nil {
		t.Fatalf("re-ingest: %v", err)
	}
	if !res.Skipped {
		t.Fatalf("expected duplicate file to be skipped")
	}
}

func TestIngestStructuredOCRAndAudioTimestamps(t *testing.T) {
	ws := t.TempDir()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ocrJSON, _ := json.Marshal(map[string]any{
		"status": "ok",
		"text":   "Page one text\nPage two clause",
		"pages": []map[string]string{
			{"locator": "page 1", "text": "甲方与乙方签订保密协议。"},
			{"locator": "page 2", "text": "违约赔偿上限为五十万元。"},
		},
	})
	sttJSON, _ := json.Marshal(map[string]any{
		"status": "ok",
		"text":   "[00:00-00:18] 客户提到下周五开庭。",
		"segments": []map[string]string{
			{"locator": "00:00-00:18", "text": "客户提到下周五开庭。"},
			{"locator": "00:18-00:35", "text": "需要提前准备银行流水证据。"},
		},
	})

	reg := tools.NewRegistry(nil, db)
	reg.Register(stubTool{name: "mcp_ocr_extract", out: string(ocrJSON)})
	reg.Register(stubTool{name: "mcp_stt_transcribe_long", out: string(sttJSON)})
	ing := NewIngestor(ws, db, reg)

	pdfPath := filepath.Join(ws, "nda.pdf")
	_ = os.WriteFile(pdfPath, []byte("%PDF-1.4 fake"), 0o644)
	resPDF, err := ing.IngestFile(context.Background(), "cli:test", "nda.pdf", false)
	if err != nil {
		t.Fatalf("ingest pdf: %v", err)
	}
	if resPDF.DocType != "pdf" || resPDF.ChunkCount != 2 {
		t.Fatalf("unexpected pdf result: %+v", resPDF)
	}

	audioPath := filepath.Join(ws, "client_call.m4a")
	_ = os.WriteFile(audioPath, []byte("fake m4a"), 0o644)
	resAud, err := ing.IngestFile(context.Background(), "cli:test", "client_call.m4a", false)
	if err != nil {
		t.Fatalf("ingest audio: %v", err)
	}
	if resAud.DocType != "audio" || resAud.ChunkCount != 2 {
		t.Fatalf("unexpected audio result: %+v", resAud)
	}

	hits, err := db.SearchKnowledge("银行流水", 5)
	if err != nil || len(hits) != 1 || hits[0].Locator != "00:18-00:35" {
		t.Fatalf("expected timestamped audio hit 00:18-00:35, got %+v (err=%v)", hits, err)
	}
	pdfHits, err := db.SearchKnowledge("五十万元", 5)
	if err != nil || len(pdfHits) != 1 || pdfHits[0].Locator != "page 2" {
		t.Fatalf("expected page 2 pdf hit, got %+v (err=%v)", pdfHits, err)
	}
}

func TestIngestRejectsWorkerDiagnosticOrError(t *testing.T) {
	ws := t.TempDir()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	diagJSON, _ := json.Marshal(map[string]any{
		"status":       "diagnostic",
		"error":        "neither pymupdf nor pypdf is installed",
		"install_hint": "uv pip install pymupdf",
	})
	reg := tools.NewRegistry(nil, db)
	reg.Register(stubTool{name: "mcp_ocr_extract", out: string(diagJSON)})
	ing := NewIngestor(ws, db, reg)

	pdfPath := filepath.Join(ws, "broken.pdf")
	_ = os.WriteFile(pdfPath, []byte("%PDF-1.4"), 0o644)
	if _, err := ing.IngestFile(context.Background(), "web:upload", "broken.pdf", false); err == nil {
		t.Fatalf("expected diagnostic response to fail ingestion, not index error JSON")
	}
	if n, _ := db.CountKnowledgeDocs(); n != 0 {
		t.Fatalf("expected 0 indexed docs after failed diagnostic, got %d", n)
	}
}
