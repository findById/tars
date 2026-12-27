package channel

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"tars/internal/bus"
	"tars/internal/config"
)

const (
	maxSiriBodyBytes   = 1 << 20 // 1 MiB
	siriAsyncReplyText = "任务耗时较长，已转入后台继续处理，完成后将推送结果。"
)

// AsyncFallbackFunc handles background Siri replies whose HTTP request already timed out or closed.
type AsyncFallbackFunc func(ctx context.Context, msg bus.OutboundMessage)

// TodoDedupStore is the minimal SQLite store contract needed for idempotent cert expiry reminders.
type TodoDedupStore interface {
	EnsureTodoOnce(dedupKey, content string) (inserted bool, err error)
}

type CertExpiryStatus struct {
	CertPath  string
	NotAfter  time.Time
	DaysLeft  int
	Expired   bool
	NeedsWarn bool
	DedupKey  string
	TodoText  string
}

// CheckCertExpiry parses the PEM leaf certificate and determines whether an expiry reminder is needed.
func CheckCertExpiry(certPath string, now time.Time, warnDays int) (CertExpiryStatus, error) {
	if strings.TrimSpace(certPath) == "" {
		return CertExpiryStatus{}, errors.New("cert path is empty")
	}
	if warnDays <= 0 {
		warnDays = 30
	}
	data, err := os.ReadFile(certPath)
	if err != nil {
		return CertExpiryStatus{}, fmt.Errorf("read cert %q: %w", certPath, err)
	}
	var block *pem.Block
	rest := data
	for {
		block, rest = pem.Decode(rest)
		if block == nil {
			return CertExpiryStatus{}, fmt.Errorf("no CERTIFICATE PEM block found in %q", certPath)
		}
		if block.Type == "CERTIFICATE" {
			break
		}
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return CertExpiryStatus{}, fmt.Errorf("parse x509 certificate %q: %w", certPath, err)
	}

	remaining := cert.NotAfter.Sub(now)
	daysLeft := int(math.Floor(remaining.Hours() / 24))
	expiryDate := cert.NotAfter.UTC().Format("2006-01-02")

	st := CertExpiryStatus{
		CertPath: certPath,
		NotAfter: cert.NotAfter,
		DaysLeft: daysLeft,
		Expired:  remaining <= 0,
	}
	if st.Expired {
		overdue := int(math.Ceil((-remaining).Hours() / 24))
		st.NeedsWarn = true
		st.DedupKey = fmt.Sprintf("证书已于 %s 过期", expiryDate)
		st.TodoText = fmt.Sprintf(
			"[TLS提醒] tars 证书已于 %s 过期（已超期 %d 天），请立即重新执行 mkcert 签发并重启 tars",
			expiryDate, overdue,
		)
	} else if daysLeft < warnDays {
		st.NeedsWarn = true
		st.DedupKey = fmt.Sprintf("证书将于 %s 到期", expiryDate)
		st.TodoText = fmt.Sprintf(
			"[TLS提醒] tars 证书将于 %s 到期（剩余 %d 天），请重新执行 mkcert 签发并重启 tars",
			expiryDate, daysLeft,
		)
	}
	return st, nil
}

// CheckAndRecordCertExpiry checks certPath and idempotently records a reminder todo when expiring/expired.
func CheckAndRecordCertExpiry(certPath string, now time.Time, warnDays int, db TodoDedupStore) (CertExpiryStatus, bool, error) {
	st, err := CheckCertExpiry(certPath, now, warnDays)
	if err != nil {
		return st, false, err
	}
	if !st.NeedsWarn || db == nil {
		return st, false, nil
	}
	inserted, err := db.EnsureTodoOnce(st.DedupKey, st.TodoText)
	return st, inserted, err
}

// SiriServer exposes POST /v1/ask for Apple Shortcuts / Siri with native TLS 1.2+,
// constant-time Bearer auth, 30s sync wait, and lossless async background fallback.
type SiriServer struct {
	bus         *bus.MessageBus
	cfg         config.SiriConfig
	syncTimeout time.Duration
	fallback    AsyncFallbackFunc

	mu      sync.Mutex
	pending map[string]chan bus.OutboundMessage
}

func NewSiriServer(b *bus.MessageBus, cfg config.SiriConfig, fallback AsyncFallbackFunc) (*SiriServer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, errors.New("siri channel is disabled")
	}
	timeout := time.Duration(cfg.SyncTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if fallback == nil {
		token := cfg.Token
		fallback = func(_ context.Context, msg bus.OutboundMessage) {
			reqID := ""
			if msg.Metadata != nil {
				reqID = msg.Metadata["request_id"]
			}
			fmt.Fprintf(os.Stderr, "[siri async] request_id=%s chat=%s err=%s reply=%s\n",
				reqID, msg.ChatID, config.Redact(msg.Err, token), config.Redact(msg.Text, token))
		}
	}
	return &SiriServer{
		bus:         b,
		cfg:         cfg,
		syncTimeout: timeout,
		fallback:    fallback,
		pending:     make(map[string]chan bus.OutboundMessage),
	}, nil
}

func (s *SiriServer) Name() string { return "siri" }

func (s *SiriServer) SetSyncTimeout(d time.Duration) {
	if d > 0 {
		s.syncTimeout = d
	}
}

func (s *SiriServer) PendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

func (s *SiriServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/ask", s.HandleAsk)
	return mux
}

// Run starts the HTTP/TLS listener and shuts down gracefully when ctx is canceled.
func (s *SiriServer) Run(ctx context.Context) error {
	if err := s.cfg.Validate(); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("siri listen %s: %w", s.cfg.ListenAddr, err)
	}
	return s.serveListener(ctx, ln)
}

// RunWithListener allows tests to bind an ephemeral port (e.g. 127.0.0.1:0) with real TLS.
func (s *SiriServer) RunWithListener(ctx context.Context, ln net.Listener) error {
	return s.serveListener(ctx, ln)
}

func (s *SiriServer) serveListener(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      s.syncTimeout + 10*time.Second,
	}
	useTLS := strings.TrimSpace(s.cfg.TLSCert) != "" && strings.TrimSpace(s.cfg.TLSKey) != ""
	if useTLS {
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	errCh := make(chan error, 1)
	go func() {
		var serveErr error
		if useTLS {
			serveErr = srv.ServeTLS(ln, s.cfg.TLSCert, s.cfg.TLSKey)
		} else {
			serveErr = srv.Serve(ln)
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func (s *SiriServer) authorize(r *http.Request) (ok bool, configured bool) {
	expected := strings.TrimSpace(s.cfg.Token)
	if expected == "" {
		return false, false
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false, true
	}
	got := strings.TrimPrefix(auth, prefix)
	if got == "" {
		return false, true
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1, true
}

func (s *SiriServer) logRequest(r *http.Request, status int, reqID, detail string) {
	// Never log Authorization headers or tokens.
	safeDetail := config.Redact(detail, s.cfg.Token)
	if reqID != "" {
		fmt.Fprintf(os.Stderr, "[siri] %s %s remote=%s status=%d req=%s %s\n", r.Method, r.URL.Path, r.RemoteAddr, status, reqID, safeDetail)
		return
	}
	fmt.Fprintf(os.Stderr, "[siri] %s %s remote=%s status=%d %s\n", r.Method, r.URL.Path, r.RemoteAddr, status, safeDetail)
}

func (s *SiriServer) HandleAsk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.logRequest(r, http.StatusMethodNotAllowed, "", "method_not_allowed")
		writeSiriJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	ok, configured := s.authorize(r)
	if !configured {
		s.logRequest(r, http.StatusServiceUnavailable, "", "token_not_configured")
		writeSiriJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "siri token not configured"})
		return
	}
	if !ok {
		s.logRequest(r, http.StatusUnauthorized, "", "unauthorized")
		writeSiriJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxSiriBodyBytes)
	var body struct {
		Text    string `json:"text"`
		Session string `json:"session"`
		Mode    string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.logRequest(r, http.StatusBadRequest, "", "invalid_json")
		writeSiriJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}

	text := strings.TrimSpace(body.Text)
	if text == "" {
		s.logRequest(r, http.StatusBadRequest, "", "empty_text")
		writeSiriJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "text is required"})
		return
	}
	session := strings.TrimSpace(body.Session)
	session = strings.TrimPrefix(session, "siri:")
	if session == "" {
		session = "default"
	}
	mode := strings.ToLower(strings.TrimSpace(body.Mode))
	if mode == "" {
		mode = "voice"
	}
	if mode != "voice" && mode != "text" {
		s.logRequest(r, http.StatusBadRequest, "", "invalid_mode")
		writeSiriJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "mode must be 'voice' or 'text'"})
		return
	}

	reqID := newSiriRequestID()
	s.logRequest(r, http.StatusAccepted, reqID, fmt.Sprintf("session=siri:%s mode=%s text_len=%d", session, mode, len([]rune(text))))
	ch := make(chan bus.OutboundMessage, 1)
	s.mu.Lock()
	s.pending[reqID] = ch
	s.mu.Unlock()

	msg := bus.InboundMessage{
		Channel:   "siri",
		ChatID:    session,
		SenderID:  "siri",
		Text:      text,
		CreatedAt: time.Now(),
		Metadata: map[string]string{
			"request_id": reqID,
			"mode":       mode,
			"source":     "siri",
		},
	}

	// Non-blocking enqueue so a saturated core bus fails fast without leaking pending entry.
	select {
	case s.bus.Inbound <- msg:
	default:
		s.mu.Lock()
		delete(s.pending, reqID)
		s.mu.Unlock()
		writeSiriJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":         false,
			"request_id": reqID,
			"error":      "inbound queue full",
		})
		return
	}

	timer := time.NewTimer(s.syncTimeout)
	defer timer.Stop()

	select {
	case out := <-ch:
		s.writeSyncReply(w, reqID, out)
	case <-timer.C:
		if out, delivered := s.claimOrCancelPending(reqID, ch); delivered {
			s.writeSyncReply(w, reqID, out)
			return
		}
		writeSiriJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"async":      true,
			"request_id": reqID,
			"lang":       detectReplyLang(siriAsyncReplyText),
			"reply":      siriAsyncReplyText,
		})
	case <-r.Context().Done():
		// Client disconnected early: clean pending entry without canceling background AgentLoop.
		if out, delivered := s.claimOrCancelPending(reqID, ch); delivered && s.fallback != nil {
			s.fallback(context.Background(), out)
		}
	}
}

// claimOrCancelPending atomically decides whether HTTP timed out before DeliverOutbound
// or DeliverOutbound already claimed the slot and buffered the reply in ch.
func (s *SiriServer) claimOrCancelPending(reqID string, ch <-chan bus.OutboundMessage) (bus.OutboundMessage, bool) {
	s.mu.Lock()
	_, stillPending := s.pending[reqID]
	if stillPending {
		delete(s.pending, reqID)
	}
	s.mu.Unlock()
	if stillPending {
		return bus.OutboundMessage{}, false
	}
	return <-ch, true
}

func detectReplyLang(text string) string {
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			return "zh"
		}
	}
	return "en"
}

func (s *SiriServer) writeSyncReply(w http.ResponseWriter, reqID string, out bus.OutboundMessage) {
	if out.Err != "" && out.Text == "" {
		reply := config.Redact(out.Err, s.cfg.Token)
		writeSiriJSON(w, http.StatusOK, map[string]any{
			"ok":         false,
			"async":      false,
			"request_id": reqID,
			"lang":       detectReplyLang(reply),
			"reply":      reply,
		})
		return
	}
	writeSiriJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"async":      false,
		"request_id": reqID,
		"lang":       detectReplyLang(out.Text),
		"reply":      out.Text,
	})
}

// DeliverOutbound routes a completed siri OutboundMessage either to the waiting HTTP
// request (sync hit) or to AsyncFallbackFunc (after HTTP timeout/disconnect).
func (s *SiriServer) DeliverOutbound(ctx context.Context, msg bus.OutboundMessage) {
	reqID := ""
	if msg.Metadata != nil {
		reqID = msg.Metadata["request_id"]
	}

	var ch chan bus.OutboundMessage
	if reqID != "" {
		s.mu.Lock()
		var ok bool
		ch, ok = s.pending[reqID]
		if ok {
			delete(s.pending, reqID)
		}
		s.mu.Unlock()
	}

	if ch != nil {
		// Buffered cap=1 channel guarantees DeliverOutbound never blocks.
		ch <- msg
		return
	}
	if s.fallback != nil {
		s.fallback(ctx, msg)
	}
}

func newSiriRequestID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("siri_%d_%s", time.Now().Unix(), hex.EncodeToString(b[:]))
}

func writeSiriJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
