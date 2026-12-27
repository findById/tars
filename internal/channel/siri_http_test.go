package channel_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tars/internal/bus"
	"tars/internal/channel"
	"tars/internal/config"
	"tars/internal/core"
	"tars/internal/provider"
	"tars/internal/store"
)

func generateTestCerts(t *testing.T, dir string, notBefore, notAfter time.Time) (caPEM []byte, certPath, keyPath string) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "TARS Test Root CA"},
		NotBefore:             notBefore.Add(-time.Hour),
		NotAfter:              notAfter.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	certPath = filepath.Join(dir, "leaf.pem")
	keyPath = filepath.Join(dir, "leaf-key.pem")
	if err := os.WriteFile(certPath, leafPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	return caPEM, certPath, keyPath
}

type siriMockLLM struct {
	delay         time.Duration
	sawVoiceMode  atomic.Bool
	lastSeenToken atomic.Value
}

func (m *siriMockLLM) Chat(_ context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	last := req.Messages[len(req.Messages)-1].Content
	if strings.Contains(last, "口语播报模式") || strings.Contains(last, "Voice mode:") {
		m.sawVoiceMode.Store(true)
	}
	firstLine, _, _ := strings.Cut(last, "\n")
	if m.delay > 0 {
		time.Sleep(m.delay)
	}
	return provider.ChatResponse{Content: "echo:" + firstLine}, nil
}

func TestSiriConfigValidation(t *testing.T) {
	base := func() config.SiriConfig {
		return config.SiriConfig{
			Enabled:            true,
			ListenAddr:         "127.0.0.1:8787",
			Token:              "siri-tok-1234",
			CertWarnDays:       30,
			SyncTimeoutSeconds: 30,
		}
	}

	// Wildcard and public IPs must fail.
	for _, badAddr := range []string{":8787", "0.0.0.0:8787", "[::]:8787", "8.8.8.8:8787", "1.1.1.1:8787", "example.com:8787"} {
		c := base()
		c.ListenAddr = badAddr
		c.AllowInsecureHTTP = true
		if err := c.Validate(); err == nil {
			t.Fatalf("expected listen_addr %q to be rejected", badAddr)
		}
	}

	// Empty token must fail.
	cNoTok := base()
	cNoTok.Token = ""
	if err := cNoTok.Validate(); err == nil {
		t.Fatal("expected empty token to be rejected")
	}

	// Non-loopback plaintext without allow_insecure_http must fail.
	cPlain := base()
	cPlain.ListenAddr = "192.168.xx.xx:8787"
	if err := cPlain.Validate(); err == nil {
		t.Fatal("expected non-loopback plaintext HTTP to be rejected by default")
	}

	// Non-loopback plaintext allowed only with explicit allow_insecure_http=true (e.g. WireGuard).
	cWG := base()
	cWG.ListenAddr = "10.8.0.2:8787"
	cWG.AllowInsecureHTTP = true
	if err := cWG.Validate(); err != nil {
		t.Fatalf("expected WireGuard IP with allow_insecure_http=true to pass, got %v", err)
	}

	// CGNAT 100.64.0.0/10 with TLS passes.
	cCG := base()
	cCG.ListenAddr = "100.64.1.5:8787"
	cCG.TLSCert = "/tmp/cert.pem"
	cCG.TLSKey = "/tmp/key.pem"
	if err := cCG.Validate(); err != nil {
		t.Fatalf("expected CGNAT IP with TLS to pass, got %v", err)
	}
}

func TestSiriHTTPAuthAndFailClosed503(t *testing.T) {
	// Unconfigured (empty token) handler must return 503 fail-closed.
	zeroSrv := &channel.SiriServer{}
	req503 := httptest.NewRequest(http.MethodPost, "/v1/ask", strings.NewReader(`{"text":"hi"}`))
	req503.Header.Set("Authorization", "Bearer anything")
	rr503 := httptest.NewRecorder()
	zeroSrv.HandleAsk(rr503, req503)
	if rr503.Code != http.StatusServiceUnavailable {
		t.Fatalf("empty configured token: want 503, got %d", rr503.Code)
	}

	srv, err := channel.NewSiriServer(bus.New(4), config.SiriConfig{
		Enabled:            true,
		ListenAddr:         "127.0.0.1:8787",
		Token:              "secret-siri-token-99",
		SyncTimeoutSeconds: 5,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, hdr := range []string{"", "Basic abc", "Bearer ", "Bearer wrong-token"} {
		req := httptest.NewRequest(http.MethodPost, "/v1/ask", strings.NewReader(`{"text":"hello"}`))
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		rr := httptest.NewRecorder()
		srv.HandleAsk(rr, req)
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("auth header %q: want 401, got %d", hdr, rr.Code)
		}
	}
}

func TestSiriHTTPSyncVoiceModeAndConcurrentIsolation(t *testing.T) {
	msgBus := bus.New(32)
	llm := &siriMockLLM{}
	loop := core.NewAgentLoop(msgBus, core.NewAgentRunner(llm, nil, 4))

	srv, err := channel.NewSiriServer(msgBus, config.SiriConfig{
		Enabled:            true,
		ListenAddr:         "127.0.0.1:8787",
		Token:              "siri-sync-tok",
		SyncTimeoutSeconds: 5,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetSyncTimeout(2 * time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = loop.Run(ctx) }()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case out := <-msgBus.Outbound:
				if out.Channel == "siri" {
					srv.DeliverOutbound(ctx, out)
				}
			}
		}
	}()

	const n = 6
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := fmt.Sprintf(`{"text":"请求编号_%d","session":"siri:u%d","mode":"voice"}`, idx, idx)
			req := httptest.NewRequest(http.MethodPost, "/v1/ask", strings.NewReader(payload))
			req.Header.Set("Authorization", "Bearer siri-sync-tok")
			rr := httptest.NewRecorder()
			srv.HandleAsk(rr, req)
			if rr.Code != http.StatusOK {
				errs <- fmt.Errorf("req %d: status=%d body=%s", idx, rr.Code, rr.Body.String())
				return
			}
			var resp struct {
				OK        bool   `json:"ok"`
				Async     bool   `json:"async"`
				RequestID string `json:"request_id"`
				Lang      string `json:"lang"`
				Reply     string `json:"reply"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
				errs <- err
				return
			}
			want := fmt.Sprintf("echo:请求编号_%d", idx)
			if !resp.OK || resp.Async || resp.RequestID == "" || resp.Reply != want || resp.Lang != "zh" {
				errs <- fmt.Errorf("req %d mismatch: got %+v want reply=%q lang=zh", idx, resp, want)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if !llm.sawVoiceMode.Load() {
		t.Fatal("expected mode='voice' spoken instruction to propagate to LLM turn")
	}

	// English reply should report lang="en" for automatic TTS voice switching in Shortcuts.
	enReq := httptest.NewRequest(http.MethodPost, "/v1/ask", strings.NewReader(`{"text":"turn on the light","session":"siri:en","mode":"voice"}`))
	enReq.Header.Set("Authorization", "Bearer siri-sync-tok")
	enRR := httptest.NewRecorder()
	srv.HandleAsk(enRR, enReq)
	var enResp struct {
		OK   bool   `json:"ok"`
		Lang string `json:"lang"`
	}
	if err := json.Unmarshal(enRR.Body.Bytes(), &enResp); err != nil || !enResp.OK || enResp.Lang != "en" {
		t.Fatalf("expected lang='en' for English reply, got body=%s", enRR.Body.String())
	}
	if srv.PendingCount() != 0 {
		t.Fatalf("expected 0 pending entries, got %d", srv.PendingCount())
	}

	// Verify session key deduplication ("siri:iphone" -> ChatID "iphone", SessionKey "siri:iphone").
	dedupBus := bus.New(2)
	srvDedup, err := channel.NewSiriServer(dedupBus, config.SiriConfig{
		Enabled: true, ListenAddr: "127.0.0.1:8787", Token: "tok-dedup", SyncTimeoutSeconds: 1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	srvDedup.SetSyncTimeout(50 * time.Millisecond)
	reqDedup := httptest.NewRequest(http.MethodPost, "/v1/ask", strings.NewReader(`{"text":"hi","session":"siri:iphone"}`))
	reqDedup.Header.Set("Authorization", "Bearer tok-dedup")
	srvDedup.HandleAsk(httptest.NewRecorder(), reqDedup)
	inMsg := <-dedupBus.Inbound
	if inMsg.SessionKey() != "siri:iphone" {
		t.Fatalf("expected deduplicated session key 'siri:iphone', got %q", inMsg.SessionKey())
	}
}

func TestSiriHTTPTimeoutAsyncFallbackAndQueueFull(t *testing.T) {
	// 1) Queue full -> immediate 503 + zero pending leak.
	fullBus := bus.New(1)
	fullBus.Inbound <- bus.InboundMessage{Channel: "cli", ChatID: "fill", Text: "busy"}
	srvFull, err := channel.NewSiriServer(fullBus, config.SiriConfig{
		Enabled: true, ListenAddr: "127.0.0.1:8787", Token: "tok-full", SyncTimeoutSeconds: 5,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	reqFull := httptest.NewRequest(http.MethodPost, "/v1/ask", strings.NewReader(`{"text":"hello"}`))
	reqFull.Header.Set("Authorization", "Bearer tok-full")
	rrFull := httptest.NewRecorder()
	srvFull.HandleAsk(rrFull, reqFull)
	if rrFull.Code != http.StatusServiceUnavailable {
		t.Fatalf("full queue: want 503, got %d", rrFull.Code)
	}
	if time.Since(start) > 150*time.Millisecond {
		t.Fatalf("full queue blocked for %v", time.Since(start))
	}
	if srvFull.PendingCount() != 0 {
		t.Fatalf("pending leaked on 503: count=%d", srvFull.PendingCount())
	}

	// 2) Slow task exceeds short sync timeout -> 200 + async:true; background finishes -> AsyncFallbackFunc called once.
	msgBus := bus.New(8)
	slowLLM := &siriMockLLM{delay: 220 * time.Millisecond}
	loop := core.NewAgentLoop(msgBus, core.NewAgentRunner(slowLLM, nil, 4))

	fallbackCh := make(chan bus.OutboundMessage, 4)
	var fallbackCount atomic.Int32
	srvSlow, err := channel.NewSiriServer(msgBus, config.SiriConfig{
		Enabled: true, ListenAddr: "127.0.0.1:8787", Token: "tok-slow", SyncTimeoutSeconds: 5,
	}, func(_ context.Context, out bus.OutboundMessage) {
		fallbackCount.Add(1)
		fallbackCh <- out
	})
	if err != nil {
		t.Fatal(err)
	}
	srvSlow.SetSyncTimeout(90 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = loop.Run(ctx) }()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case out := <-msgBus.Outbound:
				if out.Channel == "siri" {
					srvSlow.DeliverOutbound(ctx, out)
				}
			}
		}
	}()

	req := httptest.NewRequest(http.MethodPost, "/v1/ask", strings.NewReader(`{"text":"slow job","session":"siri:iphone","mode":"voice"}`))
	req.Header.Set("Authorization", "Bearer tok-slow")
	rr := httptest.NewRecorder()
	srvSlow.HandleAsk(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("timeout response: want 200, got %d", rr.Code)
	}
	var resp struct {
		OK        bool   `json:"ok"`
		Async     bool   `json:"async"`
		RequestID string `json:"request_id"`
		Reply     string `json:"reply"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || !resp.OK || !resp.Async || resp.RequestID == "" {
		t.Fatalf("unexpected async response: %s", rr.Body.String())
	}
	if srvSlow.PendingCount() != 0 {
		t.Fatalf("pending entry not removed after timeout: count=%d", srvSlow.PendingCount())
	}

	select {
	case out := <-fallbackCh:
		if out.Text != "echo:slow job" || out.Metadata["request_id"] != resp.RequestID {
			t.Fatalf("unexpected fallback message: %+v", out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("AsyncFallbackFunc was not called when slow background task completed")
	}
	time.Sleep(50 * time.Millisecond)
	if fallbackCount.Load() != 1 {
		t.Fatalf("expected AsyncFallbackFunc called exactly once, got %d", fallbackCount.Load())
	}
}

func TestSiriNativeTLSEndToEnd(t *testing.T) {
	now := time.Now()
	caPEM, certPath, keyPath := generateTestCerts(t, t.TempDir(), now.Add(-time.Hour), now.Add(90*24*time.Hour))

	msgBus := bus.New(8)
	llm := &siriMockLLM{}
	loop := core.NewAgentLoop(msgBus, core.NewAgentRunner(llm, nil, 4))

	srv, err := channel.NewSiriServer(msgBus, config.SiriConfig{
		Enabled:            true,
		ListenAddr:         "127.0.0.1:0",
		Token:              "tls-siri-secret",
		TLSCert:            certPath,
		TLSKey:             keyPath,
		CertWarnDays:       30,
		SyncTimeoutSeconds: 5,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = loop.Run(ctx) }()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case out := <-msgBus.Outbound:
				if out.Channel == "siri" {
					srv.DeliverOutbound(ctx, out)
				}
			}
		}
	}()
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.RunWithListener(ctx, ln) }()

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		t.Fatal("failed to append test CA")
	}
	httpClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
	}

	req, err := http.NewRequest(http.MethodPost, "https://"+ln.Addr().String()+"/v1/ask", strings.NewReader(`{"text":"tls ping","mode":"text"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tls-siri-secret")
	req.Header.Set("Content-Type", "application/json")

	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("HTTPS request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS status: want 200, got %d", resp.StatusCode)
	}
	if resp.TLS == nil || resp.TLS.Version < tls.VersionTLS12 {
		t.Fatalf("expected TLS >= 1.2, got %+v", resp.TLS)
	}
	var body struct {
		OK    bool   `json:"ok"`
		Async bool   `json:"async"`
		Reply string `json:"reply"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || !body.OK || body.Async || body.Reply != "echo:tls ping" {
		t.Fatalf("unexpected TLS response body: %+v err=%v", body, err)
	}

	cancel()
	if err := <-srvDone; err != nil {
		t.Fatalf("TLS server exit error: %v", err)
	}
}

func TestCheckCertExpiryAndIdempotentTodo(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 1) 60 days left -> no warning, 0 todos.
	_, cert60, _ := generateTestCerts(t, t.TempDir(), now.Add(-24*time.Hour), now.Add(60*24*time.Hour))
	st60, ins60, err := channel.CheckAndRecordCertExpiry(cert60, now, 30, db)
	if err != nil || st60.NeedsWarn || ins60 {
		t.Fatalf("60-day cert should not warn: st=%+v ins=%v err=%v", st60, ins60, err)
	}

	// 2) 20 days left -> inserts 1 todo; second check is idempotent (still 1 todo).
	_, cert20, _ := generateTestCerts(t, t.TempDir(), now.Add(-24*time.Hour), now.Add(20*24*time.Hour))
	st20, ins20a, err := channel.CheckAndRecordCertExpiry(cert20, now, 30, db)
	if err != nil || !st20.NeedsWarn || st20.Expired || !ins20a || !strings.Contains(st20.TodoText, "[TLS提醒]") {
		t.Fatalf("20-day cert first check failed: st=%+v ins=%v err=%v", st20, ins20a, err)
	}
	_, ins20b, err := channel.CheckAndRecordCertExpiry(cert20, now, 30, db)
	if err != nil || ins20b {
		t.Fatalf("20-day cert second check must be idempotent: ins=%v err=%v", ins20b, err)
	}

	// 3) Already expired cert -> inserts urgent reminder; second check is idempotent.
	_, certExp, _ := generateTestCerts(t, t.TempDir(), now.Add(-10*24*time.Hour), now.Add(-3*24*time.Hour))
	stExp, insExp1, err := channel.CheckAndRecordCertExpiry(certExp, now, 30, db)
	if err != nil || !stExp.Expired || !stExp.NeedsWarn || !insExp1 || !strings.Contains(stExp.TodoText, "已于") {
		t.Fatalf("expired cert first check failed: st=%+v ins=%v err=%v", stExp, insExp1, err)
	}
	_, insExp2, err := channel.CheckAndRecordCertExpiry(certExp, now, 30, db)
	if err != nil || insExp2 {
		t.Fatalf("expired cert second check must be idempotent: ins=%v err=%v", insExp2, err)
	}

	todos, err := db.ListTodos(false)
	if err != nil || len(todos) != 2 {
		t.Fatalf("expected exactly 2 distinct cert todos (1 expiring + 1 expired), got %d: %+v", len(todos), todos)
	}

	// 4) Missing / corrupt cert returns clear error without panic.
	if _, err := channel.CheckCertExpiry(filepath.Join(t.TempDir(), "missing.pem"), now, 30); err == nil {
		t.Fatal("expected error for missing cert file")
	}
	corrupt := filepath.Join(t.TempDir(), "corrupt.pem")
	_ = os.WriteFile(corrupt, []byte("not a pem cert"), 0o644)
	if _, err := channel.CheckCertExpiry(corrupt, now, 30); err == nil {
		t.Fatal("expected error for corrupt cert file")
	}
}
