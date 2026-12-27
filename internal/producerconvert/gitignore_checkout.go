package producerconvert

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const foldedAgentsPathspec = ":(top,icase,glob)" + agentsDir + "/**"

type ignoreCheckout struct {
	git, folded            bool
	nestedSource           string
	nestedIndexOnly        bool
	nested                 []ignoreRule
	nativeLock             string
	indexedLockAlias       string
	indexedCanonicalLock   bool
	indexedCanonicalParent bool
	canonicalParentGitlink bool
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
			return nil, diagnostic.WithAdvice(fmt.Errorf("invalid ignore index entry"), "check the checkout's index")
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

func (c *ignoreCheckout) inspectLockIndex(entries []ignoreIndexEntry) {
	var parentAlias string
	for _, entry := range entries {
		if ignoreEqualFold(entry.name, agentsLockFile) {
			// Git can treat the lock as already tracked under the alias
			// during discovery, before applying staged deletions. On a
			// folding filesystem, creating the lock can also revive it.
			if entry.name != agentsLockFile {
				c.indexedLockAlias = entry.name
				return
			}
			// A stage-zero lock will be updated as tracked when materialized,
			// even if the file was missing during planning.
			c.indexedCanonicalLock = c.indexedCanonicalLock || entry.stage == "0"
			continue
		}
		if entry.deleted {
			continue
		}
		parent, _, descendant := strings.Cut(entry.name, "/")
		if !descendant {
			continue
		}
		if parent == agentsDir {
			c.indexedCanonicalParent = true
		} else if parentAlias == "" {
			parentAlias = parent + "/" + agentsLockName
		}
	}
	// If the exact file is already indexed, a sibling's directory spelling
	// cannot override it without a competing file alias.
	if !c.indexedCanonicalLock {
		c.indexedLockAlias = parentAlias
	}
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
			return c, diagnostic.WithAdvice(fmt.Errorf("Git did not report a boolean core.ignoreCase"), "check the checkout's configuration before retrying")
		}
		index, err = readIgnoreIndex(root, ":(top,icase,glob)"+agentsDir)
		if err != nil {
			return c, err
		}
		c.git, c.folded = true, string(config) == "true\n"
		for _, entry := range index {
			// A parent gitlink at any stage prevents ordinary staging even
			// when absent from disk. Git may fold the parent's index spelling.
			if entry.mode == "160000" && (entry.name == agentsDir || c.folded && ignoreEqualFold(entry.name, agentsDir)) {
				c.canonicalParentGitlink = true
				return c, nil
			}
		}
	}

	parent := agentsDir
	if err := checkParents(root, agentsIgnoreFile); err == nil {
		parent, err = nativePathSpelling(root, agentsDir)
		if err != nil {
			return c, err
		}
		if parent == "" {
			return c, refuse("source_changed", agentsDir, "directory changed during ignore lookup", "rerun the dry-run")
		}
		if parent == agentsDir {
			c.canonicalParentGitlink, err = hasEmbeddedGitMetadata(root, parent)
			if c.canonicalParentGitlink || err != nil {
				return c, err
			}
		}
		c.nestedSource, err = nativePathSpelling(root, path.Join(parent, ".gitignore"))
		if err != nil {
			return c, err
		}
		c.nativeLock, err = nativePathSpelling(root, path.Join(parent, agentsLockName))
		if err != nil {
			return c, err
		}
		if c.nativeLock == "" && parent != agentsDir {
			c.nativeLock = path.Join(parent, agentsLockName)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return c, err
	}
	c.inspectLockIndex(index)
	// The fallback follows native traversal, not the directory spelling
	// Git could later inherit when staging the lock.
	var indexedSource ignoreIndexEntry
	if c.nestedSource == "" {
		indexedSource = indexIgnoreSource(index, path.Join(parent, ".gitignore"))
		c.nestedSource = indexedSource.name
		c.nestedIndexOnly = indexedSource.name != ""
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
	if !c.nestedIndexOnly {
		info, err := root.Lstat(c.nestedSource)
		if err != nil {
			return c, err
		}
		data, err = readBoundedIgnoreFile(root, c.nestedSource, info)
		if err != nil {
			return c, err
		}
	} else {
		if indexedSource.mode != "100644" && indexedSource.mode != "100755" {
			return c, refuse("unsafe_path", c.nestedSource, "only regular index-only ignore files can be evaluated", "replace this entry with a regular file and rerun the dry-run")
		}
		metadata, err := runGitIgnoreQuery(root, "cat-file", "-s", indexedSource.blob)
		if err != nil {
			return c, fmt.Errorf("inspect index copy of %s: %w", c.nestedSource, err)
		}
		text, terminated := strings.CutSuffix(string(metadata), "\n")
		size, err := strconv.ParseUint(text, 10, 64)
		if err != nil || !terminated {
			return c, diagnostic.WithAdvice(fmt.Errorf("invalid Git blob size for %s", c.nestedSource), "check the checkout's index")
		}
		if size >= gitPatternFileLimit {
			return c, ignoreFileLimit(c.nestedSource)
		}
		data, err = runGitIgnoreQuery(root, "cat-file", "blob", indexedSource.blob)
		if err != nil {
			return c, fmt.Errorf("read index copy of %s: %w", c.nestedSource, err)
		}
		if uint64(len(data)) != size {
			return c, diagnostic.WithAdvice(fmt.Errorf("Git blob size changed for %s", c.nestedSource), "check the checkout's index")
		}
	}
	c.nested = parseIgnoreRules(c.nestedSource, string(data))
	return c, nil
}

func (c ignoreCheckout) mode(root *os.Root, rules []ignoreRule, folded bool) (agentsIgnoreMode, Blocker, error) {
	mode := agentsIgnoreMode{folded: folded, nested: c.nested}
	pruned := mode.parent(rules).ignored()
	if pruned && c.nestedSource != "" {
		return mode, adviceBlocker(c.nestedSource, nestedAgentsIgnoreReason, nestedAgentsIgnoreAdvice), nil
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

// Return the on-disk spelling reached by native lookup, or empty if absent.
func nativePathSpelling(root *os.Root, name string) (string, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", name, err)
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
		// Directory identity is unambiguous. Files may have hard links, so
		// restrict file candidates to aliases of the requested spelling.
		if info.IsDir() && !entry.IsDir() || !info.IsDir() && !ignoreEqualFold(entry.Name(), base) {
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
	return "", refuse("source_changed", name, "cannot establish the spelling reached by native lookup", "restore the canonical spelling and rerun the dry-run")
}

func (c ignoreCheckout) lockSpellingBlocker(root *os.Root, rules []ignoreRule, mode agentsIgnoreMode, hasTail bool) (Blocker, error) {
	// Successful lowercase lookup does not establish the path that an
	// ordinary git add records, even when no new exception is needed.
	if c.nativeLock != "" && c.nativeLock != agentsLockFile {
		return Blocker{Path: c.nativeLock, Reason: "Git can traverse this spelling instead of .agents/registry.lock", Remedy: "restore the canonical path spelling and rerun the dry-run"}, nil
	}
	if c.git && mode.folded && c.indexedLockAlias != "" {
		return Blocker{Path: c.indexedLockAlias, Reason: "this spelling in Git's index can prevent staging .agents/registry.lock under its canonical name", Remedy: "restore the canonical path spelling in the index and rerun the dry-run"}, nil
	}
	// Separately, pattern folding can widen a new exception to a distinct
	// path that native lookup and staged spelling did not select.
	if !mode.folded {
		return Blocker{}, nil
	}
	dirAdmitted := !mode.lock(rules, true).ignored()
	if hasTail {
		return foldedLockAlias(root, dirAdmitted && !c.indexedCanonicalLock)
	}
	if c.indexedCanonicalLock {
		return Blocker{}, nil
	}

	// Removing managed comments leaves these live rules unchanged. Git can
	// enumerate admitted authored paths, but cannot report the spelling it
	// would assign to the not-yet-materialized canonical lock.
	if !c.git {
		return standaloneLockAlias(root, rules, dirAdmitted)
	}
	data, err := runGitIgnoreQuery(root, "ls-files", "--others", "--exclude-standard", "-z", "--", foldedAgentsPathspec)
	if err != nil {
		return Blocker{}, err
	}
	for name := range strings.SplitSeq(string(data), "\x00") {
		leaf := strings.TrimSuffix(name, "/")
		parent, _, descendant := strings.Cut(leaf, "/")
		if leaf != agentsLockFile && ignoreEqualFold(leaf, agentsLockFile) ||
			descendant && !c.indexedCanonicalParent && parent != agentsDir && ignoreEqualFold(parent, agentsDir) {
			return stagingAliasBlocker(leaf), nil
		}
	}
	return Blocker{}, nil
}

func stagingAliasBlocker(name string) Blocker {
	return adviceBlocker(name, "this path can prevent Git from staging .agents/registry.lock under its canonical name", "reconcile the path spelling and rerun the dry-run")
}

// An admitted directory with embedded Git metadata might itself be staged
// as a Git link, even when it has no stageable worktree files. This checks
// for metadata without interpreting it or following Git's references.
func hasEmbeddedGitMetadata(root *os.Root, dir string) (bool, error) {
	name := path.Join(dir, ".git")
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect %s for embedded Git metadata: %w", name, err)
	}
	switch {
	case info.IsDir():
		if _, err := root.Lstat(path.Join(name, "HEAD")); errors.Is(err, fs.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, fmt.Errorf("inspect %s/HEAD for embedded Git metadata: %w", name, err)
		}
	case info.Mode().IsRegular():
		state, err := readState(root, name)
		return strings.HasPrefix(string(state.Content), "gitdir: "), err
	default:
		return info.Mode()&fs.ModeSymlink != 0, nil
	}
	return true, nil
}

func standaloneGitlinkBlocker(root *os.Root, dir string) (Blocker, error) {
	if embedded, err := hasEmbeddedGitMetadata(root, dir); !embedded || err != nil {
		return Blocker{}, err
	}
	return Blocker{Path: dir, Reason: "embedded Git metadata makes the staging spelling uncertain in a standalone package", Remedy: "rerun the dry-run from the intended Git checkout"}, nil
}

func standaloneLockAlias(root *os.Root, rules []ignoreRule, dirAdmitted bool) (Blocker, error) {
	parents, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return Blocker{}, fmt.Errorf("inspect .agents case variants: %w", err)
	}
	// A distinct folded parent matters only if Git could stage a descendant.
	// Each scope has precedence over its ancestors and uses paths relative
	// to the directory it came from. Never descend through an ignored dir.
	var firstAdmitted func(string, [][]ignoreRule) (Blocker, error)
	firstAdmitted = func(dir string, scopes [][]ignoreRule) (Blocker, error) {
		if conflict, err := standaloneGitlinkBlocker(root, dir); conflict.Path != "" || err != nil {
			return conflict, err
		}
		name := path.Join(dir, ".gitignore")
		var nested []ignoreRule
		if info, err := root.Lstat(name); err == nil && info.Mode().IsRegular() {
			data, err := readBoundedIgnoreFile(root, name, info)
			if err != nil {
				return Blocker{}, err
			}
			nested = parseIgnoreRules(name, string(data))
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Blocker{}, fmt.Errorf("inspect %s for ignore evaluation: %w", name, err)
		}
		scopes = append(scopes, nested)
		entries, err := fs.ReadDir(root.FS(), dir)
		if err != nil {
			return Blocker{}, fmt.Errorf("inspect staging candidates in %s: %w", dir, err)
		}
		for _, entry := range entries {
			if ignoreEqualFold(entry.Name(), ".git") {
				continue
			}
			name := path.Join(dir, entry.Name())
			var winner ignoreRule
			relative := name
			for _, scope := range scopes {
				if rule := ignoreWinner(scope, relative, entry.IsDir(), true); rule.line != 0 {
					winner = rule
				}
				_, relative, _ = strings.Cut(relative, "/")
			}
			if winner.ignored() {
				continue
			}
			if entry.IsDir() {
				if conflict, err := firstAdmitted(name, scopes); conflict.Path != "" || err != nil {
					return conflict, err
				}
			} else if entry.Type().IsRegular() || entry.Type()&fs.ModeSymlink != 0 {
				return stagingAliasBlocker(name), nil
			}
		}
		return Blocker{}, nil
	}
	for _, parent := range parents {
		name := parent.Name()
		if !parent.IsDir() || !ignoreEqualFold(name, agentsDir) {
			continue
		}
		if name != agentsDir {
			if conflict, err := firstAdmitted(name, [][]ignoreRule{rules}); conflict.Path != "" || err != nil {
				return conflict, err
			}
			continue
		}
		entries, err := fs.ReadDir(root.FS(), name)
		if err != nil {
			return Blocker{}, fmt.Errorf("inspect case variants of %s: %w", agentsLockFile, err)
		}
		for _, entry := range entries {
			leaf := entry.Name()
			if leaf == agentsLockName || !ignoreEqualFold(leaf, agentsLockName) {
				continue
			}
			alias := path.Join(name, leaf)
			if entry.IsDir() {
				// Git applies directory rules before considering a Git link.
				if !dirAdmitted {
					continue
				}
				if conflict, err := standaloneGitlinkBlocker(root, alias); conflict.Path != "" || err != nil {
					return conflict, err
				}
			} else if entry.Type().IsRegular() || entry.Type()&fs.ModeSymlink != 0 {
				// The same folded file rules admit either spelling.
				return stagingAliasBlocker(alias), nil
			}
		}
	}
	return Blocker{}, nil
}

func foldedLockAlias(root *os.Root, dirAdmitted bool) (Blocker, error) {
	for _, target := range []string{agentsDir, agentsLockFile} {
		entries, err := fs.ReadDir(root.FS(), path.Dir(target))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Blocker{}, fmt.Errorf("inspect case variants of %s: %w", target, err)
		}
		for _, entry := range entries {
			if entry.Name() == path.Base(target) || !ignoreEqualFold(entry.Name(), path.Base(target)) {
				continue
			}
			alias := path.Join(path.Dir(target), entry.Name())
			if entry.IsDir() == (target == agentsDir) {
				return adviceBlocker(alias, agentsCaseReason, agentsCaseAdvice), nil
			}
			if target == agentsLockFile && dirAdmitted {
				// The rendered tail preserves directory ignore decisions, but
				// an already admitted Git link can collide with the new lock.
				if embedded, err := hasEmbeddedGitMetadata(root, alias); err != nil {
					return Blocker{}, err
				} else if embedded {
					return stagingAliasBlocker(alias), nil
				}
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
	if !info.Mode().IsRegular() {
		return nil, diagnostic.WithAdvice(fmt.Errorf("cannot evaluate Git exclude source %s", name), "use a regular file below Git's 100 MiB pattern limit")
	}
	data, err := readBoundedIgnoreFile(nil, name, info)
	if err != nil {
		return nil, err
	}
	return parseIgnoreRules(name, string(data)), nil
}

func ignoreFileLimit(name string) error {
	return diagnostic.WithAdvice(fmt.Errorf("cannot evaluate Git exclude source %s", name), "reduce it below Git's 100 MiB pattern limit")
}

// The caller selects the path and its expected file. Configured excludes may
// resolve symlinks outside the checkout; nested ignores use the confined root.
func readBoundedIgnoreFile(root *os.Root, name string, expected fs.FileInfo) (data []byte, err error) {
	if !expected.Mode().IsRegular() {
		return nil, refuse("unsafe_path", name, "only regular files can be converted", "replace the symlink or special file")
	}
	if expected.Size() >= gitPatternFileLimit {
		return nil, ignoreFileLimit(name)
	}
	if root != nil {
		if err := checkParents(root, name); err != nil {
			return nil, err
		}
	}
	f, err := openGitIgnoreSource(root, name)
	if err != nil {
		return nil, fmt.Errorf("open Git exclude source %q: %w", name, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	opened, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect open Git exclude source %q: %w", name, err)
	}
	if !opened.Mode().IsRegular() || !os.SameFile(expected, opened) || (root != nil && expected.Mode() != opened.Mode()) {
		return nil, refuse("source_changed", name, "ignore file changed while opening", "rerun the dry-run")
	}
	if opened.Size() >= gitPatternFileLimit {
		return nil, ignoreFileLimit(name)
	}
	data, err = io.ReadAll(io.LimitReader(f, gitPatternFileLimit))
	if err != nil {
		return nil, fmt.Errorf("read Git exclude source %q: %w", name, err)
	}
	if len(data) >= gitPatternFileLimit {
		return nil, ignoreFileLimit(name)
	}
	if root != nil {
		again, err := root.Lstat(name)
		if err != nil {
			return nil, err
		}
		if !os.SameFile(expected, again) || expected.Mode() != again.Mode() {
			return nil, refuse("source_changed", name, "ignore file changed while reading", "rerun the dry-run")
		}
	}
	return data, nil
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
		return diagnostic.WithAdvice(fmt.Errorf("Git did not report a typed ignore result for %s", agentsLockFile), "check the checkout and rerun the dry-run")
	}
	gitIgnored := !strings.HasPrefix(fields[2], "!")
	if fields[0] != "" && gitIgnored != mode.lock(rules, info.IsDir()).ignored() {
		return refuse("source_changed", name, "Git reported a different ignore decision for "+agentsLockFile, "check the ignore sources and rerun the dry-run")
	}
	return nil
}
