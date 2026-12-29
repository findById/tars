package core

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const maxMemoryChars = 8000

type SkillMeta struct {
	Name, Description, RelPath, Body string
	Aliases                          []string
	Always                           bool
	DisableTools                     bool
	IsolatedHistory                  bool
	LockedSessions                   []string
	BlocklistFile                    string
	BlockReplyZH                     string
	BlockReplyEN                     string
}

// ContextBuilder assembles the system prompt from soft memory and progressive SKILL.md disclosure.
type ContextBuilder struct {
	workspace      string
	extraSkillDirs []string
}

func NewContextBuilder(workspace string, extraSkillDirs ...string) *ContextBuilder {
	return &ContextBuilder{workspace: workspace, extraSkillDirs: extraSkillDirs}
}
func (b *ContextBuilder) Skills() ([]SkillMeta, error) { return b.discoverSkills() }
func (b *ContextBuilder) SoulParams() (string, string) {
	return ParseSoulParams(filepath.Join(b.workspace, "SOUL.md"))
}

func (b *ContextBuilder) Build() (string, error) {
	now := time.Now()
	sections := []string{
		fmt.Sprintf("## RUNTIME\nCurrent local time: %s (%s)", now.Format("2006-01-02 15:04:05 MST"), now.Weekday().String()),
	}
	if soul := readOptional(filepath.Join(b.workspace, "SOUL.md")); soul != "" {
		sections = append(sections, "## SOUL\n"+soul)
	} else {
		sections = append(sections, "## SOUL\nYou are TARS, a calm, honest, efficient local tactical AI assistant with understated dry humor.")
	}
	if user := readOptional(filepath.Join(b.workspace, "USER.md")); user != "" {
		sections = append(sections, "## USER\n"+user)
	}
	if mem := readOptional(filepath.Join(b.workspace, "memory", "MEMORY.md")); mem != "" {
		sections = append(sections, "## MEMORY\n"+truncateRunes(mem, maxMemoryChars))
	}

	skills, err := b.discoverSkills()
	if err != nil {
		return "", err
	}
	var alwaysParts, onDemandLines []string
	for _, sk := range skills {
		if sk.Always {
			header := sk.Name
			if header == "" {
				header = sk.RelPath
			}
			alwaysParts = append(alwaysParts, fmt.Sprintf("### Skill: %s (%s)\n%s", header, sk.RelPath, sk.Body))
		} else {
			desc := sk.Description
			if desc == "" {
				desc = sk.Name
			}
			if desc == "" {
				desc = "No description provided"
			}
			onDemandLines = append(onDemandLines, fmt.Sprintf("- %s: %s", sk.RelPath, strings.Join(strings.Fields(desc), " ")))
		}
	}
	if len(alwaysParts) > 0 {
		sections = append(sections, "## ALWAYS-ON SKILLS\n"+strings.Join(alwaysParts, "\n\n"))
	}
	if len(onDemandLines) > 0 {
		sections = append(sections, "## AVAILABLE SKILLS (call read_file on the path below only when needed)\n"+strings.Join(onDemandLines, "\n"))
	}
	return strings.Join(sections, "\n\n"), nil
}

func (b *ContextBuilder) discoverSkills() ([]SkillMeta, error) {
	matches, err := filepath.Glob(filepath.Join(b.workspace, "skills", "*", "SKILL.md"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	out := make([]SkillMeta, 0, len(matches))
	for _, fullPath := range matches {
		data, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(b.workspace, fullPath); err == nil {
			out = append(out, parseSkillMarkdown(string(data), filepath.ToSlash(rel)))
		}
	}
	for _, extraDir := range b.extraSkillDirs {
		extraDir = strings.TrimSpace(extraDir)
		if extraDir == "" {
			continue
		}
		extraMatches, err := filepath.Glob(filepath.Join(extraDir, "*", "SKILL.md"))
		if err != nil {
			continue
		}
		direct := filepath.Join(extraDir, "SKILL.md")
		if _, statErr := os.Stat(direct); statErr == nil {
			extraMatches = append(extraMatches, direct)
		}
		sort.Strings(extraMatches)
		for _, fullPath := range extraMatches {
			data, err := os.ReadFile(fullPath)
			if err != nil {
				continue
			}
			label := filepath.ToSlash(fullPath)
			if rel, err := filepath.Rel(b.workspace, fullPath); err == nil && !strings.HasPrefix(rel, "..") {
				label = filepath.ToSlash(rel)
			}
			out = append(out, parseSkillMarkdown(string(data), label))
		}
	}
	return out, nil
}

func parseSkillMarkdown(raw, relPath string) SkillMeta {
	meta := SkillMeta{RelPath: relPath}
	trimmed := strings.TrimPrefix(strings.ReplaceAll(raw, "\r\n", "\n"), "\ufeff")
	if !strings.HasPrefix(trimmed, "---\n") {
		meta.Body = strings.TrimSpace(trimmed)
		return meta
	}
	lines := strings.Split(trimmed, "\n")
	endIdx := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			endIdx = i
			break
		}
	}
	if endIdx == -1 {
		meta.Body = strings.TrimSpace(trimmed)
		return meta
	}
	for _, line := range lines[1:endIdx] {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "name":
			meta.Name = val
		case "description":
			meta.Description = val
		case "aliases":
			for _, part := range strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == '，' || r == ';' }) {
				if a := strings.Trim(strings.TrimSpace(part), `"'[]`); a != "" {
					meta.Aliases = append(meta.Aliases, a)
				}
			}
		case "always":
			meta.Always = strings.EqualFold(val, "true")
		case "tools":
			meta.DisableTools = strings.EqualFold(val, "none") || strings.EqualFold(val, "off") || strings.EqualFold(val, "false")
		case "isolated_history":
			meta.IsolatedHistory = strings.EqualFold(val, "true")
		case "locked_sessions":
			for _, part := range strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == '，' || r == ';' }) {
				if p := strings.Trim(strings.TrimSpace(part), `"'[]`); p != "" {
					meta.LockedSessions = append(meta.LockedSessions, p)
				}
			}
		case "blocklist_file":
			meta.BlocklistFile = val
		case "block_reply_zh":
			meta.BlockReplyZH = val
		case "block_reply_en":
			meta.BlockReplyEN = val
		}
	}
	meta.Body = strings.TrimSpace(strings.Join(lines[endIdx+1:], "\n"))
	return meta
}

func readOptional(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func truncateRunes(s string, maxChars int) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars]) + "\n...[MEMORY.md truncated at 8000 chars]"
}
