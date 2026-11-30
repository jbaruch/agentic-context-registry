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
	git    bool
	folded bool
	index  string
}

func readIgnoreCheckout(root *os.Root) (ignoreCheckout, error) {
	metadata, err := gitIgnoreMetadata(root)
	if err != nil || metadata == nil {
		return ignoreCheckout{}, err
	}
	config, err := runGitIgnoreQuery(root, "config", "--type=bool", "--get", "core.ignoreCase")
	if err != nil {
		return ignoreCheckout{}, err
	}
	if string(config) != "" && string(config) != "false\n" && string(config) != "true\n" {
		return ignoreCheckout{}, fmt.Errorf("Git did not report a boolean core.ignoreCase; check the checkout's configuration before retrying")
	}
	index, err := runGitIgnoreQuery(root, "ls-files", "--cached", "--stage", "-t", "-z", "--",
		":(top,literal,icase)"+agentsIgnoreFile, ":(top,literal,icase)"+agentsLockFile)
	return ignoreCheckout{git: true, folded: string(config) == "true\n", index: string(index)}, err
}

func (c ignoreCheckout) mode(root *os.Root, rules []ignoreRule, folded bool) (agentsIgnoreMode, Blocker, error) {
	mode := agentsIgnoreMode{folded: folded}
	pruned := mode.parent(rules).ignored()
	exists, err := c.nestedOnDisk(root)
	if err != nil {
		return mode, Blocker{}, err
	}
	if exists && pruned {
		return mode, Blocker{Path: agentsIgnoreFile, Reason: nestedAgentsIgnoreReason}, nil
	}
	if exists {
		data, err := readState(root, agentsIgnoreFile)
		if err != nil {
			return mode, Blocker{}, err
		}
		mode.nested, err = externalIgnoreRules(agentsIgnoreFile, data.Content)
		if err != nil {
			return mode, Blocker{}, err
		}
	}
	for entry := range strings.SplitSeq(c.index, "\x00") {
		meta, name, ok := strings.Cut(entry, "\t")
		if !ok || !(name == agentsIgnoreFile || folded && ignoreEqualFold(name, agentsIgnoreFile)) {
			continue
		}
		if pruned {
			// Keep the conservative guard for every potentially newly
			// activated nested source, including folded index aliases.
			return mode, Blocker{Path: name, Reason: nestedAgentsIgnoreReason}, nil
		}
		// Git's index-only fallback uses a byte-exact skip-worktree
		// entry. A normal unstaged deletion does not load its blob.
		if exists || name != agentsIgnoreFile {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 4 {
			return mode, Blocker{}, fmt.Errorf("invalid nested ignore index entry; check the checkout's index")
		}
		if fields[0] != "S" || fields[3] != "0" || !strings.HasPrefix(fields[1], "100") {
			continue
		}
		data, err := runGitIgnoreQuery(root, "cat-file", "blob", fields[2])
		if err != nil {
			return mode, Blocker{}, err
		}
		mode.nested, err = externalIgnoreRules(name, data)
		if err != nil {
			return mode, Blocker{}, err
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

func (c ignoreCheckout) nestedOnDisk(root *os.Root) (bool, error) {
	if !c.git {
		// A standalone archive has no checkout spelling resolution. Use
		// the authored entries, independent of the host filesystem's fold.
		for _, name := range []string{agentsDir, agentsIgnoreFile} {
			entries, err := fs.ReadDir(root.FS(), path.Dir(name))
			if err != nil {
				return false, err
			}
			found := false
			for _, entry := range entries {
				if entry.Name() == path.Base(name) {
					found = true
					break
				}
			}
			if !found {
				return false, nil
			}
			if name == agentsDir {
				if err := checkParents(root, agentsIgnoreFile); err != nil {
					return false, err
				}
			}
		}
		return true, nil
	}
	if err := checkParents(root, agentsIgnoreFile); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	_, err := root.Lstat(agentsIgnoreFile)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect nested %s: %w", agentsIgnoreFile, err)
	}
	return true, nil
}

func (c ignoreCheckout) lockAlias(root *os.Root) (Blocker, error) {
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
