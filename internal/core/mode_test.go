package core_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/core"
	"tars/internal/provider"
	"tars/internal/store"
	"tars/internal/tools"
)

type guardrailCaptureLLM struct {
	calls     int
	lastTools int
	lastSys   string
}

func (m *guardrailCaptureLLM) Chat(_ context.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
	m.calls++
	m.lastTools = len(req.Tools)
	if len(req.Messages) > 0 && req.Messages[0].Role == "system" {
		m.lastSys = req.Messages[0].Content
	}
	return provider.ChatResponse{Content: "Great job! Tell me about your favorite color!"}, nil
}

func TestGenericSkillGuardrailsAndBilingualModeSwitching(t *testing.T) {
	ws := t.TempDir()
	blockFile := filepath.Join(t.TempDir(), "restricted_keywords.txt")
	if err := os.WriteFile(blockFile, []byte("# comment\n王者荣耀\ngambling\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Skill 1: Zero-tool, isolated-history, locked-session, blocklist-filtered skill (no Go hardcoding!).
	restrictedSkill := "---\n" +
		"name: kids_study\n" +
		"aliases: 学习英语, 英语学习, english tutor\n" +
		"description: Child-safe English companion\n" +
		"tools: none\n" +
		"isolated_history: true\n" +
		"locked_sessions: tutor:*, *:tutor\n" +
		"blocklist_file: " + blockFile + "\n" +
		"block_reply_zh: 这个话题和学习无关哦，我们换个话题吧！\n" +
		"block_reply_en: Not related to study, let's practice English!\n" +
		"---\n# Kids Study Skill\nSpeak warmly in simple English.\n"
	s1Dir := filepath.Join(ws, "skills", "kids_study")
	_ = os.MkdirAll(s1Dir, 0o755)
	_ = os.WriteFile(filepath.Join(s1Dir, "SKILL.md"), []byte(restrictedSkill), 0o644)

	// Skill 2: Regular tool-enabled skill (e.g. legal_review).
	regularSkill := "---\nname: legal_review\naliases: 合同审查, contract review\ndescription: Review contracts\nalways: false\n---\n# Legal Review\nCite every clause.\n"
	s2Dir := filepath.Join(ws, "skills", "legal_review")
	_ = os.MkdirAll(s2Dir, 0o755)
	_ = os.WriteFile(filepath.Join(s2Dir, "SKILL.md"), []byte(regularSkill), 0o644)

	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "tars.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cfg := config.Default()
	cfg.Workspace = ws
	reg := tools.NewRegistry(nil, db)
	tools.RegisterBuiltins(reg, ws, db)
	ctxBuilder := core.NewContextBuilder(ws)
	router := core.NewFastPathRouter(cfg, db, reg, func() int { return 0 }, ctxBuilder.SoulParams)
	modes := core.NewModeController(ctxBuilder.Skills, "")
	router.SetModes(modes)

	llm := &guardrailCaptureLLM{}
	loop := core.NewAgentLoop(
		bus.New(8),
		core.NewAgentRunner(llm, reg, 4),
		core.WithFastRouter(router),
		core.WithPromptBuilder(ctxBuilder),
		core.WithModes(modes),
		core.WithWorkspace(ws),
	)

	// 1. Enter via Chinese alias -> continuous ON, 0 LLM calls.
	out1 := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "进入学习英语模式"})
	if out1.Err != "" || out1.Metadata["voice_continuous"] != "on" || !modes.IsContinuousActive("cli:local") {
		t.Fatalf("expected enter kids_study mode: %+v", out1)
	}

	// 2. Pre-LLM blocklist intercepts off-topic Chinese & English without calling LLM!
	blkZH := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "我们聊聊王者荣耀吧"})
	if llm.calls != 0 || !strings.Contains(blkZH.Text, "和学习无关") {
		t.Fatalf("expected pre-LLM blocklist intercept, calls=%d out=%+v", llm.calls, blkZH)
	}
	blkEN := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "Tell me about gambling"})
	if llm.calls != 0 || !strings.Contains(blkEN.Text, "Not related to study") {
		t.Fatalf("expected English pre-LLM blocklist intercept, calls=%d out=%+v", llm.calls, blkEN)
	}

	// 3. Hot-reload: append new keyword to blocklist file -> immediately blocked on next turn!
	_ = os.WriteFile(blockFile, []byte("王者荣耀\ngambling\n奥特曼卡牌\n"), 0o600)
	blkHot := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "我想买奥特曼卡牌"})
	if llm.calls != 0 || !strings.Contains(blkHot.Text, "和学习无关") {
		t.Fatalf("expected hot-reloaded blocklist intercept, calls=%d out=%+v", llm.calls, blkHot)
	}

	// 4. Legitimate message reaches LLM with ZERO tools (tools: none) and skill prompt!
	okMsg := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "I like dogs!"})
	if okMsg.Err != "" || llm.calls != 1 || llm.lastTools != 0 || !strings.Contains(llm.lastSys, "Kids Study Skill") {
		t.Fatalf("expected zero-tool skill turn, calls=%d tools=%d sys=%q out=%+v", llm.calls, llm.lastTools, llm.lastSys, okMsg)
	}

	// 5. Combined natural goodbye exits immediately with voice_session=end!
	bye := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "再见，拜拜。"})
	if bye.Metadata["voice_session"] != "end" || modes.IsContinuousActive("cli:local") {
		t.Fatalf("expected goodbye to exit skill & end session: %+v", bye)
	}

	// 6. Locked session (tutor:kid) automatically enforces kids_study and cannot be exited!
	if _, ok := modes.ActiveSkill("tutor:kid"); !ok {
		t.Fatal("expected tutor:kid to auto-lock into kids_study")
	}
	lockedExit := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "tutor", ChatID: "kid", Text: "退出模式"})
	if lockedExit.Err == "" {
		t.Fatalf("expected locked session exit to be rejected, got %+v", lockedExit)
	}

	// 7. Regular tool-enabled skill (合同审查) exposes builtin tools as normal.
	enterLegal := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "进入合同审查模式"})
	if enterLegal.Metadata["voice_continuous"] != "on" {
		t.Fatalf("expected legal_review mode ON: %+v", enterLegal)
	}
	_ = loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "审查这份租房合同"})
	if llm.lastTools == 0 {
		t.Fatal("expected regular tool-enabled skill to expose registered tools")
	}
	// 8. Dynamic exit by active skill alias (without suffix "模式") works generically for any skill.
	exitByAlias := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "退出合同审查"})
	if exitByAlias.Err != "" || exitByAlias.Metadata["voice_session"] != "end" || modes.IsContinuousActive("cli:local") {
		t.Fatalf("expected dynamic alias exit for legal_review, got %+v", exitByAlias)
	}
}
