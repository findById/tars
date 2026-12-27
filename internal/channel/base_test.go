package channel_test

import (
	"testing"

	"tars/internal/channel"
)

func TestBaseChannelFailClosedAllowFrom(t *testing.T) {
	empty := channel.NewBaseChannel("telegram", nil)
	if empty.IsAllowed("anyone") {
		t.Fatal("empty allowFrom must reject all external senders")
	}

	restricted := channel.NewBaseChannel("telegram", []string{"user-42"})
	if !restricted.IsAllowed("user-42") {
		t.Fatal("whitelisted sender should be allowed")
	}
	if restricted.IsAllowed("user-99") {
		t.Fatal("non-whitelisted sender must be rejected")
	}
}
