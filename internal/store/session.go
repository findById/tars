package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"tars/internal/provider"
)

// FileSessionStore persists per-session message histories as JSON files with a sliding window.
type FileSessionStore struct {
	dir    string
	window int
	mu     sync.Mutex
}

func NewFileSessionStore(workspace string, window int) (*FileSessionStore, error) {
	if window <= 0 {
		window = 20
	}
	dir := filepath.Join(workspace, "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create sessions dir: %w", err)
	}
	return &FileSessionStore{dir: dir, window: window}, nil
}

func (s *FileSessionStore) sessionPath(sessionKey string) string {
	sum := sha256.Sum256([]byte(sessionKey))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:12])+".json")
}

func (s *FileSessionStore) Load(sessionKey string) ([]provider.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.sessionPath(sessionKey))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var msgs []provider.Message
	if err := json.Unmarshal(data, &msgs); err != nil {
		return nil, fmt.Errorf("decode session %q: %w", sessionKey, err)
	}
	return TrimWindow(msgs, s.window), nil
}

func (s *FileSessionStore) Save(sessionKey string, messages []provider.Message) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	trimmed := TrimWindow(messages, s.window)
	data, err := json.MarshalIndent(trimmed, "", "  ")
	if err != nil {
		return err
	}
	dst := s.sessionPath(sessionKey)
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// TrimWindow keeps at most window messages while never leaving orphan leading "tool" messages.
func TrimWindow(messages []provider.Message, window int) []provider.Message {
	if window > 0 && len(messages) > window {
		messages = messages[len(messages)-window:]
	}
	// Never start a history slice with an orphan tool response (or non-user fragment).
	start := 0
	for start < len(messages) && messages[start].Role == "tool" {
		start++
	}
	return append([]provider.Message(nil), messages[start:]...)
}
