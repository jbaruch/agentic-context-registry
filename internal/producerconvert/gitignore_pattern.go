package producerconvert

import "strings"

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
		if (!rule.dirOnly || dir) && matchIgnore(rule.pattern, target, folded, !rule.base) {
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
				width, _ := ignoreClass(pattern[i:], 0, false)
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
			if !matchIgnore(pattern[:lastSlash+1]+sentinel, parent+"/"+sentinel, folded, true) {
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

// matchIgnore matches Git's byte patterns, not filesystem glob syntax.
// Each state is a reachable offset in the probe path. Walking
// the pattern once avoids recursive backtracking on runs of globstars.
func matchIgnore(pattern, name string, folded, pathname bool) bool {
	var shortStates, shortNext [len(agentsLockFile) + 1]bool
	states, next := shortStates[:], shortNext[:]
	if len(name) >= len(states) {
		states, next = make([]bool, len(name)+1), make([]bool, len(name)+1)
	}
	states[0] = true
	for i := 0; i < len(pattern); {
		atom := pattern[i]
		if atom == '*' {
			start := i
			for i < len(pattern) && pattern[i] == '*' {
				i++
			}
			slash := i < len(pattern) && pattern[i] == '/'
			escapedSlash := strings.HasPrefix(pattern[i:], "\\/")
			broad := !pathname || (i-start > 1 && (start == 0 || pattern[start-1] == '/') &&
				(i == len(pattern) || slash || escapedSlash))
			if pathname && broad && slash {
				// A component globstar can skip its following unescaped slash.
				copy(next, states)
				for j := 0; j < len(name); j++ {
					if states[j] {
						states[j+1] = true
						if name[j] == '/' {
							next[j+1] = true
						}
					}
				}
				states, next = next, states
				i++
			} else {
				for j := 0; j < len(name); j++ {
					if states[j] && (broad || name[j] != '/') {
						states[j+1] = true
					}
				}
			}
			continue
		}
		start := i
		i++
		quoted := atom == '\\'
		class := atom == '['
		if quoted {
			if i == len(pattern) {
				return false
			}
			atom = pattern[i]
			i++
		} else if class {
			width, _ := ignoreClass(pattern[i-1:], 0, false)
			if width == 0 {
				return false
			}
			i += width - 1
		} else if folded {
			atom = ignoreLower(atom)
		}
		clear(next)
		any := false
		for j := 0; j < len(name); j++ {
			if !states[j] {
				continue
			}
			b := name[j]
			if folded {
				b = ignoreLower(b)
			}
			matches := b == atom
			switch {
			case class:
				_, matches = ignoreClass(pattern[start:i], b, folded)
			case !quoted && atom == '?':
				matches = !pathname || b != '/'
			}
			if matches && (!class || !pathname || b != '/') {
				next[j+1], any = true, true
			}
		}
		if !any {
			return false
		}
		states, next = next, states
	}
	return states[len(name)]
}

// ignoreClass returns the bracket expression's byte width, or zero for an
// invalid expression. Git folds the subject, but not literal class members.
func ignoreClass(pattern string, b byte, folded bool) (int, bool) {
	i := 1
	negated := len(pattern) > 1 && (pattern[i] == '!' || pattern[i] == '^')
	if negated {
		i++
	}
	var prev byte
	match := false
	for first := true; i < len(pattern); first = false {
		c := pattern[i]
		i++
		switch {
		case c == ']' && !first:
			return i, match != negated
		case c == '\\':
			if i == len(pattern) {
				return 0, false
			}
			c = pattern[i]
			i++
			match = match || b == c
		case c == '-' && prev != 0 && i < len(pattern) && pattern[i] != ']':
			c = pattern[i]
			i++
			if c == '\\' {
				if i == len(pattern) {
					return 0, false
				}
				c = pattern[i]
				i++
			}
			match = match || prev <= b && b <= c ||
				folded && b >= 'a' && b <= 'z' && prev <= b-('a'-'A') && b-('a'-'A') <= c
			c = 0
		default:
			if c == '[' && i < len(pattern) && pattern[i] == ':' {
				end := strings.IndexByte(pattern[i:], ']')
				if end < 0 {
					return 0, false
				}
				if end > 1 && pattern[i+end-1] == ':' {
					ok, known := ignorePOSIXClass(pattern[i+1:i+end-1], b, folded)
					if !known {
						return 0, false
					}
					match = match || ok
					i += end + 1
					c = 0
					break
				}
			}
			match = match || b == c
		}
		prev = c
	}
	return 0, false
}

func ignorePOSIXClass(class string, b byte, folded bool) (bool, bool) {
	lower, upper, digit := b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9'
	switch class {
	case "alnum":
		return lower || upper || digit, true
	case "alpha":
		return lower || upper, true
	case "blank":
		return b == ' ' || b == '\t', true
	case "cntrl":
		return b < ' ' || b == 127, true
	case "digit":
		return digit, true
	case "graph":
		return b > ' ' && b < 127, true
	case "lower":
		return lower, true
	case "print":
		return b >= ' ' && b < 127, true
	case "punct":
		return b > ' ' && b < 127 && !(lower || upper || digit), true
	case "space":
		return b == ' ' || b >= '\t' && b <= '\r', true
	case "upper":
		return upper || folded && lower, true
	case "xdigit":
		return digit || ignoreLower(b) >= 'a' && ignoreLower(b) <= 'f', true
	default:
		return false, false
	}
}
