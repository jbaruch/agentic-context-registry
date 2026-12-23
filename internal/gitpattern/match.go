// Package gitpattern matches Git wildmatch patterns as .gitignore uses them.
package gitpattern

import "strings"

// Match matches Git's byte patterns, not filesystem glob syntax.
// Each state is a reachable offset in the probe path. Walking
// the pattern once avoids recursive backtracking on runs of globstars.
func Match(pattern, name string, folded, pathname bool) bool {
	var shortStates, shortNext [64]bool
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
			width, _ := bracket(pattern[i-1:], 0, false)
			if width == 0 {
				return false
			}
			i += width - 1
		} else if folded {
			atom = foldByte(atom)
		}
		clear(next)
		any := false
		for j := 0; j < len(name); j++ {
			if !states[j] {
				continue
			}
			b := name[j]
			if folded {
				b = foldByte(b)
			}
			matches := b == atom
			switch {
			case class:
				_, matches = bracket(pattern[start:i], b, folded)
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

// bracket returns the bracket expression's byte width, or zero for an
// invalid expression. Git folds the subject, but not literal class members.
func bracket(pattern string, b byte, folded bool) (int, bool) {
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
					ok, known := posixClass(pattern[i+1:i+end-1], b, folded)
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

func posixClass(class string, b byte, folded bool) (bool, bool) {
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
		return digit || foldByte(b) >= 'a' && foldByte(b) <= 'f', true
	default:
		return false, false
	}
}

// MatchLine reports whether one .gitignore pattern line, without its negation
// prefix, matches the slash-separated path name itself rather than a parent.
// A trailing slash matches only directories. A slash elsewhere anchors the
// pattern to the root; otherwise it matches the last path component.
func MatchLine(pattern, name string, directory bool) bool {
	pattern, dirOnly := strings.CutSuffix(pattern, "/")
	if dirOnly && !directory {
		return false
	}
	anchored := strings.Contains(pattern, "/")
	if !anchored {
		name = name[strings.LastIndexByte(name, '/')+1:]
	}
	return Match(strings.TrimPrefix(pattern, "/"), name, false, anchored)
}

// TrimTrailingSpaces removes the trailing spaces Git ignores on a pattern
// line, keeping a backslash-escaped space and any leading spaces.
func TrimTrailingSpaces(s string) string {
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

// ClassWidth returns the byte width of the bracket expression at the start of
// pattern, or zero for an invalid expression.
func ClassWidth(pattern string) int {
	width, _ := bracket(pattern, 0, false)
	return width
}

func foldByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}
