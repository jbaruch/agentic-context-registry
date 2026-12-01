package producerconvert

import (
	"fmt"
	"os"
	"strings"
)

const agentsDir = ".agents"
const agentsAlias = ".Agents"

// Git folds the subject but not an escaped literal. This prefix can repair
// the sensitive alias without changing anything in folded mode.
const sensitiveAliasPrefix = `/.\Agents/`
const lockNegation = "!/" + agentsLockFile

type agentsIgnoreMode struct {
	folded bool
	nested []ignoreRule
	lower  []ignoreRule
}

func (m agentsIgnoreMode) parent(rules []ignoreRule) ignoreRule {
	return ignoreWinner(rules, agentsDir, true, m.folded)
}

func (m agentsIgnoreMode) nestedLockBlocker() ignoreRule {
	return ignoreWinner(m.nested, agentsLockName, false, m.folded)
}

func (m agentsIgnoreMode) lock(rules []ignoreRule, dir bool) ignoreRule {
	if parent := m.parent(rules); parent.ignored() {
		return parent
	}
	if nested := ignoreWinner(m.nested, agentsLockName, dir, m.folded); nested.line != 0 {
		return nested
	}
	if own := ignoreWinner(rules, agentsLockFile, dir, m.folded); own.line != 0 {
		return own
	}
	return ignoreWinner(m.lower, agentsLockFile, dir, m.folded)
}

func rewriteManagedGitignore(root *os.Root, name, before string) (string, Blocker, error) {
	start, end, reason := managedGitignoreBlock(before)
	if reason != "" {
		return "", Blocker{Path: name, Reason: reason}, nil
	}
	if start < 0 {
		return before, Blocker{}, nil
	}
	const sizeReason = ".gitignore reaches Git's 100 MiB pattern-file limit; split or reduce its rules and remove the Tessl markers before retrying"
	if len(before) >= gitPatternFileLimit {
		return "", Blocker{Path: name, Reason: sizeReason}, nil
	}
	if nul := strings.IndexByte(before, 0); nul >= 0 {
		reason := fmt.Sprintf("line %d contains a NUL byte; reconcile the .agents rules and remove the Tessl markers before retrying", strings.Count(before[:nul], "\n")+1)
		return "", Blocker{Path: name, Reason: reason}, nil
	}

	block := before[start:end]
	eol := "\n"
	if first, _, _ := strings.Cut(block, "\n"); strings.HasSuffix(first, "\r") {
		eol = "\r\n"
	}
	var retained strings.Builder
	retained.WriteString(before[:start])
	for line := range strings.SplitAfterSeq(block, "\n") {
		if !strings.HasPrefix(line, "#") {
			retained.WriteString(line)
		}
	}
	retained.WriteString(before[end:])

	rules := parseIgnoreRules(name, before)
	facts, err := readIgnoreCheckout(root, rules)
	if err != nil {
		return "", Blocker{}, err
	}
	if facts.canonicalParentGitlink {
		return "", Blocker{Path: agentsDir, Reason: "Git cannot stage .agents/registry.lock through a gitlink. Make .agents an ordinary project directory, reconcile its outer Git index entry if it is a gitlink, and rerun the dry-run"}, nil
	}
	var modes []agentsIgnoreMode
	for _, folded := range []bool{false, true} {
		if facts.git && facts.folded != folded {
			continue
		}
		mode, conflict, err := facts.mode(root, rules, folded)
		if err != nil || conflict.Path != "" {
			return "", conflict, err
		}
		modes = append(modes, mode)
	}

	for i, mode := range modes {
		winner := mode.nestedLockBlocker()
		if !winner.ignored() {
			continue
		}
		reason := fmt.Sprintf("line %d excludes %s with core.ignoreCase=%t and cannot be overridden from the root .gitignore",
			winner.line, agentsLockFile, mode.folded)
		var other agentsIgnoreMode
		var guard Blocker
		if facts.git {
			other, guard, err = facts.mode(root, rules, !mode.folded)
			if err != nil {
				return "", Blocker{}, err
			}
		} else {
			other = modes[1-i]
		}
		if guard.Path == "" && !other.nestedLockBlocker().ignored() {
			guard, err = facts.lockSpellingBlocker(root, rules, other, other.lock(rules, false).ignored())
			if err != nil {
				return "", Blocker{}, err
			}
		}
		// Only a concrete higher-priority winner with a viable alternate
		// justifies a case-specific remedy, never a guard by itself.
		if guard.Path == "" && !other.nestedLockBlocker().ignored() {
			reason += fmt.Sprintf("; retry from a Git checkout whose effective core.ignoreCase is %t", other.folded)
			if !other.folded {
				reason += " (including Git's unset default)"
			}
		}
		return "", Blocker{Path: winner.source, Reason: reason}, nil
	}

	tail := renderIgnoreTail(rules, modes)
	after := appendIgnoreLines(retained.String(), tail, eol)
	if len(after) >= gitPatternFileLimit {
		return "", Blocker{Path: name, Reason: sizeReason}, nil
	}
	if conflict, err := facts.lockSpellingBlocker(root, rules, modes[len(modes)-1], len(tail) != 0); err != nil || conflict.Path != "" {
		return "", conflict, err
	}
	if facts.git {
		if err := verifyLiveLockDecision(root, name, before, rules, modes[0]); err != nil {
			return "", Blocker{}, err
		}
	}
	return after, Blocker{}, nil
}

func renderIgnoreTail(rules []ignoreRule, modes []agentsIgnoreMode) []string {
	needLock := false
	for _, mode := range modes {
		needLock = needLock || mode.lock(rules, false).ignored()
	}
	if !needLock {
		return nil
	}

	var tail []string
	restoreAlias := false
	firstPruned := modes[0].parent(rules).ignored()
	lastPruned := modes[len(modes)-1].parent(rules).ignored()
	switch {
	case firstPruned && lastPruned:
		tail = append(tail, "!/.agents/", "/.agents/*")
	case firstPruned != lastPruned:
		// The mixed-case child selector reaches the canonical tree only
		// in the folded mode, leaving the sensitive parent untouched.
		tail = append(tail, "!/.agents/")
		restoreAlias = !ignoreWinner(rules, agentsAlias, true, false).ignored()
		if firstPruned {
			tail = append(tail, "/.agents/*")
			tail = appendChildReplay(tail, rules, "/.Agents/", agentsDir, true)
		} else {
			tail = append(tail, "/.Agents/*")
		}
	}
	tail = append(tail, lockNegation)

	withTail := func(lines []string) []ignoreRule {
		return append(rules[:len(rules):len(rules)], parseIgnoreRules(".gitignore", appendIgnoreLines("", lines, "\n"))...)
	}
	preservesDir := func(lines []string) bool {
		after := withTail(lines)
		for _, mode := range modes {
			if mode.lock(after, true).ignored() != mode.lock(rules, true).ignored() {
				return false
			}
		}
		return true
	}

	if !preservesDir(tail) {
		sensitiveDir := modes[0].lock(rules, true).ignored()
		common := append(tail, lockDirRule("/.agents/", sensitiveDir))
		if preservesDir(common) {
			tail = common
		} else if opposite := append(tail, lockDirRule("/.agents/", !sensitiveDir)); preservesDir(opposite) {
			tail = opposite
		} else {
			if modes[0].lock(withTail(tail), true).ignored() != sensitiveDir {
				tail = append(tail, lockDirRule("/.agents/", sensitiveDir))
			}
			foldedDir := modes[1].lock(rules, true).ignored()
			tail = append(tail, lockDirRule("/.Agents/", foldedDir))
			if !restoreAlias && !ignoreWinner(rules, agentsAlias, true, false).ignored() {
				aliasDir := agentsAlias + "/" + agentsLockName
				old := ignoreWinner(rules, aliasDir, true, false).ignored()
				if old != ignoreWinner(withTail(tail), aliasDir, true, false).ignored() {
					tail = append(tail, lockDirRule(sensitiveAliasPrefix, old))
				}
			}
		}
	}
	if restoreAlias {
		tail = appendChildReplay(tail, rules, sensitiveAliasPrefix, agentsAlias, false)
	}
	return tail
}

func lockDirRule(prefix string, ignored bool) string {
	if !ignored {
		prefix = "!" + prefix
	}
	return prefix + agentsLockName + "/"
}

func appendChildReplay(tail []string, rules []ignoreRule, prefix, parent string, folded bool) []string {
	tail = append(tail, "!"+prefix+"*")
	for _, rule := range rules {
		child, ok := projectIgnoreChild(rule, parent, folded)
		if !ok {
			continue
		}
		rendered := prefix + child
		if rule.negated {
			rendered = "!" + rendered
		}
		if rule.dirOnly {
			rendered += "/"
		}
		tail = append(tail, rendered)
	}
	return tail
}

func appendIgnoreLines(body string, tail []string, eol string) string {
	if len(tail) == 0 {
		return body
	}
	var result strings.Builder
	result.WriteString(body)
	if body != "" && !strings.HasSuffix(body, "\n") {
		if strings.HasSuffix(body, "\r") {
			result.WriteByte('\n')
		} else {
			result.WriteString(eol)
		}
	}
	for _, line := range tail {
		result.WriteString(line)
		// A literal CR in a parsed residual needs its own delimiter CR
		// even when the managed block otherwise uses LF.
		if eol == "\n" && strings.HasSuffix(line, "\r") {
			result.WriteByte('\r')
		}
		result.WriteString(eol)
	}
	return result.String()
}
