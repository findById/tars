package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"tars/internal/bus"
	"tars/internal/channel"
	"tars/internal/config"
	"tars/internal/core"
	mcpbridge "tars/internal/mcp"
	"tars/internal/plugin"
	"tars/internal/provider"
	"tars/internal/store"
	"tars/internal/tools"
	"tars/internal/web"
)

const (
	defaultSoulMD        = "# TARS — Tactical Local AI Assistant\n\n## Personality Parameters\n- honesty: 90%\n- humor: 75%\n\n## Directives\n1. Calm, direct, factual; state uncertainty plainly.\n2. Understated dry humor only when it does not obscure facts.\n3. Respect confirmation gates and workspace boundaries.\n4. Load on-demand skills with `read_file` only when needed.\n"
	defaultUserMD        = "# User Profile\n\n- Style: concise, technical, direct\n"
	defaultMemoryMD      = "# Long-Term Memory\n\n- Durable preferences and recurring facts (truncated at 8,000 chars).\n"
	defaultSampleSkillMD = "---\nname: document_triage\ndescription: Summarize scanned PDFs or images via the OCR worker and index them in the knowledge vault.\nalways: false\n---\n# Document Triage\n1. Call the mounted OCR MCP tool or `/ingest`.\n2. Summarize key facts and cite page numbers.\n"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "tars: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "init":
			return runInit(args[1:])
		case "plugin":
			return runPluginCLI(args[1:])
		case "backup":
			return runBackupCLI(args[1:])
		case "restore":
			return runRestoreCLI(args[1:])
		}
	}

	fs := flag.NewFlagSet("tars", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path to config.json (default ~/.tars/config.json)")
	workspace := fs.String("workspace", "", "override workspace directory")
	speakFlag := fs.Bool("speak", false, "automatically speak replies aloud via mounted TTS worker")
	voiceFlag := fs.Bool("voice", false, "enable microphone wake-word + voice command listener")
	skillFlag := fs.String("skill", "", "start directly in a specific installed skill mode (e.g. document_triage)")
	webFlag := fs.Bool("web", false, "enable embedded local Web Console (PWA) on web.listen_addr")
	daemonFlag := fs.Bool("daemon", false, "run headless without reading stdin (suitable for background/user-space daemon)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if *workspace != "" {
		cfg.Workspace = config.ExpandHome(*workspace)
	}
	if *speakFlag {
		cfg.AutoSpeak = true
	}
	if *voiceFlag {
		cfg.Voice.Enabled = true
	}
	if strings.TrimSpace(*skillFlag) != "" {
		cfg.DefaultSkill = strings.TrimSpace(*skillFlag)
	}
	if *webFlag {
		cfg.Web.Enabled = true
	}
	if err := os.MkdirAll(cfg.Workspace, 0o755); err != nil {
		return fmt.Errorf("ensure workspace: %w", err)
	}

	db, err := store.OpenSQLite(cfg.DBPath, cfg.LLM.APIKey, cfg.Bridge.Token, cfg.Siri.Token, cfg.Web.Token)
	if err != nil {
		return fmt.Errorf("open sqlite: %w", err)
	}
	defer db.Close()

	sessions, err := store.NewFileSessionStore(cfg.Workspace, cfg.SessionWindow)
	if err != nil {
		return fmt.Errorf("init session store: %w", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	msgBus := bus.New(64)
	var cli *channel.CLIChannel
	var cliOutbound chan bus.OutboundMessage
	if !*daemonFlag {
		cli = channel.NewCLI(msgBus, os.Stdin, os.Stdout)
		cliOutbound = make(chan bus.OutboundMessage, 64)
		cli.SetOutboundSource(cliOutbound)
	}

	// Channel-aware confirmation gate: never hang on stdin for headless/remote channels.
	confirmFn := makeChannelAwareConfirm(*daemonFlag, cli)
	reg := tools.NewRegistry(confirmFn, db, cfg.LLM.APIKey, cfg.Bridge.Token, cfg.Siri.Token, cfg.Web.Token)
	tools.RegisterBuiltins(reg, cfg.Workspace, db)

	bridge := mcpbridge.NewBridge()
	defer bridge.Close()
	for _, srv := range cfg.MCPServers {
		mCtx, mCancel := context.WithTimeout(ctx, 15*time.Second)
		if _, err := bridge.MountServer(mCtx, srv, reg); err != nil {
			fmt.Fprintf(os.Stderr, "[warn] mcp server %q skipped: %s\n", srv.Name, config.Redact(err.Error(), cfg.LLM.APIKey))
		}
		mCancel()
	}

	// Discover declarative out-of-process plugins under ~/.tars/plugins/*/plugin.json.
	loadedPlugins, pluginErrs := plugin.Discover(plugin.DefaultDir())
	for _, pErr := range pluginErrs {
		fmt.Fprintf(os.Stderr, "[warn] %v\n", pErr)
	}
	var pluginSkillDirs []string
	for _, p := range loadedPlugins {
		if !p.Manifest.IsEnabled() {
			continue
		}
		if srv, ok := p.ToMCPServer(); ok {
			mCtx, mCancel := context.WithTimeout(ctx, 15*time.Second)
			if _, err := bridge.MountServer(mCtx, srv, reg); err != nil {
				fmt.Fprintf(os.Stderr, "[warn] plugin %q skipped: %s\n", p.Manifest.Name, config.Redact(err.Error(), cfg.LLM.APIKey))
			}
			mCancel()
		}
		if dir, err := p.ResolveSkillsDir(); err == nil && dir != "" {
			pluginSkillDirs = append(pluginSkillDirs, dir)
		}
	}

	ctxBuilder := core.NewContextBuilder(cfg.Workspace, pluginSkillDirs...)
	router := core.NewFastPathRouter(cfg, db, reg, bridge.ToolCount, ctxBuilder.SoulParams)
	ingestor := core.NewIngestor(cfg.Workspace, db, reg)
	router.SetIngestor(ingestor)
	modes := core.NewModeController(ctxBuilder.Skills, cfg.DefaultSkill)
	router.SetModes(modes)
	var voiceCh *channel.VoiceChannel
	if cfg.Voice.Enabled {
		voiceCh = channel.NewVoice(msgBus, cfg.Voice, os.Stdout)
		if cfg.DefaultSkill != "" {
			voiceCh.SetContinuous(true)
		}
	}
	if cli != nil {
		cli.SetSpeaker(func(sCtx context.Context, text string) error {
			if voiceCh != nil {
				voiceCh.Pause()
				defer voiceCh.Resume()
			}
			_, err := router.Speak(sCtx, "cli:local", text)
			return err
		}, !router.IsMuted())
		if voiceCh != nil {
			cli.SetOnTurnDone(voiceCh.Resume)
		}
		router.SetVoiceControl(cli.AutoSpeak, cli.SetAutoSpeak)
	}
	runner := core.NewAgentRunner(provider.NewClient(cfg.LLM), reg, cfg.LLM.MaxIterations)
	turnTimeout := time.Duration(cfg.LLM.TimeoutSec*3) * time.Second
	loop := core.NewAgentLoop(
		msgBus, runner,
		core.WithSessionStore(sessions),
		core.WithFastRouter(router),
		core.WithPromptBuilder(ctxBuilder),
		core.WithModes(modes),
		core.WithWorkspace(cfg.Workspace),
		core.WithTurnTimeout(turnTimeout),
	)

	var bridgeCh *channel.BridgeHTTPChannel
	if cfg.Bridge.Enabled {
		br, brErr := channel.NewBridgeHTTP(msgBus, cfg.Bridge, func() channel.BridgeStates {
			return channel.BridgeStates{Muted: router.IsMuted()}
		})
		if brErr != nil {
			return fmt.Errorf("invalid bridge config: %s", config.Redact(brErr.Error(), cfg.Bridge.Token))
		}
		bridgeCh = br
		router.SetStateSyncer(func(origin string, muted bool) {
			bridgeCh.SyncStates(origin, channel.BridgeStates{Muted: muted})
		})
	}

	var siriSrv *channel.SiriServer
	var cronTasks []core.PeriodicTask
	if cfg.Siri.Enabled {
		siriFallback := func(_ context.Context, out bus.OutboundMessage) {
			reqID := ""
			if out.Metadata != nil {
				reqID = out.Metadata["request_id"]
			}
			status, summary := "async_ok", out.Text
			if out.Err != "" {
				status, summary = "async_error", out.Err
			}
			_ = db.LogAudit(store.AuditEntry{
				SessionKey:  "siri:" + out.ChatID,
				ToolName:    "siri_async_fallback",
				ArgsSummary: config.Redact(fmt.Sprintf("request_id=%s reply=%s", reqID, summary), cfg.LLM.APIKey, cfg.Siri.Token),
				Status:      status,
			})
			fmt.Fprintf(os.Stderr, "[siri async fallback] request_id=%s status=%s\n", reqID, status)
		}
		ss, sErr := channel.NewSiriServer(msgBus, cfg.Siri, siriFallback)
		if sErr != nil {
			return fmt.Errorf("invalid siri config: %s", config.Redact(sErr.Error(), cfg.Siri.Token))
		}
		siriSrv = ss
		if cfg.Siri.TLSCert != "" {
			checkCert := func(_ context.Context) {
				if st, inserted, cErr := channel.CheckAndRecordCertExpiry(cfg.Siri.TLSCert, time.Now(), cfg.Siri.CertWarnDays, db); cErr != nil {
					fmt.Fprintf(os.Stderr, "[warn] siri cert expiry check failed: %v\n", cErr)
				} else if inserted {
					fmt.Fprintf(os.Stderr, "[warn] %s\n", st.TodoText)
				}
			}
			checkCert(ctx)
			cronTasks = append(cronTasks, core.PeriodicTask{Interval: 24 * time.Hour, Fn: checkCert})
		}
	}

	var webSrv *web.Server
	if cfg.Web.Enabled {
		ws, wErr := web.NewServer(web.Dependencies{
			Config:      cfg,
			DB:          db,
			Sessions:    sessions,
			Ingestor:    ingestor,
			Loop:        loop,
			ToolCountFn: bridge.ToolCount,
			SkillsFn:    ctxBuilder.Skills,
			StopAudioFn: router.StopSpeaking,
			PluginsDir:  plugin.DefaultDir(),
		})
		if wErr != nil {
			return fmt.Errorf("invalid web config: %s", config.Redact(wErr.Error(), cfg.Web.Token))
		}
		webSrv = ws
		if cfg.Web.TLSCert != "" && cfg.Web.TLSCert != cfg.Siri.TLSCert {
			checkWebCert := func(_ context.Context) {
				if st, inserted, cErr := channel.CheckAndRecordCertExpiry(cfg.Web.TLSCert, time.Now(), cfg.Web.CertWarnDays, db); cErr != nil {
					fmt.Fprintf(os.Stderr, "[warn] web cert expiry check failed: %v\n", cErr)
				} else if inserted {
					fmt.Fprintf(os.Stderr, "[warn] %s\n", st.TodoText)
				}
			}
			checkWebCert(ctx)
			cronTasks = append(cronTasks, core.PeriodicTask{Interval: 24 * time.Hour, Fn: checkWebCert})
		}
	}

	var inboxWatcher *core.InboxWatcher
	if cfg.Web.WatchInboxSec > 0 {
		inboxWatcher = core.NewInboxWatcher(ingestor, time.Duration(cfg.Web.WatchInboxSec)*time.Second, func(msg string) {
			fmt.Fprintln(os.Stderr, msg)
		})
	}

	// Independent outbound dispatcher decouples Siri/Bridge/Daemon replies from interactive CLI.
	dispatchDone := make(chan struct{})
	go func() {
		defer close(dispatchDone)
		for {
			select {
			case <-ctx.Done():
				return
			case out, ok := <-msgBus.Outbound:
				if !ok {
					return
				}
				if voiceCh != nil && out.Metadata != nil {
					if out.Metadata["voice_session"] == "end" {
						voiceCh.EndSession()
					} else {
						switch out.Metadata["voice_continuous"] {
						case "on":
							voiceCh.SetContinuous(true)
						case "off":
							voiceCh.SetContinuous(false)
						}
					}
				}
				switch {
				case out.Channel == "siri" && siriSrv != nil:
					siriSrv.DeliverOutbound(ctx, out)
				case cliOutbound != nil:
					select {
					case cliOutbound <- out:
					case <-ctx.Done():
						return
					}
				default:
					if out.Err != "" {
						fmt.Fprintf(os.Stderr, "[daemon %s:%s error] %s\n", out.Channel, out.ChatID, config.Redact(out.Err, cfg.LLM.APIKey, cfg.Bridge.Token, cfg.Siri.Token))
						if out.Channel == "cli" && voiceCh != nil {
							voiceCh.Resume()
						}
					} else if out.Text != "" {
						fmt.Fprintf(os.Stdout, "[daemon %s:%s] %s\n", out.Channel, out.ChatID, out.Text)
						shouldSpeak := !router.IsMuted() && (out.Metadata == nil || out.Metadata["no_auto_speak"] != "1") &&
							((out.Channel == "cli" && voiceCh != nil) || (out.Channel == "bridge" && strings.HasPrefix(out.Text, "TARS Briefing")))
						if shouldSpeak {
							if voiceCh != nil {
								voiceCh.Pause()
							}
							sCtx, sCancel := context.WithTimeout(ctx, 25*time.Second)
							if _, sErr := router.Speak(sCtx, "daemon:tts", out.Text); sErr != nil && ctx.Err() == nil {
								fmt.Fprintf(os.Stderr, "[warn] daemon TTS skipped: %v\n", sErr)
							}
							sCancel()
							if voiceCh != nil {
								voiceCh.Resume()
							}
						} else if out.Channel == "cli" && voiceCh != nil {
							voiceCh.Resume()
						}
					} else if out.Channel == "cli" && voiceCh != nil {
						voiceCh.Resume()
					}
				}
			}
		}
	}()

	loopDone, cronDone, voiceDone, bridgeDone, siriDone, webDone, watcherDone := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { defer close(loopDone); _ = loop.Run(ctx) }()
	go func() { defer close(cronDone); core.NewCronScheduler(msgBus, cfg.Cron, cronTasks...).Run(ctx) }()
	go func() {
		defer close(voiceDone)
		if voiceCh != nil {
			if vErr := voiceCh.Start(ctx); vErr != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "[warn] voice listener stopped: %v\n", vErr)
			}
		}
	}()
	go func() {
		defer close(bridgeDone)
		if bridgeCh != nil {
			if bErr := bridgeCh.Start(ctx); bErr != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "[warn] bridge http stopped: %s\n", config.Redact(bErr.Error(), cfg.Bridge.Token))
			}
		}
	}()
	go func() {
		defer close(siriDone)
		if siriSrv != nil {
			if sErr := siriSrv.Run(ctx); sErr != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "[warn] siri http stopped: %s\n", config.Redact(sErr.Error(), cfg.Siri.Token))
			}
		}
	}()
	go func() {
		defer close(webDone)
		if webSrv != nil {
			scheme := "http"
			if webSrv.TLSEnabled() {
				scheme = "https"
			}
			fmt.Fprintf(os.Stdout, "[web] local console listening at %s://%s\n", scheme, cfg.Web.ListenAddr)
			if wErr := webSrv.Run(ctx); wErr != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "[warn] web console stopped: %s\n", config.Redact(wErr.Error(), cfg.Web.Token))
			}
		}
	}()
	go func() {
		defer close(watcherDone)
		if inboxWatcher != nil {
			inboxWatcher.Run(ctx)
		}
	}()

	if *daemonFlag {
		fmt.Fprintf(os.Stdout, "TARS daemon online (web=%v, bridge=%v, siri=%v, mcp_tools=%d). Send SIGINT/SIGTERM to stop.\n",
			webSrv != nil, bridgeCh != nil, siriSrv != nil, bridge.ToolCount())
		<-ctx.Done()
		err = nil
	} else {
		err = cli.Start(ctx)
	}
	cancel()
	<-watcherDone
	<-webDone
	<-siriDone
	<-bridgeDone
	<-voiceDone
	<-cronDone
	<-loopDone
	<-dispatchDone
	return err
}

func makeChannelAwareConfirm(daemon bool, cli *channel.CLIChannel) tools.ConfirmFunc {
	return func(ctx context.Context, toolName, summary string) (bool, error) {
		sessionKey := tools.SessionKeyFromContext(ctx)
		if daemon || cli == nil || !strings.HasPrefix(sessionKey, "cli:") {
			return false, errors.New("high-risk tool requires interactive CLI confirmation (blocked on remote/daemon channel)")
		}
		return cli.Confirm(ctx, toolName, summary)
	}
}

func runInit(args []string) error {
	fs := flag.NewFlagSet("tars init", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path to write config.json")
	workspace := fs.String("workspace", "", "workspace directory to initialize")
	if err := fs.Parse(args); err != nil {
		return err
	}

	targetCfg := config.DefaultConfigPath()
	if *cfgPath != "" {
		targetCfg = config.ExpandHome(*cfgPath)
	}
	cfg := config.Default()
	if *workspace != "" {
		cfg.Workspace = *workspace
	}
	cfg.Workspace = config.ExpandHome(cfg.Workspace)
	cfg.DBPath = filepath.Join(filepath.Dir(targetCfg), "tars.db")

	for path, content := range map[string]string{
		filepath.Join(cfg.Workspace, "SOUL.md"):                               defaultSoulMD,
		filepath.Join(cfg.Workspace, "USER.md"):                               defaultUserMD,
		filepath.Join(cfg.Workspace, "memory", "MEMORY.md"):                   defaultMemoryMD,
		filepath.Join(cfg.Workspace, "skills", "document_triage", "SKILL.md"): defaultSampleSkillMD,
	} {
		if err := writeIfAbsent(path, content, 0o644); err != nil {
			return err
		}
	}
	rawCfg, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := writeIfAbsent(targetCfg, string(rawCfg)+"\n", 0o600); err != nil {
		return err
	}
	fmt.Printf("Initialized TARS workspace at %s\nConfig file: %s\n", cfg.Workspace, targetCfg)
	return nil
}

func writeIfAbsent(path, content string, perm os.FileMode) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), perm)
}

func runPluginCLI(args []string) error {
	fs := flag.NewFlagSet("plugin", flag.ContinueOnError)
	dirFlag := fs.String("dir", "", "override plugins directory (default ~/.tars/plugins)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	sub := "list"
	if len(rest) > 0 {
		sub = strings.ToLower(strings.TrimSpace(rest[0]))
	}
	root := plugin.DefaultDir()
	if strings.TrimSpace(*dirFlag) != "" {
		root = config.ExpandHome(*dirFlag)
	}

	switch sub {
	case "list":
		plugins, errs := plugin.Discover(root)
		if len(plugins) == 0 && len(errs) == 0 {
			fmt.Printf("No plugins installed in %s\n", root)
			return nil
		}
		for _, p := range plugins {
			state := "enabled"
			if !p.Manifest.IsEnabled() {
				state = "disabled"
			}
			fmt.Printf("%-20s kind=%-6s state=%-8s version=%s\n", p.Manifest.Name, p.Manifest.Kind, state, p.Manifest.Version)
		}
		for _, err := range errs {
			fmt.Fprintf(os.Stderr, "[invalid] %v\n", err)
		}
		return nil
	case "enable", "disable":
		if len(rest) < 2 || strings.TrimSpace(rest[1]) == "" {
			return fmt.Errorf("usage: tars plugin %s <name>", sub)
		}
		enabled := sub == "enable"
		if err := plugin.SetEnabled(root, strings.TrimSpace(rest[1]), enabled); err != nil {
			return err
		}
		fmt.Printf("Plugin %q %sd.\n", strings.TrimSpace(rest[1]), sub)
		return nil
	case "doctor":
		diags := plugin.Doctor(root)
		if len(diags) == 0 {
			fmt.Printf("Plugin doctor: no plugins found in %s\n", root)
			return nil
		}
		failed := 0
		for _, d := range diags {
			status := "OK"
			if !d.OK {
				status = "FAIL"
				failed++
			}
			fmt.Printf("[%s] %-20s kind=%-6s enabled=%v\n", status, d.Name, d.Kind, d.Enabled)
			for _, m := range d.Messages {
				fmt.Printf("     - %s\n", m)
			}
		}
		if failed > 0 {
			return fmt.Errorf("%d plugin(s) failed doctor check", failed)
		}
		return nil
	default:
		return errors.New("usage: tars plugin [--dir <path>] {list|enable <name>|disable <name>|doctor}")
	}
}

func runBackupCLI(args []string) error {
	fs := flag.NewFlagSet("tars backup", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path to config.json (default ~/.tars/config.json)")
	outFlag := fs.String("out", "", "destination .tar.gz path (default ~/.tars/backups/tars-vault-<timestamp>.tar.gz)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	dest := strings.TrimSpace(*outFlag)
	if dest == "" {
		baseDir := filepath.Dir(cfg.DBPath)
		dest = filepath.Join(baseDir, "backups", fmt.Sprintf("tars-vault-%s.tar.gz", time.Now().Format("20060102-150405")))
	} else {
		dest = config.ExpandHome(dest)
	}
	manifest, err := store.BackupVault(nil, cfg.Workspace, cfg.DBPath, dest)
	if err != nil {
		return err
	}
	fmt.Printf("Backup created: %s (%d files, %d bytes, sha256 manifest verified)\n", dest, manifest.FileCount, manifest.TotalBytes)
	return nil
}

func runRestoreCLI(args []string) error {
	fs := flag.NewFlagSet("tars restore", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "path to config.json (default ~/.tars/config.json)")
	wsFlag := fs.String("workspace", "", "override target workspace directory")
	dbFlag := fs.String("db", "", "override target sqlite db path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) == 0 || strings.TrimSpace(rest[0]) == "" {
		return errors.New("usage: tars restore [--config <path>] [--workspace <dir>] [--db <file>] <backup.tar.gz>")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	targetWS := cfg.Workspace
	if strings.TrimSpace(*wsFlag) != "" {
		targetWS = config.ExpandHome(*wsFlag)
	}
	targetDB := cfg.DBPath
	if strings.TrimSpace(*dbFlag) != "" {
		targetDB = config.ExpandHome(*dbFlag)
	}
	archive := config.ExpandHome(rest[0])
	manifest, err := store.RestoreVault(archive, targetWS, targetDB)
	if err != nil {
		return err
	}
	fmt.Printf("Restored %d files (%d bytes) into workspace=%s db=%s (checksums verified)\n", manifest.FileCount, manifest.TotalBytes, targetWS, targetDB)
	return nil
}
