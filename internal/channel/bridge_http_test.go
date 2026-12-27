package channel_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tars/internal/bus"
	"tars/internal/channel"
	"tars/internal/config"
)

func TestBridgeConfigValidationAndAntiSSRF(t *testing.T) {
	msgBus := bus.New(4)

	// Empty token rejected (fail-closed).
	if _, err := channel.NewBridgeHTTP(msgBus, config.BridgeConfig{
		Enabled: true, ListenAddr: "127.0.0.1:8788", SyncTimeoutMs: 1500,
	}, nil); err == nil {
		t.Fatal("expected error for empty bridge token")
	}

	// Non-loopback listen_addr rejected.
	for _, badListen := range []string{"0.0.0.0:8788", ":8788", "192.168.xx.xx:8788", "[::]:8788"} {
		if _, err := channel.NewBridgeHTTP(msgBus, config.BridgeConfig{
			Enabled: true, ListenAddr: badListen, Token: "tok-1234", SyncTimeoutMs: 1500,
		}, nil); err == nil {
			t.Fatalf("expected non-loopback listen_addr %q to be rejected", badListen)
		}
	}

	// Non-loopback or non-http sync_targets rejected (anti-SSRF).
	for _, badTarget := range []string{
		"http://192.168.xx.xx:8789/state",
		"http://169.254.xx.xx/latest/meta-data",
		"https://127.0.0.1:8789/state",
		"file:///etc/passwd",
	} {
		if _, err := channel.NewBridgeHTTP(msgBus, config.BridgeConfig{
			Enabled: true, ListenAddr: "127.0.0.1:8788", Token: "tok-1234", SyncTimeoutMs: 1500,
			SyncTargets: []config.BridgeSyncTarget{{Name: "edge", URL: badTarget}},
		}, nil); err == nil {
			t.Fatalf("expected SSRF/non-loopback sync_target %q to be rejected", badTarget)
		}
	}
}

func TestBridgeHTTPTriggerAuthAllowlistCooldownQueueAndState(t *testing.T) {
	msgBus := bus.New(1)
	muted := false
	br, err := channel.NewBridgeHTTP(msgBus, config.BridgeConfig{
		Enabled:         true,
		ListenAddr:      "127.0.0.1:8788",
		Token:           "bridge-secret-xyz",
		AllowedSources:  []string{"adapter_a", "adapter_b"},
		CooldownSeconds: 5,
		SyncTimeoutMs:   1500,
	}, func() channel.BridgeStates { return channel.BridgeStates{Muted: muted} })
	if err != nil {
		t.Fatalf("new bridge http: %v", err)
	}
	handler := br.Handler()

	post := func(token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/internal/bridge/trigger", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// 401 on missing / wrong token.
	if rr := post("", `{"source":"adapter_a","action":"briefing"}`); rr.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: want 401, got %d", rr.Code)
	}
	if rr := post("wrong-tok", `{"source":"adapter_a","action":"briefing"}`); rr.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: want 401, got %d", rr.Code)
	}

	// 400 on malformed JSON or missing required fields.
	if rr := post("bridge-secret-xyz", `{bad`); rr.Code != http.StatusBadRequest {
		t.Fatalf("bad json: want 400, got %d", rr.Code)
	}
	if rr := post("bridge-secret-xyz", `{"source":"adapter_a"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("missing action: want 400, got %d", rr.Code)
	}

	// 403 on unknown source or unknown action (prompt injection blocked).
	if rr := post("bridge-secret-xyz", `{"source":"untrusted","action":"briefing"}`); rr.Code != http.StatusForbidden {
		t.Fatalf("unknown source: want 403, got %d", rr.Code)
	}
	for _, badAct := range []string{"/briefing", "free_prompt", "exec_shell", "status"} {
		if rr := post("bridge-secret-xyz", `{"source":"adapter_a","action":"`+badAct+`"}`); rr.Code != http.StatusForbidden {
			t.Fatalf("unknown action %q: want 403, got %d", badAct, rr.Code)
		}
	}

	// 202 Accepted on valid momentary action.
	rr := post("bridge-secret-xyz", `{"source":"adapter_a","action":"briefing","event_id":"evt_001"}`)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("valid briefing: want 202, got %d body=%s", rr.Code, rr.Body.String())
	}
	var resp1 struct {
		OK        bool                 `json:"ok"`
		Accepted  bool                 `json:"accepted"`
		Throttled bool                 `json:"throttled"`
		States    channel.BridgeStates `json:"states"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp1); err != nil || !resp1.OK || !resp1.Accepted || resp1.Throttled {
		t.Fatalf("unexpected 202 payload: %s", rr.Body.String())
	}

	// Immediate duplicate within cooldown -> 200 OK + throttled:true (not enqueued).
	rrDup := post("bridge-secret-xyz", `{"source":"adapter_a","action":"briefing","event_id":"evt_002"}`)
	if rrDup.Code != http.StatusOK {
		t.Fatalf("cooldown duplicate: want 200, got %d body=%s", rrDup.Code, rrDup.Body.String())
	}
	var respDup struct {
		OK        bool `json:"ok"`
		Accepted  bool `json:"accepted"`
		Throttled bool `json:"throttled"`
	}
	if err := json.Unmarshal(rrDup.Body.Bytes(), &respDup); err != nil || !respDup.OK || respDup.Accepted || !respDup.Throttled {
		t.Fatalf("unexpected cooldown payload: %s", rrDup.Body.String())
	}

	// Inbound queue is full (cap=1): different non-throttled action must return 503 immediately without blocking.
	start := time.Now()
	rrFull := post("bridge-secret-xyz", `{"source":"adapter_a","action":"mute_on"}`)
	if rrFull.Code != http.StatusServiceUnavailable {
		t.Fatalf("full queue: want 503, got %d", rrFull.Code)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("full queue response blocked for %v", time.Since(start))
	}

	// Verify queued message fields.
	got := <-msgBus.Inbound
	if got.Channel != "bridge" || got.SenderID != "bridge:adapter_a" || got.ChatID != "bridge:default" || got.Text != "/briefing" {
		t.Fatalf("unexpected bus message: %+v", got)
	}

	// GET /internal/bridge/state requires token and returns states + updated_at.
	muted = true
	reqUnauth := httptest.NewRequest(http.MethodGet, "/internal/bridge/state", nil)
	rrUnauth := httptest.NewRecorder()
	handler.ServeHTTP(rrUnauth, reqUnauth)
	if rrUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("state unauth: want 401, got %d", rrUnauth.Code)
	}

	reqState := httptest.NewRequest(http.MethodGet, "/internal/bridge/state", nil)
	reqState.Header.Set("Authorization", "Bearer bridge-secret-xyz")
	rrState := httptest.NewRecorder()
	handler.ServeHTTP(rrState, reqState)
	if rrState.Code != http.StatusOK {
		t.Fatalf("state auth: want 200, got %d", rrState.Code)
	}
	var st struct {
		OK        bool                 `json:"ok"`
		States    channel.BridgeStates `json:"states"`
		UpdatedAt string               `json:"updated_at"`
	}
	if err := json.Unmarshal(rrState.Body.Bytes(), &st); err != nil || !st.OK || !st.States.Muted || st.UpdatedAt == "" {
		t.Fatalf("unexpected state response: %s", rrState.Body.String())
	}
}

func TestBridgeSyncStatesSkipsOriginAndTimesOutSlowTargetWithoutBlocking(t *testing.T) {
	var hitsA atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srvA.Close()

	gotB := make(chan struct {
		Origin string               `json:"origin"`
		States channel.BridgeStates `json:"states"`
	}, 2)
	var authB atomic.Value
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authB.Store(r.Header.Get("Authorization"))
		var p struct {
			Origin string               `json:"origin"`
			States channel.BridgeStates `json:"states"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		gotB <- p
		w.WriteHeader(http.StatusOK)
	}))
	defer srvB.Close()

	blockSlow := make(chan struct{})
	srvSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-blockSlow:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		close(blockSlow)
		srvSlow.Close()
	}()

	br, err := channel.NewBridgeHTTP(bus.New(4), config.BridgeConfig{
		Enabled:        true,
		ListenAddr:     "127.0.0.1:8788",
		Token:          "sync-tok-555",
		AllowedSources: []string{"adapter_a", "adapter_b"},
		SyncTimeoutMs:  300,
		SyncTargets: []config.BridgeSyncTarget{
			{Name: "adapter_a", URL: srvA.URL + "/state"},
			{Name: "adapter_b", URL: srvB.URL + "/state"},
			{Name: "slow_adapter", URL: srvSlow.URL + "/state"},
		},
	}, nil)
	if err != nil {
		t.Fatalf("new bridge http: %v", err)
	}

	// Origin is "adapter_a": adapter_a must be skipped, adapter_b must receive push, slow_adapter must not block.
	start := time.Now()
	br.SyncStates("adapter_a", channel.BridgeStates{Muted: true})
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("SyncStates blocked caller for %v", elapsed)
	}

	select {
	case p := <-gotB:
		if p.Origin != "adapter_a" || !p.States.Muted {
			t.Fatalf("unexpected sync payload on adapter_b: %+v", p)
		}
		if authB.Load() != "Bearer sync-tok-555" {
			t.Fatalf("unexpected auth header: %v", authB.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("adapter_b did not receive sync push")
	}

	// Wait briefly to confirm adapter_a was skipped and slow_adapter timed out cleanly.
	time.Sleep(350 * time.Millisecond)
	if hitsA.Load() != 0 {
		t.Fatalf("expected origin target adapter_a to be skipped, got %d hits", hitsA.Load())
	}
}
