package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tars/internal/core"
	"tars/internal/store"
)

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.deps.Ingestor == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "ingestor not configured"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "failed to parse upload"})
		return
	}
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "missing file field"})
		return
	}
	defer file.Close()

	cleanName, err := sanitizeUploadFilename(hdr.Filename)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	inboxDir := filepath.Join(s.deps.Config.Workspace, "inbox")
	if err := os.MkdirAll(inboxDir, 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "cannot create inbox dir"})
		return
	}
	dst := filepath.Join(inboxDir, cleanName)
	if _, err := os.Stat(dst); err == nil {
		ext := filepath.Ext(cleanName)
		stem := strings.TrimSuffix(cleanName, ext)
		cleanName = fmt.Sprintf("%s_%d%s", stem, time.Now().UnixNano(), ext)
		dst = filepath.Join(inboxDir, cleanName)
	}
	outFile, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to save upload"})
		return
	}
	if _, err := io.Copy(outFile, file); err != nil {
		outFile.Close()
		_ = os.Remove(dst)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to write upload"})
		return
	}
	outFile.Close()

	res, err := s.deps.Ingestor.IngestFile(r.Context(), "web:upload", filepath.Join("inbox", cleanName), true)
	if err != nil {
		_ = os.Remove(dst)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func sanitizeUploadFilename(raw string) (string, error) {
	if strings.Contains(raw, "..") || strings.ContainsRune(raw, '/') || strings.ContainsRune(raw, '\\') {
		base := filepath.Base(strings.ReplaceAll(raw, "\\", "/"))
		if base == "." || base == ".." || base == "/" || strings.HasPrefix(base, ".") {
			return "", errors.New("invalid filename")
		}
		return "", errors.New("path separators or '..' are forbidden in upload filename")
	}
	base := strings.TrimSpace(filepath.Base(raw))
	if base == "" || base == "." || base == ".." || strings.HasPrefix(base, ".") {
		return "", errors.New("invalid upload filename")
	}
	return base, nil
}

func (s *Server) handleKnowledgeSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	hits, err := s.deps.DB.SearchKnowledge(q, 12)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hits": hits})
}

func (s *Server) handleKnowledgeDocs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	docType := strings.TrimSpace(r.URL.Query().Get("doc_type"))
	docs, err := s.deps.DB.ListKnowledgeDocs(docType, 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "docs": docs})
}

func (s *Server) handleKnowledgeDocDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("id")), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "valid doc id required"})
		return
	}
	switch r.Method {
	case http.MethodGet:
		doc, chunks, found, err := s.deps.DB.GetKnowledgeDocWithChunks(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "document not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "doc": doc, "chunks": chunks})
	case http.MethodDelete:
		doc, deleted, err := s.deps.DB.DeleteKnowledgeDoc(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if !deleted {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "document not found"})
			return
		}
		if r.URL.Query().Get("delete_file") == "1" && strings.TrimSpace(doc.ArchivePath) != "" {
			rel := filepath.Clean(filepath.FromSlash(doc.ArchivePath))
			if !filepath.IsAbs(rel) && !strings.HasPrefix(rel, "..") {
				if root, openErr := os.OpenRoot(s.deps.Config.Workspace); openErr == nil {
					_ = root.Remove(rel)
					_ = root.Close()
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": true, "id": id})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) handleKnowledgeReindex(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.deps.Ingestor == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "ingestor not configured"})
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("id")), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "valid doc id required"})
		return
	}
	res, err := s.deps.Ingestor.ReindexDoc(r.Context(), "web:reindex", id)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleKnowledgeFileDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	id, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("id")), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "valid doc id required"})
		return
	}
	doc, _, found, err := s.deps.DB.GetKnowledgeDocWithChunks(id)
	if err != nil || !found || strings.TrimSpace(doc.ArchivePath) == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "archived file not found"})
		return
	}
	rel := filepath.Clean(filepath.FromSlash(doc.ArchivePath))
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "..") {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "invalid archive path"})
		return
	}
	root, err := os.OpenRoot(s.deps.Config.Workspace)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "workspace unavailable"})
		return
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "archived file missing on disk"})
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "cannot stat archived file"})
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Query().Get("inline") == "1" {
		if ct := mediaContentType(rel); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		http.ServeContent(w, r, filepath.Base(rel), info.ModTime(), f)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(rel)))
	_, _ = io.Copy(w, f)
}

func mediaContentType(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".m4a", ".mp4":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".flac":
		return "audio/flac"
	case ".ogg":
		return "audio/ogg"
	case ".webm":
		return "audio/webm"
	case ".pdf":
		return "application/pdf"
	default:
		return ""
	}
}

func (s *Server) handleKnowledgeNote(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
	var req struct {
		Title   string `json:"title"`
		Content string `json:"content"`
		Tags    string `json:"tags"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	title := strings.TrimSpace(req.Title)
	content := strings.TrimSpace(req.Content)
	if title == "" || content == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "title and content are required"})
		return
	}
	chunks := core.ChunkText(content, "note")
	docID, err := s.deps.DB.UpsertKnowledgeDoc(store.KnowledgeDoc{
		Title:   title,
		DocType: "note",
		DocHash: core.HashTextContent(title, content),
		Summary: truncateRunes(content, 180),
		Tags:    strings.TrimSpace(req.Tags),
	}, chunks)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "doc_id": docID, "chunk_count": len(chunks)})
}

func (s *Server) handleTodos(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		todos, err := s.deps.DB.ListTodos(true)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "todos": todos})
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
		var req struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Text) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "text is required"})
			return
		}
		id, err := s.deps.DB.AddTodo(strings.TrimSpace(req.Text))
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) handleTodoDone(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
	var req struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "valid id required"})
		return
	}
	ok, err := s.deps.DB.MarkTodoDone(req.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok})
}

func (s *Server) handleMemories(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		items, err := s.deps.DB.SearchMemories(q, 30)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "memories": items})
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
		var req struct {
			Category string `json:"category"`
			Content  string `json:"content"`
			Tags     string `json:"tags"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Content) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "content is required"})
			return
		}
		id, created, err := s.deps.DB.SaveMemory(req.Category, req.Content, req.Tags)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "created": created})
	case http.MethodDelete:
		id, err := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("id")), 10, 64)
		if err != nil || id <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "valid memory id required"})
			return
		}
		deleted, err := s.deps.DB.DeleteMemory(id)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if !deleted {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "memory not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": true, "id": id})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) handleBackup(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	baseDir := filepath.Dir(s.deps.Config.DBPath)
	if baseDir == "" || baseDir == "." {
		baseDir = filepath.Dir(s.deps.Config.Workspace)
	}
	name := fmt.Sprintf("tars-vault-%s.tar.gz", time.Now().Format("20060102-150405"))
	dest := filepath.Join(baseDir, "backups", name)
	manifest, err := store.BackupVault(s.deps.DB, s.deps.Config.Workspace, s.deps.Config.DBPath, dest)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"path":        dest,
		"created_at":  manifest.CreatedAt,
		"file_count":  manifest.FileCount,
		"total_bytes": manifest.TotalBytes,
	})
}
