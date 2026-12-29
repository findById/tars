package store

import (
	"database/sql"
	"fmt"
	"strings"

	"tars/internal/config"
)

type Memory struct {
	ID        int64
	Category  string
	Content   string
	Tags      string
	CreatedAt string
	UpdatedAt string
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
