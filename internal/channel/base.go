package channel

import (
	"context"
	"strings"
)

type Channel interface {
	Name() string
	Start(ctx context.Context) error
}

// BaseChannel enforces a fail-closed allowFrom whitelist for external channels.
// When allowFrom is empty, all external senders are denied by default.
type BaseChannel struct {
	name      string
	allowFrom map[string]struct{}
}

func NewBaseChannel(name string, allowFrom []string) BaseChannel {
	m := make(map[string]struct{}, len(allowFrom))
	for _, id := range allowFrom {
		id = strings.TrimSpace(id)
		if id != "" {
			m[id] = struct{}{}
		}
	}
	return BaseChannel{name: name, allowFrom: m}
}

func (b BaseChannel) Name() string {
	return b.name
}

func (b BaseChannel) IsAllowed(senderID string) bool {
	if len(b.allowFrom) == 0 {
		return false
	}
	_, ok := b.allowFrom[strings.TrimSpace(senderID)]
	return ok
}
