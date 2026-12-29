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
		"name: focus_sandbox\n" +
		"aliases: 专注练习, 沙箱练习, focus practice\n" +
		"description: Isolated zero-tool practice mode\n" +
		"tools: none\n" +
		"isolated_history: true\n" +
		"locked_sessions: sandbox:*, *:sandbox\n" +
		"blocklist_file: " + blockFile + "\n" +
		"block_reply_zh: 这个话题不在当前专注范围内，我们换个话题吧！\n" +
		"block_reply_en: Not related to current practice, let's stay on topic!\n" +
		"---\n# Focus Sandbox Skill\nRespond concisely and stay strictly on topic.\n"
	s1Dir := filepath.Join(ws, "skills", "focus_sandbox")
	_ = os.MkdirAll(s1Dir, 0o755)
	_ = os.WriteFile(filepath.Join(s1Dir, "SKILL.md"), []byte(restrictedSkill), 0o644)

	// Skill 2: Regular tool-enabled skill (e.g. doc_review).
	regularSkill := "---\nname: doc_review\naliases: 文档评审, document review\ndescription: Review workspace documents\nalways: false\n---\n# Document Review\nCite every source page.\n"
	s2Dir := filepath.Join(ws, "skills", "doc_review")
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
	out1 := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "进入专注练习模式"})
	if out1.Err != "" || out1.Metadata["voice_continuous"] != "on" || !modes.IsContinuousActive("cli:local") {
		t.Fatalf("expected enter focus_sandbox mode: %+v", out1)
	}

	// 2. Pre-LLM blocklist intercepts off-topic Chinese & English without calling LLM!
	blkZH := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "我们聊聊王者荣耀吧"})
	if llm.calls != 0 || !strings.Contains(blkZH.Text, "不在当前专注范围内") {
		t.Fatalf("expected pre-LLM blocklist intercept, calls=%d out=%+v", llm.calls, blkZH)
	}
	blkEN := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "Tell me about gambling"})
	if llm.calls != 0 || !strings.Contains(blkEN.Text, "Not related to current practice") {
		t.Fatalf("expected English pre-LLM blocklist intercept, calls=%d out=%+v", llm.calls, blkEN)
	}

	// 3. Hot-reload: append new keyword to blocklist file -> immediately blocked on next turn!
	_ = os.WriteFile(blockFile, []byte("王者荣耀\ngambling\n随机干扰词\n"), 0o600)
	blkHot := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "测试随机干扰词拦截"})
	if llm.calls != 0 || !strings.Contains(blkHot.Text, "不在当前专注范围内") {
		t.Fatalf("expected hot-reloaded blocklist intercept, calls=%d out=%+v", llm.calls, blkHot)
	}

	// 4. Legitimate message reaches LLM with ZERO tools (tools: none) and skill prompt!
	okMsg := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "How was your day?"})
	if okMsg.Err != "" || llm.calls != 1 || llm.lastTools != 0 || !strings.Contains(llm.lastSys, "Focus Sandbox Skill") {
		t.Fatalf("expected zero-tool skill turn, calls=%d tools=%d sys=%q out=%+v", llm.calls, llm.lastTools, llm.lastSys, okMsg)
	}

	// 5. Combined natural goodbye exits immediately with voice_session=end!
	bye := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "再见，拜拜。"})
	if bye.Metadata["voice_session"] != "end" || modes.IsContinuousActive("cli:local") {
		t.Fatalf("expected goodbye to exit skill & end session: %+v", bye)
	}

	// 6. Locked session (sandbox:demo) automatically enforces focus_sandbox and cannot be exited!
	if _, ok := modes.ActiveSkill("sandbox:demo"); !ok {
		t.Fatal("expected sandbox:demo to auto-lock into focus_sandbox")
	}
	lockedExit := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "sandbox", ChatID: "demo", Text: "退出模式"})
	if lockedExit.Err == "" {
		t.Fatalf("expected locked session exit to be rejected, got %+v", lockedExit)
	}

	// 7. Regular tool-enabled skill (文档评审) exposes builtin tools as normal.
	enterDoc := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "进入文档评审模式"})
	if enterDoc.Metadata["voice_continuous"] != "on" {
		t.Fatalf("expected doc_review mode ON: %+v", enterDoc)
	}
	_ = loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "请帮我评审这份说明文档"})
	if llm.lastTools == 0 {
		t.Fatal("expected regular tool-enabled skill to expose registered tools")
	}
	// 8. Dynamic exit by active skill alias (without suffix "模式") works generically for any skill.
	exitByAlias := loop.HandleMessage(context.Background(), bus.InboundMessage{Channel: "cli", ChatID: "local", Text: "退出文档评审"})
	if exitByAlias.Err != "" || exitByAlias.Metadata["voice_session"] != "end" || modes.IsContinuousActive("cli:local") {
		t.Fatalf("expected dynamic alias exit for doc_review, got %+v", exitByAlias)
	}
}
