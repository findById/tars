package core

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var (
	reEnterZH = regexp.MustCompile(`(?:进入|开启|打开|开始|切换到|切换)(.+?)(?:模式)$`)
	reExitZH  = regexp.MustCompile(`^(?:退出|结束|关闭|离开|停止)(.*?)(?:模式)?$`)
	reEnterEN = regexp.MustCompile(`(?i)^(?:please\s+)?(?:enter|start|switch\s+to|open|enable)\s+(.+?)\s+mode$`)
	reExitEN  = regexp.MustCompile(`(?i)^(?:please\s+)?(?:exit|stop|leave|quit|end)\s*(.*?)\s*(?:mode)?$`)
)

// ModeController manages continuous voice/text Skill modes
// ("进入 xxx 模式" / "退出 xxx 模式" / "Enter xxx mode" / "Exit xxx mode")
// purely from discovered SKILL.md definitions (zero hardcoded vertical skills).
type ModeController struct {
	skills       func() ([]SkillMeta, error)
	defaultSkill string

	mu           sync.RWMutex
	activeSkills map[string]SkillMeta
	disabledDef  map[string]bool
}

func NewModeController(skillsFn func() ([]SkillMeta, error), defaultSkill string) *ModeController {
	return &ModeController{
		skills:       skillsFn,
		defaultSkill: strings.TrimSpace(defaultSkill),
		activeSkills: make(map[string]SkillMeta),
		disabledDef:  make(map[string]bool),
	}
}

func (m *ModeController) ActiveSkill(sessionKey string) (SkillMeta, bool) {
	if m == nil {
		return SkillMeta{}, false
	}
	// 1. Locked-session skills (e.g. locked_sessions: isolated:*) take non-bypassable precedence.
	if sk, ok := m.findLockedSkill(sessionKey); ok {
		return sk, true
	}
	// 2. Explicitly entered skill for this session.
	m.mu.RLock()
	sk, ok := m.activeSkills[sessionKey]
	defOff := m.disabledDef[sessionKey]
	m.mu.RUnlock()
	if ok {
		return sk, true
	}
	// 3. Optional default skill configured via config.default_skill / --skill flag.
	if m.defaultSkill != "" && !defOff {
		if defSk, found := m.findSkill(m.defaultSkill); found {
			return defSk, true
		}
	}
	return SkillMeta{}, false
}

func (m *ModeController) IsLockedSession(sessionKey string) bool {
	if m == nil {
		return false
	}
	_, locked := m.findLockedSkill(sessionKey)
	return locked
}

func (m *ModeController) IsContinuousActive(sessionKey string) bool {
	_, ok := m.ActiveSkill(sessionKey)
	return ok
}

// TryHandleNaturalCommand intercepts bilingual voice/text enter/exit/goodbye commands before the LLM.
// voiceAction is "on" (enter continuous), "off" (exit continuous), "end" (end session & skip follow-up), or "".
func (m *ModeController) TryHandleNaturalCommand(sessionKey, rawText string) (reply string, voiceAction string, handled bool, err error) {
	if m == nil {
		return "", "", false, nil
	}
	cleaned := cleanModePhrase(rawText)
	if cleaned == "" {
		return "", "", false, nil
	}
	isEN := detectInputLanguage(cleaned) == "en"

	// 1. Natural goodbye / end-of-conversation phrases (Siri-style "Bye" / "拜拜").
	if isGoodbyePhrase(cleaned) {
		if !m.IsLockedSession(sessionKey) {
			m.mu.Lock()
			delete(m.activeSkills, sessionKey)
			m.disabledDef[sessionKey] = true
			m.mu.Unlock()
		}
		if isEN {
			return "Bye! Call me anytime you need me.", "end", true, nil
		}
		return "好的，拜拜！有需要随时叫我。", "end", true, nil
	}

	// 2. Explicit EXIT mode commands ("退出 xxx 模式" / "exit xxx mode", or exiting the active skill by name/alias).
	activeSk, hasActive := m.ActiveSkill(sessionKey)
	if isExitPhrase(cleaned, activeSk, hasActive) {
		reply, err = m.Exit(sessionKey, isEN)
		if err != nil {
			return "", "", true, err
		}
		return reply, "end", true, nil
	}

	// 3. Explicit ENTER mode commands ("进入 xxx 模式" / "enter xxx mode").
	if target, ok := extractEnterTarget(cleaned); ok {
		reply, entered, err := m.Enter(sessionKey, target, isEN)
		if err != nil {
			return "", "", true, err
		}
		if entered {
			return reply, "on", true, nil
		}
		return reply, "", true, nil
	}

	return "", "", false, nil
}

func (m *ModeController) Enter(sessionKey, rawTarget string, preferEN bool) (reply string, entered bool, err error) {
	if lockedSk, locked := m.findLockedSkill(sessionKey); locked {
		return "", false, fmt.Errorf("session %q is locked to skill %q", sessionKey, lockedSk.Name)
	}
	target := cleanTargetName(rawTarget)
	if target == "" {
		return m.listAvailableModes(preferEN), false, nil
	}

	if sk, ok := m.findSkill(target); ok {
		m.mu.Lock()
		m.activeSkills[sessionKey] = sk
		delete(m.disabledDef, sessionKey)
		m.mu.Unlock()
		name := skillDisplayName(sk)
		if preferEN {
			return fmt.Sprintf("Entered %s mode. You can speak continuously now without saying a wake word. Say 'exit %s mode' when you are done.", name, name), true, nil
		}
		return fmt.Sprintf("已进入 %s 模式，现在可以直接持续对话，不需要每次喊唤醒词。说完告诉我「退出%s模式」即可结束。", name, name), true, nil
	}

	if preferEN {
		return fmt.Sprintf("I could not find a mode or skill named %q. %s", target, m.listAvailableModes(true)), false, nil
	}
	return fmt.Sprintf("没有找到名为「%s」的技能模式。%s", target, m.listAvailableModes(false)), false, nil
}

func (m *ModeController) Exit(sessionKey string, preferEN bool) (string, error) {
	if lockedSk, locked := m.findLockedSkill(sessionKey); locked {
		return "", fmt.Errorf("skill %q is locked on session %q and cannot be exited here", lockedSk.Name, sessionKey)
	}
	active, had := m.ActiveSkill(sessionKey)
	m.mu.Lock()
	delete(m.activeSkills, sessionKey)
	m.disabledDef[sessionKey] = true
	m.mu.Unlock()
	if had {
		name := skillDisplayName(active)
		if preferEN {
			return fmt.Sprintf("Exited %s mode. Back to wake-word mode.", name), nil
		}
		return fmt.Sprintf("已退出 %s 模式，恢复为唤醒词模式。", name), nil
	}
	if preferEN {
		return "No active skill mode right now. Back to wake-word mode.", nil
	}
	return "当前没有开启中的专项模式，保持唤醒词模式。", nil
}

func (m *ModeController) Status(sessionKey string) string {
	active := "normal (wake-word)"
	if sk, ok := m.ActiveSkill(sessionKey); ok {
		flags := []string{"continuous"}
		if sk.DisableTools {
			flags = append(flags, "zero-tools")
		}
		if sk.IsolatedHistory {
			flags = append(flags, "isolated")
		}
		if m.IsLockedSession(sessionKey) {
			flags = append(flags, "locked")
		}
		active = fmt.Sprintf("skill:%s (%s)", skillDisplayName(sk), strings.Join(flags, ", "))
	}
	return fmt.Sprintf("Active Mode     : %s\n%s", active, m.listAvailableModes(true))
}

func skillDisplayName(sk SkillMeta) string {
	if strings.TrimSpace(sk.Name) != "" {
		return strings.TrimSpace(sk.Name)
	}
	return filepath.Base(filepath.Dir(sk.RelPath))
}

func (m *ModeController) listAvailableModes(preferEN bool) string {
	seen := make(map[string]bool)
	var names []string
	if m.skills != nil {
		if list, err := m.skills(); err == nil {
			for _, sk := range list {
				n := skillDisplayName(sk)
				if n != "" && !seen[n] {
					seen[n] = true
					names = append(names, n)
				}
			}
		}
	}
	sort.Strings(names)
	if preferEN {
		return "Available modes: " + strings.Join(names, ", ")
	}
	return "当前支持的模式：" + strings.Join(names, "、")
}

func (m *ModeController) findLockedSkill(sessionKey string) (SkillMeta, bool) {
	if m.skills == nil {
		return SkillMeta{}, false
	}
	list, err := m.skills()
	if err != nil {
		return SkillMeta{}, false
	}
	for _, sk := range list {
		if len(sk.LockedSessions) > 0 && MatchesSessionPatterns(sessionKey, sk.LockedSessions) {
			return sk, true
		}
	}
	return SkillMeta{}, false
}

func (m *ModeController) findSkill(target string) (SkillMeta, bool) {
	if m.skills == nil {
		return SkillMeta{}, false
	}
	list, err := m.skills()
	if err != nil {
		return SkillMeta{}, false
	}
	want := normalizeMatchKey(target)
	if want == "" {
		return SkillMeta{}, false
	}
	for _, sk := range list {
		candidates := []string{sk.Name, filepath.Base(filepath.Dir(sk.RelPath))}
		candidates = append(candidates, sk.Aliases...)
		for _, c := range candidates {
			nc := normalizeMatchKey(c)
			if nc != "" && (nc == want || strings.Contains(nc, want) || strings.Contains(want, nc)) {
				return sk, true
			}
		}
	}
	return SkillMeta{}, false
}

func cleanModePhrase(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimRight(s, "。！？!?.,~～ ")
	s = strings.TrimLeft(s, "请帮我帮我们麻烦帮一下给我")
	return strings.TrimSpace(s)
}

func cleanTargetName(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'「」《》()（） `)
	s = strings.TrimSuffix(s, "模式")
	s = strings.TrimSuffix(s, " mode")
	return strings.TrimSpace(s)
}

func normalizeMatchKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	repl := strings.NewReplacer(" ", "", "_", "", "-", "", "模式", "", "的", "")
	return repl.Replace(s)
}

func extractEnterTarget(cleaned string) (string, bool) {
	if m := reEnterZH.FindStringSubmatch(cleaned); len(m) > 1 {
		t := strings.TrimSpace(m[1])
		if t != "" {
			return t, true
		}
	}
	if m := reEnterEN.FindStringSubmatch(cleaned); len(m) > 1 {
		t := strings.TrimSpace(m[1])
		if t != "" {
			return t, true
		}
	}
	return "", false
}

func matchesSkillTarget(target string, sk SkillMeta) bool {
	want := normalizeMatchKey(target)
	if len([]rune(want)) < 2 {
		return false
	}
	candidates := []string{sk.Name, filepath.Base(filepath.Dir(sk.RelPath))}
	candidates = append(candidates, sk.Aliases...)
	for _, c := range candidates {
		nc := normalizeMatchKey(c)
		if nc != "" && (nc == want || strings.Contains(nc, want) || strings.Contains(want, nc)) {
			return true
		}
	}
	return false
}

func isExitPhrase(cleaned string, active SkillMeta, hasActive bool) bool {
	if m := reExitZH.FindStringSubmatch(cleaned); len(m) > 0 {
		rest := strings.TrimSpace(m[1])
		if strings.HasSuffix(cleaned, "模式") || rest == "" {
			return true
		}
		if hasActive && matchesSkillTarget(rest, active) {
			return true
		}
	}
	if m := reExitEN.FindStringSubmatch(cleaned); len(m) > 0 {
		lower := strings.ToLower(cleaned)
		rest := strings.TrimSpace(m[1])
		if strings.HasSuffix(lower, "mode") || lower == "exit" || lower == "quit" {
			return true
		}
		if hasActive && matchesSkillTarget(rest, active) {
			return true
		}
	}
	return false
}

var goodbyeExact = map[string]bool{
	"bye": true, "byebye": true, "bye bye": true, "goodbye": true, "good bye": true,
	"see you": true, "see ya": true, "good night": true, "goodnight": true,
	"that's all": true, "thats all": true, "no thanks": true, "nothing else": true,
	"never mind": true, "nevermind": true, "stop listening": true, "go to sleep": true,
	"拜拜": true, "再见": true, "掰掰": true, "晚安": true, "回见": true, "下次见": true,
	"没事了": true, "不用了": true, "谢谢不用了": true, "先这样": true, "先这样吧": true,
	"就这样": true, "就这样吧": true, "好了": true, "结束对话": true, "结束聊天": true, "退下": true,
}

var goodbyeTokens = map[string]bool{
	"bye": true, "byebye": true, "goodbye": true, "goodnight": true,
	"see you": true, "see ya": true, "good night": true, "thanks": true, "thank you": true,
	"ok": true, "okay": true, "alright": true, "all right": true,
	"拜拜": true, "再见": true, "掰掰": true, "晚安": true, "回见": true, "下次见": true,
	"好了": true, "好的": true, "好吧": true, "行": true, "行了": true, "谢谢": true,
	"没事了": true, "不用了": true, "先这样": true, "先这样吧": true, "就这样": true, "就这样吧": true,
	"吧": true, "哦": true, "呀": true, "啊": true, "啦": true, "哈": true, "了": true,
}

var goodbyeTriggerTokens = map[string]bool{
	"bye": true, "byebye": true, "goodbye": true, "goodnight": true,
	"see you": true, "see ya": true, "good night": true,
	"拜拜": true, "再见": true, "掰掰": true, "晚安": true, "回见": true, "下次见": true,
	"没事了": true, "不用了": true, "先这样": true, "先这样吧": true, "就这样": true, "就这样吧": true,
}

func isGoodbyePhrase(cleaned string) bool {
	low := strings.ToLower(strings.TrimSpace(cleaned))
	low = strings.Trim(low, "。！？!?.,~～ ")
	if low == "" {
		return false
	}
	if goodbyeExact[low] {
		return true
	}
	parts := strings.FieldsFunc(low, func(r rune) bool {
		return r == ',' || r == '，' || r == '。' || r == '！' || r == '!' || r == '?' || r == '？' || r == '、' || r == ';' || r == '；' || r == ' '
	})
	if len(parts) == 0 || len(parts) > 5 {
		return false
	}
	hasTrigger := false
	for i := 0; i < len(parts); i++ {
		if i+1 < len(parts) {
			pair := parts[i] + " " + parts[i+1]
			if goodbyeTokens[pair] {
				if goodbyeTriggerTokens[pair] {
					hasTrigger = true
				}
				i++
				continue
			}
		}
		if !goodbyeTokens[parts[i]] {
			return false
		}
		if goodbyeTriggerTokens[parts[i]] {
			hasTrigger = true
		}
	}
	return hasTrigger
}
