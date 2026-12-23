package producerconvert

import (
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/gitpattern"
)

const gitPatternFileLimit = 100 << 20

type ignoreRule struct {
	pattern string
	source  string
	line    int
	negated bool
	dirOnly bool
	base    bool
}

func parseIgnoreRules(source, body string) []ignoreRule {
	body = strings.TrimPrefix(body, "\xef\xbb\xbf")
	var rules []ignoreRule
	line := 0
	for raw := range strings.SplitSeq(body, "\n") {
		line++
		raw, _, _ = strings.Cut(strings.TrimSuffix(raw, "\r"), "\x00")
		raw = trimIgnoreSpaces(raw)
		if raw == "" || raw[0] == '#' {
			continue
		}
		pattern, negated := strings.CutPrefix(raw, "!")
		pattern, dirOnly := strings.CutSuffix(pattern, "/")
		base := !strings.Contains(pattern, "/")
		pattern, _ = strings.CutPrefix(pattern, "/")
		rules = append(rules, ignoreRule{pattern, source, line, negated, dirOnly, base})
	}
	return rules
}

func trimIgnoreSpaces(s string) string {
	end := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			continue
		}
		if s[i] == '\\' {
			i++
			if i == len(s) {
				return s
			}
		}
		end = i + 1
	}
	return s[:end]
}

func ignoreWinner(rules []ignoreRule, name string, dir, folded bool) ignoreRule {
	base := name[strings.LastIndexByte(name, '/')+1:]
	for i := len(rules) - 1; i >= 0; i-- {
		rule := rules[i]
		target := name
		if rule.base {
			target = base
		}
		if (!rule.dirOnly || dir) && gitpattern.Match(rule.pattern, target, folded, !rule.base) {
			return rule
		}
	}
	return ignoreRule{}
}

func (r ignoreRule) ignored() bool { return r.line != 0 && !r.negated }

// projectIgnoreChild reduces a root rule to its effect on one direct
// child. Prefix matching depends only on the parent, even when **/ in
// the prefix consumes zero components. A final globstar is limited to
// one component in the replay, so it cannot affect deeper paths.
func projectIgnoreChild(rule ignoreRule, parent string, folded bool) (string, bool) {
	pattern := rule.pattern
	if !rule.base {
		lastSlash := -1
		for i := 0; i < len(pattern); i++ {
			switch pattern[i] {
			case '\\':
				i++
				if i == len(pattern) {
					return "", false
				}
				if pattern[i] == '/' {
					lastSlash = i
				}
			case '[':
				width := gitpattern.ClassWidth(pattern[i:])
				if width == 0 {
					return "", false
				}
				i += width - 1
			case '/':
				lastSlash = i
			}
		}
		if lastSlash < 0 {
			if strings.Trim(pattern, "*") != "" {
				return "", false
			}
		} else {
			const sentinel = "x"
			if !gitpattern.Match(pattern[:lastSlash+1]+sentinel, parent+"/"+sentinel, folded, true) {
				return "", false
			}
			pattern = pattern[lastSlash+1:]
		}
	}
	if pattern == "" {
		return "", false
	}
	if strings.Trim(pattern, "*") == "" {
		pattern = "*"
	}
	return pattern, true
}

func ignoreLower(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}
