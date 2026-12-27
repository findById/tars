package core_test

import (
	"context"
	"testing"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/core"
)

func TestCronSchedulerDeliversSyntheticInboundAndExitsCleanly(t *testing.T) {
	msgBus := bus.New(8)
	sched := core.NewCronScheduler(msgBus, []config.CronJobConfig{
		{
			Name:         "heartbeat",
			EverySeconds: 1,
			SessionKey:   "cli:local",
			Prompt:       "/status",
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sched.Run(ctx)
	}()

	select {
	case msg := <-msgBus.Inbound:
		if msg.Channel != "cli" || msg.ChatID != "local" || msg.Text != "/status" {
			t.Fatalf("unexpected cron message: %+v", msg)
		}
		if msg.Metadata["cron_job"] != "heartbeat" {
			t.Fatalf("missing cron_job metadata: %+v", msg.Metadata)
		}
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("cron job did not fire within 3s")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cron scheduler did not exit cleanly after context cancel")
	}
}
