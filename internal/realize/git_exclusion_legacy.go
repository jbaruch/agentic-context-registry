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
	if _, covered := state.ownedBlockCovers(content, state.layout.worktreeID, legacy); !covered {
		return content, separator, false, nil
	}

	retirable, err := state.legacyCoverage(ctx, claim, content, start, legacy)
	if !retirable || err != nil {
		return content, separator, false, err
	}
	after, next := spliceExcludeBlock(content, nil, start, end, separator)
	return after, next, true, nil
}

func (state gitContext) legacyCoverage(ctx context.Context, claim *gitExclusionClaim, content []byte, legacyStart int, patterns []string) (bool, error) {
	const action = "list worktrees for legacy Git exclusion cleanup"
	list, err := runInspectionGit(ctx, state.layout.project.path, action, "worktree", "list", "--porcelain", "-z")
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
	preservesOrder := false
	// An owned copy must still win over any negation that preceded the legacy
	// copy. Positive patterns alone can be moved without changing precedence.
	lastNegation := bytes.LastIndex(content[:legacyStart], []byte("\n!"))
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
			// prove coverage. Keep the existing legacy-exclusion notice.
			return false, ctx.Err()
		}
		seen[layout.worktreeID] = true
		start, covered := state.ownedBlockCovers(content, layout.worktreeID, patterns)
		if !covered {
			return false, nil
		}
		preservesOrder = preservesOrder || start > lastNegation
		worktrees = append(worktrees, worktreeRegistration{worktree, layout})
	}
	if !seen[state.layout.worktreeID] || !preservesOrder {
		return false, nil
	}
	// Lock each physical worktree before looking for local journals.
	for _, worktree := range worktrees {
		if err := claim.guardWorktree(worktree.layout.project.path, true); err != nil {
			var busy *TransactionBusyError
			if errors.As(err, &busy) {
				return false, ctx.Err()
			}
			return false, err
		}
		if err := inspectWorktreeJournals(ctx, worktree.path, worktree.layout); err != nil {
			return false, ctx.Err()
		}
	}
	claim.checkWorktrees = func() error {
		current, err := runInspectionGit(ctx, state.layout.project.path, action, "worktree", "list", "--porcelain", "-z")
		if err != nil {
			return err
		}
		changed := errors.New("Git worktree registrations changed during exclusion cleanup; retry 'acr realize'")
		if !bytes.Equal(list, current) {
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

const legacyExclusionClaimLabel = "legacy Git exclusion cleanup"

// The scan includes nested projects even when Git discovery stops at a
// ceiling or a different repository. Guard every enclosing worktree.
func (claim *gitExclusionClaim) guardJournal(project *os.Root) error {
	dir, err := filepath.Abs(project.Name())
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	for {
		if err := claim.guardWorktree(dir, false); err != nil {
			return err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func (claim *gitExclusionClaim) guardWorktree(dir string, exclusive bool) error {
	marker := filepath.Join(dir, ".git")
	info, err := namedTransactionLstat(marker)
	if !exclusive && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		// Windows rejects junctions before returning transaction metadata.
		if link, statErr := os.Lstat(marker); !exclusive && statErr == nil && link.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		return err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		if !exclusive {
			return nil // Unsupported markers cannot participate in retirement.
		}
		return gitMetadata(gitVerifyOperation, gitMarker, gitInvalid, nil)
	}
	id, ok := gitWorktreeFileIdentity(info)
	if !ok {
		return gitMetadata(gitVerifyOperation, gitMarker, gitUnknown, nil)
	}
	if claim.legacyLocks[id] != nil {
		return nil
	}
	lock, err := lockLegacyMarker(marker, info, exclusive)
	if err != nil {
		return transactionLockError(legacyExclusionClaimLabel, err)
	}
	if claim.legacyLocks == nil {
		claim.legacyLocks = make(map[string]*os.File)
	}
	claim.legacyLocks[id] = lock
	return nil
}

func legacyWorktreeLayout(ctx context.Context, worktree string) (gitLayout, error) {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return gitLayout{}, err
	}
	defer root.Close()
	// A publisher and a retiring worktree must resolve the same physical
	// marker even when the caller selected a different Git repository.
	env := slices.DeleteFunc(os.Environ(), func(variable string) bool {
		key, _, _ := strings.Cut(variable, "=")
		return strings.EqualFold(key, "GIT_DIR") || strings.EqualFold(key, "GIT_WORK_TREE") || strings.EqualFold(key, "GIT_COMMON_DIR")
	})
	return discoverGitLayoutWithEnv(ctx, root, env)
}

func (state gitContext) ownedBlockCovers(content []byte, worktreeID string, patterns []string) (int, bool) {
	begin, end := ownedExcludeMarkers(worktreeID, state.layout.prefix)
	start, stop, err := gitExcludeBlock(content, begin, end)
	if err != nil || start < 0 {
		return 0, false
	}
	owned := make(map[string]bool)
	for _, pattern := range exclusionBlockPatterns(content[start:stop]) {
		owned[pattern] = true
	}
	for _, pattern := range patterns {
		if !owned[pattern] {
			return 0, false
		}
	}
	return start, true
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
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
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
			project, err := root.OpenRoot(path.Dir(name))
			if err != nil {
				return err
			}
			_, err = InspectRootTransactions(project)
			return errors.Join(err, project.Close())
		}
		return nil
	})
	if err != nil {
		return err
	}
	return layout.verify(root)
}
