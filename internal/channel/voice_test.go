package channel_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tars/internal/bus"
	"tars/internal/channel"
	"tars/internal/config"
)

func TestVoiceChannelPublishesCommandAndHandlesPauseResume(t *testing.T) {
	dir := t.TempDir()
	fakeWorker := filepath.Join(dir, "fake_voice.sh")
	script := `#!/bin/sh
echo '{"event":"ready","wake_words":["hey tars","塔斯"]}'
echo '{"event":"wake","word":"塔斯"}'
echo '{"event":"command","text":"今天有什么待办"}'
`
	if err := os.WriteFile(fakeWorker, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	msgBus := bus.New(4)
	var out bytes.Buffer
	vc := channel.NewVoice(msgBus, config.VoiceConfig{Enabled: true, Command: fakeWorker}, &out)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- vc.Start(ctx) }()

	select {
	case msg := <-msgBus.Inbound:
		if msg.Text != "今天有什么待办" || msg.SenderID != "voice" {
			t.Fatalf("unexpected voice inbound message: %+v", msg)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("voice command did not arrive on MessageBus.Inbound")
	}

	vc.Pause()
	vc.Resume()
	if err := <-done; err != nil {
		t.Fatalf("voice channel exited with error: %v", err)
	}
}
