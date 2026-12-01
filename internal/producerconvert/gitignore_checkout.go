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
	git, folded      bool
	nestedSource     string
	nested           []ignoreRule
	nativeLock       string
	indexedLockAlias string
}

type ignoreIndexEntry struct {
	name, mode, blob, stage string
	tag                     byte
	deleted                 bool
}

func readIgnoreIndex(root *os.Root, pathspec string) ([]ignoreIndexEntry, error) {
	data, err := runGitIgnoreQuery(root, "ls-files", "--cached", "--deleted", "--stage", "-v", "-z", "--", pathspec)
	if err != nil {
		return nil, err
	}
	var entries []ignoreIndexEntry
	deleted := map[string]bool{}
	for record := range strings.SplitSeq(string(data), "\x00") {
		if record == "" {
			continue
		}
		meta, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || name == "" || len(fields) != 4 || len(fields[0]) != 1 {
			return nil, fmt.Errorf("invalid ignore index entry; check the checkout's index")
		}
		switch tag := fields[0][0]; tag {
		case 'R':
			deleted[name] = true
		case 'r': // Assume-unchanged entries are kept by ordinary git add.
		default:
			entries = append(entries, ignoreIndexEntry{name: name, mode: fields[1], blob: fields[2], stage: fields[3], tag: tag})
		}
	}
	for i := range entries {
		entries[i].deleted = deleted[entries[i].name]
	}
	return entries, nil
}

func indexedLockAlias(entries []ignoreIndexEntry) string {
	var parentAlias string
	var canonicalLock bool
	for _, entry := range entries {
		if ignoreEqualFold(entry.name, agentsLockFile) {
			// Git can treat the lock as already tracked under the alias
			// during discovery, before applying staged deletions. On a
			// folding filesystem, creating the lock can also revive it.
			if entry.name != agentsLockFile {
				return entry.name
			}
			canonicalLock = true
			continue
		}
		parent, _, _ := strings.Cut(entry.name, "/")
		if !entry.deleted && parent != agentsDir && parentAlias == "" {
			parentAlias = parent + "/" + agentsLockName
		}
	}
	// If the exact file is already indexed, a sibling's directory spelling
	// cannot override it without a competing file alias.
	if canonicalLock {
		return ""
	}
	return parentAlias
}

func indexIgnoreSource(entries []ignoreIndexEntry, name string) ignoreIndexEntry {
	// After native lookup fails, Git uses only a byte-exact stage-zero
	// skip-worktree entry. Pattern folding and ordinary deletions do not apply.
	for _, entry := range entries {
		if entry.name == name && entry.stage == "0" && (entry.tag == 'S' || entry.tag == 's') {
			return entry
		}
	}
	return ignoreIndexEntry{}
}

func readIgnoreCheckout(root *os.Root, rules []ignoreRule) (ignoreCheckout, error) {
	var c ignoreCheckout
	var index []ignoreIndexEntry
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
		index, err = readIgnoreIndex(root, ":(top,icase,glob)"+agentsDir+"/**")
		if err != nil {
			return c, err
		}
		c.git, c.folded = true, string(config) == "true\n"
	}

	parent := agentsDir
	if err := checkParents(root, agentsIgnoreFile); err == nil {
		parent, err = ignorePathSpelling(root, agentsDir)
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
		c.nativeLock, err = ignorePathSpelling(root, path.Join(parent, agentsLockName))
		if err != nil {
			return c, err
		}
		if c.nativeLock == "" && parent != agentsDir {
			c.nativeLock = path.Join(parent, agentsLockName)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return c, err
	}
	c.indexedLockAlias = indexedLockAlias(index)
	// The fallback follows native traversal, not the directory spelling
	// Git could later inherit when staging the lock.
	var indexedSource ignoreIndexEntry
	if c.nestedSource == "" {
		indexedSource = indexIgnoreSource(index, path.Join(parent, ".gitignore"))
		c.nestedSource = indexedSource.name
	}
	// A source in a pruned scope is a reopening blocker. It does not
	// contribute rules to a plan and does not have to be opened.
	active := !ignoreWinner(rules, agentsDir, true, c.folded).ignored()
	if !c.git {
		active = active && !ignoreWinner(rules, agentsDir, true, true).ignored()
	}
	if c.nestedSource == "" || !active {
		return c, nil
	}
	var data []byte
	if indexedSource.name == "" {
		state, err := readState(root, c.nestedSource)
		if err != nil {
			return c, err
		}
		data = state.Content
	} else {
		if indexedSource.mode != "100644" && indexedSource.mode != "100755" {
			return c, refuse("unsafe_path", c.nestedSource, "only regular index-only ignore files can be evaluated; replace this entry with a regular file and rerun the dry-run")
		}
		data, err = runGitIgnoreQuery(root, "cat-file", "blob", indexedSource.blob)
		if err != nil {
			return c, err
		}
	}
	c.nested, err = externalIgnoreRules(c.nestedSource, data)
	return c, err
}

func (c ignoreCheckout) mode(root *os.Root, rules []ignoreRule, folded bool) (agentsIgnoreMode, Blocker, error) {
	mode := agentsIgnoreMode{folded: folded, nested: c.nested}
	pruned := mode.parent(rules).ignored()
	if pruned && c.nestedSource != "" {
		return mode, Blocker{Path: c.nestedSource, Reason: nestedAgentsIgnoreReason}, nil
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
	// Successful lowercase lookup does not establish the path that an
	// ordinary git add records, even when no new exception is needed.
	if c.nativeLock != "" && c.nativeLock != agentsLockFile {
		return Blocker{Path: c.nativeLock, Reason: "Git can traverse this spelling instead of .agents/registry.lock; restore the canonical path spelling and rerun the dry-run"}, nil
	}
	if c.git && folded && c.indexedLockAlias != "" {
		return Blocker{Path: c.indexedLockAlias, Reason: "this spelling in Git's index can prevent staging .agents/registry.lock under its canonical name; restore the canonical path spelling in the index and rerun the dry-run"}, nil
	}
	// Separately, pattern folding can widen a new exception to a distinct
	// path that native lookup and staged spelling did not select.
	if folded && hasTail {
		return foldedLockAlias(root)
	}
	return Blocker{}, nil
}

func foldedLockAlias(root *os.Root) (Blocker, error) {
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
