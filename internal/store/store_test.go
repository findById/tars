package store_test

import (
	"path/filepath"
	"strings"
	"testing"

	"tars/internal/provider"
	"tars/internal/store"
)

func TestSQLiteTodosOCRAndRedactedAudit(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "tars.db")
	db, err := store.OpenSQLite(dbPath, "my-top-secret-key")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	id1, err := db.AddTodo("calibrate thrusters")
	if err != nil {
		t.Fatalf("add todo: %v", err)
	}
	id2, err := db.AddTodo("check endurance docking")
	if err != nil {
		t.Fatalf("add todo 2: %v", err)
	}

	todos, err := db.ListTodos(false)
	if err != nil || len(todos) != 2 {
		t.Fatalf("expected 2 pending todos, got %d err=%v", len(todos), err)
	}

	ok, err := db.MarkTodoDone(id1)
	if err != nil || !ok {
		t.Fatalf("mark todo done failed: ok=%v err=%v", ok, err)
	}
	pending, err := db.ListTodos(false)
	if err != nil || len(pending) != 1 || pending[0].ID != id2 {
		t.Fatalf("expected only todo #%d pending, got %+v", id2, pending)
	}

	// Idempotent OCR upsert by doc_hash.
	docID1, err := db.UpsertOCRDoc("a.pdf", "hash123", "first summary")
	if err != nil {
		t.Fatalf("upsert ocr 1: %v", err)
	}
	docID2, err := db.UpsertOCRDoc("a.pdf", "hash123", "updated summary")
	if err != nil {
		t.Fatalf("upsert ocr 2: %v", err)
	}
	if docID1 != docID2 {
		t.Fatalf("expected idempotent upsert same id, got %d vs %d", docID1, docID2)
	}
	doc, found, err := db.GetOCRDocByHash("hash123")
	if err != nil || !found || doc.Summary != "updated summary" {
		t.Fatalf("unexpected ocr doc: %+v found=%v err=%v", doc, found, err)
	}

	// Audit log secret redaction.
	if err := db.LogAudit(store.AuditEntry{
		SessionKey:  "cli:local",
		ToolName:    "write_file",
		ArgsSummary: `{"api_key":"sk-1234567890abcdef","note":"my-top-secret-key"}`,
		Status:      "ok",
		DurationMS:  12,
	}); err != nil {
		t.Fatalf("log audit: %v", err)
	}
	entries, err := db.ListAudit(5)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected 1 audit entry, got %d err=%v", len(entries), err)
	}
	if strings.Contains(entries[0].ArgsSummary, "sk-1234567890abcdef") || strings.Contains(entries[0].ArgsSummary, "my-top-secret-key") {
		t.Fatalf("secret leaked in audit_log: %s", entries[0].ArgsSummary)
	}
}

func TestFileSessionStoreSlidingWindow(t *testing.T) {
	ws := t.TempDir()
	ss, err := store.NewFileSessionStore(ws, 3)
	if err != nil {
		t.Fatalf("new session store: %v", err)
	}

	msgs := []provider.Message{
		{Role: "user", Content: "m1"},
		{Role: "assistant", Content: "m2"},
		{Role: "user", Content: "m3"},
		{Role: "assistant", Content: "m4"},
	}
	if err := ss.Save("cli:local", msgs); err != nil {
		t.Fatalf("save: %v", err)
	}

	loaded, err := ss.Load("cli:local")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded) != 3 || loaded[0].Content != "m2" || loaded[2].Content != "m4" {
		t.Fatalf("unexpected sliding window result: %+v", loaded)
	}

	// Sliding window cutting between assistant(tool_calls) and tool result must not leave orphan tool messages.
	withTools := []provider.Message{
		{Role: "user", Content: "q1"},
		{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "tc1", Type: "function", Function: provider.FunctionCall{Name: "get_weather", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "tc1", Name: "get_weather", Content: "sunny"},
		{Role: "assistant", Content: "It is sunny."},
		{Role: "user", Content: "q2"},
	}
	if err := ss.Save("cli:tools", withTools); err != nil {
		t.Fatalf("save tool history: %v", err)
	}
	loadedTools, err := ss.Load("cli:tools")
	if err != nil {
		t.Fatalf("load tool history: %v", err)
	}
	if len(loadedTools) == 0 || loadedTools[0].Role == "tool" {
		t.Fatalf("history must never start with orphan tool message: %+v", loadedTools)
	}
}

func TestSQLiteMemoriesFTSAndChineseSearch(t *testing.T) {
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"), "secret-tok-999")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	id1, created1, err := db.SaveMemory("home", "快递一般放在东门丰巢柜", "快递,丰巢")
	if err != nil || !created1 || id1 <= 0 {
		t.Fatalf("save memory 1: id=%d created=%v err=%v", id1, created1, err)
	}
	// Idempotent upsert updates metadata without creating a duplicate row.
	id1Dup, createdDup, err := db.SaveMemory("home", "快递一般放在东门丰巢柜", "快递,丰巢,门禁")
	if err != nil || createdDup || id1Dup != id1 {
		t.Fatalf("expected idempotent update on same content: id=%d created=%v err=%v", id1Dup, createdDup, err)
	}
	if _, _, err := db.SaveMemory("schedule", "Weekly sync happens every Friday at 15:00 secret-tok-999", "work,meeting"); err != nil {
		t.Fatalf("save memory 2: %v", err)
	}

	// Chinese substring search works reliably.
	zhRes, err := db.SearchMemories("丰巢", 10)
	if err != nil || len(zhRes) != 1 || zhRes[0].ID != id1 {
		t.Fatalf("chinese memory search failed: %+v err=%v", zhRes, err)
	}
	// English FTS search works and secrets are redacted.
	enRes, err := db.SearchMemories("Friday sync", 10)
	if err != nil || len(enRes) != 1 {
		t.Fatalf("english FTS search failed: %+v err=%v", enRes, err)
	}
	if strings.Contains(enRes[0].Content, "secret-tok-999") {
		t.Fatalf("secret leaked in memory content: %s", enRes[0].Content)
	}

	cnt, err := db.CountMemories()
	if err != nil || cnt != 2 {
		t.Fatalf("expected 2 memories, got %d err=%v", cnt, err)
	}
	ok, err := db.DeleteMemory(id1)
	if err != nil || !ok {
		t.Fatalf("delete memory failed: ok=%v err=%v", ok, err)
	}
	cnt, _ = db.CountMemories()
	if cnt != 1 {
		t.Fatalf("expected 1 memory after delete, got %d", cnt)
	}
}
