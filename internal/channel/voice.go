package channel

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"

	"tars/internal/bus"
	"tars/internal/config"
)

type voiceEvent struct {
	Event      string   `json:"event"`
	Word       string   `json:"word,omitempty"`
	Text       string   `json:"text,omitempty"`
	Error      string   `json:"error,omitempty"`
	WakeWords  []string `json:"wake_words,omitempty"`
	Continuous bool     `json:"continuous,omitempty"`
	Seconds    float64  `json:"seconds,omitempty"`
}

// VoiceChannel bridges the isolated Python wake-word + STT listener into MessageBus.Inbound
// and supports half-duplex Pause/Resume and wake-free continuous mode for active skills.
type VoiceChannel struct {
	bus        *bus.MessageBus
	cfg        config.VoiceConfig
	out        io.Writer
	stdinMu    sync.Mutex
	stdin      io.WriteCloser
	continuous bool
}

func NewVoice(b *bus.MessageBus, cfg config.VoiceConfig, out io.Writer) *VoiceChannel {
	if out == nil {
		out = os.Stdout
	}
	return &VoiceChannel{bus: b, cfg: cfg, out: out}
}

func (v *VoiceChannel) Name() string { return "voice" }

func (v *VoiceChannel) Pause()  { v.sendControl("pause") }
func (v *VoiceChannel) Resume() { v.sendControl("resume") }

// EndSession terminates continuous/follow-up listening so the next resume drops straight to wake-word IDLE.
func (v *VoiceChannel) EndSession() {
	v.stdinMu.Lock()
	v.continuous = false
	stdin := v.stdin
	v.stdinMu.Unlock()
	if stdin != nil {
		v.sendControl("end_session")
	}
}

// SetContinuous toggles wake-free continuous listening (e.g. while in English Tutor or a Skill mode).
func (v *VoiceChannel) SetContinuous(enabled bool) {
	v.stdinMu.Lock()
	v.continuous = enabled
	stdin := v.stdin
	v.stdinMu.Unlock()
	if stdin != nil {
		if enabled {
			v.sendControl("continuous_on")
		} else {
			v.sendControl("continuous_off")
		}
	}
}

func (v *VoiceChannel) sendControl(cmd string) {
	v.stdinMu.Lock()
	defer v.stdinMu.Unlock()
	if v.stdin != nil {
		_, _ = io.WriteString(v.stdin, cmd+"\n")
	}
}

func (v *VoiceChannel) Start(ctx context.Context) error {
	if !v.cfg.Enabled || strings.TrimSpace(v.cfg.Command) == "" {
		return nil
	}
	cmd := exec.CommandContext(ctx, v.cfg.Command, v.cfg.Args...)
	cmd.Env = config.SanitizedEnv([]string{"TARS_CONFIG", "TARS_MODELS_DIR"}, nil)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("voice stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("voice stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start voice listener: %w", err)
	}

	v.stdinMu.Lock()
	v.stdin = stdinPipe
	v.stdinMu.Unlock()

	defer func() {
		v.sendControl("quit")
		v.stdinMu.Lock()
		if v.stdin != nil {
			_ = v.stdin.Close()
			v.stdin = nil
		}
		v.stdinMu.Unlock()
		_ = cmd.Wait()
	}()

	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev voiceEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		switch ev.Event {
		case "ready":
			fmt.Fprintf(v.out, "\n[voice] wake listener active: %v\nyou> ", ev.WakeWords)
			v.stdinMu.Lock()
			wantCont := v.continuous
			v.stdinMu.Unlock()
			if wantCont {
				v.sendControl("continuous_on")
			}
		case "mode":
			if ev.Continuous {
				fmt.Fprintf(v.out, "\n[voice] continuous conversation mode ON (no wake word needed)\nyou> ")
			} else {
				fmt.Fprintf(v.out, "\n[voice] continuous conversation mode OFF (back to wake-word mode)\nyou> ")
			}
		case "followup_start":
			fmt.Fprintf(v.out, "\n[voice] follow-up window active (%.0fs — speak directly or say \"bye\" / \"拜拜\")\nyou> ", ev.Seconds)
		case "followup_timeout":
			fmt.Fprintf(v.out, "\n[voice] follow-up window ended -> back to wake-word idle.\nyou> ")
		case "session_ended":
			fmt.Fprintf(v.out, "\n[voice] conversation ended -> back to wake-word idle.\nyou> ")
		case "heard":
			if text := strings.TrimSpace(ev.Text); text != "" {
				fmt.Fprintf(v.out, "\n[voice heard] %q (say \"塔斯\" or \"Hey TARS\" to wake)\nyou> ", text)
			}
		case "wake":
			fmt.Fprintf(v.out, "\n[voice] woken by %q — listening...\n", ev.Word)
		case "timeout":
			fmt.Fprintf(v.out, "\n[voice] no command heard, back to idle.\nyou> ")
		case "command":
			text := strings.TrimSpace(ev.Text)
			if text == "" {
				continue
			}
			fmt.Fprintf(v.out, "\n[voice]> %s\n", text)
			if err := v.bus.PublishInbound(ctx, bus.InboundMessage{
				Channel:  "cli",
				ChatID:   "local",
				SenderID: "voice",
				Text:     text,
				Metadata: map[string]string{"source": "voice"},
			}); err != nil {
				return err
			}
		case "error":
			fmt.Fprintf(v.out, "\n[voice error] %s\nyou> ", ev.Error)
		}
	}
	return scanner.Err()
}
