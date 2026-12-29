package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"tars/internal/provider"
)

type SessionMeta struct {
	Key          string `json:"key"`
	Title        string `json:"title"`
	Preview      string `json:"preview"`
	MessageCount int    `json:"message_count"`
	UpdatedAt    string `json:"updated_at"`
}

// FileSessionStore persists per-session message histories as JSON files with a sliding window
// plus a lightweight index.json for fast multi-session listing in the Web Console.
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

func (s *FileSessionStore) indexPath() string {
	return filepath.Join(s.dir, "index.json")
}

func (s *FileSessionStore) readIndexLocked() map[string]SessionMeta {
	out := make(map[string]SessionMeta)
	data, err := os.ReadFile(s.indexPath())
	if err != nil {
		return out
	}
	_ = json.Unmarshal(data, &out)
	return out
}

func (s *FileSessionStore) writeIndexLocked(idx map[string]SessionMeta) {
	data, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return
	}
	tmp := s.indexPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		_ = os.Rename(tmp, s.indexPath())
	}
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
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}

	idx := s.readIndexLocked()
	meta := idx[sessionKey]
	meta.Key = sessionKey
	meta.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	count := 0
	for _, m := range trimmed {
		if m.Role == "user" || (m.Role == "assistant" && strings.TrimSpace(m.Content) != "") {
			count++
			if meta.Title == "" && m.Role == "user" {
				meta.Title = clipRunes(m.Content, 36)
			}
			meta.Preview = clipRunes(m.Content, 64)
		}
	}
	if meta.Title == "" {
		meta.Title = strings.TrimPrefix(sessionKey, "web:")
	}
	meta.MessageCount = count
	idx[sessionKey] = meta
	s.writeIndexLocked(idx)
	return nil
}

func (s *FileSessionStore) ListSessions(prefix string) ([]SessionMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := s.readIndexLocked()
	out := make([]SessionMeta, 0, len(idx))
	for key, meta := range idx {
		if prefix != "" && !strings.HasPrefix(key, prefix) {
			continue
		}
		if meta.Key == "" {
			meta.Key = key
		}
		out = append(out, meta)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].UpdatedAt != out[j].UpdatedAt {
			return out[i].UpdatedAt > out[j].UpdatedAt
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

func (s *FileSessionStore) Delete(sessionKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_ = os.Remove(s.sessionPath(sessionKey))
	idx := s.readIndexLocked()
	delete(idx, sessionKey)
	s.writeIndexLocked(idx)
	return nil
}

func clipRunes(s string, maxLen int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	r := []rune(clean)
	if len(r) > maxLen {
		return string(r[:maxLen]) + "..."
	}
	return clean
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
