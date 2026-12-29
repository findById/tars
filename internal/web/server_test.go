package web

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/core"
	"tars/internal/provider"
	"tars/internal/store"
	"tars/internal/tools"
)

type fakeLoop struct {
	sessions *store.FileSessionStore
}

func (f fakeLoop) HandleMessage(_ context.Context, msg bus.InboundMessage) bus.OutboundMessage {
	if f.sessions != nil {
		_ = f.sessions.Save(msg.SessionKey(), []provider.Message{
			{Role: "user", Content: msg.Text},
			{Role: "assistant", Content: "echo:" + msg.Text},
		})
	}
	return bus.OutboundMessage{Channel: msg.Channel, ChatID: msg.ChatID, Text: "echo:" + msg.Text}
}

func (f fakeLoop) HandleMessageStream(ctx context.Context, msg bus.InboundMessage, emit core.EventFunc) bus.OutboundMessage {
	if emit != nil {
		emit(core.StreamEvent{Type: "tool", Tool: "search_knowledge", Text: "调用工具: search_knowledge"})
		emit(core.StreamEvent{Type: "delta", Text: "echo:"})
		emit(core.StreamEvent{Type: "delta", Text: msg.Text})
	}
	return f.HandleMessage(ctx, msg)
}

func newTestWebServer(t *testing.T, token string) (*Server, *store.SQLiteStore, string) {
	t.Helper()
	ws := t.TempDir()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	sessions, err := store.NewFileSessionStore(ws, 20)
	if err != nil {
		t.Fatalf("session store: %v", err)
	}

	blockFile := filepath.Join(t.TempDir(), "kids_blocklist.txt")
	cfg := config.Default()
	cfg.Workspace = ws
	cfg.DBPath = filepath.Join(t.TempDir(), "tars.db")
	cfg.Web = config.WebConfig{
		Enabled:       true,
		ListenAddr:    "127.0.0.1:8790",
		Token:         token,
		WatchInboxSec: 0,
	}
	reg := tools.NewRegistry(nil, db)
	tools.RegisterBuiltins(reg, ws, db)
	ing := core.NewIngestor(ws, db, reg)

	srv, err := NewServer(Dependencies{
		Config:      cfg,
		DB:          db,
		Sessions:    sessions,
		Ingestor:    ing,
		Loop:        fakeLoop{sessions: sessions},
		ToolCountFn: func() int { return 3 },
		SkillsFn: func() ([]core.SkillMeta, error) {
			return []core.SkillMeta{{Name: "safe_study", BlocklistFile: blockFile}}, nil
		},
		PluginsDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("new web server: %v", err)
	}
	return srv, db, ws
}

func TestWebConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.WebConfig
		ok   bool
	}{
		{"loopback no token ok", config.WebConfig{Enabled: true, ListenAddr: "127.0.0.1:8790"}, true},
		{"wildcard rejected", config.WebConfig{Enabled: true, ListenAddr: "0.0.0.0:8790", Token: "sec"}, false},
		{"lan without token rejected", config.WebConfig{Enabled: true, ListenAddr: "192.168.10.20:8790"}, false},
		{"lan with token ok", config.WebConfig{Enabled: true, ListenAddr: "192.168.10.20:8790", Token: "sec"}, true},
		{"public ip rejected", config.WebConfig{Enabled: true, ListenAddr: "8.8.8.8:8790", Token: "sec"}, false},
	}
	for _, tc := range cases {
		err := tc.cfg.Validate()
		if tc.ok && err != nil {
			t.Fatalf("%s: expected ok, got %v", tc.name, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestWebAuthUploadSearchAndKeywords(t *testing.T) {
	srv, _, _ := newTestWebServer(t, "secret-web-token")
	h := srv.Handler()

	// 1. Static PWA root loads without token.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "TARS") {
		t.Fatalf("expected index.html, got %d", rec.Code)
	}

	// 2. API rejects missing/wrong token.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// 3. Authenticated upload ingests & archives document.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "architecture_note.txt")
	_, _ = fw.Write([]byte("团队于2026年完成了分布式检索架构升级，默认部署节点位于上海机房。"))
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/upload", &body)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload failed: %d %s", rec.Code, rec.Body.String())
	}

	// 4. Knowledge search finds uploaded excerpt.
	req = httptest.NewRequest(http.MethodGet, "/api/knowledge/search?q=分布式检索", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "architecture_note.txt") {
		t.Fatalf("expected search hit for architecture_note.txt, got %d %s", rec.Code, rec.Body.String())
	}

	// 5. Hidden/invalid filename is rejected with 400 and traversal filename is never accepted.
	var badBody bytes.Buffer
	badW := multipart.NewWriter(&badBody)
	bfw, _ := badW.CreateFormFile("file", ".env")
	_, _ = bfw.Write([]byte("SECRET=1"))
	_ = badW.Close()
	req = httptest.NewRequest(http.MethodPost, "/api/upload", &badBody)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	req.Header.Set("Content-Type", badW.FormDataContentType())
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for hidden filename, got %d", rec.Code)
	}
	if _, err := sanitizeUploadFilename("../../etc/passwd"); err == nil {
		t.Fatalf("expected sanitizeUploadFilename to reject path traversal")
	}

	// 6. Chat and Tutor keywords round-trip.
	req = httptest.NewRequest(http.MethodPost, "/api/chat", strings.NewReader(`{"text":"hello"}`))
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "echo:hello") {
		t.Fatalf("chat failed: %d %s", rec.Code, rec.Body.String())
	}

	putBody, _ := json.Marshal(map[string]string{"skill": "safe_study", "content": "# custom\n手游\n"})
	req = httptest.NewRequest(http.MethodPut, "/api/blocklists", bytes.NewReader(putBody))
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("put blocklist failed: %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/api/blocklists", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "手游") {
		t.Fatalf("get blocklists mismatch: %d %s", rec.Code, rec.Body.String())
	}

	// 7. Streaming SSE chat + persisted session list/history + doc preview/download + audio stop.
	req = httptest.NewRequest(http.MethodPost, "/api/chat/stream", strings.NewReader(`{"text":"stream-hi","session":"case_alpha"}`))
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"type":"tool"`) || !strings.Contains(rec.Body.String(), `"type":"done"`) {
		t.Fatalf("chat stream failed: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/sessions", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "web:case_alpha") {
		t.Fatalf("sessions list failed: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/sessions/history?session=case_alpha", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "echo:stream-hi") {
		t.Fatalf("session history failed: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/knowledge/doc?id=1", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "architecture_note.txt") {
		t.Fatalf("knowledge doc detail failed: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/api/knowledge/file?id=1", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "上海机房") {
		t.Fatalf("knowledge file download failed: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/audio/stop", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("audio stop failed: %d %s", rec.Code, rec.Body.String())
	}

	// 8. Static split assets (app.css, app.js) and POST /api/backup work cleanly.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "renderMarkdown") {
		t.Fatalf("app.js missing or invalid: %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/backup", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"file_count"`) {
		t.Fatalf("backup api failed: %d %s", rec.Code, rec.Body.String())
	}

	// 9. Inline media streaming, reindex, doc delete, and memory delete.
	req = httptest.NewRequest(http.MethodGet, "/api/knowledge/file?id=1&inline=1", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "上海机房") {
		t.Fatalf("inline knowledge file failed: %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/knowledge/reindex?id=1", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("reindex failed: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/knowledge/doc?id=1&delete_file=1", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete doc failed: %d %s", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/memories", strings.NewReader(`{"category":"work","content":"偏好简洁回复"}`))
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("add memory failed: %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodDelete, "/api/memories?id=1", nil)
	req.Header.Set("Authorization", "Bearer secret-web-token")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete memory failed: %d %s", rec.Code, rec.Body.String())
	}
}

func TestWebNativeTLSEndToEnd(t *testing.T) {
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "TARS Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)

	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(dir, "web.pem")
	keyPath := filepath.Join(dir, "web-key.pem")
	_ = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600)
	keyBytes, _ := x509.MarshalECPrivateKey(leafKey)
	_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes}), 0o600)

	ws := t.TempDir()
	db, err := store.OpenSQLite(filepath.Join(dir, "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := config.Default()
	cfg.Workspace = ws
	cfg.DBPath = filepath.Join(dir, "tars.db")
	cfg.Web = config.WebConfig{
		Enabled:    true,
		ListenAddr: "127.0.0.1:0",
		Token:      "tls-web-tok",
		TLSCert:    certPath,
		TLSKey:     keyPath,
	}
	srv, err := NewServer(Dependencies{Config: cfg, DB: db})
	if err != nil {
		t.Fatalf("new tls web server: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.ServeListener(ctx, ln) }()
	defer func() { cancel(); <-done }()

	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	req, _ := http.NewRequest(http.MethodGet, "https://"+ln.Addr().String()+"/api/status", nil)
	req.Header.Set("Authorization", "Bearer tls-web-tok")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("https request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 over HTTPS, got %d", resp.StatusCode)
	}
}
