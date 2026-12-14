package realize

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const worktreeOwnerComment = "# ACR WORKTREE OWNER v1 "

// Registration absence must be corroborated by the administrative directory.
// Git can omit a registration with an unreadable backlink from its listing.
func (state gitContext) collectWorktreeExclusions(ctx context.Context, claim *gitExclusionClaim, content []byte, separator int) ([]byte, int, error) {
	type removal struct {
		start, end   int
		registration string
	}
	worktrees := filepath.Join(state.layout.common.Path, "worktrees")
	absent := func(registration string) bool {
		parent, err := os.Lstat(worktrees)
		if err == nil && parent.IsDir() {
			_, err = os.Lstat(filepath.Join(worktrees, registration))
		}
		return errors.Is(err, os.ErrNotExist)
	}
	var removals []removal
	offset := 0
	for line := range bytes.Lines(content) {
		lineStart := offset
		offset += len(line)
		encoded, found := bytes.CutPrefix(bytes.TrimRight(line, "\r\n"), []byte(worktreeOwnerComment))
		if !found {
			continue
		}
		owner, err := base64.RawStdEncoding.DecodeString(string(encoded))
		if err != nil {
			continue
		}
		id, prefix, ok := strings.Cut(string(owner), "\x00")
		registration, linked := linkedRegistrationName(id)
		if !ok || !linked || !absent(registration) {
			continue
		}
		begin, end := ownedExcludeMarkers(id, prefix)
		start, stop, err := gitExcludeBlock(content, begin, end)
		if err != nil || start < 0 || start >= lineStart || !bytes.Equal(bytes.TrimRight(content[start:lineStart], "\r\n"), begin) {
			continue
		}
		patterns := exclusionBlockPatterns(content[start:stop])
		if len(patterns) < 2 || patterns[0] != worktreeOwnerComment+string(encoded) ||
			slices.ContainsFunc(patterns[1:], func(pattern string) bool { return !strings.HasPrefix(pattern, "/") }) {
			continue
		}
		removals = append(removals, removal{start, stop, registration})
	}
	if len(removals) == 0 {
		return content, separator, nil
	}
	const action = "list worktrees for Git exclusion cleanup"
	list := func() ([]byte, error) {
		return RunInspectionGit(ctx, state.layout.project.path, action, "worktree", "list", "--porcelain", "-z")
	}
	before, err := list()
	if err != nil {
		return nil, 0, err
	}
	if !bytes.HasPrefix(before, []byte("worktree ")) || !bytes.HasSuffix(before, []byte{0, 0}) {
		return nil, 0, errors.New("Git returned an incomplete worktree listing during exclusion cleanup; check 'git worktree list' and retry")
	}
	prior := claim.checkWorktrees
	claim.checkWorktrees = func() error {
		if prior != nil {
			if err := prior(); err != nil {
				return err
			}
		}
		current, err := list()
		if err != nil {
			return err
		}
		if !bytes.Equal(before, current) || slices.ContainsFunc(removals, func(block removal) bool { return !absent(block.registration) }) {
			return errors.New("Git worktree registrations changed during exclusion cleanup; retry 'acr realize'")
		}
		return nil
	}
	for _, block := range slices.Backward(removals) {
		// Git strips a BOM only at the start of the file.
		if block.start != 0 || !bytes.HasPrefix(content[block.end:], []byte("\xef\xbb\xbf")) {
			content, separator = spliceExcludeBlock(content, nil, block.start, block.end, separator)
		}
	}
	return content, separator, nil
}

func linkedRegistrationName(id string) (string, bool) {
	name, linked := strings.CutPrefix(id, "linked:")
	if !linked {
		return "", false
	}
	// Strip the device, inode and modification time. Git names may contain colons.
	for range 3 {
		index := strings.LastIndexByte(name, ':')
		if index < 0 {
			return "", false
		}
		name = name[:index]
	}
	return name, fenceBasename(name)
}
