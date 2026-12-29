package web

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"tars/internal/bus"
	"tars/internal/config"
	"tars/internal/core"
)

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.deps.Loop == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "agent loop unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
	var req struct {
		Text    string `json:"text"`
		Session string `json:"session"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "text is required"})
		return
	}
	chatID := normalizeWebChatID(req.Session)
	out := s.deps.Loop.HandleMessage(r.Context(), bus.InboundMessage{
		Channel:  "web",
		SenderID: "web_user",
		ChatID:   chatID,
		Text:     text,
	})
	if out.Err != "" {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": config.Redact(out.Err, s.deps.Config.LLM.APIKey, s.deps.Config.Web.Token)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reply": out.Text, "session": "web:" + chatID})
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.deps.Loop == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "agent loop unavailable"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
	var req struct {
		Text    string `json:"text"`
		Session string `json:"session"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "text is required"})
		return
	}
	chatID := normalizeWebChatID(req.Session)

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	flusher, canFlush := w.(http.Flusher)
	sendEvent := func(ev core.StreamEvent) {
		raw, err := json.Marshal(ev)
		if err != nil {
			return
		}
		_, _ = io.WriteString(w, "data: ")
		_, _ = w.Write(raw)
		_, _ = io.WriteString(w, "\n\n")
		if canFlush {
			flusher.Flush()
		}
	}

	msg := bus.InboundMessage{
		Channel:  "web",
		SenderID: "web_user",
		ChatID:   chatID,
		Text:     text,
	}

	var out bus.OutboundMessage
	if streamer, ok := s.deps.Loop.(StreamingChatHandler); ok {
		out = streamer.HandleMessageStream(r.Context(), msg, sendEvent)
	} else {
		out = s.deps.Loop.HandleMessage(r.Context(), msg)
		if out.Err == "" && out.Text != "" {
			sendEvent(core.StreamEvent{Type: "delta", Text: out.Text})
		}
	}

	if out.Err != "" {
		sendEvent(core.StreamEvent{
			Type: "error",
			Text: config.Redact(out.Err, s.deps.Config.LLM.APIKey, s.deps.Config.Web.Token),
		})
		return
	}
	sendEvent(core.StreamEvent{Type: "done", Text: out.Text})
}

func (s *Server) handleAudioStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	stopped := false
	if s.deps.StopAudioFn != nil {
		stopped = s.deps.StopAudioFn(r.Context())
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "stopped": stopped})
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if s.deps.Sessions == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sessions": []any{}})
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := s.deps.Sessions.ListSessions("web:")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sessions": list})
	case http.MethodDelete:
		raw := strings.TrimSpace(r.URL.Query().Get("session"))
		if raw == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "session is required"})
			return
		}
		key := "web:" + normalizeWebChatID(raw)
		if err := s.deps.Sessions.Delete(key); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) handleSessionHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.deps.Sessions == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "messages": []any{}})
		return
	}
	chatID := normalizeWebChatID(r.URL.Query().Get("session"))
	key := "web:" + chatID
	msgs, err := s.deps.Sessions.Load(key)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	type uiMsg struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	out := make([]uiMsg, 0, len(msgs))
	for _, m := range msgs {
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		txt := strings.TrimSpace(m.Content)
		if txt == "" {
			continue
		}
		out = append(out, uiMsg{Role: m.Role, Content: txt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "session": key, "messages": out})
}
