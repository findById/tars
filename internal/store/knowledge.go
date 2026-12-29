package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"tars/internal/config"
)

type KnowledgeDoc struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	SourcePath  string `json:"source_path"`
	ArchivePath string `json:"archive_path"`
	DocType     string `json:"doc_type"` // "pdf", "image", "docx", "audio", "note", "text"
	DocHash     string `json:"doc_hash"`
	Summary     string `json:"summary"`
	Tags        string `json:"tags"`
	ChunkCount  int    `json:"chunk_count"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

type DocChunk struct {
	ID         int64  `json:"id"`
	DocID      int64  `json:"doc_id"`
	ChunkIndex int    `json:"chunk_index"`
	Locator    string `json:"locator"` // e.g. "page 3", "00:01:20-00:01:40", "section 2"
	Content    string `json:"content"`
}

type KnowledgeHit struct {
	DocID       int64  `json:"doc_id"`
	Title       string `json:"title"`
	ArchivePath string `json:"archive_path"`
	DocType     string `json:"doc_type"`
	Locator     string `json:"locator"`
	Content     string `json:"content"`
	UpdatedAt   string `json:"updated_at"`
}

// UpsertKnowledgeDoc idempotently stores a document and atomically replaces its searchable chunks.
func (s *SQLiteStore) UpsertKnowledgeDoc(doc KnowledgeDoc, chunks []DocChunk) (int64, error) {
	doc.Title = strings.TrimSpace(config.Redact(doc.Title, s.secrets...))
	doc.Summary = strings.TrimSpace(config.Redact(doc.Summary, s.secrets...))
	doc.Tags = strings.TrimSpace(config.Redact(doc.Tags, s.secrets...))
	if doc.Title == "" {
		doc.Title = filepath.Base(doc.SourcePath)
	}
	if doc.DocType == "" {
		doc.DocType = "text"
	}
	if strings.TrimSpace(doc.DocHash) == "" {
		return 0, fmt.Errorf("knowledge doc hash is required")
	}
	now := nowRFC3339()

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	_, err = tx.Exec(`
		INSERT INTO knowledge_docs (title, source_path, archive_path, doc_type, doc_hash, summary, tags, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(doc_hash) DO UPDATE SET
			title=excluded.title,
			source_path=excluded.source_path,
			archive_path=excluded.archive_path,
			doc_type=excluded.doc_type,
			summary=excluded.summary,
			tags=excluded.tags,
			updated_at=excluded.updated_at`,
		doc.Title, doc.SourcePath, doc.ArchivePath, doc.DocType, doc.DocHash, doc.Summary, doc.Tags, now, now,
	)
	if err != nil {
		return 0, err
	}
	var docID int64
	if err := tx.QueryRow(`SELECT id FROM knowledge_docs WHERE doc_hash = ?`, doc.DocHash).Scan(&docID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM doc_chunks WHERE doc_id = ?`, docID); err != nil {
		return 0, err
	}
	for i, ch := range chunks {
		content := strings.TrimSpace(config.Redact(ch.Content, s.secrets...))
		if content == "" {
			continue
		}
		idx := ch.ChunkIndex
		if idx == 0 {
			idx = i + 1
		}
		loc := strings.TrimSpace(ch.Locator)
		if loc == "" {
			loc = fmt.Sprintf("part %d", idx)
		}
		if _, err := tx.Exec(`INSERT INTO doc_chunks (doc_id, chunk_index, locator, content) VALUES (?, ?, ?, ?)`, docID, idx, loc, content); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return docID, nil
}

func (s *SQLiteStore) GetKnowledgeDocByHash(docHash string) (KnowledgeDoc, bool, error) {
	var d KnowledgeDoc
	err := s.db.QueryRow(`
		SELECT d.id, d.title, d.source_path, d.archive_path, d.doc_type, d.doc_hash, d.summary, d.tags,
		       (SELECT COUNT(*) FROM doc_chunks c WHERE c.doc_id = d.id), d.created_at, d.updated_at
		FROM knowledge_docs d WHERE d.doc_hash = ?`, docHash,
	).Scan(&d.ID, &d.Title, &d.SourcePath, &d.ArchivePath, &d.DocType, &d.DocHash, &d.Summary, &d.Tags, &d.ChunkCount, &d.CreatedAt, &d.UpdatedAt)
	if err == sql.ErrNoRows {
		return KnowledgeDoc{}, false, nil
	}
	return d, err == nil, err
}

func (s *SQLiteStore) ListKnowledgeDocs(docType string, limit int) ([]KnowledgeDoc, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	q := `
		SELECT d.id, d.title, d.source_path, d.archive_path, d.doc_type, d.doc_hash, d.summary, d.tags,
		       (SELECT COUNT(*) FROM doc_chunks c WHERE c.doc_id = d.id), d.created_at, d.updated_at
		FROM knowledge_docs d`
	var args []any
	if dt := strings.TrimSpace(strings.ToLower(docType)); dt != "" && dt != "all" {
		q += ` WHERE d.doc_type = ?`
		args = append(args, dt)
	}
	q += ` ORDER BY d.updated_at DESC, d.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KnowledgeDoc
	for rows.Next() {
		var d KnowledgeDoc
		if err := rows.Scan(&d.ID, &d.Title, &d.SourcePath, &d.ArchivePath, &d.DocType, &d.DocHash, &d.Summary, &d.Tags, &d.ChunkCount, &d.CreatedAt, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) CountKnowledgeDocs() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM knowledge_docs`).Scan(&n)
	return n, err
}

func (s *SQLiteStore) DeleteKnowledgeDoc(docID int64) (KnowledgeDoc, bool, error) {
	doc, _, found, err := s.GetKnowledgeDocWithChunks(docID)
	if err != nil || !found {
		return KnowledgeDoc{}, false, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return KnowledgeDoc{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM doc_chunks WHERE doc_id = ?`, docID); err != nil {
		return KnowledgeDoc{}, false, err
	}
	res, err := tx.Exec(`DELETE FROM knowledge_docs WHERE id = ?`, docID)
	if err != nil {
		return KnowledgeDoc{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return KnowledgeDoc{}, false, err
	}
	n, _ := res.RowsAffected()
	return doc, n > 0, nil
}

func (s *SQLiteStore) GetKnowledgeDocWithChunks(docID int64) (KnowledgeDoc, []DocChunk, bool, error) {
	var d KnowledgeDoc
	err := s.db.QueryRow(`
		SELECT d.id, d.title, d.source_path, d.archive_path, d.doc_type, d.doc_hash, d.summary, d.tags,
		       (SELECT COUNT(*) FROM doc_chunks c WHERE c.doc_id = d.id), d.created_at, d.updated_at
		FROM knowledge_docs d WHERE d.id = ?`, docID,
	).Scan(&d.ID, &d.Title, &d.SourcePath, &d.ArchivePath, &d.DocType, &d.DocHash, &d.Summary, &d.Tags, &d.ChunkCount, &d.CreatedAt, &d.UpdatedAt)
	if err == sql.ErrNoRows {
		return KnowledgeDoc{}, nil, false, nil
	}
	if err != nil {
		return KnowledgeDoc{}, nil, false, err
	}
	rows, err := s.db.Query(`SELECT chunk_index, locator, content FROM doc_chunks WHERE doc_id = ? ORDER BY chunk_index ASC, id ASC`, docID)
	if err != nil {
		return KnowledgeDoc{}, nil, false, err
	}
	defer rows.Close()
	var chunks []DocChunk
	for rows.Next() {
		var c DocChunk
		if err := rows.Scan(&c.ChunkIndex, &c.Locator, &c.Content); err != nil {
			return KnowledgeDoc{}, nil, false, err
		}
		chunks = append(chunks, c)
	}
	return d, chunks, true, rows.Err()
}

// SearchKnowledge performs 3-stage hybrid search: FTS5 BM25 -> strict phrase LIKE -> CJK bigram reranking.
func (s *SQLiteStore) SearchKnowledge(query string, limit int) ([]KnowledgeHit, error) {
	if limit <= 0 {
		limit = 8
	}
	if limit > 30 {
		limit = 30
	}
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return s.queryKnowledgeHits(`
			SELECT d.id, d.title, d.archive_path, d.doc_type, c.locator, c.content, d.updated_at
			FROM doc_chunks c
			JOIN knowledge_docs d ON d.id = c.doc_id
			ORDER BY d.updated_at DESC, c.id ASC
			LIMIT ?`, limit)
	}

	seen := make(map[string]bool)
	var out []KnowledgeHit
	appendUnique := func(items []KnowledgeHit) {
		for _, h := range items {
			key := fmt.Sprintf("%d:%s:%s", h.DocID, h.Locator, h.Content[:min(len(h.Content), 48)])
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, h)
			if len(out) >= limit {
				return
			}
		}
	}

	if ftsExpr := buildFTSQuery(trimmed); ftsExpr != "" {
		if ftsHits, err := s.queryKnowledgeHits(`
			SELECT d.id, d.title, d.archive_path, d.doc_type, c.locator, c.content, d.updated_at
			FROM doc_chunks_fts f
			JOIN doc_chunks c ON c.id = f.rowid
			JOIN knowledge_docs d ON d.id = c.doc_id
			WHERE doc_chunks_fts MATCH ?
			ORDER BY bm25(doc_chunks_fts), d.updated_at DESC
			LIMIT ?`, ftsExpr, limit); err == nil {
			appendUnique(ftsHits)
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
			conds = append(conds, `(c.content LIKE ? OR d.title LIKE ? OR d.tags LIKE ? OR c.locator LIKE ?)`)
			args = append(args, pat, pat, pat, pat)
		}
		args = append(args, limit)
		sqlStr := `
			SELECT d.id, d.title, d.archive_path, d.doc_type, c.locator, c.content, d.updated_at
			FROM doc_chunks c
			JOIN knowledge_docs d ON d.id = c.doc_id
			WHERE ` + strings.Join(conds, " AND ") + `
			ORDER BY d.updated_at DESC, c.chunk_index ASC
			LIMIT ?`
		likeHits, err := s.queryKnowledgeHits(sqlStr, args...)
		if err != nil {
			return nil, err
		}
		appendUnique(likeHits)
	}

	if len(out) < limit {
		signals := extractSearchSignals(trimmed)
		if len(signals) > 0 {
			if len(signals) > 12 {
				signals = signals[:12]
			}
			var orConds []string
			var args []any
			for _, sig := range signals {
				pat := "%" + sig + "%"
				orConds = append(orConds, `(c.content LIKE ? OR d.title LIKE ? OR d.tags LIKE ?)`)
				args = append(args, pat, pat, pat)
			}
			args = append(args, 80)
			sqlStr := `
				SELECT d.id, d.title, d.archive_path, d.doc_type, c.locator, c.content, d.updated_at
				FROM doc_chunks c
				JOIN knowledge_docs d ON d.id = c.doc_id
				WHERE ` + strings.Join(orConds, " OR ") + `
				ORDER BY d.updated_at DESC, c.chunk_index ASC
				LIMIT ?`
			cands, err := s.queryKnowledgeHits(sqlStr, args...)
			if err == nil && len(cands) > 0 {
				type scoredHit struct {
					hit   KnowledgeHit
					score float64
				}
				ranked := make([]scoredHit, 0, len(cands))
				for _, h := range cands {
					if sc := scoreKnowledgeHit(h, signals); sc > 0 {
						ranked = append(ranked, scoredHit{hit: h, score: sc})
					}
				}
				sort.Slice(ranked, func(i, j int) bool {
					if ranked[i].score != ranked[j].score {
						return ranked[i].score > ranked[j].score
					}
					return ranked[i].hit.UpdatedAt > ranked[j].hit.UpdatedAt
				})
				ordered := make([]KnowledgeHit, 0, len(ranked))
				for _, r := range ranked {
					ordered = append(ordered, r.hit)
				}
				appendUnique(ordered)
			}
		}
	}
	return out, nil
}

func (s *SQLiteStore) queryKnowledgeHits(sqlStr string, args ...any) ([]KnowledgeHit, error) {
	rows, err := s.db.Query(sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []KnowledgeHit
	for rows.Next() {
		var h KnowledgeHit
		if err := rows.Scan(&h.DocID, &h.Title, &h.ArchivePath, &h.DocType, &h.Locator, &h.Content, &h.UpdatedAt); err != nil {
			return nil, err
		}
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

func extractSearchSignals(query string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if len([]rune(s)) < 2 || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}

	var asciiBuf strings.Builder
	var cjkRun []rune
	flushASCII := func() {
		if asciiBuf.Len() >= 2 {
			add(asciiBuf.String())
		}
		asciiBuf.Reset()
	}
	flushCJK := func() {
		if len(cjkRun) == 2 {
			add(string(cjkRun))
		} else if len(cjkRun) > 2 {
			for i := 0; i < len(cjkRun)-1; i++ {
				add(string(cjkRun[i : i+2]))
			}
		}
		cjkRun = cjkRun[:0]
	}

	for _, r := range query {
		switch {
		case unicode.Is(unicode.Han, r):
			flushASCII()
			cjkRun = append(cjkRun, r)
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'):
			flushCJK()
			asciiBuf.WriteRune(unicode.ToLower(r))
		default:
			flushASCII()
			flushCJK()
		}
	}
	flushASCII()
	flushCJK()
	return out
}

func scoreKnowledgeHit(h KnowledgeHit, signals []string) float64 {
	if len(signals) == 0 {
		return 0
	}
	titleLow := strings.ToLower(h.Title)
	contentLow := strings.ToLower(h.Content)
	score := 0.0
	for _, sig := range signals {
		if strings.Contains(titleLow, sig) {
			score += 2.0
		}
		if strings.Contains(contentLow, sig) {
			score += 1.5
		}
	}
	return score / float64(len(signals))
}
