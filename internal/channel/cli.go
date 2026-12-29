package channel

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"tars/internal/bus"
)

type SpeakFunc func(ctx context.Context, text string) error
type OutboundInterceptor func(ctx context.Context, msg bus.OutboundMessage) bool

type CLIChannel struct {
	bus         *bus.MessageBus
	outboundCh  <-chan bus.OutboundMessage
	in          io.Reader
	out         io.Writer
	chatID      string
	outMu       sync.Mutex
	confirmMu   sync.Mutex
	confirmCh   chan string
	autoSpeak   atomic.Bool
	speakFn     SpeakFunc
	onTurnDone  func()
	interceptor OutboundInterceptor
}

func NewCLI(b *bus.MessageBus, in io.Reader, out io.Writer) *CLIChannel {
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	return &CLIChannel{bus: b, outboundCh: b.Outbound, in: in, out: out, chatID: "local"}
}

// SetOutboundSource detaches CLI rendering from the raw bus.Outbound so an external
// OutboundDispatcher can route multi-channel replies cleanly in both CLI and daemon modes.
func (c *CLIChannel) SetOutboundSource(ch <-chan bus.OutboundMessage) {
	if ch != nil {
		c.outboundCh = ch
	}
}

func (c *CLIChannel) Name() string        { return "cli" }
func (c *CLIChannel) AutoSpeak() bool     { return c.autoSpeak.Load() }
func (c *CLIChannel) SetAutoSpeak(v bool) { c.autoSpeak.Store(v) }
func (c *CLIChannel) SetSpeaker(fn SpeakFunc, enabled bool) {
	c.speakFn = fn
	c.autoSpeak.Store(enabled)
}
func (c *CLIChannel) SetOnTurnDone(fn func()) {
	c.onTurnDone = fn
}
func (c *CLIChannel) SetOutboundInterceptor(fn OutboundInterceptor) {
	c.interceptor = fn
}

// Confirm prompts the operator without deadlocking stdin reads.
func (c *CLIChannel) Confirm(ctx context.Context, toolName, summary string) (bool, error) {
	ch := make(chan string, 1)
	c.confirmMu.Lock()
	c.confirmCh = ch
	c.confirmMu.Unlock()
	defer func() {
		c.confirmMu.Lock()
		if c.confirmCh == ch {
			c.confirmCh = nil
		}
		c.confirmMu.Unlock()
	}()

	c.outMu.Lock()
	fmt.Fprintf(c.out, "\n[confirm] tool=%s %s\nAllow? [y/N]: ", toolName, summary)
	c.outMu.Unlock()

	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case line, ok := <-ch:
		if !ok {
			return false, io.EOF
		}
		ans := strings.ToLower(strings.TrimSpace(line))
		return ans == "y" || ans == "yes", nil
	}
}

func (c *CLIChannel) Start(ctx context.Context) error {
	subCtx, subCancel := context.WithCancel(ctx)
	outDone, speakDone := make(chan struct{}), make(chan struct{})
	speakCh := make(chan string, 8)
	defer func() {
		subCancel()
		<-outDone
		<-speakDone
	}()

	go func() {
		defer close(speakDone)
		for {
			select {
			case <-subCtx.Done():
				return
			case text := <-speakCh:
				if c.speakFn != nil {
					if err := c.speakFn(subCtx, text); err != nil && subCtx.Err() == nil {
						c.outMu.Lock()
						fmt.Fprintf(c.out, "\n[tts error] %v\nyou> ", err)
						c.outMu.Unlock()
					}
				}
			}
		}
	}()

	c.outMu.Lock()
	fmt.Fprint(c.out, "TARS online. Type /help for fast commands, /quit to exit.\nyou> ")
	c.outMu.Unlock()

	go func() {
		defer close(outDone)
		for {
			select {
			case <-subCtx.Done():
				return
			case msg, ok := <-c.outboundCh:
				if !ok {
					return
				}
				if c.interceptor != nil && c.interceptor(subCtx, msg) {
					continue
				}
				c.outMu.Lock()
				if msg.Err != "" {
					fmt.Fprintf(c.out, "\ntars [error]> %s\n", msg.Err)
				}
				if msg.Text != "" {
					fmt.Fprintf(c.out, "\ntars> %s\n", msg.Text)
				}
				fmt.Fprint(c.out, "you> ")
				c.outMu.Unlock()

				if msg.Text != "" && msg.Err == "" && msg.Metadata["no_auto_speak"] != "1" && c.autoSpeak.Load() && c.speakFn != nil {
					select {
					case speakCh <- msg.Text:
					default:
						if c.onTurnDone != nil {
							c.onTurnDone()
						}
					}
				} else if c.onTurnDone != nil {
					c.onTurnDone()
				}
			}
		}
	}()

	scanner := bufio.NewScanner(c.in)
	for scanner.Scan() {
		line := scanner.Text()
		c.confirmMu.Lock()
		ch := c.confirmCh
		c.confirmCh = nil
		c.confirmMu.Unlock()
		if ch != nil {
			ch <- line
			continue
		}
		text := strings.TrimSpace(line)
		if text == "" {
			c.outMu.Lock()
			fmt.Fprint(c.out, "you> ")
			c.outMu.Unlock()
			continue
		}
		if text == "/quit" || text == "/exit" {
			return nil
		}
		if err := c.bus.PublishInbound(subCtx, bus.InboundMessage{
			Channel: c.Name(), ChatID: c.chatID, SenderID: "local", Text: text,
		}); err != nil {
			return err
		}
	}
	return scanner.Err()
}
