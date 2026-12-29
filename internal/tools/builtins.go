package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tars/internal/store"
)

const maxReadBytes = 256 << 10

type funcTool struct {
	name    string
	desc    string
	params  map[string]any
	confirm bool
	fn      func(ctx context.Context, args map[string]any) (string, error)
}

func (t *funcTool) Name() string               { return t.name }
func (t *funcTool) Description() string        { return t.desc }
func (t *funcTool) Parameters() map[string]any { return t.params }
func (t *funcTool) RequiresConfirm() bool      { return t.confirm }
func (t *funcTool) Execute(ctx context.Context, args map[string]any) (string, error) {
	return t.fn(ctx, args)
}

func RegisterBuiltins(reg *Registry, workspace string, db *store.SQLiteStore) {
	reg.Register(&funcTool{
		name:   "get_current_time",
		desc:   "Get the current local date, time, weekday, and timezone from the host clock.",
		params: map[string]any{"type": "object", "properties": map[string]any{}},
		fn: func(_ context.Context, _ map[string]any) (string, error) {
			now := time.Now()
			zone, offset := now.Zone()
			return fmt.Sprintf(
				"local_time=%s weekday=%s timezone=%s (UTC%+d) unix=%d",
				now.Format("2006-01-02 15:04:05"), now.Weekday().String(), zone, offset/3600, now.Unix(),
			), nil
		},
	})
	reg.Register(&funcTool{
		name: "read_file",
		desc: "Read a UTF-8 file inside the workspace sandbox.",
		params: map[string]any{
			"type": "object", "required": []string{"path"},
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
		},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			return readWorkspaceFile(workspace, fmt.Sprint(args["path"]))
		},
	})
	reg.Register(&funcTool{
		name: "write_file", confirm: true,
		desc: "Write UTF-8 content to a file inside the workspace sandbox (requires confirmation).",
		params: map[string]any{
			"type": "object", "required": []string{"path", "content"},
			"properties": map[string]any{
				"path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"},
			},
		},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			content, _ := args["content"].(string)
			return writeWorkspaceFile(workspace, fmt.Sprint(args["path"]), content)
		},
	})
	if db == nil {
		return
	}
	reg.Register(&funcTool{
		name: "todo_list", desc: "List pending (or all) todo items from SQLite.",
		params: map[string]any{"type": "object", "properties": map[string]any{"include_done": map[string]any{"type": "boolean"}}},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			includeDone, _ := args["include_done"].(bool)
			todos, err := db.ListTodos(includeDone)
			if err != nil {
				return "", err
			}
			return FormatTodos(todos), nil
		},
	})
	reg.Register(&funcTool{
		name: "todo_add", desc: "Add a new todo item.",
		params: map[string]any{"type": "object", "required": []string{"text"}, "properties": map[string]any{"text": map[string]any{"type": "string"}}},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			text := strings.TrimSpace(fmt.Sprint(args["text"]))
			if text == "" {
				return "", fmt.Errorf("todo text cannot be empty")
			}
			id, err := db.AddTodo(text)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Added todo #%d: %s", id, text), nil
		},
	})
	reg.Register(&funcTool{
		name: "todo_done", desc: "Mark a todo item as done by its numeric ID.",
		params: map[string]any{"type": "object", "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "integer"}}},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			id, err := toInt64(args["id"])
			if err != nil {
				return "", err
			}
			ok, err := db.MarkTodoDone(id)
			if err != nil {
				return "", err
			}
			if !ok {
				return fmt.Sprintf("Todo #%d not found.", id), nil
			}
			return fmt.Sprintf("Marked todo #%d as done.", id), nil
		},
	})
	reg.Register(&funcTool{
		name: "remember_fact",
		desc: "Save a personal fact, preference, habit, or recurring note into long-term memory (SQLite + synced to MEMORY.md) across all channels.",
		params: map[string]any{
			"type":     "object",
			"required": []string{"content"},
			"properties": map[string]any{
				"content":  map[string]any{"type": "string", "description": "The fact or preference to remember"},
				"category": map[string]any{"type": "string", "description": "Optional category such as preference, schedule, home, contact, or general"},
				"tags":     map[string]any{"type": "string", "description": "Optional comma-separated keywords for easier recall"},
			},
		},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			content, _ := args["content"].(string)
			category, _ := args["category"].(string)
			tags, _ := args["tags"].(string)
			id, created, err := db.SaveMemory(category, content, tags)
			if err != nil {
				return "", err
			}
			if workspace != "" {
				_ = syncAutoMemoriesMarkdown(workspace, db)
			}
			verb := "Updated"
			if created {
				verb = "Saved"
			}
			return fmt.Sprintf("%s memory #%d: %s", verb, id, strings.TrimSpace(content)), nil
		},
	})
	reg.Register(&funcTool{
		name: "recall_memory",
		desc: "Search or list saved personal long-term memories by Chinese or English keyword (leave query empty to list latest memories).",
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Search keyword or phrase (Chinese or English); empty lists most recent"},
				"limit": map[string]any{"type": "integer", "description": "Maximum items to return (default 10, max 30)"},
			},
		},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			query, _ := args["query"].(string)
			limit := 10
			if rawLim, ok := args["limit"]; ok && rawLim != nil {
				if v, err := toInt64(rawLim); err == nil && v > 0 {
					limit = int(v)
				}
			}
			if limit > 30 {
				limit = 30
			}
			items, err := db.SearchMemories(query, limit)
			if err != nil {
				return "", err
			}
			return FormatMemories(items), nil
		},
	})
	reg.Register(&funcTool{
		name:    "forget_memory",
		confirm: true,
		desc:    "Delete a saved long-term memory entry by its numeric ID (requires CLI confirmation).",
		params: map[string]any{
			"type":     "object",
			"required": []string{"id"},
			"properties": map[string]any{
				"id": map[string]any{"type": "integer"},
			},
		},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			id, err := toInt64(args["id"])
			if err != nil {
				return "", err
			}
			ok, err := db.DeleteMemory(id)
			if err != nil {
				return "", err
			}
			if !ok {
				return fmt.Sprintf("Memory #%d not found.", id), nil
			}
			if workspace != "" {
				_ = syncAutoMemoriesMarkdown(workspace, db)
			}
			return fmt.Sprintf("Deleted memory #%d.", id), nil
		},
	})
	reg.Register(&funcTool{
		name: "search_knowledge",
		desc: "Search the local knowledge vault (archived PDFs, OCR scans, DOCX, meeting audio transcripts, and notes) and return traceable snippets with exact source filename and page/timestamp citations.",
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Chinese or English search keywords; leave empty for latest excerpts"},
				"limit": map[string]any{"type": "integer", "description": "Max snippets to return (default 6, max 20)"},
			},
		},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			query, _ := args["query"].(string)
			limit := 6
			if rawLim, ok := args["limit"]; ok && rawLim != nil {
				if v, err := toInt64(rawLim); err == nil && v > 0 {
					limit = int(v)
				}
			}
			if limit > 20 {
				limit = 20
			}
			hits, err := db.SearchKnowledge(query, limit)
			if err != nil {
				return "", err
			}
			return FormatKnowledgeHits(hits), nil
		},
	})
	reg.Register(&funcTool{
		name: "list_knowledge_docs",
		desc: "List archived documents in the local knowledge vault (filterable by doc_type: pdf, image, docx, audio, note, text).",
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"doc_type": map[string]any{"type": "string", "description": "Optional filter: all, pdf, image, docx, audio, note, text"},
				"limit":    map[string]any{"type": "integer"},
			},
		},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			docType, _ := args["doc_type"].(string)
			limit := 20
			if rawLim, ok := args["limit"]; ok && rawLim != nil {
				if v, err := toInt64(rawLim); err == nil && v > 0 {
					limit = int(v)
				}
			}
			docs, err := db.ListKnowledgeDocs(docType, limit)
			if err != nil {
				return "", err
			}
			return FormatKnowledgeDocs(docs), nil
		},
	})
	reg.Register(&funcTool{
		name: "ingest_note",
		desc: "Save a structured note or summary directly into the searchable local knowledge vault.",
		params: map[string]any{
			"type":     "object",
			"required": []string{"title", "content"},
			"properties": map[string]any{
				"title":   map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
				"tags":    map[string]any{"type": "string"},
			},
		},
		fn: func(_ context.Context, args map[string]any) (string, error) {
			title := strings.TrimSpace(fmt.Sprint(args["title"]))
			content := strings.TrimSpace(fmt.Sprint(args["content"]))
			tags, _ := args["tags"].(string)
			if title == "" || content == "" {
				return "", fmt.Errorf("title and content are required")
			}
			sum := sha256.Sum256([]byte(title + "\n" + content))
			hash := hex.EncodeToString(sum[:])
			summary := content
			if runes := []rune(summary); len(runes) > 160 {
				summary = string(runes[:160]) + "..."
			}
			docID, err := db.UpsertKnowledgeDoc(store.KnowledgeDoc{
				Title:      title,
				SourcePath: "note://" + title,
				DocType:    "note",
				DocHash:    hash,
				Summary:    summary,
				Tags:       tags,
			}, []store.DocChunk{{ChunkIndex: 1, Locator: "note", Content: content}})
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("Indexed knowledge note #%d (%s)", docID, title), nil
		},
	})
}

func sanitizeWorkspaceRel(rel string) (string, error) {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" {
		return "", fmt.Errorf("path is required")
	}
	if filepath.IsAbs(trimmed) || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, `\`) {
		return "", fmt.Errorf("absolute paths are not allowed: %q", rel)
	}
	cleaned := filepath.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path traversal outside workspace denied: %q", rel)
	}
	return cleaned, nil
}

func readWorkspaceFile(workspace, rawPath string) (string, error) {
	rel, err := sanitizeWorkspaceRel(rawPath)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", fmt.Errorf("open workspace root: %w", err)
	}
	defer root.Close()
	// os.Root enforces kernel-level confinement against .. traversal and symlink escapes.
	f, err := root.Open(rel)
	if err != nil {
		return "", fmt.Errorf("read_file %q denied or missing: %w", rel, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxReadBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxReadBytes {
		return string(data[:maxReadBytes]) + "\n...[truncated]", nil
	}
	return string(data), nil
}

func writeWorkspaceFile(workspace, rawPath, content string) (string, error) {
	rel, err := sanitizeWorkspaceRel(rawPath)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", fmt.Errorf("open workspace root: %w", err)
	}
	defer root.Close()
	if dir := filepath.Dir(rel); dir != "." {
		if err := mkdirAllInRoot(root, dir); err != nil {
			return "", fmt.Errorf("create parent dir %q: %w", dir, err)
		}
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return "", fmt.Errorf("write_file %q denied: %w", rel, err)
	}
	defer f.Close()
	n, err := f.WriteString(content)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", n, rel), nil
}

func mkdirAllInRoot(root *os.Root, relDir string) error {
	cur := ""
	for _, p := range strings.Split(filepath.Clean(relDir), string(filepath.Separator)) {
		if p == "" || p == "." {
			continue
		}
		cur = filepath.Join(cur, p)
		if err := root.Mkdir(cur, 0o755); err != nil && !os.IsExist(err) {
			if info, statErr := root.Stat(cur); statErr != nil || !info.IsDir() {
				return err
			}
		}
	}
	return nil
}

func toInt64(v any) (int64, error) {
	switch n := v.(type) {
	case float64:
		return int64(n), nil
	case int:
		return int64(n), nil
	case int64:
		return n, nil
	default:
		return 0, fmt.Errorf("invalid integer argument")
	}
}

func FormatTodos(todos []store.Todo) string {
	if len(todos) == 0 {
		return "No pending todos."
	}
	var sb strings.Builder
	for _, t := range todos {
		mark := "[ ]"
		if t.Done {
			mark = "[x]"
		}
		fmt.Fprintf(&sb, "%s #%d %s\n", mark, t.ID, t.Text)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func FormatMemories(memories []store.Memory) string {
	if len(memories) == 0 {
		return "No matching memories."
	}
	var sb strings.Builder
	for _, m := range memories {
		if m.Tags != "" {
			fmt.Fprintf(&sb, "- #%d [%s] %s (tags: %s)\n", m.ID, m.Category, m.Content, m.Tags)
		} else {
			fmt.Fprintf(&sb, "- #%d [%s] %s\n", m.ID, m.Category, m.Content)
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

func FormatKnowledgeHits(hits []store.KnowledgeHit) string {
	if len(hits) == 0 {
		return "No matching knowledge excerpts found."
	}
	var sb strings.Builder
	for _, h := range hits {
		snippet := strings.Join(strings.Fields(h.Content), " ")
		if runes := []rune(snippet); len(runes) > 260 {
			snippet = string(runes[:260]) + "..."
		}
		fmt.Fprintf(&sb, "- [%s | %s] (%s) %s\n", h.Title, h.Locator, h.DocType, snippet)
	}
	return strings.TrimRight(sb.String(), "\n")
}

func FormatKnowledgeDocs(docs []store.KnowledgeDoc) string {
	if len(docs) == 0 {
		return "Knowledge vault is empty. Drop files into workspace/inbox/ or upload via Web Console."
	}
	var sb strings.Builder
	for _, d := range docs {
		fmt.Fprintf(&sb, "- #%d [%s] %s (%d chunks) %s\n", d.ID, d.DocType, d.Title, d.ChunkCount, d.ArchivePath)
	}
	return strings.TrimRight(sb.String(), "\n")
}

const (
	autoMemStartMarker = "<!-- tars:auto-memories:start -->"
	autoMemEndMarker   = "<!-- tars:auto-memories:end -->"
	maxAutoMemChars    = 7500
)

// syncAutoMemoriesMarkdown projects the latest SQLite memories into workspace/memory/MEMORY.md
// inside dedicated markers while preserving any manually written sections outside them.
func syncAutoMemoriesMarkdown(workspace string, db *store.SQLiteStore) error {
	items, err := db.SearchMemories("", 30)
	if err != nil {
		return err
	}
	existing := ""
	if raw, readErr := readWorkspaceFile(workspace, "memory/MEMORY.md"); readErr == nil {
		existing = raw
	}

	prefix, suffix := existing, ""
	if startIdx := strings.Index(existing, autoMemStartMarker); startIdx >= 0 {
		prefix = strings.TrimRight(existing[:startIdx], "\n")
		if endIdx := strings.Index(existing[startIdx:], autoMemEndMarker); endIdx >= 0 {
			suffix = strings.TrimLeft(existing[startIdx+endIdx+len(autoMemEndMarker):], "\n")
		}
	} else {
		prefix = strings.TrimRight(existing, "\n")
	}

	var block strings.Builder
	block.WriteString(autoMemStartMarker)
	block.WriteString("\n## Auto-Saved Memories\n")
	if len(items) == 0 {
		block.WriteString("- (none)\n")
	} else {
		for _, m := range items {
			line := fmt.Sprintf("- #%d [%s] %s", m.ID, m.Category, m.Content)
			if m.Tags != "" {
				line += fmt.Sprintf(" (tags: %s)", m.Tags)
			}
			line += "\n"
			if len([]rune(prefix))+len([]rune(block.String()))+len([]rune(line))+len([]rune(suffix))+64 > maxAutoMemChars {
				block.WriteString("- ...(truncated to preserve MEMORY.md budget)\n")
				break
			}
			block.WriteString(line)
		}
	}
	block.WriteString(autoMemEndMarker)

	var final strings.Builder
	if prefix != "" {
		final.WriteString(prefix)
		final.WriteString("\n\n")
	}
	final.WriteString(block.String())
	if suffix != "" {
		final.WriteString("\n\n")
		final.WriteString(suffix)
	}
	final.WriteString("\n")
	_, err = writeWorkspaceFile(workspace, "memory/MEMORY.md", final.String())
	return err
}
