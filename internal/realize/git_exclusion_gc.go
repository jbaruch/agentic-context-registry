package realize

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const worktreeOwnerComment = "# ACR WORKTREE OWNER v2 "

func (layout gitLayout) exclusionRepositoryID() string {
	return fmt.Sprintf("%d:%d", layout.common.Device, layout.common.Inode)
}

// Worktree names can be reused. Only an absent slot or a verified commondir
// identity can distinguish a retired registration from a live owner.
func (layout gitLayout) exclusionRegistration(name string) (id string, verified bool) {
	common, err := namedTransactionLstat(layout.common.Path)
	if err != nil || !layout.common.matches(common) {
		return "", false
	}
	worktrees := filepath.Join(layout.common.Path, "worktrees")
	parent, err := namedTransactionLstat(worktrees)
	if err != nil || !parent.IsDir() {
		return "", errors.Is(err, os.ErrNotExist)
	}
	slot := filepath.Join(worktrees, name)
	registration, err := namedTransactionLstat(slot)
	if err != nil || !registration.IsDir() {
		return "", errors.Is(err, os.ErrNotExist)
	}
	marker, err := namedTransactionLstat(filepath.Join(slot, "commondir"))
	if err != nil {
		return "", false
	}
	id, err = gitWorktreeIdentity(slot, true, marker)
	return id, err == nil
}

func (state gitContext) collectWorktreeExclusions(claim *gitExclusionClaim, content []byte, separator int) ([]byte, int) {
	type removal struct {
		start, end   int
		registration string
		observedID   string
	}
	repository := state.layout.exclusionRepositoryID()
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
		id, scope, ok := strings.Cut(string(owner), "\x00")
		prefix, ownerRepo, scoped := strings.Cut(scope, "\x00")
		registration, linked := linkedRegistrationName(id)
		if !ok || !scoped || !linked || ownerRepo != repository {
			continue
		}
		begin, end := ownedExcludeMarkers(id, prefix)
		start, stop, err := gitExcludeBlock(content, begin, end)
		if err != nil || start < 0 || start >= lineStart || !bytes.Equal(bytes.TrimRight(content[start:lineStart], "\r\n"), begin) {
			continue
		}
		patterns := exclusionBlockPatterns(content[start:stop])
		anchor := gitExcludePattern(prefix)
		if len(patterns) < 2 || patterns[0] != worktreeOwnerComment+string(encoded) ||
			slices.ContainsFunc(patterns[1:], func(pattern string) bool { return !strings.HasPrefix(pattern, anchor) }) {
			continue
		}
		observed, verified := state.layout.exclusionRegistration(registration)
		if verified && observed != id {
			removals = append(removals, removal{start, stop, registration, observed})
		}
	}
	if len(removals) == 0 {
		return content, separator
	}
	prior := claim.checkWorktrees
	claim.checkWorktrees = func() error {
		if prior != nil {
			if err := prior(); err != nil {
				return err
			}
		}
		for _, block := range removals {
			current, verified := state.layout.exclusionRegistration(block.registration)
			if !verified || current != block.observedID {
				return errors.New("Git worktree registrations changed during exclusion cleanup; retry 'acr realize'")
			}
		}
		return nil
	}
	for _, block := range slices.Backward(removals) {
		// Git strips a BOM only at the start of the file.
		if block.start != 0 || !bytes.HasPrefix(content[block.end:], []byte("\xef\xbb\xbf")) {
			content, separator = spliceExcludeBlock(content, nil, block.start, block.end, separator)
		}
	}
	return content, separator
}

func linkedRegistrationName(id string) (string, bool) {
	name, linked := strings.CutPrefix(id, "linked:")
	if !linked {
		return "", false
	}
	// The identity suffix has three fields. Git names may contain colons.
	parts := strings.Split(name, ":")
	if len(parts) < 4 {
		return "", false
	}
	suffix := len(parts) - 3
	name = strings.Join(parts[:suffix], ":")
	device, inode, stamp := parts[suffix], parts[suffix+1], parts[suffix+2]
	// Git worktree identities retain the native signed device spelling on Unix.
	_, deviceErr := strconv.ParseUint(device, 10, 64)
	if strings.HasPrefix(device, "-") {
		_, deviceErr = strconv.ParseInt(device, 10, 64)
	}
	inodeNumber, inodeErr := strconv.ParseUint(inode, 10, 64)
	_, stampErr := strconv.ParseInt(stamp, 10, 64)
	return name, deviceErr == nil && inodeErr == nil && inodeNumber != 0 && stampErr == nil && fenceBasename(name)
}
