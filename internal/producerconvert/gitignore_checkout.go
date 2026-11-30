package producerconvert

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

type ignoreCheckout struct {
	git              bool
	folded           bool
	index            string
	nestedSource     string
	nested           []ignoreRule
	nestedIndexAlias string
	lockSpelling     string
}

func readIgnoreCheckout(root *os.Root, rules []ignoreRule) (ignoreCheckout, error) {
	var c ignoreCheckout
	metadata, err := gitIgnoreMetadata(root)
	if err != nil {
		return c, err
	}
	if metadata != nil {
		config, err := runGitIgnoreQuery(root, "config", "--type=bool", "--get", "core.ignoreCase")
		if err != nil {
			return c, err
		}
		if string(config) != "" && string(config) != "false\n" && string(config) != "true\n" {
			return c, fmt.Errorf("Git did not report a boolean core.ignoreCase; check the checkout's configuration before retrying")
		}
		index, err := runGitIgnoreQuery(root, "ls-files", "--cached", "--stage", "-t", "-z", "--",
			":(top,literal,icase)"+agentsIgnoreFile, ":(top,literal,icase)"+agentsLockFile)
		if err != nil {
			return c, err
		}
		c.git, c.folded, c.index = true, string(config) == "true\n", string(index)
	}

	if err := checkParents(root, agentsIgnoreFile); err == nil {
		parent, err := ignorePathSpelling(root, agentsDir)
		if err != nil {
			return c, err
		}
		if parent == "" {
			return c, refuse("source_changed", agentsDir, "directory changed during ignore lookup; rerun the dry-run")
		}
		c.nestedSource, err = ignorePathSpelling(root, path.Join(parent, ".gitignore"))
		if err != nil {
			return c, err
		}
		c.lockSpelling, err = ignorePathSpelling(root, path.Join(parent, agentsLockName))
		if err != nil {
			return c, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return c, err
	}
	// A source in a pruned scope is a reopening blocker. It does not
	// contribute rules to a plan and does not have to be opened.
	active := !ignoreWinner(rules, agentsDir, true, c.folded).ignored()
	if !c.git {
		active = active && !ignoreWinner(rules, agentsDir, true, true).ignored()
	}
	if c.nestedSource != "" {
		if !active {
			return c, nil
		}
		state, err := readState(root, c.nestedSource)
		if err != nil {
			return c, err
		}
		c.nested, err = externalIgnoreRules(c.nestedSource, state.Content)
		return c, err
	}

	for entry := range strings.SplitSeq(c.index, "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		if !ok || !ignoreEqualFold(name, agentsIgnoreFile) {
			continue
		}
		// Git's index-only fallback uses a byte-exact skip-worktree
		// entry. A folded alias is only a reopening guard, not a source.
		if name != agentsIgnoreFile {
			c.nestedIndexAlias = name
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 4 {
			return c, fmt.Errorf("invalid nested ignore index entry; check the checkout's index")
		}
		if fields[0] != "S" || fields[3] != "0" || !strings.HasPrefix(fields[1], "100") {
			continue
		}
		c.nestedSource = name
		if !active {
			return c, nil
		}
		data, err := runGitIgnoreQuery(root, "cat-file", "blob", fields[2])
		if err != nil {
			return c, err
		}
		c.nested, err = externalIgnoreRules(name, data)
		return c, err
	}
	return c, nil
}

func (c ignoreCheckout) mode(root *os.Root, rules []ignoreRule, folded bool) (agentsIgnoreMode, Blocker, error) {
	mode := agentsIgnoreMode{folded: folded, nested: c.nested}
	pruned := mode.parent(rules).ignored()
	if pruned {
		if c.nestedSource != "" {
			return mode, Blocker{Path: c.nestedSource, Reason: nestedAgentsIgnoreReason}, nil
		}
		if folded && c.nestedIndexAlias != "" {
			return mode, Blocker{Path: c.nestedIndexAlias, Reason: nestedAgentsIgnoreReason}, nil
		}
	}
	if mode.nestedLockBlocker().ignored() {
		return mode, Blocker{}, nil
	}

	if c.git && !pruned && unresolvedLock(mode, rules) {
		info, err := runGitIgnoreQuery(root, "rev-parse", "--git-path", "info/exclude")
		if err != nil {
			return mode, Blocker{}, err
		}
		mode.lower, err = readLowerIgnore(root, strings.TrimSuffix(string(info), "\n"))
		if err != nil {
			return mode, Blocker{}, err
		}
		if unresolvedLock(mode, rules) {
			global, err := runGitIgnoreQuery(root, "config", "--null", "--type=path", "--get", "core.excludesFile")
			if err != nil {
				return mode, Blocker{}, err
			}
			filename := strings.TrimSuffix(string(global), "\x00")
			if len(global) == 0 {
				if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
					filename = xdg + "/git/ignore"
				} else if home := os.Getenv("HOME"); home != "" {
					filename = home + "/.config/git/ignore"
				}
			}
			globalRules, err := readLowerIgnore(root, filename)
			if err != nil {
				return mode, Blocker{}, err
			}
			mode.lower = append(globalRules, mode.lower...)
		}
	}
	return mode, Blocker{}, nil
}

func unresolvedLock(mode agentsIgnoreMode, rootRules []ignoreRule) bool {
	return mode.lock(rootRules, false).line == 0 || mode.lock(rootRules, true).line == 0
}

// Look up the requested spelling natively first. A distinct entry that only
// matches under Git's pattern folding is not the file the filesystem opens.
func ignorePathSpelling(root *os.Root, name string) (string, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect %s for ignore evaluation: %w", name, err)
	}
	dir, base := path.Split(name)
	entries, err := fs.ReadDir(root.FS(), path.Dir(name))
	if err != nil {
		return "", fmt.Errorf("inspect spelling of %s: %w", name, err)
	}
	for _, entry := range entries {
		if entry.Name() == base {
			return name, nil
		}
	}
	for _, entry := range entries {
		if !ignoreEqualFold(entry.Name(), base) {
			continue
		}
		authored, err := entry.Info()
		if err != nil {
			return "", fmt.Errorf("inspect spelling of %s: %w", name, err)
		}
		if os.SameFile(info, authored) {
			return dir + entry.Name(), nil
		}
	}
	return "", refuse("source_changed", name, "cannot establish the spelling reached by native lookup; restore the canonical spelling and rerun the dry-run")
}

func (c ignoreCheckout) lockSpellingBlocker(root *os.Root, folded, hasTail bool) (Blocker, error) {
	// Pattern folding can widen a new exception to a distinct path. Keep
	// this guard even when the effective source already admits the lock.
	if folded && hasTail {
		if conflict, err := c.foldedLockAlias(root); err != nil || conflict.Path != "" {
			return conflict, err
		}
	}
	// Successful lowercase lookup does not establish the path that an
	// ordinary git add records, even when no new exception is needed.
	if c.lockSpelling != "" && c.lockSpelling != agentsLockFile {
		return Blocker{Path: c.lockSpelling, Reason: "Git can traverse this spelling instead of .agents/registry.lock; restore the canonical path spelling and rerun the dry-run"}, nil
	}
	return Blocker{}, nil
}

func (c ignoreCheckout) foldedLockAlias(root *os.Root) (Blocker, error) {
	for entry := range strings.SplitSeq(c.index, "\x00") {
		_, name, _ := strings.Cut(entry, "\t")
		if name != agentsLockFile && ignoreEqualFold(name, agentsLockFile) {
			return Blocker{Path: name, Reason: agentsCaseReason}, nil
		}
	}
	for _, target := range []string{agentsDir, agentsLockFile} {
		entries, err := fs.ReadDir(root.FS(), path.Dir(target))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Blocker{}, fmt.Errorf("inspect case variants of %s: %w", target, err)
		}
		for _, entry := range entries {
			if entry.IsDir() == (target == agentsDir) && entry.Name() != path.Base(target) &&
				ignoreEqualFold(entry.Name(), path.Base(target)) {
				return Blocker{Path: path.Join(path.Dir(target), entry.Name()), Reason: agentsCaseReason}, nil
			}
		}
	}
	return Blocker{}, nil
}

func ignoreEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if ignoreLower(a[i]) != ignoreLower(b[i]) {
			return false
		}
	}
	return true
}

func readLowerIgnore(root *os.Root, name string) ([]ignoreRule, error) {
	if name == "" || name == os.DevNull {
		return nil, nil
	}
	if !filepath.IsAbs(name) {
		// Git opens the configured path from the worktree. Cleaning a
		// symlink/../ segment would change which ignore file it reads.
		name = root.Name() + string(filepath.Separator) + name
	}
	info, err := os.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect Git exclude source: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() >= gitPatternFileLimit {
		return nil, fmt.Errorf("cannot evaluate Git exclude source %s; use a regular file below Git's 100 MiB pattern limit", name)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, fmt.Errorf("read Git exclude source: %w", err)
	}
	return externalIgnoreRules(name, data)
}

func externalIgnoreRules(name string, data []byte) ([]ignoreRule, error) {
	if len(data) >= gitPatternFileLimit {
		return nil, fmt.Errorf("cannot evaluate Git exclude source %s; reduce it below Git's 100 MiB pattern limit", name)
	}
	return parseIgnoreRules(name, string(data)), nil
}

// Ask Git for a live, typed verdict only when the actual terminal and the
// saved root preimage are both present. An index-suppressed result (no
// winning source) is not evidence of admission.
func verifyLiveLockDecision(root *os.Root, name, before string, rules []ignoreRule, mode agentsIgnoreMode) error {
	info, err := root.Lstat(agentsLockFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect %s for Git ignore evaluation: %w", agentsLockFile, err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil
	}
	state, err := readState(root, name)
	if err != nil {
		return err
	}
	if string(state.Content) != before {
		return nil // Commit validation models the saved preimage instead.
	}
	data, err := runGitIgnoreQuery(root, "check-ignore", "-v", "-z", "--non-matching", "--stdin")
	if err != nil {
		return err
	}
	fields := strings.Split(string(data), "\x00")
	if len(fields) != 5 || fields[3] != agentsLockFile {
		return fmt.Errorf("Git did not report a typed ignore result for %s; check the checkout and rerun the dry-run", agentsLockFile)
	}
	gitIgnored := !strings.HasPrefix(fields[2], "!")
	if fields[0] != "" && gitIgnored != mode.lock(rules, info.IsDir()).ignored() {
		return refuse("source_changed", name, "Git reported a different ignore decision for "+agentsLockFile+"; check the ignore sources and rerun the dry-run")
	}
	return nil
}
