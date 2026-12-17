package realize

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// retireLegacyExclude runs under the shared exclusion claim. Verify against
// the proposed owned block, since the current realization may change it.
func (state gitContext) retireLegacyExclude(ctx context.Context, claim *gitExclusionClaim, content []byte, separator int) ([]byte, int, bool, error) {
	start, end, err := state.legacyExcludeBlock(content)
	if err != nil || start < 0 {
		return content, separator, false, err
	}
	// Git strips a UTF-8 BOM only at the start of an exclude file.
	// Exposing one by removing the first block can change a user rule.
	if start == 0 && bytes.HasPrefix(content[end:], []byte("\xef\xbb\xbf")) {
		return content, separator, false, nil
	}
	legacy := exclusionBlockPatterns(content[start:end])
	for _, pattern := range legacy {
		// ACR emits anchored positive patterns. Leave unfamiliar block
		// contents alone, even if duplicated in a worktree's owned block.
		if !strings.HasPrefix(pattern, "/") {
			return content, separator, false, nil
		}
	}
	begin, finish := ownedExcludeMarkers(state.layout.worktreeID, state.layout.prefix)
	if own, _, err := gitExcludeBlock(content, begin, finish); err != nil || own < 0 {
		return content, separator, false, nil
	}

	retirable, err := state.legacyRetirementReady(ctx, claim, content, start, legacy)
	if !retirable || err != nil {
		return content, separator, false, err
	}
	after, next := spliceExcludeBlock(content, nil, start, end, separator)
	return after, next, true, nil
}

func (state gitContext) legacyRetirementReady(ctx context.Context, claim *gitExclusionClaim, content []byte, legacyStart int, patterns []string) (bool, error) {
	const action = "list worktrees for legacy Git exclusion cleanup"
	list, err := RunInspectionGit(ctx, state.layout.project.path, action, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false, ctx.Err()
	}
	if !bytes.HasSuffix(list, []byte{0, 0}) {
		return false, nil
	}
	type worktreeRegistration struct {
		path   string
		layout gitLayout
	}
	var worktrees []worktreeRegistration
	seen := make(map[string]bool)
	linked := make(map[string]bool)
	preservesOrder := false
	// An owned copy must still win over any negation that preceded the legacy
	// copy. Positive patterns alone can be moved without changing precedence.
	lastNegation := bytes.LastIndex(content[:legacyStart], []byte("\n!"))
	if bytes.HasPrefix(content[:legacyStart], []byte("!")) && lastNegation < 0 {
		lastNegation = 0
	}
	patternOrder := make(map[string]bool)
	for record := range strings.SplitSeq(string(list), "\x00\x00") {
		if record == "" {
			continue
		}
		fields := strings.Split(record, "\x00")
		worktree, ok := strings.CutPrefix(fields[0], "worktree ")
		if !ok || !filepath.IsAbs(worktree) {
			return false, nil
		}
		if len(fields) == 2 && fields[1] == "bare" {
			continue
		}
		layout, err := legacyWorktreeLayout(ctx, worktree)
		if err != nil || !layout.present() || layout.prefix != "" ||
			layout.common != state.layout.common || layout.info != state.layout.info || seen[layout.worktreeID] {
			// Inaccessible, missing, or unverified registrations cannot
			// prove ownership. Keep the existing legacy-exclusion notice.
			return false, ctx.Err()
		}
		seen[layout.worktreeID] = true
		if layout.linked {
			linked[layout.private.Path] = true
		}
		begin, end := ownedExcludeMarkers(layout.worktreeID, state.layout.prefix)
		start, stop, err := gitExcludeBlock(content, begin, end)
		if err != nil || start < 0 {
			return false, nil
		}
		preservesOrder = preservesOrder || start > lastNegation
		if lastNegation >= 0 {
			for _, pattern := range exclusionBlockPatterns(content[start:stop]) {
				patternOrder[pattern] = patternOrder[pattern] || start > lastNegation
			}
		}
		worktrees = append(worktrees, worktreeRegistration{worktree, layout})
	}
	// Git silently omits registrations whose backlinks it cannot read.
	registrationsMatch := func() bool {
		dir := filepath.Join(state.layout.common.Path, "worktrees")
		entries, err := os.ReadDir(dir)
		if err != nil {
			return errors.Is(err, fs.ErrNotExist) && len(linked) == 0
		}
		for _, entry := range entries {
			if !linked[filepath.Join(dir, entry.Name())] {
				return false
			}
		}
		return len(entries) == len(linked)
	}
	if !seen[state.layout.worktreeID] || !preservesOrder || !registrationsMatch() {
		return false, nil
	}
	// A stale pattern can disappear. A surviving copy must still outweigh
	// any negation that the legacy copy outweighed.
	for _, pattern := range patterns {
		if wins, copied := patternOrder[pattern]; copied && !wins {
			return false, nil
		}
	}
	for _, worktree := range worktrees {
		if err := inspectWorktreeJournals(ctx, worktree.path, worktree.layout); err != nil {
			return false, ctx.Err()
		}
	}
	claim.checkWorktrees = func() error {
		current, err := RunInspectionGit(ctx, state.layout.project.path, action, "worktree", "list", "--porcelain", "-z")
		if err != nil {
			return err
		}
		changed := errors.New("Git worktree registrations changed during exclusion cleanup; retry 'acr realize'")
		if !bytes.Equal(list, current) || !registrationsMatch() {
			return changed
		}
		// Reusing a path and commit can leave the porcelain list identical.
		for _, worktree := range worktrees {
			layout := worktree.layout
			if layout.project.verify() != nil || layout.verifyAnchors() != nil {
				return changed
			}
		}
		return nil
	}
	return true, ctx.Err()
}

func legacyWorktreeLayout(ctx context.Context, worktree string) (gitLayout, error) {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return gitLayout{}, err
	}
	defer root.Close()
	// Resolve the registered worktree even when the caller selected a
	// different Git repository.
	env := slices.DeleteFunc(os.Environ(), func(variable string) bool {
		key, _, _ := strings.Cut(variable, "=")
		return strings.EqualFold(key, "GIT_DIR") || strings.EqualFold(key, "GIT_WORK_TREE") || strings.EqualFold(key, "GIT_COMMON_DIR")
	})
	return discoverGitLayoutWithEnv(ctx, root, env)
}

func exclusionBlockPatterns(block []byte) []string {
	lines := strings.Split(strings.TrimSuffix(string(block), "\n"), "\n")
	patterns := lines[1 : len(lines)-1]
	for index, line := range patterns {
		patterns[index] = strings.TrimSuffix(line, "\r")
	}
	return patterns
}

func inspectWorktreeJournals(ctx context.Context, worktree string, layout gitLayout) error {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := layout.verify(root); err != nil {
		return err
	}
	// The walk skips verified Git metadata. Check that it can be opened
	// before trusting this worktree for retirement.
	metadata, err := os.Open(layout.private.Path)
	if err != nil {
		return err
	}
	if err := metadata.Close(); err != nil {
		return err
	}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// The entry alone is enough. Never open an untrusted peer manifest.
		parent := path.Dir(name)
		if strings.EqualFold(path.Base(parent), ".acr-transactions") &&
			strings.EqualFold(path.Base(path.Dir(parent)), ".agents") &&
			(entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") || strings.HasPrefix(entry.Name(), committedVendorPrefix)) {
			return errors.New("pending worktree journal")
		}
		switch strings.ToLower(path.Base(name)) {
		case ".git":
			if entry.IsDir() {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if sameTransactionFile(info, layout.marker.info) {
					return fs.SkipDir
				}
			}
		case ".agents":
			if !entry.IsDir() {
				return errors.New("cannot verify transactions in a non-directory .agents")
			}
		case ".acr-transactions":
			if strings.EqualFold(path.Base(parent), ".agents") && !entry.IsDir() {
				return errors.New("cannot verify worktree transaction directory")
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return layout.verify(root)
}
