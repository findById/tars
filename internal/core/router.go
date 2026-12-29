package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/store"
	"tars/internal/tools"
)

const defaultThrottleWindow = 5 * time.Second

type throttleState struct {
	running bool
	lastRun time.Time
}

// StateSyncFunc notifies protocol-agnostic bridge channels when mute state changes.
type StateSyncFunc func(origin string, muted bool)

type FastPathRouter struct {
	cfg            config.Config
	db             *store.SQLiteStore
	registry       *tools.Registry
	mcpToolCount   func() int
	soulParams     func() (string, string)
	getAutoSpeak   func() bool
	setAutoSpeak   func(bool)
	stateSyncer    StateSyncFunc
	modes          *ModeController
	ingestor       *Ingestor
	muteFlagPath   string
	throttleWindow time.Duration

	mu       sync.Mutex
	muted    bool
	throttle map[string]*throttleState
}

func NewFastPathRouter(cfg config.Config, db *store.SQLiteStore, reg *tools.Registry, mcpCount func() int, soulParams func() (string, string)) *FastPathRouter {
	flagPath := defaultMuteFlagPath(cfg)
	initialMuted := !cfg.AutoSpeak
	if _, err := os.Stat(flagPath); err == nil {
		initialMuted = true
	}
	window := defaultThrottleWindow
	if cfg.Bridge.CooldownSeconds > 0 {
		window = time.Duration(cfg.Bridge.CooldownSeconds) * time.Second
	}
	return &FastPathRouter{
		cfg:            cfg,
		db:             db,
		registry:       reg,
		mcpToolCount:   mcpCount,
		soulParams:     soulParams,
		muteFlagPath:   flagPath,
		throttleWindow: window,
		muted:          initialMuted,
		throttle:       make(map[string]*throttleState),
	}
}

func defaultMuteFlagPath(cfg config.Config) string {
	base := filepath.Dir(cfg.DBPath)
	if base == "" || base == "." || cfg.DBPath == ":memory:" {
		base = cfg.Workspace
	}
	return filepath.Join(base, "runtime", "tts_muted.flag")
}

func (r *FastPathRouter) SetVoiceControl(get func() bool, set func(bool)) {
	r.mu.Lock()
	r.getAutoSpeak = get
	r.setAutoSpeak = set
	muted := r.muted
	r.mu.Unlock()
	if set != nil {
		set(!muted)
	}
}

func (r *FastPathRouter) SetStateSyncer(fn StateSyncFunc) {
	r.mu.Lock()
	r.stateSyncer = fn
	r.mu.Unlock()
}

func (r *FastPathRouter) SetModes(m *ModeController) {
	r.mu.Lock()
	r.modes = m
	r.mu.Unlock()
}

func (r *FastPathRouter) SetIngestor(g *Ingestor) {
	r.mu.Lock()
	r.ingestor = g
	r.mu.Unlock()
}

func (r *FastPathRouter) SetThrottleWindow(d time.Duration) {
	r.mu.Lock()
	r.throttleWindow = d
	r.mu.Unlock()
}

func (r *FastPathRouter) IsMuted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.getAutoSpeak != nil {
		return !r.getAutoSpeak()
	}
	return r.muted
}

func messageOrigin(msg bus.InboundMessage) string {
	if msg.Channel == "bridge" {
		if src := strings.TrimSpace(msg.Metadata["source"]); src != "" {
			return src
		}
	}
	if strings.TrimSpace(msg.Channel) != "" {
		return msg.Channel
	}
	return "local"
}

func (r *FastPathRouter) TryHandle(ctx context.Context, msg bus.InboundMessage) (string, bool, error) {
	text := strings.TrimSpace(msg.Text)
	if !strings.HasPrefix(text, "/") {
		return "", false, nil
	}
	fields := strings.Fields(text)
	cmd := strings.ToLower(fields[0])
	rest := strings.TrimSpace(strings.TrimPrefix(text, fields[0]))

	switch cmd {
	case "/help":
		return strings.Join([]string{
			"TARS Fast-Path Commands (zero LLM calls):",
			"  /help               Show this command list",
			"  /status             Show LLM config, workspace, MCP tools, SOUL parameters",
			"  /briefing           Generate quick local briefing (time + todos + memories + OCR)",
			"  /todo list          List pending todos",
			"  /todo add <text>    Add a todo item",
			"  /todo done <id>     Mark a todo item complete",
			"  /memory [query]     List or search saved long-term memories",
			"  /kb [query]         Search traceable local knowledge vault (citations + page/time)",
			"  /ingest <path>      Ingest & archive a workspace file (PDF/DOCX/image/audio/md)",
			"  /ocr inbox          OCR and archive files under workspace/inbox",
			"  /ocr <path>         Run mounted OCR MCP worker on a file",
			"  /say <text>         Speak text via mounted TTS MCP worker",
			"  /tts mute [on|off]  Mute/unmute TTS playback and broadcast state to bridges",
			"  /voice [on|off]     Toggle automatic voice playback for replies",
			"  /mode enter <skill> Enter continuous voice/text mode for any skill (or /mode exit)",
			"  /quit               Exit CLI",
		}, "\n"), true, nil
	case "/status":
		return r.handleStatus(), true, nil
	case "/briefing":
		out, err := r.handleBriefing()
		return out, true, err
	case "/tts":
		out, handled, err := r.handleTTS(rest, messageOrigin(msg))
		return out, handled, err
	case "/voice":
		return r.handleVoice(rest, messageOrigin(msg)), true, nil
	case "/todo":
		out, err := r.handleTodo(rest)
		return out, true, err
	case "/memory":
		out, err := r.handleMemory(rest)
		return out, true, err
	case "/kb":
		out, err := r.handleKB(rest)
		return out, true, err
	case "/ingest":
		out, err := r.handleIngest(ctx, msg.SessionKey(), rest)
		return out, true, err
	case "/ocr":
		out, err := r.handleOCR(ctx, msg.SessionKey(), rest)
		return out, true, err
	case "/say":
		out, err := r.handleSay(ctx, msg.SessionKey(), rest)
		return out, true, err
	case "/mode":
		out, err := r.handleMode(msg.SessionKey(), rest)
		return out, true, err
	default:
		return "", false, nil
	}
}

func (r *FastPathRouter) tryAcquireAction(key string) (release func(), reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.throttle[key]
	if !ok {
		st = &throttleState{}
		r.throttle[key] = st
	}
	if st.running {
		return nil, fmt.Sprintf("%s is already running; ignored duplicate trigger.", key)
	}
	if !st.lastRun.IsZero() && r.throttleWindow > 0 {
		if rem := r.throttleWindow - time.Since(st.lastRun); rem > 0 {
			return nil, fmt.Sprintf("%s is cooling down (%.1fs remaining); ignored duplicate trigger.", key, rem.Seconds())
		}
	}
	st.running = true
	return func() {
		r.mu.Lock()
		st.running = false
		st.lastRun = time.Now()
		r.mu.Unlock()
	}, ""
}

func (r *FastPathRouter) handleBriefing() (string, error) {
	release, msg := r.tryAcquireAction("/briefing")
	if release == nil {
		return msg, nil
	}
	defer release()

	now := time.Now()
	todosSummary := "Todo store not initialized."
	memoriesSummary := ""
	ocrSummary := ""
	if r.db != nil {
		todos, err := r.db.ListTodos(false)
		if err != nil {
			return "", err
		}
		todosSummary = tools.FormatTodos(todos)

		if mems, err := r.db.SearchMemories("", 5); err == nil && len(mems) > 0 {
			total, _ := r.db.CountMemories()
			memoriesSummary = fmt.Sprintf("\nRecent Memories (%d total):\n%s", total, tools.FormatMemories(mems))
		}
		if kdocs, err := r.db.ListKnowledgeDocs("", 3); err == nil && len(kdocs) > 0 {
			var lines []string
			for _, d := range kdocs {
				summary := strings.ReplaceAll(strings.TrimSpace(d.Summary), "\n", " ")
				if runes := []rune(summary); len(runes) > 80 {
					summary = string(runes[:80]) + "..."
				}
				lines = append(lines, fmt.Sprintf("- [%s] %s: %s", d.DocType, d.Title, summary))
			}
			ocrSummary = "\nRecent Archived Docs:\n" + strings.Join(lines, "\n")
		} else if docs, err := r.db.ListRecentOCRDocs(3); err == nil && len(docs) > 0 {
			var lines []string
			for _, d := range docs {
				summary := strings.ReplaceAll(strings.TrimSpace(d.Summary), "\n", " ")
				if runes := []rune(summary); len(runes) > 80 {
					summary = string(runes[:80]) + "..."
				}
				lines = append(lines, fmt.Sprintf("- %s: %s", filepath.Base(d.Path), summary))
			}
			ocrSummary = "\nRecent OCR Docs:\n" + strings.Join(lines, "\n")
		}
	}
	muteState := "unmuted"
	if r.IsMuted() {
		muteState = "muted"
	}
	return fmt.Sprintf(
		"TARS Briefing (%s %s)\nTTS State: %s\nPending Todos:\n%s%s%s",
		now.Format("2006-01-02 15:04"), now.Weekday().String(), muteState, todosSummary, memoriesSummary, ocrSummary,
	), nil
}

func (r *FastPathRouter) handleMemory(rest string) (string, error) {
	if r.db == nil {
		return "Memory store not initialized.", nil
	}
	items, err := r.db.SearchMemories(strings.TrimSpace(rest), 10)
	if err != nil {
		return "", err
	}
	return tools.FormatMemories(items), nil
}

func (r *FastPathRouter) handleKB(rest string) (string, error) {
	if r.db == nil {
		return "Knowledge vault not initialized.", nil
	}
	q := strings.TrimSpace(rest)
	if q == "" {
		docs, err := r.db.ListKnowledgeDocs("", 15)
		if err != nil {
			return "", err
		}
		return tools.FormatKnowledgeDocs(docs), nil
	}
	hits, err := r.db.SearchKnowledge(q, 8)
	if err != nil {
		return "", err
	}
	return tools.FormatKnowledgeHits(hits), nil
}

func (r *FastPathRouter) handleIngest(ctx context.Context, sessionKey, rest string) (string, error) {
	p := strings.TrimSpace(rest)
	if p == "" {
		return "Usage: /ingest <workspace-relative-path>", nil
	}
	r.mu.Lock()
	ing := r.ingestor
	r.mu.Unlock()
	if ing == nil {
		ing = NewIngestor(r.cfg.Workspace, r.db, r.registry)
	}
	res, err := ing.IngestFile(ctx, sessionKey, p, false)
	if err != nil {
		return "", err
	}
	if res.Skipped {
		return fmt.Sprintf("Already indexed: #%d %s (%s, %d chunks)", res.DocID, res.Title, res.ArchivePath, res.ChunkCount), nil
	}
	return fmt.Sprintf("Indexed #%d [%s] %s -> %s (%d chunks)", res.DocID, res.DocType, res.Title, res.ArchivePath, res.ChunkCount), nil
}

func (r *FastPathRouter) handleTTS(rest, origin string) (string, bool, error) {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(rest)))
	if len(fields) == 0 || fields[0] != "mute" {
		return "", false, nil
	}
	if len(fields) == 1 {
		if r.IsMuted() {
			return "TTS mute is ON.", true, nil
		}
		return "TTS mute is OFF.", true, nil
	}
	switch fields[1] {
	case "on", "true", "1":
		if err := r.SetMuted(true, origin); err != nil {
			return "", true, err
		}
		return "TTS muted.", true, nil
	case "off", "false", "0":
		if err := r.SetMuted(false, origin); err != nil {
			return "", true, err
		}
		return "TTS unmuted.", true, nil
	default:
		return "Usage: /tts mute [on|off]", true, nil
	}
}

// SetMuted updates the unified mute truth source (in-memory + tts_muted.flag)
// and notifies registered bridge syncers only when the state actually changed.
func (r *FastPathRouter) SetMuted(muted bool, origin string) error {
	r.mu.Lock()
	prev := r.muted
	if r.getAutoSpeak != nil {
		prev = !r.getAutoSpeak()
	}
	changed := prev != muted
	r.muted = muted
	setAuto := r.setAutoSpeak
	syncer := r.stateSyncer
	flagPath := r.muteFlagPath
	r.mu.Unlock()

	if setAuto != nil {
		setAuto(!muted)
	}
	if flagPath != "" {
		if muted {
			if err := os.MkdirAll(filepath.Dir(flagPath), 0o700); err != nil {
				return fmt.Errorf("create runtime dir: %w", err)
			}
			if err := os.WriteFile(flagPath, []byte("muted\n"), 0o600); err != nil {
				return fmt.Errorf("write mute flag: %w", err)
			}
		} else if err := os.Remove(flagPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove mute flag: %w", err)
		}
	}
	if changed && syncer != nil {
		syncer(origin, muted)
	}
	return nil
}

func (r *FastPathRouter) handleStatus() string {
	mcpCount := 0
	if r.mcpToolCount != nil {
		mcpCount = r.mcpToolCount()
	}
	honesty, humor := ParseSoulParams(filepath.Join(r.cfg.Workspace, "SOUL.md"))
	if r.soulParams != nil {
		honesty, humor = r.soulParams()
	}
	voiceState := "on"
	if r.IsMuted() {
		voiceState = "off (muted)"
	}
	return fmt.Sprintf(
		"LLM Endpoint : %s (model=%s, temp=%.2f)\nWorkspace    : %s\nMCP Tools    : %d\nAuto Speak   : %s\nSOUL Params  : honesty=%s, humor=%s",
		r.cfg.LLM.BaseURL, r.cfg.LLM.Model, r.cfg.LLM.Temperature, r.cfg.Workspace, mcpCount, voiceState, honesty, humor,
	)
}

func (r *FastPathRouter) handleVoice(rest, origin string) string {
	arg := strings.ToLower(strings.TrimSpace(rest))
	switch arg {
	case "":
		if !r.IsMuted() {
			return "Auto-speak is currently ON. Use /voice off (or /tts mute on) to mute."
		}
		return "Auto-speak is currently OFF (muted). Use /voice on (or /tts mute off) to unmute."
	case "on", "true", "1":
		_ = r.SetMuted(false, origin)
		return "Auto-speak enabled. Replies will be spoken aloud."
	case "off", "false", "0":
		_ = r.SetMuted(true, origin)
		return "Auto-speak disabled (TTS muted)."
	default:
		return "Usage: /voice [on|off]"
	}
}

func (r *FastPathRouter) handleTodo(rest string) (string, error) {
	if r.db == nil {
		return "", fmt.Errorf("todo store is not initialized")
	}
	switch {
	case rest == "" || rest == "list":
		todos, err := r.db.ListTodos(false)
		if err != nil {
			return "", err
		}
		return tools.FormatTodos(todos), nil
	case strings.HasPrefix(rest, "add "):
		item := strings.TrimSpace(strings.TrimPrefix(rest, "add "))
		if item == "" {
			return "Usage: /todo add <text>", nil
		}
		id, err := r.db.AddTodo(item)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Added todo #%d: %s", id, item), nil
	case strings.HasPrefix(rest, "done "):
		id, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(rest, "done ")), 10, 64)
		if err != nil {
			return "Usage: /todo done <id>", nil
		}
		ok, err := r.db.MarkTodoDone(id)
		if err != nil {
			return "", err
		}
		if !ok {
			return fmt.Sprintf("Todo #%d not found.", id), nil
		}
		return fmt.Sprintf("Marked todo #%d as done.", id), nil
	default:
		return "Usage: /todo list | /todo add <text> | /todo done <id>", nil
	}
}

func (r *FastPathRouter) handleOCR(ctx context.Context, sessionKey, pathArg string) (string, error) {
	if pathArg == "" {
		return "Usage: /ocr <path> | /ocr inbox", nil
	}
	if strings.EqualFold(strings.TrimSpace(pathArg), "inbox") {
		return r.handleOCRInbox(ctx, sessionKey)
	}
	safePath, err := resolveWorkspaceFilePath(r.cfg.Workspace, pathArg)
	if err != nil {
		return "", err
	}
	toolName := r.findTool("ocr")
	if toolName == "" {
		return "OCR MCP worker not mounted. Configure an OCR server in config.json.", nil
	}
	fileHash, hashErr := hashFileBytes(safePath)
	out, err := r.registry.Execute(ctx, sessionKey, toolName, map[string]any{"path": safePath})
	if err != nil {
		return "", err
	}
	if r.db != nil {
		if hashErr != nil || fileHash == "" {
			sum := sha256.Sum256([]byte(safePath + "\n" + out))
			fileHash = hex.EncodeToString(sum[:])
		}
		_, _ = r.db.UpsertOCRDoc(safePath, fileHash, out)
	}
	return out, nil
}

func (r *FastPathRouter) handleOCRInbox(ctx context.Context, sessionKey string) (string, error) {
	release, msg := r.tryAcquireAction("/ocr inbox")
	if release == nil {
		return msg, nil
	}
	defer release()

	inboxDir := filepath.Join(r.cfg.Workspace, "inbox")
	entries, err := os.ReadDir(inboxDir)
	if os.IsNotExist(err) {
		return fmt.Sprintf("OCR inbox is empty (%s does not exist).", inboxDir), nil
	}
	if err != nil {
		return "", fmt.Errorf("read inbox: %w", err)
	}

	var files []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		safeFile, err := resolveWorkspaceFilePath(r.cfg.Workspace, filepath.Join("inbox", e.Name()))
		if err != nil {
			continue
		}
		files = append(files, safeFile)
	}
	sort.Strings(files)
	if len(files) == 0 {
		return "OCR inbox is empty.", nil
	}

	toolName := r.findTool("ocr")
	if toolName == "" {
		return fmt.Sprintf("Found %d file(s) in inbox, but OCR MCP worker is not mounted.", len(files)), nil
	}

	processed, skipped, failed := 0, 0, 0
	for _, f := range files {
		fileHash, hashErr := hashFileBytes(f)
		if r.db != nil && hashErr == nil && fileHash != "" {
			if _, exists, err := r.db.GetOCRDocByHash(fileHash); err == nil && exists {
				skipped++
				continue
			}
		}
		out, err := r.registry.Execute(ctx, sessionKey, toolName, map[string]any{"path": f})
		if err != nil {
			failed++
			continue
		}
		if r.db != nil {
			if hashErr != nil || fileHash == "" {
				sum := sha256.Sum256([]byte(f + "\n" + out))
				fileHash = hex.EncodeToString(sum[:])
			}
			_, _ = r.db.UpsertOCRDoc(f, fileHash, out)
		}
		processed++
	}
	if skipped > 0 {
		return fmt.Sprintf("OCR inbox archived: %d processed, %d skipped (unchanged), %d failed (total %d).", processed, skipped, failed, len(files)), nil
	}
	return fmt.Sprintf("OCR inbox archived: %d processed, %d failed (total %d).", processed, failed, len(files)), nil
}

// resolveWorkspaceFilePath confines OCR file paths strictly inside workspace after symlink resolution.
func resolveWorkspaceFilePath(workspace, rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", fmt.Errorf("ocr path is required")
	}
	absWS, err := filepath.Abs(workspace)
	if err != nil {
		return "", fmt.Errorf("resolve workspace: %w", err)
	}
	realWS, err := filepath.EvalSymlinks(absWS)
	if err != nil {
		realWS = absWS
	}

	candidate := trimmed
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(realWS, candidate)
	}
	realTarget, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("ocr path %q denied or missing: %w", rawPath, err)
	}
	rel, err := filepath.Rel(realWS, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("ocr path %q outside workspace denied", rawPath)
	}
	info, err := os.Stat(realTarget)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("ocr path %q must be a readable file inside workspace", rawPath)
	}
	return realTarget, nil
}

func hashFileBytes(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func (r *FastPathRouter) Speak(ctx context.Context, sessionKey, textArg string) (string, error) {
	return r.handleSay(ctx, sessionKey, textArg)
}

// StopSpeaking interrupts any active local TTS playback cleanly via mounted tts_stop tool
// (falling back to tracked runtime player PID when TTS runs in an on-demand subprocess).
func (r *FastPathRouter) StopSpeaking(ctx context.Context) bool {
	if toolName := r.findTool("tts_stop"); toolName != "" && r.registry != nil {
		sCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		out, err := r.registry.Execute(sCtx, "system:audio", toolName, map[string]any{})
		cancel()
		if err == nil && strings.Contains(out, `"stopped": true`) {
			return true
		}
	}
	pidPath := strings.TrimSpace(os.Getenv("TARS_TTS_PID_FILE"))
	if pidPath == "" {
		pidPath = config.ExpandHome("~/.tars/runtime/tts_player.pid")
	} else {
		pidPath = config.ExpandHome(pidPath)
	}
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return false
	}
	_ = os.Remove(pidPath)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.SIGTERM) == nil
}

func (r *FastPathRouter) handleSay(ctx context.Context, sessionKey, textArg string) (string, error) {
	if textArg == "" {
		return "Usage: /say <text>", nil
	}
	toolName := r.findTool("tts_speak", "speak", "say")
	if toolName == "" {
		return "TTS MCP worker not mounted. Configure a TTS server in config.json.", nil
	}
	return r.registry.Execute(ctx, sessionKey, toolName, map[string]any{"text": textArg, "play": true})
}

func (r *FastPathRouter) handleMode(sessionKey, rest string) (string, error) {
	r.mu.Lock()
	modes := r.modes
	r.mu.Unlock()
	if modes == nil {
		return "Mode controller is not initialized.", nil
	}
	fields := strings.Fields(strings.TrimSpace(rest))
	if len(fields) == 0 || strings.EqualFold(fields[0], "status") {
		return modes.Status(sessionKey), nil
	}
	sub := strings.ToLower(fields[0])
	arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rest), fields[0]))
	switch sub {
	case "enter", "on", "start":
		reply, _, err := modes.Enter(sessionKey, arg, false)
		return reply, err
	case "exit", "off", "stop":
		return modes.Exit(sessionKey, false)
	default:
		reply, _, err := modes.Enter(sessionKey, rest, false)
		return reply, err
	}
}

func (r *FastPathRouter) findTool(keywords ...string) string {
	if r.registry == nil {
		return ""
	}
	for _, name := range r.registry.Names() {
		if name == "save_ocr_doc" {
			continue
		}
		lower := strings.ToLower(name)
		for _, kw := range keywords {
			if strings.Contains(lower, kw) {
				return name
			}
		}
	}
	return ""
}

var (
	reHonesty = regexp.MustCompile(`(?i)(?:honesty|坦诚度)\s*[:：=]\s*([^\s,;\n]+)`)
	reHumor   = regexp.MustCompile(`(?i)(?:humor|幽默度)\s*[:：=]\s*([^\s,;\n]+)`)
)

func ParseSoulParams(soulPath string) (honesty, humor string) {
	honesty, humor = "90%", "75%"
	data, err := os.ReadFile(soulPath)
	if err != nil {
		return honesty + " (default)", humor + " (default)"
	}
	if m := reHonesty.FindStringSubmatch(string(data)); len(m) > 1 {
		honesty = m[1]
	}
	if m := reHumor.FindStringSubmatch(string(data)); len(m) > 1 {
		humor = m[1]
	}
	return honesty, humor
}
