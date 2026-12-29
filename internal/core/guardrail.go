package core

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"tars/internal/config"
)

// ResolveBlocklistPath resolves a skill's blocklist_file relative to workspace (or ~ expansion).
func ResolveBlocklistPath(workspace, rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~") || filepath.IsAbs(p) {
		return config.ExpandHome(p)
	}
	if workspace != "" {
		return filepath.Join(workspace, p)
	}
	return p
}

// MatchesSessionPatterns reports whether sessionKey matches any wildcard pattern
// such as "isolated:*", "*:sandbox", or an exact key.
func MatchesSessionPatterns(sessionKey string, patterns []string) bool {
	k := strings.ToLower(strings.TrimSpace(sessionKey))
	if k == "" {
		return false
	}
	for _, raw := range patterns {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		switch {
		case p == "*":
			return true
		case strings.HasPrefix(p, "*") && strings.HasSuffix(p, "*"):
			mid := strings.Trim(p, "*")
			if mid != "" && strings.Contains(k, mid) {
				return true
			}
		case strings.HasSuffix(p, "*"):
			if strings.HasPrefix(k, strings.TrimSuffix(p, "*")) {
				return true
			}
		case strings.HasPrefix(p, "*"):
			if strings.HasSuffix(k, strings.TrimPrefix(p, "*")) {
				return true
			}
		default:
			if k == p {
				return true
			}
		}
	}
	return false
}

// CheckSkillBlocklist runs a hot-reloading deterministic pre-LLM keyword filter declared by any SKILL.md.
// Matched inputs are intercepted locally before any text is sent to a remote LLM.
func CheckSkillBlocklist(workspace string, sk SkillMeta, text string) (blocked bool, matched string, reply string) {
	filePath := ResolveBlocklistPath(workspace, sk.BlocklistFile)
	if filePath == "" {
		return false, "", ""
	}
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false, "", ""
	}
	keywords := loadBlocklistFile(filePath)
	for _, kw := range keywords {
		if matchesKeyword(lower, kw) {
			if detectInputLanguage(text) == "en" {
				if r := strings.TrimSpace(sk.BlockReplyEN); r != "" {
					return true, kw, r
				}
				return true, kw, "This topic is outside the allowed scope of the current skill mode. Let's stay on topic!"
			}
			if r := strings.TrimSpace(sk.BlockReplyZH); r != "" {
				return true, kw, r
			}
			return true, kw, "当前话题不在该技能模式的允许范围内，我们换个相关话题吧。"
		}
	}
	return false, "", ""
}

func loadBlocklistFile(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		k := strings.ToLower(strings.TrimSpace(line))
		if k == "" || strings.HasPrefix(k, "#") || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func matchesKeyword(textLower, kwLower string) bool {
	if kwLower == "" {
		return false
	}
	if hasNonASCII(kwLower) || strings.ContainsRune(kwLower, ' ') {
		return strings.Contains(textLower, kwLower)
	}
	idx := 0
	for {
		pos := strings.Index(textLower[idx:], kwLower)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(kwLower)
		leftOK := start == 0 || !isASCIIWordByte(textLower[start-1])
		rightOK := end == len(textLower) || !isASCIIWordByte(textLower[end])
		if leftOK && rightOK {
			return true
		}
		idx = start + 1
	}
}

func hasNonASCII(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return true
		}
	}
	return false
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}
