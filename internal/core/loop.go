package core

import (
	"context"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"time"
	"unicode"

	"tars/internal/bus"
	"tars/internal/provider"
)

type SessionStore interface {
	Load(sessionKey string) ([]provider.Message, error)
	Save(sessionKey string, messages []provider.Message) error
}

type FastRouter interface {
	TryHandle(ctx context.Context, msg bus.InboundMessage) (reply string, handled bool, err error)
}

type SystemPromptBuilder interface {
	Build() (string, error)
}

type memorySessionStore struct {
	mu       sync.RWMutex
	sessions map[string][]provider.Message
	window   int
}

func (s *memorySessionStore) Load(key string) ([]provider.Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]provider.Message(nil), s.sessions[key]...), nil
}

func (s *memorySessionStore) Save(key string, msgs []provider.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(msgs) > s.window {
		msgs = msgs[len(msgs)-s.window:]
	}
	msgs = sanitizeHistory(msgs)
	s.sessions[key] = append([]provider.Message(nil), msgs...)
	return nil
}

const (
	sessionLockShards  = 64
	maxConcurrentTurns = 16
	defaultTurnTimeout = 3 * time.Minute
)

// AgentLoop serializes turns per session_key while allowing cross-session concurrency.
type AgentLoop struct {
	bus         *bus.MessageBus
	runner      *AgentRunner
	sessions    SessionStore
	router      FastRouter
	prompt      SystemPromptBuilder
	modes       *ModeController
	workspace   string
	turnTimeout time.Duration
	sem         chan struct{}
	lockShards  [sessionLockShards]sync.Mutex
}

type LoopOption func(*AgentLoop)

func WithSessionStore(s SessionStore) LoopOption {
	return func(l *AgentLoop) {
		if s != nil {
			l.sessions = s
		}
	}
}
func WithFastRouter(r FastRouter) LoopOption             { return func(l *AgentLoop) { l.router = r } }
func WithPromptBuilder(p SystemPromptBuilder) LoopOption { return func(l *AgentLoop) { l.prompt = p } }
func WithModes(m *ModeController) LoopOption             { return func(l *AgentLoop) { l.modes = m } }
func WithWorkspace(ws string) LoopOption                 { return func(l *AgentLoop) { l.workspace = ws } }
func WithTurnTimeout(d time.Duration) LoopOption {
	return func(l *AgentLoop) {
		if d > 0 {
			l.turnTimeout = d
		}
	}
}

func NewAgentLoop(b *bus.MessageBus, runner *AgentRunner, opts ...LoopOption) *AgentLoop {
	l := &AgentLoop{
		bus:         b,
		runner:      runner,
		sessions:    &memorySessionStore{sessions: make(map[string][]provider.Message), window: 20},
		turnTimeout: defaultTurnTimeout,
		sem:         make(chan struct{}, maxConcurrentTurns),
	}
	for _, opt := range opts {
		opt(l)
	}
	return l
}

func (l *AgentLoop) sessionLock(key string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return &l.lockShards[h.Sum32()%sessionLockShards]
}

func (l *AgentLoop) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-l.bus.Inbound:
			if !ok {
				return nil
			}
			select {
			case l.sem <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			wg.Add(1)
			go func(m bus.InboundMessage) {
				defer wg.Done()
				defer func() { <-l.sem }()
				_ = l.bus.PublishOutbound(ctx, l.HandleMessage(ctx, m))
			}(msg)
		}
	}
}

func (l *AgentLoop) HandleMessage(ctx context.Context, msg bus.InboundMessage) bus.OutboundMessage {
	return l.HandleMessageStream(ctx, msg, nil)
}

func (l *AgentLoop) HandleMessageStream(ctx context.Context, msg bus.InboundMessage, emit EventFunc) bus.OutboundMessage {
	key := msg.SessionKey()
	mu := l.sessionLock(key)
	mu.Lock()
	defer mu.Unlock()

	if l.router != nil {
		if reply, handled, err := l.router.TryHandle(ctx, msg); handled {
			if err != nil {
				return makeOutbound(msg, "", err.Error(), nil)
			}
			if emit != nil && reply != "" {
				emit(StreamEvent{Type: "delta", Text: reply})
			}
			lowerCmd := strings.ToLower(strings.TrimSpace(msg.Text))
			switch {
			case strings.HasPrefix(lowerCmd, "/mode enter "):
				return makeOutbound(msg, reply, "", map[string]string{"voice_continuous": "on"})
			case lowerCmd == "/mode exit":
				return makeOutbound(msg, reply, "", map[string]string{"voice_continuous": "off"})
			}
			return makeOutbound(msg, reply, "", map[string]string{"no_auto_speak": "1"})
		}
	}

	// Natural bilingual voice/text mode switching & goodbye ("进入/退出 xxx 模式", "拜拜", "Bye").
	if l.modes != nil {
		if reply, action, handled, err := l.modes.TryHandleNaturalCommand(key, msg.Text); handled {
			if err != nil {
				return makeOutbound(msg, "", err.Error(), nil)
			}
			if emit != nil && reply != "" {
				emit(StreamEvent{Type: "delta", Text: reply})
			}
			extra := map[string]string{}
			switch action {
			case "on", "off":
				extra["voice_continuous"] = action
			case "end":
				extra["voice_session"] = "end"
			}
			return makeOutbound(msg, reply, "", extra)
		}
	}

	// Universal Skill Guardrail Engine (blocklist_file, isolated_history, tools: none).
	var activeSkill SkillMeta
	hasActiveSkill := false
	if l.modes != nil {
		activeSkill, hasActiveSkill = l.modes.ActiveSkill(key)
	}
	if hasActiveSkill && activeSkill.BlocklistFile != "" {
		if blocked, _, redirect := CheckSkillBlocklist(l.workspace, activeSkill, msg.Text); blocked {
			if emit != nil && redirect != "" {
				emit(StreamEvent{Type: "delta", Text: redirect})
			}
			return makeOutbound(msg, redirect, "", nil)
		}
	}

	histKey := key
	if hasActiveSkill && activeSkill.IsolatedHistory {
		histKey = key + ":" + skillDisplayName(activeSkill)
	}
	history, err := l.sessions.Load(histKey)
	if err != nil {
		return makeOutbound(msg, "", fmt.Sprintf("load session: %v", err), nil)
	}
	history = sanitizeHistory(history)

	var sysPrompt string
	if hasActiveSkill && activeSkill.DisableTools {
		// Isolated zero-tool skill mode uses the skill's own focused system instructions cleanly.
		sysPrompt = activeSkill.Body
		if strings.TrimSpace(sysPrompt) == "" {
			sysPrompt = "You are TARS acting strictly within skill mode: " + skillDisplayName(activeSkill)
		}
	} else {
		sysPrompt = "You are TARS, a calm, honest, efficient local tactical AI assistant with understated dry humor."
		if l.prompt != nil {
			if built, err := l.prompt.Build(); err == nil && built != "" {
				sysPrompt = built
			}
		}
		if hasActiveSkill {
			sysPrompt += fmt.Sprintf("\n\n## ACTIVE SKILL MODE: %s\nStay focused on this skill workflow until the user exits this mode.\n%s", skillDisplayName(activeSkill), activeSkill.Body)
		}
		sysPrompt += "\n\n[Language Policy] Always match the exact language of the user's LATEST message, regardless of earlier turns."
	}

	userIdx := 1 + len(history)
	turnInput := make([]provider.Message, 0, len(history)+2)
	turnInput = append(turnInput, provider.Message{Role: "system", Content: sysPrompt})
	turnInput = append(turnInput, history...)
	userContent := msg.Text
	if !(hasActiveSkill && activeSkill.DisableTools) {
		userContent += turnInstructionSuffix(msg)
	}
	turnInput = append(turnInput, provider.Message{Role: "user", Content: userContent})

	turnCtx := ctx
	if l.turnTimeout > 0 {
		var cancel context.CancelFunc
		turnCtx, cancel = context.WithTimeout(ctx, l.turnTimeout)
		defer cancel()
	}

	var (
		reply   string
		updated []provider.Message
	)
	if hasActiveSkill && activeSkill.DisableTools {
		reply, updated, err = l.runner.RunWithoutToolsStream(turnCtx, histKey, turnInput, emit)
	} else {
		reply, updated, err = l.runner.RunStream(turnCtx, histKey, turnInput, emit)
	}
	if err != nil {
		return makeOutbound(msg, "", err.Error(), nil)
	}
	if userIdx < len(updated) && updated[userIdx].Role == "user" {
		updated[userIdx].Content = msg.Text
	}
	if len(updated) > 0 && updated[0].Role == "system" {
		updated = updated[1:]
	}
	for i := range updated {
		updated[i].ReasoningContent = ""
	}
	if err := l.sessions.Save(histKey, updated); err != nil {
		return makeOutbound(msg, reply, fmt.Sprintf("save session: %v", err), nil)
	}
	return makeOutbound(msg, reply, "", nil)
}

func makeOutbound(in bus.InboundMessage, text, errStr string, extra map[string]string) bus.OutboundMessage {
	meta := make(map[string]string, len(extra)+1)
	for k, v := range extra {
		meta[k] = v
	}
	if reqID := in.Metadata["request_id"]; reqID != "" {
		meta["request_id"] = reqID
	}
	if len(meta) == 0 {
		meta = nil
	}
	return bus.OutboundMessage{
		Channel:  in.Channel,
		ChatID:   in.ChatID,
		Text:     text,
		Err:      errStr,
		Metadata: meta,
	}
}

func turnInstructionSuffix(msg bus.InboundMessage) string {
	lang := detectInputLanguage(msg.Text)
	isVoiceMode := msg.Metadata["mode"] == "voice" || msg.Metadata["source"] == "voice"
	if isVoiceMode {
		if lang == "zh" {
			return "\n\n[口语播报模式：请严格仅用 2-3 句自然简洁的简体中文纯文本回复，禁止 Markdown 表格、代码块、列表符号与 Emoji。]"
		}
		if lang == "en" {
			return "\n\n[Voice mode: Reply strictly in 2-3 natural plain-text English sentences. No Markdown tables, code blocks, bullet lists, or emoji. Do NOT use Chinese.]"
		}
		return "\n\n[Voice mode: Reply in 2-3 natural plain-text sentences only. No Markdown tables, code blocks, bullet lists, or emoji.]"
	}
	if lang == "zh" {
		return "\n\n[请使用简体中文回复。]"
	}
	if lang == "en" {
		return "\n\n[Reply strictly in English. Do NOT use Chinese.]"
	}
	return ""
}

func detectInputLanguage(text string) string {
	var cjk, latin int
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			cjk++
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			latin++
		}
	}
	if cjk == 0 && latin == 0 {
		return ""
	}
	if cjk*2 >= latin {
		return "zh"
	}
	return "en"
}

// sanitizeHistory drops orphan tool messages and dangling assistant tool_calls
// so sliding-window truncation never breaks OpenAI/DeepSeek tool_call protocol.
func sanitizeHistory(msgs []provider.Message) []provider.Message {
	out := make([]provider.Message, 0, len(msgs))
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		m.ReasoningContent = ""
		if m.Role == "tool" {
			continue
		}
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			j := i + 1
			for j < len(msgs) && msgs[j].Role == "tool" {
				j++
			}
			if j-i-1 >= len(m.ToolCalls) {
				out = append(out, m)
				out = append(out, msgs[i+1:j]...)
			}
			i = j - 1
			continue
		}
		out = append(out, m)
	}
	return out
}
