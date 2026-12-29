package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"tars/internal/core"
	"tars/internal/plugin"
)

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	docCount, memCount := 0, 0
	if s.deps.DB != nil {
		docCount, _ = s.deps.DB.CountKnowledgeDocs()
		memCount, _ = s.deps.DB.CountMemories()
	}
	toolCount := 0
	if s.deps.ToolCountFn != nil {
		toolCount = s.deps.ToolCountFn()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"llm_model":       s.deps.Config.LLM.Model,
		"llm_base_url":    s.deps.Config.LLM.BaseURL,
		"workspace":       s.deps.Config.Workspace,
		"web_listen_addr": s.deps.Config.Web.ListenAddr,
		"tls_enabled":     s.TLSEnabled(),
		"watch_inbox_sec": s.deps.Config.Web.WatchInboxSec,
		"mcp_tools":       toolCount,
		"knowledge_docs":  docCount,
		"memories":        memCount,
	})
}

func (s *Server) llmBaseURL() string {
	return strings.TrimRight(strings.TrimSpace(s.deps.Config.LLM.BaseURL), "/")
}

func isLoopbackBaseURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) handlePrivacyStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	base := s.llmBaseURL()
	out := map[string]any{
		"ok":                true,
		"llm_base_url":      base,
		"llm_model":         s.deps.Config.LLM.Model,
		"mode":              "direct-cloud",
		"gateway_connected": false,
		"entities_editable": false,
	}
	if isLoopbackBaseURL(base) {
		out["mode"] = "local-llm"
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, base+"/usage", nil)
	if err == nil {
		if s.deps.Config.LLM.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+s.deps.Config.LLM.APIKey)
		}
		if resp, doErr := s.httpClient.Do(req); doErr == nil {
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				var usage map[string]any
				if json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&usage) == nil && usage["client"] != nil {
					out["mode"] = "tars-agent"
					out["gateway_connected"] = true
					out["entities_editable"] = true
					out["usage"] = usage
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handlePrivacyEntities(w http.ResponseWriter, r *http.Request) {
	base := s.llmBaseURL()
	if base == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "llm base_url not configured"})
		return
	}
	var bodyReader io.Reader
	if r.Method == http.MethodPut {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid body"})
			return
		}
		bodyReader = bytes.NewReader(raw)
	} else if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, base+"/pii/entities", bodyReader)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "gateway request failed"})
		return
	}
	if r.Method == http.MethodPut {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.deps.Config.LLM.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.deps.Config.LLM.APIKey)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "tars-agent gateway unreachable"})
		return
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBytes)
}

func (s *Server) handleSkills(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if s.deps.SkillsFn == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skills": []any{}})
		return
	}
	skills, err := s.deps.SkillsFn()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	type skillItem struct {
		Name         string   `json:"name"`
		Description  string   `json:"description"`
		Aliases      []string `json:"aliases,omitempty"`
		Always       bool     `json:"always"`
		DisableTools bool     `json:"disable_tools,omitempty"`
		HasBlocklist bool     `json:"has_blocklist,omitempty"`
	}
	out := make([]skillItem, 0, len(skills))
	for _, sk := range skills {
		if sk.Name == "" {
			continue
		}
		out = append(out, skillItem{
			Name:         sk.Name,
			Description:  sk.Description,
			Aliases:      sk.Aliases,
			Always:       sk.Always,
			DisableTools: sk.DisableTools,
			HasBlocklist: strings.TrimSpace(sk.BlocklistFile) != "",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skills": out})
}

// handleBlocklists provides generic hot-reload editing for any discovered Skill that declares a blocklist_file.
func (s *Server) handleBlocklists(w http.ResponseWriter, r *http.Request) {
	if s.deps.SkillsFn == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "blocklists": []any{}})
		return
	}
	skills, err := s.deps.SkillsFn()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	switch r.Method {
	case http.MethodGet:
		type entry struct {
			Skill   string `json:"skill"`
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		out := make([]entry, 0)
		for _, sk := range skills {
			p := core.ResolveBlocklistPath(s.deps.Config.Workspace, sk.BlocklistFile)
			if p == "" {
				continue
			}
			content := ""
			if data, readErr := os.ReadFile(p); readErr == nil {
				content = string(data)
			}
			out = append(out, entry{Skill: sk.Name, Path: p, Content: content})
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "blocklists": out})

	case http.MethodPut:
		r.Body = http.MaxBytesReader(w, r.Body, maxKeywordsBytes)
		var req struct {
			Skill   string `json:"skill"`
			Content string `json:"content"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
			return
		}
		targetPath := ""
		for _, sk := range skills {
			if strings.EqualFold(sk.Name, strings.TrimSpace(req.Skill)) {
				targetPath = core.ResolveBlocklistPath(s.deps.Config.Workspace, sk.BlocklistFile)
				break
			}
		}
		if targetPath == "" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "skill blocklist not found"})
			return
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		tmp := targetPath + ".tmp"
		if err := os.WriteFile(tmp, []byte(req.Content), 0o600); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if err := os.Rename(tmp, targetPath); err != nil {
			_ = os.Remove(tmp)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) handlePlugins(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		loaded, _ := plugin.Discover(s.deps.PluginsDir)
		type item struct {
			Name    string `json:"name"`
			Kind    string `json:"kind"`
			Version string `json:"version"`
			Enabled bool   `json:"enabled"`
		}
		out := make([]item, 0, len(loaded))
		for _, p := range loaded {
			out = append(out, item{
				Name:    p.Manifest.Name,
				Kind:    p.Manifest.Kind,
				Version: p.Manifest.Version,
				Enabled: p.Manifest.IsEnabled(),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "plugins": out})
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
		var req struct {
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Name) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "name is required"})
			return
		}
		if err := plugin.SetEnabled(s.deps.PluginsDir, strings.TrimSpace(req.Name), req.Enabled); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	entries, err := s.deps.DB.ListAudit(30)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entries": entries})
}
