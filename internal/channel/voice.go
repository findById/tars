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
	Event     string   `json:"event"`
	Word      string   `json:"word,omitempty"`
	Text      string   `json:"text,omitempty"`
	Error     string   `json:"error,omitempty"`
	WakeWords []string `json:"wake_words,omitempty"`
}

// VoiceChannel bridges the isolated Python wake-word + STT listener into MessageBus.Inbound
// and supports half-duplex Pause/Resume while TTS audio is playing.
type VoiceChannel struct {
	bus     *bus.MessageBus
	cfg     config.VoiceConfig
	out     io.Writer
	stdinMu sync.Mutex
	stdin   io.WriteCloser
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
