package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type LLMConfig struct {
	BaseURL       string  `json:"base_url"`
	APIKey        string  `json:"api_key"`
	Model         string  `json:"model"`
	Temperature   float64 `json:"temperature"`
	MaxIterations int     `json:"max_iterations"`
	TimeoutSec    int     `json:"timeout_sec"`
}

type MCPServerConfig struct {
	Name            string            `json:"name"`
	Transport       string            `json:"transport"` // "stdio" or "http"
	Command         string            `json:"command,omitempty"`
	Args            []string          `json:"args,omitempty"`
	WorkDir         string            `json:"work_dir,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	EnvAllowlist    []string          `json:"env_allowlist,omitempty"`
	URL             string            `json:"url,omitempty"`
	OnDemand        bool              `json:"on_demand,omitempty"`
	RequiresConfirm bool              `json:"requires_confirm,omitempty"`
}

type CronJobConfig struct {
	Name         string `json:"name"`
	EverySeconds int    `json:"every_seconds"`
	SessionKey   string `json:"session_key"`
	Prompt       string `json:"prompt"`
}

type VoiceConfig struct {
	Enabled bool     `json:"enabled"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
}

type BridgeSyncTarget struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// BridgeConfig is strictly protocol-agnostic; protocol-specific worker configs under
// `bridge.workers` are intentionally ignored by the Go core.
type BridgeConfig struct {
	Enabled         bool               `json:"enabled"`
	ListenAddr      string             `json:"listen_addr"`
	Token           string             `json:"token"`
	AllowedSources  []string           `json:"allowed_sources"`
	CooldownSeconds int                `json:"cooldown_seconds"`
	SyncTimeoutMs   int                `json:"sync_timeout_ms"`
	SyncTargets     []BridgeSyncTarget `json:"sync_targets"`
}

// Validate enforces fail-closed authentication and loopback-only addresses (anti-SSRF).
func (b BridgeConfig) Validate() error {
	if !b.Enabled {
		return nil
	}
	if strings.TrimSpace(b.Token) == "" {
		return errors.New("bridge.token must not be empty when bridge.enabled is true")
	}
	if err := ValidateLoopbackHostPort(b.ListenAddr, "bridge.listen_addr"); err != nil {
		return err
	}
	if b.CooldownSeconds < 0 {
		return fmt.Errorf("bridge.cooldown_seconds must be >= 0, got %d", b.CooldownSeconds)
	}
	if b.SyncTimeoutMs <= 0 {
		return fmt.Errorf("bridge.sync_timeout_ms must be > 0, got %d", b.SyncTimeoutMs)
	}
	for i, t := range b.SyncTargets {
		if strings.TrimSpace(t.Name) == "" {
			return fmt.Errorf("bridge.sync_targets[%d].name must not be empty", i)
		}
		if err := ValidateLoopbackHTTPURL(t.URL, fmt.Sprintf("bridge.sync_targets[%d].url", i)); err != nil {
			return err
		}
	}
	return nil
}

func ValidateLoopbackHostPort(addr, label string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || port == "" {
		return fmt.Errorf("invalid %s %q: expected loopback host:port", label, addr)
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("%s %q must bind loopback (127.0.0.1/::1/localhost)", label, addr)
	}
	return nil
}

func ValidateLoopbackHTTPURL(rawURL, label string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("invalid %s: %w", label, err)
	}
	if u.Scheme != "http" {
		return fmt.Errorf("%s %q must use http:// loopback URL", label, rawURL)
	}
	if !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("%s %q must target loopback host (127.0.0.1/::1/localhost)", label, rawURL)
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

var cgnatNet = func() *net.IPNet {
	_, n, _ := net.ParseCIDR("100.64.0.0/10")
	return n
}()

func isAllowedPrivateOrLoopbackIP(ip net.IP) bool {
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || (cgnatNet != nil && cgnatNet.Contains(ip)))
}

type SiriConfig struct {
	Enabled            bool   `json:"enabled"`
	ListenAddr         string `json:"listen_addr"`
	Token              string `json:"token"`
	TLSCert            string `json:"tls_cert"`
	TLSKey             string `json:"tls_key"`
	AllowInsecureHTTP  bool   `json:"allow_insecure_http"`
	CertWarnDays       int    `json:"cert_warn_days"`
	SyncTimeoutSeconds int    `json:"sync_timeout_seconds"`
}

// Validate enforces explicit private/CGNAT/loopback IP binding, fail-closed token,
// and TLS-by-default on non-loopback interfaces.
func (s SiriConfig) Validate() error {
	if !s.Enabled {
		return nil
	}
	if strings.TrimSpace(s.Token) == "" {
		return errors.New("siri.token (or TARS_SIRI_TOKEN) must not be empty when siri.enabled is true")
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(s.ListenAddr))
	if err != nil || port == "" {
		return fmt.Errorf("invalid siri.listen_addr %q: expected explicit ip:port", s.ListenAddr)
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "*" {
		return fmt.Errorf("siri.listen_addr %q must specify an explicit IP, wildcards are forbidden", s.ListenAddr)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("siri.listen_addr %q must use an explicit IP address", s.ListenAddr)
	}
	if !ip.IsLoopback() && !ip.IsPrivate() && (cgnatNet == nil || !cgnatNet.Contains(ip)) {
		return fmt.Errorf("siri.listen_addr %q must be loopback, private LAN, or WireGuard/CGNAT (100.64.0.0/10)", s.ListenAddr)
	}

	hasCert := strings.TrimSpace(s.TLSCert) != ""
	hasKey := strings.TrimSpace(s.TLSKey) != ""
	if hasCert != hasKey {
		return errors.New("siri.tls_cert and siri.tls_key must either both be set or both be empty")
	}
	if !ip.IsLoopback() && !hasCert && !s.AllowInsecureHTTP {
		return fmt.Errorf("siri.listen_addr %q is non-loopback without TLS; configure tls_cert/tls_key or explicitly set allow_insecure_http=true", s.ListenAddr)
	}
	if s.CertWarnDays < 0 {
		return fmt.Errorf("siri.cert_warn_days must be >= 0, got %d", s.CertWarnDays)
	}
	if s.SyncTimeoutSeconds <= 0 {
		return fmt.Errorf("siri.sync_timeout_seconds must be > 0, got %d", s.SyncTimeoutSeconds)
	}
	return nil
}

type WebConfig struct {
	Enabled       bool   `json:"enabled"`
	ListenAddr    string `json:"listen_addr"`
	Token         string `json:"token"`
	TLSCert       string `json:"tls_cert"`
	TLSKey        string `json:"tls_key"`
	CertWarnDays  int    `json:"cert_warn_days"`
	WatchInboxSec int    `json:"watch_inbox_sec"`
}

// Validate enforces explicit private/loopback binding, paired TLS cert/key, and fail-closed token auth for non-loopback Web UI.
func (w WebConfig) Validate() error {
	if !w.Enabled {
		return nil
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(w.ListenAddr))
	if err != nil || port == "" || strings.TrimSpace(host) == "" {
		return fmt.Errorf("invalid web.listen_addr %q: expected explicit ip:port", w.ListenAddr)
	}
	if host == "0.0.0.0" || host == "::" || host == "*" {
		return fmt.Errorf("web.listen_addr %q must not bind wildcard address", w.ListenAddr)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		if strings.EqualFold(host, "localhost") {
			ip = net.ParseIP("127.0.0.1")
		} else {
			return fmt.Errorf("web.listen_addr %q must use a static IP or localhost", w.ListenAddr)
		}
	}
	if !isAllowedPrivateOrLoopbackIP(ip) {
		return fmt.Errorf("web.listen_addr %q must bind loopback or private LAN/WG IP", w.ListenAddr)
	}
	if !ip.IsLoopback() && strings.TrimSpace(w.Token) == "" {
		return errors.New("web.token (or TARS_WEB_TOKEN) is required when web.listen_addr is non-loopback")
	}
	hasCert := strings.TrimSpace(w.TLSCert) != ""
	hasKey := strings.TrimSpace(w.TLSKey) != ""
	if hasCert != hasKey {
		return errors.New("web.tls_cert and web.tls_key must either both be set or both be empty")
	}
	if w.CertWarnDays < 0 {
		return fmt.Errorf("web.cert_warn_days must be >= 0, got %d", w.CertWarnDays)
	}
	return nil
}

type Config struct {
	LLM           LLMConfig         `json:"llm"`
	Workspace     string            `json:"workspace"`
	DBPath        string            `json:"db_path"`
	SessionWindow int               `json:"session_window"`
	AutoSpeak     bool              `json:"auto_speak"`
	DefaultSkill  string            `json:"default_skill,omitempty"`
	Voice         VoiceConfig       `json:"voice"`
	Bridge        BridgeConfig      `json:"bridge"`
	Siri          SiriConfig        `json:"siri"`
	Web           WebConfig         `json:"web"`
	WakeWords     []string          `json:"wake_words"`
	KWSThreshold  float64           `json:"kws_threshold"`
	AllowFrom     []string          `json:"allow_from"`
	MCPServers    []MCPServerConfig `json:"mcp_servers"`
	Cron          []CronJobConfig   `json:"cron"`
}

func Default() Config {
	return Config{
		LLM: LLMConfig{
			BaseURL: "http://127.0.0.1:8080/v1", Model: "local-model",
			Temperature: 0.2, MaxIterations: 8, TimeoutSec: 60,
		},
		Workspace: "~/.tars/workspace", DBPath: "~/.tars/tars.db",
		SessionWindow: 20, WakeWords: []string{"hey tars", "塔斯"}, KWSThreshold: 0.5, AllowFrom: []string{},
		Bridge: BridgeConfig{
			Enabled:         false,
			ListenAddr:      "127.0.0.1:8788",
			CooldownSeconds: 5,
			SyncTimeoutMs:   1500,
		},
		Siri: SiriConfig{
			Enabled:            false,
			ListenAddr:         "127.0.0.1:8787",
			CertWarnDays:       30,
			SyncTimeoutSeconds: 30,
		},
		Web: WebConfig{
			Enabled:       false,
			ListenAddr:    "127.0.0.1:8790",
			WatchInboxSec: 3,
		},
	}
}

func DefaultConfigPath() string {
	if p := os.Getenv("TARS_CONFIG"); p != "" {
		return ExpandHome(p)
	}
	return ExpandHome("~/.tars/config.json")
}

func ExpandHome(p string) string {
	if p == "" || p[0] != '~' {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}

func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		path = DefaultConfigPath()
	} else {
		path = ExpandHome(path)
	}
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cfg, err
	}
	if err == nil && len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return cfg, err
		}
	}
	if v := os.Getenv("TARS_LLM_BASE_URL"); v != "" {
		cfg.LLM.BaseURL = v
	} else if v := os.Getenv("ANTHROPIC_BASE_URL"); v != "" && cfg.LLM.BaseURL == "http://127.0.0.1:8080/v1" {
		cfg.LLM.BaseURL = normalizeOpenAIBaseURL(v)
	}
	if v := os.Getenv("TARS_LLM_API_KEY"); v != "" {
		cfg.LLM.APIKey = v
	} else if v := os.Getenv("OPENAI_API_KEY"); v != "" && cfg.LLM.APIKey == "" {
		cfg.LLM.APIKey = v
	} else if v := os.Getenv("ANTHROPIC_AUTH_TOKEN"); v != "" && cfg.LLM.APIKey == "" {
		cfg.LLM.APIKey = v
	}
	if v := os.Getenv("TARS_LLM_MODEL"); v != "" {
		cfg.LLM.Model = v
	}
	if v := os.Getenv("TARS_WORKSPACE"); v != "" {
		cfg.Workspace = v
	}
	if v := os.Getenv("TARS_DB_PATH"); v != "" {
		cfg.DBPath = v
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("TARS_AUTO_SPEAK"))); v == "1" || v == "true" || v == "on" {
		cfg.AutoSpeak = true
	} else if v == "0" || v == "false" || v == "off" {
		cfg.AutoSpeak = false
	}
	if v := os.Getenv("TARS_BRIDGE_TOKEN"); v != "" {
		cfg.Bridge.Token = v
	}
	if v := os.Getenv("TARS_SIRI_TOKEN"); v != "" {
		cfg.Siri.Token = v
	}
	if v := os.Getenv("TARS_WEB_TOKEN"); v != "" {
		cfg.Web.Token = v
	}
	if strings.TrimSpace(cfg.Web.ListenAddr) == "" {
		cfg.Web.ListenAddr = "127.0.0.1:8790"
	}
	if cfg.Web.WatchInboxSec == 0 {
		cfg.Web.WatchInboxSec = 3
	}
	if cfg.Web.CertWarnDays == 0 {
		cfg.Web.CertWarnDays = 30
	}
	cfg.Web.TLSCert = ExpandHome(strings.TrimSpace(cfg.Web.TLSCert))
	cfg.Web.TLSKey = ExpandHome(strings.TrimSpace(cfg.Web.TLSKey))
	if cfg.Siri.CertWarnDays == 0 {
		cfg.Siri.CertWarnDays = 30
	}
	if cfg.Siri.SyncTimeoutSeconds <= 0 {
		cfg.Siri.SyncTimeoutSeconds = 30
	}
	cfg.Siri.TLSCert = ExpandHome(strings.TrimSpace(cfg.Siri.TLSCert))
	cfg.Siri.TLSKey = ExpandHome(strings.TrimSpace(cfg.Siri.TLSKey))
	if cfg.Bridge.ListenAddr == "" {
		cfg.Bridge.ListenAddr = "127.0.0.1:8788"
	}
	if cfg.Bridge.CooldownSeconds == 0 {
		cfg.Bridge.CooldownSeconds = 5
	}
	if cfg.Bridge.SyncTimeoutMs <= 0 {
		cfg.Bridge.SyncTimeoutMs = 1500
	}
	if cfg.LLM.BaseURL == "" {
		cfg.LLM.BaseURL = "http://127.0.0.1:8080/v1"
	}
	if cfg.LLM.MaxIterations <= 0 {
		cfg.LLM.MaxIterations = 8
	}
	if cfg.LLM.TimeoutSec <= 0 {
		cfg.LLM.TimeoutSec = 60
	}
	if cfg.SessionWindow <= 0 {
		cfg.SessionWindow = 20
	}
	if len(cfg.WakeWords) == 0 {
		cfg.WakeWords = []string{"hey tars", "塔斯"}
	}
	if cfg.KWSThreshold <= 0 {
		cfg.KWSThreshold = 0.5
	}
	if v := strings.TrimSpace(os.Getenv("TARS_DEFAULT_SKILL")); v != "" {
		cfg.DefaultSkill = v
	}
	cfg.Workspace, cfg.DBPath = ExpandHome(cfg.Workspace), ExpandHome(cfg.DBPath)
	return cfg, nil
}

func normalizeOpenAIBaseURL(raw string) string {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.HasSuffix(u, "/anthropic") {
		u = strings.TrimSuffix(u, "/anthropic") + "/v1"
	} else if !strings.HasSuffix(u, "/v1") && !strings.HasPrefix(u, "codex://") {
		u += "/v1"
	}
	return u
}

var (
	reBearer   = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._\-+/=]{8,}`)
	reSkKey    = regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{8,}`)
	reKVSecret = regexp.MustCompile(`(?i)("(?:api_key|apikey|bridge_token|token|secret|password|authorization|pin)"\s*:\s*")([^"]+)(")`)
	reEqSecret = regexp.MustCompile(`(?i)\b(api_key|apikey|bridge_token|token|secret|password|pin)=([^\s&,;]+)`)
)

func Redact(s string, knownSecrets ...string) string {
	out := s
	for _, sec := range knownSecrets {
		if len(sec) >= 4 {
			out = strings.ReplaceAll(out, sec, "[REDACTED]")
		}
	}
	out = reBearer.ReplaceAllString(out, "${1}[REDACTED]")
	out = reSkKey.ReplaceAllString(out, "[REDACTED]")
	out = reKVSecret.ReplaceAllString(out, "${1}[REDACTED]${3}")
	return reEqSecret.ReplaceAllString(out, "${1}=[REDACTED]")
}

// SanitizedEnv builds a minimal subprocess environment that never inherits core secrets
// (LLM API keys, Siri/Bridge tokens) unless explicitly listed in allowlist or extra.
func SanitizedEnv(allowlist []string, extra map[string]string) []string {
	allowed := map[string]bool{
		"PATH":          true,
		"HOME":          true,
		"USER":          true,
		"LOGNAME":       true,
		"SHELL":         true,
		"LANG":          true,
		"TMPDIR":        true,
		"TERM":          true,
		"TZ":            true,
		"VIRTUAL_ENV":   true,
		"SSL_CERT_FILE": true,
		"SSL_CERT_DIR":  true,
		"PYTHONUTF8":    true,
	}
	for _, k := range allowlist {
		if key := strings.TrimSpace(k); key != "" {
			allowed[key] = true
		}
	}

	merged := make(map[string]string)
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if allowed[k] || strings.HasPrefix(k, "LC_") || strings.HasPrefix(k, "XDG_") {
			merged[k] = v
		}
	}
	for k, v := range extra {
		if key := strings.TrimSpace(k); key != "" {
			merged[key] = v
		}
	}

	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}
