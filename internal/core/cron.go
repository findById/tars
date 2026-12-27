package core

import (
	"context"
	"strings"
	"sync"
	"time"

	"tars/internal/bus"
	"tars/internal/config"
)

type PeriodicTask struct {
	Interval time.Duration
	Fn       func(context.Context)
}

// CronScheduler injects synthetic InboundMessages and executes periodic Go maintenance tasks.
type CronScheduler struct {
	bus   *bus.MessageBus
	jobs  []config.CronJobConfig
	tasks []PeriodicTask
}

func NewCronScheduler(b *bus.MessageBus, jobs []config.CronJobConfig, tasks ...PeriodicTask) *CronScheduler {
	return &CronScheduler{bus: b, jobs: jobs, tasks: tasks}
}

// Run starts all valid cron jobs and periodic tasks and waits for clean exit on ctx cancel.
func (c *CronScheduler) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()

	for _, job := range c.jobs {
		if job.EverySeconds <= 0 || strings.TrimSpace(job.Prompt) == "" {
			continue
		}
		j := job
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(time.Duration(j.EverySeconds) * time.Second)
			defer ticker.Stop()

			chName, chatID := parseSessionTarget(j.SessionKey)
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					_ = c.bus.PublishInbound(ctx, bus.InboundMessage{
						Channel:  chName,
						ChatID:   chatID,
						SenderID: "cron:" + j.Name,
						Text:     j.Prompt,
						Metadata: map[string]string{"cron_job": j.Name},
					})
				}
			}
		}()
	}

	for _, task := range c.tasks {
		if task.Interval <= 0 || task.Fn == nil {
			continue
		}
		t := task
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(t.Interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					t.Fn(ctx)
				}
			}
		}()
	}

	<-ctx.Done()
}

func parseSessionTarget(sessionKey string) (channelName, chatID string) {
	ch, id, ok := strings.Cut(strings.TrimSpace(sessionKey), ":")
	if !ok || ch == "" || id == "" {
		return "cron", "default"
	}
	return ch, id
}
