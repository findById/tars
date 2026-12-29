package web

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/core"
	"tars/internal/plugin"
	"tars/internal/provider"
	"tars/internal/store"
)

//go:embed static/*
var staticFiles embed.FS

const (
	maxJSONBytes     = 1 << 20
	maxUploadBytes   = 32 << 20
	maxKeywordsBytes = 256 << 10
)

type ChatHandler interface {
	HandleMessage(ctx context.Context, msg bus.InboundMessage) bus.OutboundMessage
}

type StreamingChatHandler interface {
	HandleMessageStream(ctx context.Context, msg bus.InboundMessage, emit core.EventFunc) bus.OutboundMessage
}

type SessionManager interface {
	Load(sessionKey string) ([]provider.Message, error)
	ListSessions(prefix string) ([]store.SessionMeta, error)
	Delete(sessionKey string) error
}

type Dependencies struct {
	Config      config.Config
	DB          *store.SQLiteStore
	Sessions    SessionManager
	Ingestor    *core.Ingestor
	Loop        ChatHandler
	ToolCountFn func() int
	SkillsFn    func() ([]core.SkillMeta, error)
	StopAudioFn func(context.Context) bool
	PluginsDir  string
}

type Server struct {
	deps       Dependencies
	server     *http.Server
	mux        *http.ServeMux
	httpClient *http.Client
}

func NewServer(deps Dependencies) (*Server, error) {
	if err := deps.Config.Web.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(deps.PluginsDir) == "" {
		deps.PluginsDir = plugin.DefaultDir()
	}
	s := &Server{
		deps:       deps,
		mux:        http.NewServeMux(),
		httpClient: &http.Client{Timeout: 2 * time.Second},
	}
	s.registerRoutes()
	s.server = &http.Server{
		Addr:              deps.Config.Web.ListenAddr,
		Handler:           s.mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       60 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	return s, nil
}

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) TLSEnabled() bool {
	return strings.TrimSpace(s.deps.Config.Web.TLSCert) != "" && strings.TrimSpace(s.deps.Config.Web.TLSKey) != ""
}

func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.server.Addr)
	if err != nil {
		return err
	}
	return s.ServeListener(ctx, ln)
}

func (s *Server) ServeListener(ctx context.Context, ln net.Listener) error {
	errCh := make(chan error, 1)
	go func() {
		var serveErr error
		if s.TLSEnabled() {
			serveErr = s.server.ServeTLS(ln, s.deps.Config.Web.TLSCert, s.deps.Config.Web.TLSKey)
		} else {
			serveErr = s.server.Serve(ln)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.server.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *Server) registerRoutes() {
	sub, _ := fs.Sub(staticFiles, "static")
	fileSrv := http.FileServer(http.FS(sub))
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			data, err := fs.ReadFile(sub, "index.html")
			if err != nil {
				http.Error(w, "ui missing", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(data)
			return
		}
		fileSrv.ServeHTTP(w, r)
	})

	// Chat & sessions
	s.mux.HandleFunc("/api/chat", s.withAuth(s.handleChat))
	s.mux.HandleFunc("/api/chat/stream", s.withAuth(s.handleChatStream))
	s.mux.HandleFunc("/api/audio/stop", s.withAuth(s.handleAudioStop))
	s.mux.HandleFunc("/api/sessions", s.withAuth(s.handleSessions))
	s.mux.HandleFunc("/api/sessions/history", s.withAuth(s.handleSessionHistory))

	// Knowledge vault, todos, memories, backup
	s.mux.HandleFunc("/api/upload", s.withAuth(s.handleUpload))
	s.mux.HandleFunc("/api/knowledge/search", s.withAuth(s.handleKnowledgeSearch))
	s.mux.HandleFunc("/api/knowledge/docs", s.withAuth(s.handleKnowledgeDocs))
	s.mux.HandleFunc("/api/knowledge/doc", s.withAuth(s.handleKnowledgeDocDetail))
	s.mux.HandleFunc("/api/knowledge/reindex", s.withAuth(s.handleKnowledgeReindex))
	s.mux.HandleFunc("/api/knowledge/file", s.withAuth(s.handleKnowledgeFileDownload))
	s.mux.HandleFunc("/api/knowledge/note", s.withAuth(s.handleKnowledgeNote))
	s.mux.HandleFunc("/api/todos", s.withAuth(s.handleTodos))
	s.mux.HandleFunc("/api/todos/done", s.withAuth(s.handleTodoDone))
	s.mux.HandleFunc("/api/memories", s.withAuth(s.handleMemories))
	s.mux.HandleFunc("/api/backup", s.withAuth(s.handleBackup))

	// System, privacy gateway, plugins, skills, blocklists, audit
	s.mux.HandleFunc("/api/status", s.withAuth(s.handleStatus))
	s.mux.HandleFunc("/api/privacy", s.withAuth(s.handlePrivacyStatus))
	s.mux.HandleFunc("/api/privacy/entities", s.withAuth(s.handlePrivacyEntities))
	s.mux.HandleFunc("/api/skills", s.withAuth(s.handleSkills))
	s.mux.HandleFunc("/api/blocklists", s.withAuth(s.handleBlocklists))
	s.mux.HandleFunc("/api/plugins", s.withAuth(s.handlePlugins))
	s.mux.HandleFunc("/api/audit", s.withAuth(s.handleAudit))
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		expected := strings.TrimSpace(s.deps.Config.Web.Token)
		if expected != "" {
			got := extractBearer(r.Header.Get("Authorization"))
			if len(got) != len(expected) || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
				return
			}
		}
		next(w, r)
	}
}

func extractBearer(header string) string {
	const prefix = "Bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

func normalizeWebChatID(raw string) string {
	id := strings.TrimSpace(raw)
	id = strings.TrimPrefix(id, "web:")
	if id == "" {
		return "console"
	}
	if len(id) > 64 {
		id = id[:64]
	}
	return id
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > maxLen {
		return string(r[:maxLen]) + "..."
	}
	return string(r)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
