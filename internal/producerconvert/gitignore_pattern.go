package producerconvert

import (
	"fmt"
	"strings"
)

// Reopening .agents changes only its boundary. For the suffix, a positive
// rule must not hide the directory or lock, and a negation must not reopen
// the directory or any direct child. All other descendants still have an
// excluded ancestor. Check each rule independently, without trying to cancel
// its effect against later rules or limiting the proof to existing children.
func validateManagedIgnoreSuffix(before string, afterSize, suffixStart int, foldCase, standalone bool) string {
	const gitPatternFileLimit = 100 << 20
	const reconcile = "reconcile the .agents rules and remove the Tessl markers before retrying"
	if len(before) >= gitPatternFileLimit || afterSize >= gitPatternFileLimit {
		return ".gitignore reaches Git's 100 MiB pattern-file limit; split or reduce its rules and remove the Tessl markers before retrying"
	}
	if nul := strings.IndexByte(before, 0); nul >= 0 {
		// The replacement is NUL-free, so any NUL in the postimage would
		// have come from the original surroundings.
		return fmt.Sprintf("line %d contains a NUL byte; %s", strings.Count(before[:nul], "\n")+1, reconcile)
	}
	lineNumber := strings.Count(before[:suffixStart], "\n")
	for line := range strings.SplitSeq(before[suffixStart:], "\n") {
		lineNumber++
		conflict, supported := managedIgnorePatternConflict(line, foldCase)
		if standalone && supported && !conflict {
			conflict, supported = managedIgnorePatternConflict(line, false)
		}
		if !supported {
			return fmt.Sprintf("line %d uses unsupported .gitignore syntax; %s", lineNumber, reconcile)
		}
		if conflict {
			return fmt.Sprintf("line %d can change .agents ignore behavior when exposing .agents/registry.lock; %s", lineNumber, reconcile)
		}
	}
	return ""
}

func managedIgnorePatternConflict(line string, foldCase bool) (conflict, supported bool) {
	pattern := strings.TrimRight(strings.TrimSuffix(line, "\r"), " ")
	if pattern == "" || strings.HasPrefix(pattern, "#") {
		return false, true
	}
	pattern, negated := strings.CutPrefix(pattern, "!")
	pattern, dirOnly := strings.CutSuffix(pattern, "/")
	pattern, anchored := strings.CutPrefix(pattern, "/")
	basename := !anchored && !strings.Contains(pattern, "/")
	child := agentsLockName
	if negated {
		child = "" // Any valid direct child, including a directory.
	}

	// reachable[n] means the processed components can consume n components
	// of .agents/<child>. A basename pattern is tested at each depth instead.
	reachable := [3]bool{true, false, false}
	for {
		component, rest, more := strings.Cut(pattern, "/")
		switch {
		case component == "":
			return false, false
		case component == "**" && !basename:
			if more {
				// A nonterminal globstar can also consume zero components.
				reachable = [3]bool{reachable[0], reachable[0] || reachable[1], reachable[0] || reachable[1] || reachable[2]}
			} else {
				// A trailing slash-globstar needs a descendant.
				reachable = [3]bool{false, reachable[0], reachable[0] || reachable[1]}
			}
		default:
			if component == "**" { // A whole basename globstar is an ordinary star.
				component = "*"
			}
			dirMatch, ok := matchIgnoreComponent(component, ".agents", foldCase)
			if !ok {
				return false, false
			}
			childMatch, _ := matchIgnoreComponent(component, child, foldCase) // Same syntax, already validated.
			if basename {
				reachable = [3]bool{false, dirMatch, childMatch}
			} else {
				reachable = [3]bool{false, reachable[0] && dirMatch, reachable[1] && childMatch}
			}
		}
		if !more {
			return reachable[1] || (negated || !dirOnly) && reachable[2], true
		}
		pattern = rest
	}
}

// An empty name asks whether the expression can match any child. Otherwise
// the name is one of the two fixed lowercase components used by the proof.
func matchIgnoreComponent(pattern, name string, foldCase bool) (matched, supported bool) {
	// Prefix matches for .agents and registry.lock need only this many slots.
	var prefix [len(agentsLockName) + 1]bool
	prefix[0] = true
	minLength, nonDot := 0, false
	for i := 0; i < len(pattern); i++ {
		atom := pattern[i]
		switch {
		case atom == '\\' || atom < ' ' || atom > '~':
			return false, false
		case atom == '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				return false, false // Embedded multistars are outside the supported grammar.
			}
			nonDot = true
			for j := 1; j <= len(name); j++ {
				prefix[j] = prefix[j] || prefix[j-1]
			}
			continue
		}

		members := ""
		if atom == '[' {
			end := strings.IndexByte(pattern[i+1:], ']')
			if end <= 0 {
				return false, false
			}
			members = pattern[i+1 : i+1+end]
			if members[0] == '!' || members[0] == '^' {
				return false, false
			}
			for k := 0; k < len(members); k++ {
				c := members[k]
				if c < ' ' || c > '~' || c == '\\' || c == '[' || c == '-' {
					return false, false // No quoting, ranges or POSIX classes.
				}
			}
			i += end + 1
		} else if foldCase && atom >= 'A' && atom <= 'Z' {
			atom += 'a' - 'A'
		}
		if name == "" {
			minLength++
			nonDot = nonDot || (atom != '.' && (atom != '[' || strings.Trim(members, ".") != ""))
			continue
		}
		for j := len(name); j > 0; j-- {
			matches := atom == '?' || atom == name[j-1]
			if atom == '[' {
				matches = strings.IndexByte(members, name[j-1]) >= 0
			}
			prefix[j] = prefix[j-1] && matches
		}
		prefix[0] = false
	}
	if name == "" {
		// All required atoms have a legal byte. A non-dot byte gives a
		// valid name, or enough required dots avoid both "." and "..".
		return nonDot || minLength >= 3, true
	}
	return prefix[len(name)], true
}
