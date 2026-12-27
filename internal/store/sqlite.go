package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tars/internal/config"

	_ "modernc.org/sqlite"
)

type Todo struct {
	ID        int64
	Text      string
	Done      bool
	CreatedAt string
	DoneAt    string
}

type OCRDoc struct {
	ID        int64
	Path      string
	DocHash   string
	Summary   string
	CreatedAt string
	UpdatedAt string
}

type AuditEntry struct {
	ID          int64
	CreatedAt   string
	SessionKey  string
	ToolName    string
	ArgsSummary string
	Status      string
	DurationMS  int64
}

type Memory struct {
	ID        int64
	Category  string
	Content   string
	Tags      string
	CreatedAt string
	UpdatedAt string
}

type SQLiteStore struct {
	db      *sql.DB
	secrets []string
}

func OpenSQLite(path string, knownSecrets ...string) (*SQLiteStore, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // Serialize writers inside SQLite to avoid SQLITE_BUSY.

	s := &SQLiteStore{db: db, secrets: knownSecrets}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *SQLiteStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *SQLiteStore) migrate() error {
	schema := `
PRAGMA journal_mode=WAL;
PRAGMA busy_timeout=5000;
CREATE TABLE IF NOT EXISTS todos (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	text TEXT NOT NULL,
	done INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	done_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS ocr_docs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	path TEXT NOT NULL,
	doc_hash TEXT NOT NULL UNIQUE,
	summary TEXT NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS audit_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	created_at TEXT NOT NULL,
	session_key TEXT NOT NULL,
	tool_name TEXT NOT NULL,
	args_summary TEXT NOT NULL,
	status TEXT NOT NULL,
	duration_ms INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS memories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	category TEXT NOT NULL DEFAULT 'general',
	content TEXT NOT NULL UNIQUE,
	tags TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
	content,
	tags,
	category,
	content='memories',
	content_rowid='id'
);
CREATE TRIGGER IF NOT EXISTS memories_ai AFTER INSERT ON memories BEGIN
	INSERT INTO memories_fts(rowid, content, tags, category) VALUES (new.id, new.content, new.tags, new.category);
END;
CREATE TRIGGER IF NOT EXISTS memories_ad AFTER DELETE ON memories BEGIN
	INSERT INTO memories_fts(memories_fts, rowid, content, tags, category) VALUES ('delete', old.id, old.content, old.tags, old.category);
END;
CREATE TRIGGER IF NOT EXISTS memories_au AFTER UPDATE ON memories BEGIN
	INSERT INTO memories_fts(memories_fts, rowid, content, tags, category) VALUES ('delete', old.id, old.content, old.tags, old.category);
	INSERT INTO memories_fts(rowid, content, tags, category) VALUES (new.id, new.content, new.tags, new.category);
END;`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("sqlite migrate: %w", err)
	}
	return nil
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339) }

func (s *SQLiteStore) AddTodo(text string) (int64, error) {
	res, err := s.db.Exec(`INSERT INTO todos (text, done, created_at) VALUES (?, 0, ?)`, text, nowRFC3339())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// EnsureTodoOnce inserts a pending todo only if no pending todo already contains dedupKey.
func (s *SQLiteStore) EnsureTodoOnce(dedupKey, content string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	err = tx.QueryRow(`SELECT 1 FROM todos WHERE done = 0 AND instr(text, ?) > 0 LIMIT 1`, dedupKey).Scan(&exists)
	if err == nil {
		return false, nil
	}
	if err != sql.ErrNoRows {
		return false, err
	}
	if _, err := tx.Exec(`INSERT INTO todos (text, done, created_at) VALUES (?, 0, ?)`, content, nowRFC3339()); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *SQLiteStore) ListTodos(includeDone bool) ([]Todo, error) {
	q := `SELECT id, text, done, created_at, done_at FROM todos`
	if !includeDone {
		q += ` WHERE done = 0`
	}
	rows, err := s.db.Query(q + ` ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var todos []Todo
	for rows.Next() {
		var t Todo
		var done int
		if err := rows.Scan(&t.ID, &t.Text, &done, &t.CreatedAt, &t.DoneAt); err != nil {
			return nil, err
		}
		t.Done = done != 0
		todos = append(todos, t)
	}
	return todos, rows.Err()
}

func (s *SQLiteStore) MarkTodoDone(id int64) (bool, error) {
	res, err := s.db.Exec(`UPDATE todos SET done = 1, done_at = ? WHERE id = ?`, nowRFC3339(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *SQLiteStore) UpsertOCRDoc(path, docHash, summary string) (int64, error) {
	now := nowRFC3339()
	_, err := s.db.Exec(`
		INSERT INTO ocr_docs (path, doc_hash, summary, created_at, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(doc_hash) DO UPDATE SET path=excluded.path, summary=excluded.summary, updated_at=excluded.updated_at`,
		path, docHash, summary, now, now,
	)
	if err != nil {
		return 0, err
	}
	var id int64
	return id, s.db.QueryRow(`SELECT id FROM ocr_docs WHERE doc_hash = ?`, docHash).Scan(&id)
}

func (s *SQLiteStore) GetOCRDocByHash(docHash string) (OCRDoc, bool, error) {
	var d OCRDoc
	err := s.db.QueryRow(`SELECT id, path, doc_hash, summary, created_at, updated_at FROM ocr_docs WHERE doc_hash = ?`, docHash).
		Scan(&d.ID, &d.Path, &d.DocHash, &d.Summary, &d.CreatedAt, &d.UpdatedAt)
	if err == sql.ErrNoRows {
		return OCRDoc{}, false, nil
	}
	return d, err == nil, err
}

func (s *SQLiteStore) LogAudit(entry AuditEntry) error {
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowRFC3339()
	}
	redacted := config.Redact(entry.ArgsSummary, s.secrets...)
	if len(redacted) > 512 {
		redacted = redacted[:512] + "...[truncated]"
	}
	_, err := s.db.Exec(
		`INSERT INTO audit_log (created_at, session_key, tool_name, args_summary, status, duration_ms) VALUES (?, ?, ?, ?, ?, ?)`,
		entry.CreatedAt, entry.SessionKey, entry.ToolName, redacted, entry.Status, entry.DurationMS,
	)
	return err
}

func (s *SQLiteStore) ListAudit(limit int) ([]AuditEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`SELECT id, created_at, session_key, tool_name, args_summary, status, duration_ms FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.ID, &e.CreatedAt, &e.SessionKey, &e.ToolName, &e.ArgsSummary, &e.Status, &e.DurationMS); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (s *SQLiteStore) ListRecentOCRDocs(limit int) ([]OCRDoc, error) {
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.Query(`SELECT id, path, doc_hash, summary, created_at, updated_at FROM ocr_docs ORDER BY updated_at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var docs []OCRDoc
	for rows.Next() {
		var d OCRDoc
		if err := rows.Scan(&d.ID, &d.Path, &d.DocHash, &d.Summary, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, err
		}
		docs = append(docs, d)
	}
	return docs, rows.Err()
}

// SaveMemory upserts a personal memory fact idempotently by content, redacting known secrets.
func (s *SQLiteStore) SaveMemory(category, content, tags string) (int64, bool, error) {
	content = strings.TrimSpace(config.Redact(content, s.secrets...))
	if content == "" {
		return 0, false, fmt.Errorf("memory content cannot be empty")
	}
	category = strings.TrimSpace(strings.ToLower(category))
	if category == "" {
		category = "general"
	}
	tags = strings.TrimSpace(config.Redact(tags, s.secrets...))
	now := nowRFC3339()

	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var existingID int64
	err = tx.QueryRow(`SELECT id FROM memories WHERE content = ?`, content).Scan(&existingID)
	if err == nil {
		if _, err := tx.Exec(`UPDATE memories SET category = ?, tags = ?, updated_at = ? WHERE id = ?`, category, tags, now, existingID); err != nil {
			return 0, false, err
		}
		if err := tx.Commit(); err != nil {
			return 0, false, err
		}
		return existingID, false, nil
	}
	if err != sql.ErrNoRows {
		return 0, false, err
	}

	res, err := tx.Exec(`INSERT INTO memories (category, content, tags, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, category, content, tags, now, now)
	if err != nil {
		return 0, false, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// SearchMemories combines FTS5 matching with substring LIKE fallback so both English tokens
// and unsegmented Chinese phrases match reliably.
func (s *SQLiteStore) SearchMemories(query string, limit int) ([]Memory, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return s.queryMemories(`SELECT id, category, content, tags, created_at, updated_at FROM memories ORDER BY updated_at DESC, id DESC LIMIT ?`, limit)
	}

	seen := make(map[int64]bool)
	var out []Memory
	appendUnique := func(items []Memory) {
		for _, m := range items {
			if seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			out = append(out, m)
			if len(out) >= limit {
				return
			}
		}
	}

	if ftsExpr := buildFTSQuery(trimmed); ftsExpr != "" {
		ftsItems, err := s.queryMemories(`
			SELECT m.id, m.category, m.content, m.tags, m.created_at, m.updated_at
			FROM memories_fts f
			JOIN memories m ON m.id = f.rowid
			WHERE memories_fts MATCH ?
			ORDER BY bm25(memories_fts), m.updated_at DESC
			LIMIT ?`, ftsExpr, limit)
		if err == nil {
			appendUnique(ftsItems)
		}
	}

	if len(out) < limit {
		terms := strings.Fields(trimmed)
		if len(terms) == 0 {
			terms = []string{trimmed}
		}
		var conds []string
		var args []any
		for _, term := range terms {
			pat := "%" + term + "%"
			conds = append(conds, `(content LIKE ? OR tags LIKE ? OR category LIKE ?)`)
			args = append(args, pat, pat, pat)
		}
		args = append(args, limit)
		sqlStr := `SELECT id, category, content, tags, created_at, updated_at FROM memories WHERE ` +
			strings.Join(conds, " AND ") + ` ORDER BY updated_at DESC, id DESC LIMIT ?`
		likeItems, err := s.queryMemories(sqlStr, args...)
		if err != nil {
			return nil, err
		}
		appendUnique(likeItems)
	}
	return out, nil
}

func (s *SQLiteStore) queryMemories(sqlStr string, args ...any) ([]Memory, error) {
	rows, err := s.db.Query(sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []Memory
	for rows.Next() {
		var m Memory
		if err := rows.Scan(&m.ID, &m.Category, &m.Content, &m.Tags, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		items = append(items, m)
	}
	return items, rows.Err()
}

func buildFTSQuery(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		clean := strings.ReplaceAll(f, `"`, "")
		clean = strings.TrimSpace(clean)
		if clean == "" {
			continue
		}
		parts = append(parts, `"`+clean+`"`)
	}
	return strings.Join(parts, " AND ")
}

func (s *SQLiteStore) DeleteMemory(id int64) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM memories WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *SQLiteStore) CountMemories() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM memories`).Scan(&n)
	return n, err
}
