package bus

import (
	"context"
	"time"
)

type InboundMessage struct {
	Channel   string
	ChatID    string
	SenderID  string
	Text      string
	Metadata  map[string]string
	CreatedAt time.Time
}

func (m InboundMessage) SessionKey() string {
	return m.Channel + ":" + m.ChatID
}

type OutboundMessage struct {
	Channel  string
	ChatID   string
	Text     string
	Err      string
	Metadata map[string]string
}

// MessageBus decouples all input/output channels from the core agent loop.
type MessageBus struct {
	Inbound  chan InboundMessage
	Outbound chan OutboundMessage
}

func New(buffer int) *MessageBus {
	if buffer <= 0 {
		buffer = 64
	}
	return &MessageBus{
		Inbound:  make(chan InboundMessage, buffer),
		Outbound: make(chan OutboundMessage, buffer),
	}
}

func (b *MessageBus) PublishInbound(ctx context.Context, msg InboundMessage) error {
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now()
	}
	select {
	case b.Inbound <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *MessageBus) PublishOutbound(ctx context.Context, msg OutboundMessage) error {
	select {
	case b.Outbound <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
