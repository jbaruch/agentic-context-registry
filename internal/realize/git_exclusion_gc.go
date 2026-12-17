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

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const worktreeOwnerComment = "# ACR WORKTREE OWNER v2 "

func (layout gitLayout) exclusionRepositoryID() string {
	return fmt.Sprintf("%d:%d", layout.common.Device, layout.common.Inode)
}

// Worktree names can be reused. A present slot must identify a registration
// of this repository before its identity can serve as evidence of reuse.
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
	admin, err := os.OpenRoot(slot)
	if err != nil {
		return "", false
	}
	defer admin.Close()
	held, err := rootTransactionInfo(admin, ".")
	if err != nil || !sameTransactionFile(registration, held) {
		return "", false
	}
	marker, err := rootTransactionInfo(admin, "commondir")
	if err != nil {
		return "", false
	}
	id, err = gitWorktreeIdentity(slot, true, marker)
	if err != nil || !layout.registrationMetadataMatches(admin, slot, marker) {
		return "", false
	}
	return id, true
}

func (layout gitLayout) registrationMetadataMatches(admin *os.Root, slot string, marker os.FileInfo) bool {
	common, err := snapshotFileLimit(admin, "commondir", 64<<10)
	if err != nil || !common.exists || common.generation != fileGenerationOf(marker) {
		return false
	}
	name := strings.TrimSuffix(string(common.content), "\n")
	if name == "" || strings.ContainsAny(name, "\x00\r\n") {
		return false
	}
	if !filepath.IsAbs(name) {
		name = slot + string(os.PathSeparator) + name
	}
	resolved, err := namedTransactionStat(name)
	if err != nil || !layout.common.matches(resolved) {
		return false
	}
	backlink, err := snapshotFileLimit(admin, "gitdir", 64<<10)
	if err != nil || !backlink.exists {
		return false
	}
	name = strings.TrimSuffix(string(backlink.content), "\n")
	return name != "" && !strings.ContainsAny(name, "\x00\r\n")
}

func (layout gitLayout) exclusionCollectionAllowed() bool {
	if layout.commonOverride {
		return false
	}
	if !layout.linked {
		return layout.private == layout.common
	}
	if filepath.Dir(layout.private.Path) != filepath.Join(layout.common.Path, "worktrees") {
		return false
	}
	id, verified := layout.exclusionRegistration(filepath.Base(layout.private.Path))
	return verified && id == layout.worktreeID
}

func (state gitContext) collectWorktreeExclusions(claim *gitExclusionClaim, content []byte, separator int) ([]byte, int) {
	if !state.layout.exclusionCollectionAllowed() {
		return content, separator
	}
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
		stored := string(bytes.TrimSuffix(line, []byte("\n")))
		encoded, found := strings.CutPrefix(stored, worktreeOwnerComment)
		if !found {
			continue
		}
		owner, err := base64.RawStdEncoding.Strict().DecodeString(encoded)
		if err != nil {
			continue
		}
		id, scope, ok := strings.Cut(string(owner), "\x00")
		prefix, _, scoped := strings.Cut(scope, "\x00")
		registration, canonicalID, linked := parseLinkedWorktreeIdentity(id)
		if prefix != "" {
			prefix = strings.TrimSuffix(prefix, "/") + "/"
		}
		if !ok || !scoped || !linked || id == state.layout.worktreeID ||
			!validGitProjectPrefix(prefix) || encodeWorktreeOwner(canonicalID, prefix, repository) != stored {
			continue
		}
		begin, end := ownedExcludeMarkers(id, prefix)
		start, stop, err := gitExcludeBlock(content, begin, end)
		if err != nil || start < 0 || start >= lineStart || !bytes.Equal(bytes.TrimRight(content[start:lineStart], "\r\n"), begin) {
			continue
		}
		patterns := exclusionBlockPatterns(content[start:stop])
		anchor := gitExcludePattern(prefix)
		if len(patterns) < 2 ||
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
		if !state.layout.exclusionCollectionAllowed() {
			return diagnostic.WithAdvice(errors.New("Git worktree registrations changed during exclusion cleanup"), "retry 'acr realize'")
		}
		for _, block := range removals {
			current, verified := state.layout.exclusionRegistration(block.registration)
			if !verified || current != block.observedID {
				return diagnostic.WithAdvice(errors.New("Git worktree registrations changed during exclusion cleanup"), "retry 'acr realize'")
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

func parseLinkedWorktreeIdentity(id string) (name, canonical string, ok bool) {
	name, linked := strings.CutPrefix(id, "linked:")
	if !linked {
		return "", "", false
	}
	// The identity suffix has three fields. Git names may contain colons.
	parts := strings.Split(name, ":")
	if len(parts) < 4 {
		return "", "", false
	}
	suffix := len(parts) - 3
	name = strings.Join(parts[:suffix], ":")
	device, inode, stamp := parts[suffix], parts[suffix+1], parts[suffix+2]
	// Git worktree identities retain the native signed device spelling on Unix.
	deviceNumber, deviceErr := strconv.ParseUint(device, 10, 64)
	canonicalDevice := strconv.FormatUint(deviceNumber, 10)
	if strings.HasPrefix(device, "-") {
		var signedDevice int64
		signedDevice, deviceErr = strconv.ParseInt(device, 10, 64)
		canonicalDevice = strconv.FormatInt(signedDevice, 10)
	}
	inodeNumber, inodeErr := strconv.ParseUint(inode, 10, 64)
	stampNumber, stampErr := strconv.ParseInt(stamp, 10, 64)
	if deviceErr != nil || inodeErr != nil || inodeNumber == 0 || stampErr != nil || !fenceBasename(name) {
		return "", "", false
	}
	identity := canonicalDevice + ":" + strconv.FormatUint(inodeNumber, 10)
	return name, linkedWorktreeIdentity(name, identity, stampNumber), true
}
