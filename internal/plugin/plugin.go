package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"tars/internal/config"
)

var validPluginName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

// Manifest declares an out-of-process plugin under ~/.tars/plugins/<name>/plugin.json.
type Manifest struct {
	Name            string   `json:"name"`
	Version         string   `json:"version,omitempty"`
	Enabled         *bool    `json:"enabled,omitempty"`
	Kind            string   `json:"kind"` // "mcp", "bridge", or "skill"
	Transport       string   `json:"transport,omitempty"`
	Command         string   `json:"command,omitempty"`
	Args            []string `json:"args,omitempty"`
	URL             string   `json:"url,omitempty"`
	OnDemand        bool     `json:"on_demand,omitempty"`
	RequiresConfirm bool     `json:"requires_confirm,omitempty"`
	EnvAllowlist    []string `json:"env_allowlist,omitempty"`
	SkillsDir       string   `json:"skills_dir,omitempty"`
}

func (m Manifest) IsEnabled() bool {
	return m.Enabled == nil || *m.Enabled
}

type Loaded struct {
	Manifest     Manifest
	Dir          string
	ManifestPath string
}

type Diagnostic struct {
	Name     string
	Kind     string
	Enabled  bool
	OK       bool
	Messages []string
}

func DefaultDir() string {
	if v := strings.TrimSpace(os.Getenv("TARS_PLUGINS_DIR")); v != "" {
		return config.ExpandHome(v)
	}
	return config.ExpandHome("~/.tars/plugins")
}

// Discover scans root/*/plugin.json and returns validated plugins plus any per-plugin load errors.
func Discover(root string) ([]Loaded, []error) {
	if strings.TrimSpace(root) == "" {
		root = DefaultDir()
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, []error{fmt.Errorf("read plugins dir %q: %w", root, err)}
	}

	var plugins []Loaded
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(root, e.Name())
		manifestPath := filepath.Join(dir, "plugin.json")
		data, readErr := os.ReadFile(manifestPath)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				continue
			}
			errs = append(errs, fmt.Errorf("plugin %q: %w", e.Name(), readErr))
			continue
		}
		var m Manifest
		if err := json.Unmarshal(data, &m); err != nil {
			errs = append(errs, fmt.Errorf("plugin %q invalid plugin.json: %w", e.Name(), err))
			continue
		}
		if strings.TrimSpace(m.Name) == "" {
			m.Name = e.Name()
		}
		lp := Loaded{Manifest: m, Dir: dir, ManifestPath: manifestPath}
		if err := lp.Validate(); err != nil {
			errs = append(errs, fmt.Errorf("plugin %q: %w", m.Name, err))
			continue
		}
		plugins = append(plugins, lp)
	}

	sort.Slice(plugins, func(i, j int) bool { return plugins[i].Manifest.Name < plugins[j].Manifest.Name })
	return plugins, errs
}

func (p Loaded) Validate() error {
	if !validPluginName.MatchString(p.Manifest.Name) {
		return fmt.Errorf("invalid plugin name %q (use lowercase a-z, 0-9, -, _)", p.Manifest.Name)
	}
	kind := strings.ToLower(strings.TrimSpace(p.Manifest.Kind))
	switch kind {
	case "mcp":
		tr := strings.ToLower(strings.TrimSpace(p.Manifest.Transport))
		if tr == "" {
			tr = "stdio"
		}
		switch tr {
		case "stdio":
			if strings.TrimSpace(p.Manifest.Command) == "" {
				return errors.New("mcp stdio plugin requires command")
			}
			if _, err := p.ResolveCommand(); err != nil {
				return err
			}
		case "http", "streamable_http":
			if strings.TrimSpace(p.Manifest.URL) == "" {
				return errors.New("mcp http plugin requires url")
			}
		default:
			return fmt.Errorf("unsupported mcp transport %q", tr)
		}
	case "bridge", "skill":
	default:
		return fmt.Errorf("unsupported plugin kind %q (want mcp, bridge, or skill)", p.Manifest.Kind)
	}
	if strings.TrimSpace(p.Manifest.SkillsDir) != "" {
		if _, err := p.ResolveSkillsDir(); err != nil {
			return err
		}
	}
	return nil
}

// ResolveCommand resolves a relative command path strictly inside the plugin directory,
// while allowing bare executable names on PATH (e.g. "node", "python3").
func (p Loaded) ResolveCommand() (string, error) {
	cmd := strings.TrimSpace(p.Manifest.Command)
	if cmd == "" {
		return "", errors.New("command is empty")
	}
	if strings.HasPrefix(cmd, "./") || strings.HasPrefix(cmd, "../") || strings.ContainsRune(cmd, filepath.Separator) {
		if filepath.IsAbs(cmd) {
			return cmd, nil
		}
		return confineInsideDir(p.Dir, cmd, "command")
	}
	return cmd, nil
}

func (p Loaded) ResolveSkillsDir() (string, error) {
	raw := strings.TrimSpace(p.Manifest.SkillsDir)
	if raw == "" {
		if strings.EqualFold(p.Manifest.Kind, "skill") {
			return p.Dir, nil
		}
		return "", nil
	}
	return confineInsideDir(p.Dir, raw, "skills_dir")
}

func (p Loaded) ToMCPServer() (config.MCPServerConfig, bool) {
	if !p.Manifest.IsEnabled() || !strings.EqualFold(p.Manifest.Kind, "mcp") {
		return config.MCPServerConfig{}, false
	}
	tr := strings.ToLower(strings.TrimSpace(p.Manifest.Transport))
	if tr == "" {
		tr = "stdio"
	}
	cmd := ""
	if tr == "stdio" {
		resolved, err := p.ResolveCommand()
		if err != nil {
			return config.MCPServerConfig{}, false
		}
		cmd = resolved
	}
	return config.MCPServerConfig{
		Name:            p.Manifest.Name,
		Transport:       tr,
		Command:         cmd,
		Args:            append([]string(nil), p.Manifest.Args...),
		WorkDir:         p.Dir,
		EnvAllowlist:    append([]string(nil), p.Manifest.EnvAllowlist...),
		URL:             strings.TrimSpace(p.Manifest.URL),
		OnDemand:        p.Manifest.OnDemand,
		RequiresConfirm: p.Manifest.RequiresConfirm,
	}, true
}

func SetEnabled(root, name string, enabled bool) error {
	if strings.TrimSpace(root) == "" {
		root = DefaultDir()
	}
	plugins, _ := Discover(root)
	var target *Loaded
	for i := range plugins {
		if plugins[i].Manifest.Name == name {
			target = &plugins[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("plugin %q not found in %s", name, root)
	}
	val := enabled
	target.Manifest.Enabled = &val
	raw, err := json.MarshalIndent(target.Manifest, "", "  ")
	if err != nil {
		return err
	}
	tmp := target.ManifestPath + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, target.ManifestPath)
}

func Doctor(root string) []Diagnostic {
	plugins, errs := Discover(root)
	out := make([]Diagnostic, 0, len(plugins)+len(errs))
	for _, err := range errs {
		out = append(out, Diagnostic{Name: "(invalid)", OK: false, Messages: []string{err.Error()}})
	}
	for _, p := range plugins {
		d := Diagnostic{
			Name:    p.Manifest.Name,
			Kind:    p.Manifest.Kind,
			Enabled: p.Manifest.IsEnabled(),
			OK:      true,
		}
		if strings.EqualFold(p.Manifest.Kind, "mcp") && strings.ToLower(strings.TrimSpace(p.Manifest.Transport)) != "http" {
			cmd, err := p.ResolveCommand()
			if err != nil {
				d.OK = false
				d.Messages = append(d.Messages, err.Error())
			} else if strings.ContainsRune(cmd, filepath.Separator) {
				info, statErr := os.Stat(cmd)
				if statErr != nil || info.IsDir() {
					d.OK = false
					d.Messages = append(d.Messages, fmt.Sprintf("command missing: %s", cmd))
				}
			} else if _, lookErr := exec.LookPath(cmd); lookErr != nil {
				d.OK = false
				d.Messages = append(d.Messages, fmt.Sprintf("command not found on PATH: %s", cmd))
			}
		}
		if skillsDir, err := p.ResolveSkillsDir(); err != nil {
			d.OK = false
			d.Messages = append(d.Messages, err.Error())
		} else if skillsDir != "" {
			if info, statErr := os.Stat(skillsDir); statErr != nil || !info.IsDir() {
				d.OK = false
				d.Messages = append(d.Messages, fmt.Sprintf("skills_dir missing: %s", skillsDir))
			}
		}
		for _, envKey := range p.Manifest.EnvAllowlist {
			if strings.TrimSpace(os.Getenv(envKey)) == "" {
				d.Messages = append(d.Messages, fmt.Sprintf("env_allowlist key %q is currently unset", envKey))
			}
		}
		out = append(out, d)
	}
	return out
}

func confineInsideDir(baseDir, relPath, label string) (string, error) {
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("%s must be relative inside plugin directory, got %q", label, relPath)
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", err
	}
	joined := filepath.Clean(filepath.Join(absBase, relPath))
	rel, err := filepath.Rel(absBase, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s %q escapes plugin directory", label, relPath)
	}
	return joined, nil
}
