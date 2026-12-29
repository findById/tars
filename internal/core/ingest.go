package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"tars/internal/store"
	"tars/internal/tools"
)

const (
	chunkMaxRunes = 700
	maxTextBytes  = 4 << 20
)

type IngestResult struct {
	DocID       int64  `json:"doc_id"`
	Title       string `json:"title"`
	DocType     string `json:"doc_type"`
	ArchivePath string `json:"archive_path"`
	ChunkCount  int    `json:"chunk_count"`
	Skipped     bool   `json:"skipped"`
	Summary     string `json:"summary"`
}

// Ingestor extracts text from local documents, scans, and audio recordings,
// chunks them with traceable locators (page/timestamp/part), archives originals under
// workspace/archive/YYYY-MM/, and indexes them idempotently in SQLite FTS5.
type Ingestor struct {
	workspace string
	db        *store.SQLiteStore
	registry  *tools.Registry
	mu        sync.Mutex
}

func NewIngestor(workspace string, db *store.SQLiteStore, reg *tools.Registry) *Ingestor {
	return &Ingestor{workspace: workspace, db: db, registry: reg}
}

func (g *Ingestor) IngestFile(ctx context.Context, sessionKey, rawPath string, archiveFromInbox bool) (IngestResult, error) {
	if g.db == nil {
		return IngestResult{}, fmt.Errorf("knowledge store not initialized")
	}
	safePath, err := resolveWorkspaceFilePath(g.workspace, rawPath)
	if err != nil {
		return IngestResult{}, err
	}
	fileHash, err := hashFileBytes(safePath)
	if err != nil {
		return IngestResult{}, fmt.Errorf("hash file: %w", err)
	}
	if existing, ok, err := g.db.GetKnowledgeDocByHash(fileHash); err == nil && ok {
		if archiveFromInbox {
			_ = removeInboxDuplicate(g.workspace, safePath, existing.ArchivePath)
		}
		return IngestResult{
			DocID:       existing.ID,
			Title:       existing.Title,
			DocType:     existing.DocType,
			ArchivePath: existing.ArchivePath,
			ChunkCount:  existing.ChunkCount,
			Skipped:     true,
			Summary:     existing.Summary,
		}, nil
	}

	ext := strings.ToLower(filepath.Ext(safePath))
	docType, chunks, summary, err := g.extractChunks(ctx, sessionKey, safePath, ext)
	if err != nil {
		return IngestResult{}, err
	}
	if len(chunks) == 0 {
		return IngestResult{}, fmt.Errorf("no searchable text extracted from %s", filepath.Base(safePath))
	}

	archiveRel, err := g.archiveFile(safePath, archiveFromInbox)
	if err != nil {
		return IngestResult{}, err
	}

	title := filepath.Base(safePath)
	doc := store.KnowledgeDoc{
		Title:       title,
		SourcePath:  safePath,
		ArchivePath: archiveRel,
		DocType:     docType,
		DocHash:     fileHash,
		Summary:     summary,
		Tags:        docType,
	}
	docID, err := g.db.UpsertKnowledgeDoc(doc, chunks)
	if err != nil {
		return IngestResult{}, err
	}
	return IngestResult{
		DocID:       docID,
		Title:       title,
		DocType:     docType,
		ArchivePath: archiveRel,
		ChunkCount:  len(chunks),
		Summary:     summary,
	}, nil
}

// ReindexDoc forces re-extraction of an archived document's chunks in-place (e.g. after worker upgrades).
func (g *Ingestor) ReindexDoc(ctx context.Context, sessionKey string, docID int64) (IngestResult, error) {
	if g.db == nil {
		return IngestResult{}, fmt.Errorf("knowledge store not initialized")
	}
	doc, _, found, err := g.db.GetKnowledgeDocWithChunks(docID)
	if err != nil {
		return IngestResult{}, err
	}
	if !found {
		return IngestResult{}, fmt.Errorf("knowledge doc #%d not found", docID)
	}
	if strings.TrimSpace(doc.ArchivePath) == "" {
		return IngestResult{}, fmt.Errorf("document #%d has no archived source file to reindex", docID)
	}
	safePath, err := resolveWorkspaceFilePath(g.workspace, doc.ArchivePath)
	if err != nil {
		return IngestResult{}, err
	}
	fileHash, err := hashFileBytes(safePath)
	if err != nil {
		return IngestResult{}, err
	}
	ext := strings.ToLower(filepath.Ext(safePath))
	docType, chunks, summary, err := g.extractChunks(ctx, sessionKey, safePath, ext)
	if err != nil {
		return IngestResult{}, err
	}
	if len(chunks) == 0 {
		return IngestResult{}, fmt.Errorf("no searchable text extracted from %s", filepath.Base(safePath))
	}
	doc.DocType = docType
	doc.DocHash = fileHash
	doc.Summary = summary
	newID, err := g.db.UpsertKnowledgeDoc(doc, chunks)
	if err != nil {
		return IngestResult{}, err
	}
	return IngestResult{
		DocID:       newID,
		Title:       doc.Title,
		DocType:     docType,
		ArchivePath: doc.ArchivePath,
		ChunkCount:  len(chunks),
		Summary:     summary,
	}, nil
}

func (g *Ingestor) extractChunks(ctx context.Context, sessionKey, path, ext string) (string, []store.DocChunk, string, error) {
	switch ext {
	case ".txt", ".md", ".markdown", ".json", ".csv", ".log":
		f, err := os.Open(path)
		if err != nil {
			return "", nil, "", err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxTextBytes))
		if err != nil {
			return "", nil, "", err
		}
		text := strings.TrimSpace(string(data))
		chunks := ChunkText(text, "part")
		return "text", chunks, makeSummary(text), nil

	case ".png", ".jpg", ".jpeg", ".webp", ".bmp", ".tif", ".tiff", ".pdf", ".docx":
		docType := "image"
		if ext == ".pdf" {
			docType = "pdf"
		} else if ext == ".docx" {
			docType = "docx"
		}
		toolName := g.findTool("ocr")
		if toolName == "" {
			return "", nil, "", fmt.Errorf("OCR/document MCP worker not mounted for %s", filepath.Base(path))
		}
		out, err := g.registry.Execute(ctx, sessionKey, toolName, map[string]any{"path": path})
		if err != nil {
			return "", nil, "", err
		}
		chunks, fullText, parseErr := parseStructuredOCR(out)
		if parseErr != nil {
			return "", nil, "", parseErr
		}
		return docType, chunks, makeSummary(fullText), nil

	case ".wav", ".mp3", ".m4a", ".flac", ".ogg", ".webm":
		toolName := g.findTool("stt_transcribe_long", "transcribe_long")
		if toolName == "" {
			toolName = g.findTool("stt_transcribe", "transcribe")
		}
		if toolName == "" {
			return "", nil, "", fmt.Errorf("STT MCP worker not mounted for %s", filepath.Base(path))
		}
		out, err := g.registry.Execute(ctx, sessionKey, toolName, map[string]any{"audio_path": path})
		if err != nil {
			return "", nil, "", err
		}
		chunks, fullText, parseErr := parseStructuredTranscript(out)
		if parseErr != nil {
			return "", nil, "", parseErr
		}
		return "audio", chunks, makeSummary(fullText), nil

	default:
		return "", nil, "", fmt.Errorf("unsupported file type %q for knowledge ingestion", ext)
	}
}

func (g *Ingestor) archiveFile(safePath string, moveFromInbox bool) (string, error) {
	monthDir := time.Now().Format("2006-01")
	relDir := filepath.Join("archive", monthDir)
	absArchiveDir := filepath.Join(g.workspace, relDir)
	if err := os.MkdirAll(absArchiveDir, 0o755); err != nil {
		return "", fmt.Errorf("create archive dir: %w", err)
	}

	base := filepath.Base(safePath)
	dst := filepath.Join(absArchiveDir, base)
	if _, err := os.Stat(dst); err == nil && filepath.Clean(dst) != filepath.Clean(safePath) {
		ext := filepath.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		dst = filepath.Join(absArchiveDir, fmt.Sprintf("%s_%d%s", stem, time.Now().Unix(), ext))
	}

	if moveFromInbox {
		if err := os.Rename(safePath, dst); err != nil {
			if cpErr := copyFile(safePath, dst); cpErr != nil {
				return "", cpErr
			}
			_ = os.Remove(safePath)
		}
	} else if filepath.Clean(dst) != filepath.Clean(safePath) {
		if err := copyFile(safePath, dst); err != nil {
			return "", err
		}
	}

	rel, err := filepath.Rel(g.workspace, dst)
	if err != nil {
		return filepath.ToSlash(filepath.Join(relDir, filepath.Base(dst))), nil
	}
	return filepath.ToSlash(rel), nil
}

func removeInboxDuplicate(workspace, safePath, archiveRel string) error {
	inboxDir := filepath.Join(workspace, "inbox")
	if strings.HasPrefix(filepath.Clean(safePath), filepath.Clean(inboxDir)+string(filepath.Separator)) && archiveRel != "" {
		return os.Remove(safePath)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func (g *Ingestor) findTool(keywords ...string) string {
	if g.registry == nil {
		return ""
	}
	for _, kw := range keywords {
		for _, name := range g.registry.Names() {
			if name == "save_ocr_doc" {
				continue
			}
			if strings.Contains(strings.ToLower(name), strings.ToLower(kw)) {
				return name
			}
		}
	}
	return ""
}

// ChunkText splits UTF-8 text on paragraph boundaries into ~700-rune traceable chunks.
func ChunkText(text, locatorPrefix string) []store.DocChunk {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if locatorPrefix == "" {
		locatorPrefix = "part"
	}
	paras := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n\n")
	var chunks []store.DocChunk
	var cur strings.Builder
	flush := func() {
		s := strings.TrimSpace(cur.String())
		if s == "" {
			return
		}
		idx := len(chunks) + 1
		chunks = append(chunks, store.DocChunk{
			ChunkIndex: idx,
			Locator:    fmt.Sprintf("%s %d", locatorPrefix, idx),
			Content:    s,
		})
		cur.Reset()
	}
	for _, p := range paras {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		pRunes := []rune(p)
		if len(pRunes) > chunkMaxRunes {
			flush()
			for start := 0; start < len(pRunes); start += chunkMaxRunes {
				end := start + chunkMaxRunes
				if end > len(pRunes) {
					end = len(pRunes)
				}
				idx := len(chunks) + 1
				chunks = append(chunks, store.DocChunk{
					ChunkIndex: idx,
					Locator:    fmt.Sprintf("%s %d", locatorPrefix, idx),
					Content:    strings.TrimSpace(string(pRunes[start:end])),
				})
			}
			continue
		}
		if cur.Len() > 0 && len([]rune(cur.String()))+len(pRunes)+2 > chunkMaxRunes {
			flush()
		}
		if cur.Len() > 0 {
			cur.WriteString("\n\n")
		}
		cur.WriteString(p)
	}
	flush()
	return chunks
}

func parseStructuredOCR(raw string) ([]store.DocChunk, string, error) {
	var parsed struct {
		Status      string `json:"status"`
		Error       string `json:"error"`
		InstallHint string `json:"install_hint"`
		Text        string `json:"text"`
		Pages       []struct {
			Locator string `json:"locator"`
			Text    string `json:"text"`
		} `json:"pages"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
		if parsed.Status == "error" || parsed.Status == "diagnostic" {
			msg := strings.TrimSpace(parsed.Error)
			if msg == "" {
				msg = "OCR worker returned " + parsed.Status
			}
			if hint := strings.TrimSpace(parsed.InstallHint); hint != "" {
				msg += " (" + hint + ")"
			}
			return nil, "", fmt.Errorf("%s", msg)
		}
		if len(parsed.Pages) > 0 {
			var chunks []store.DocChunk
			var all []string
			for _, pg := range parsed.Pages {
				txt := strings.TrimSpace(pg.Text)
				if txt == "" {
					continue
				}
				all = append(all, txt)
				loc := strings.TrimSpace(pg.Locator)
				if loc == "" {
					loc = fmt.Sprintf("page %d", len(chunks)+1)
				}
				subs := ChunkText(txt, loc)
				for _, sub := range subs {
					sub.ChunkIndex = len(chunks) + 1
					if len(subs) == 1 && strings.HasSuffix(sub.Locator, " 1") {
						sub.Locator = loc
					}
					chunks = append(chunks, sub)
				}
			}
			if len(chunks) > 0 {
				return chunks, strings.Join(all, "\n\n"), nil
			}
		}
		if txt := strings.TrimSpace(parsed.Text); txt != "" {
			return ChunkText(txt, "page"), txt, nil
		}
		if parsed.Status == "ok" || parsed.Status == "dry_run" {
			return nil, "", nil
		}
	}
	return ChunkText(raw, "page"), strings.TrimSpace(raw), nil
}

func parseStructuredTranscript(raw string) ([]store.DocChunk, string, error) {
	var parsed struct {
		Status      string `json:"status"`
		Error       string `json:"error"`
		InstallHint string `json:"install_hint"`
		Text        string `json:"text"`
		Segments    []struct {
			Locator string `json:"locator"`
			Text    string `json:"text"`
		} `json:"segments"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
		if parsed.Status == "error" || parsed.Status == "diagnostic" {
			msg := strings.TrimSpace(parsed.Error)
			if msg == "" {
				msg = "STT worker returned " + parsed.Status
			}
			if hint := strings.TrimSpace(parsed.InstallHint); hint != "" {
				msg += " (" + hint + ")"
			}
			return nil, "", fmt.Errorf("%s", msg)
		}
		if len(parsed.Segments) > 0 {
			var chunks []store.DocChunk
			var all []string
			for i, seg := range parsed.Segments {
				txt := strings.TrimSpace(seg.Text)
				if txt == "" {
					continue
				}
				all = append(all, txt)
				loc := strings.TrimSpace(seg.Locator)
				if loc == "" {
					loc = fmt.Sprintf("seg %d", i+1)
				}
				chunks = append(chunks, store.DocChunk{
					ChunkIndex: len(chunks) + 1,
					Locator:    loc,
					Content:    txt,
				})
			}
			if len(chunks) > 0 {
				return chunks, strings.Join(all, "\n"), nil
			}
		}
		if txt := strings.TrimSpace(parsed.Text); txt != "" {
			return ChunkText(txt, "audio"), txt, nil
		}
		if parsed.Status == "ok" || parsed.Status == "dry_run" {
			return nil, "", nil
		}
	}
	return ChunkText(raw, "audio"), strings.TrimSpace(raw), nil
}

func makeSummary(text string) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	runes := []rune(clean)
	if len(runes) > 180 {
		return string(runes[:180]) + "..."
	}
	return clean
}

// InboxWatcher polls workspace/inbox/ and automatically ingests & archives dropped files.
type InboxWatcher struct {
	ingestor *Ingestor
	interval time.Duration
	onEvent  func(msg string)
}

func NewInboxWatcher(ingestor *Ingestor, interval time.Duration, onEvent func(string)) *InboxWatcher {
	if interval <= 0 {
		interval = 3 * time.Second
	}
	return &InboxWatcher{ingestor: ingestor, interval: interval, onEvent: onEvent}
}

func (w *InboxWatcher) ScanOnce(ctx context.Context) int {
	if w == nil || w.ingestor == nil || w.ingestor.workspace == "" {
		return 0
	}
	inboxDir := filepath.Join(w.ingestor.workspace, "inbox")
	entries, err := os.ReadDir(inboxDir)
	if err != nil {
		return 0
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmp") || strings.HasSuffix(name, ".part") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	count := 0
	for _, name := range names {
		if ctx.Err() != nil {
			break
		}
		full := filepath.Join(inboxDir, name)
		info, err := os.Stat(full)
		if err != nil || info.IsDir() || info.Size() == 0 {
			continue
		}
		// Skip files still being written in the last second.
		if time.Since(info.ModTime()) < 500*time.Millisecond {
			continue
		}
		res, err := w.ingestor.IngestFile(ctx, "watcher:inbox", filepath.Join("inbox", name), true)
		if err != nil {
			if w.onEvent != nil {
				w.onEvent(fmt.Sprintf("[inbox warn] %s: %v", name, err))
			}
			continue
		}
		count++
		if w.onEvent != nil {
			status := "indexed"
			if res.Skipped {
				status = "duplicate skipped"
			}
			w.onEvent(fmt.Sprintf("[inbox] %s -> %s (%s, %d chunks)", name, res.ArchivePath, status, res.ChunkCount))
		}
	}
	return count
}

func (w *InboxWatcher) Run(ctx context.Context) {
	if w == nil || w.ingestor == nil {
		return
	}
	_ = os.MkdirAll(filepath.Join(w.ingestor.workspace, "inbox"), 0o755)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.ScanOnce(ctx)
		}
	}
}

func HashTextContent(title, content string) string {
	sum := sha256.Sum256([]byte(title + "\n" + content))
	return hex.EncodeToString(sum[:])
}
