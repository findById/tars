package channel

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
)

const maxBridgeBodyBytes = 64 << 10

type BridgeStates struct {
	Muted bool `json:"muted"`
}

type bridgeActionSpec struct {
	command   string
	momentary bool
}

// Static semantic action allowlist: arbitrary text or slash commands are never accepted.
var bridgeActionAllowlist = map[string]bridgeActionSpec{
	"briefing":  {command: "/briefing", momentary: true},
	"ocr_inbox": {command: "/ocr inbox", momentary: true},
	"mute_on":   {command: "/tts mute on", momentary: false},
	"mute_off":  {command: "/tts mute off", momentary: false},
}

// BridgeHTTPChannel is a protocol-agnostic, loopback-only local HTTP ingress and
// reverse state broadcaster for external smart-home adapter workers.
type BridgeHTTPChannel struct {
	bus            *bus.MessageBus
	cfg            config.BridgeConfig
	allowedSources map[string]struct{}
	getStates      func() BridgeStates
	syncClient     *http.Client
	logWarn        func(string)

	mu        sync.Mutex
	lastRun   map[string]time.Time
	updatedAt time.Time
}

func NewBridgeHTTP(b *bus.MessageBus, cfg config.BridgeConfig, getStates func() BridgeStates) (*BridgeHTTPChannel, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, errors.New("bridge is disabled")
	}
	allowed := make(map[string]struct{}, len(cfg.AllowedSources))
	for _, src := range cfg.AllowedSources {
		s := strings.TrimSpace(src)
		if s != "" {
			allowed[s] = struct{}{}
		}
	}
	timeout := time.Duration(cfg.SyncTimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	return &BridgeHTTPChannel{
		bus:            b,
		cfg:            cfg,
		allowedSources: allowed,
		getStates:      getStates,
		syncClient:     &http.Client{Timeout: timeout},
		logWarn: func(msg string) {
			fmt.Fprintf(os.Stderr, "[warn] %s\n", msg)
		},
		lastRun:   make(map[string]time.Time),
		updatedAt: time.Now().UTC(),
	}, nil
}

func (b *BridgeHTTPChannel) Name() string { return "bridge" }

func (b *BridgeHTTPChannel) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/bridge/trigger", b.handleTrigger)
	mux.HandleFunc("/internal/bridge/state", b.handleState)
	return mux
}

func (b *BridgeHTTPChannel) Start(ctx context.Context) error {
	if err := b.cfg.Validate(); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", b.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("bridge listen %s: %w", b.cfg.ListenAddr, err)
	}
	srv := &http.Server{
		Handler:           b.Handler(),
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

// SyncStates asynchronously broadcasts state updates to all configured loopback targets,
// skipping any target whose name matches origin to prevent feedback loops.
func (b *BridgeHTTPChannel) SyncStates(origin string, states BridgeStates) {
	now := time.Now().UTC()
	b.mu.Lock()
	b.updatedAt = now
	b.mu.Unlock()

	token := strings.TrimSpace(b.cfg.Token)
	if token == "" || len(b.cfg.SyncTargets) == 0 {
		return
	}

	payload, err := json.Marshal(struct {
		Origin    string       `json:"origin"`
		States    BridgeStates `json:"states"`
		UpdatedAt string       `json:"updated_at"`
	}{
		Origin:    origin,
		States:    states,
		UpdatedAt: now.Format(time.RFC3339),
	})
	if err != nil {
		return
	}

	timeout := time.Duration(b.cfg.SyncTimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}

	for _, target := range b.cfg.SyncTargets {
		if origin != "" && strings.EqualFold(origin, target.Name) {
			continue
		}
		t := target
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.URL, bytes.NewReader(payload))
			if err != nil {
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := b.syncClient.Do(req)
			if err != nil {
				if b.logWarn != nil {
					b.logWarn(fmt.Sprintf("bridge sync to %s failed: %s", t.Name, config.Redact(err.Error(), token)))
				}
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if b.logWarn != nil {
					b.logWarn(fmt.Sprintf("bridge sync to %s returned http %d", t.Name, resp.StatusCode))
				}
			}
		}()
	}
}

func (b *BridgeHTTPChannel) currentStates() BridgeStates {
	if b.getStates != nil {
		return b.getStates()
	}
	return BridgeStates{}
}

func (b *BridgeHTTPChannel) authorize(r *http.Request) bool {
	expected := strings.TrimSpace(b.cfg.Token)
	if expected == "" {
		return false
	}
	auth := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(auth, prefix) {
		return false
	}
	got := strings.TrimPrefix(auth, prefix)
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

func (b *BridgeHTTPChannel) handleTrigger(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeBridgeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if !b.cfg.Enabled || strings.TrimSpace(b.cfg.Token) == "" {
		writeBridgeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "bridge disabled"})
		return
	}
	if !b.authorize(r) {
		writeBridgeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBridgeBodyBytes)
	var body struct {
		Source  string `json:"source"`
		Action  string `json:"action"`
		EventID string `json:"event_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json"})
		return
	}
	src := strings.TrimSpace(body.Source)
	act := strings.TrimSpace(body.Action)
	if src == "" || act == "" {
		writeBridgeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "source and action are required"})
		return
	}
	if _, ok := b.allowedSources[src]; !ok {
		writeBridgeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "source forbidden"})
		return
	}
	spec, ok := bridgeActionAllowlist[act]
	if !ok {
		writeBridgeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "action forbidden"})
		return
	}

	cooldown := time.Duration(b.cfg.CooldownSeconds) * time.Second
	var prevRun time.Time
	var hadPrev bool
	if spec.momentary && cooldown > 0 {
		now := time.Now()
		b.mu.Lock()
		prevRun, hadPrev = b.lastRun[act]
		if hadPrev && now.Sub(prevRun) < cooldown {
			b.mu.Unlock()
			writeBridgeJSON(w, http.StatusOK, map[string]any{
				"ok":        true,
				"accepted":  false,
				"throttled": true,
				"states":    b.currentStates(),
			})
			return
		}
		// Reserve cooldown atomically before non-blocking enqueue to prevent concurrent double-triggers.
		b.lastRun[act] = now
		b.mu.Unlock()
	}

	msg := bus.InboundMessage{
		Channel:   "bridge",
		SenderID:  "bridge:" + src,
		ChatID:    "bridge:default",
		Text:      spec.command,
		CreatedAt: time.Now(),
		Metadata: map[string]string{
			"source":   src,
			"action":   act,
			"event_id": strings.TrimSpace(body.EventID),
		},
	}

	select {
	case b.bus.Inbound <- msg:
		writeBridgeJSON(w, http.StatusAccepted, map[string]any{
			"ok":        true,
			"accepted":  true,
			"throttled": false,
			"states":    b.currentStates(),
		})
	default:
		if spec.momentary && cooldown > 0 {
			b.mu.Lock()
			if hadPrev {
				b.lastRun[act] = prevRun
			} else {
				delete(b.lastRun, act)
			}
			b.mu.Unlock()
		}
		if b.logWarn != nil {
			b.logWarn(fmt.Sprintf("bridge inbound queue full: dropped source=%s action=%s event_id=%s", src, act, body.EventID))
		}
		writeBridgeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ok":       false,
			"accepted": false,
			"error":    "inbound queue full",
		})
	}
}

func (b *BridgeHTTPChannel) handleState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeBridgeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if !b.cfg.Enabled || strings.TrimSpace(b.cfg.Token) == "" {
		writeBridgeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "bridge disabled"})
		return
	}
	if !b.authorize(r) {
		writeBridgeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
		return
	}
	b.mu.Lock()
	ts := b.updatedAt
	b.mu.Unlock()
	writeBridgeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"states":     b.currentStates(),
		"updated_at": ts.UTC().Format(time.RFC3339),
	})
}

func writeBridgeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
