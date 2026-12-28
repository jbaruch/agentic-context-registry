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

	"github.com/jbaruch/agentic-context-registry/internal/commandline"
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

// Layout discovery resolves both directories. snapshotFile rejects an exclude
// file that is itself a symlink before cleanup is planned.
func (layout gitLayout) localExclusionDirectory() bool {
	relative, err := filepath.Rel(layout.common.Path, layout.info.Path)
	return err == nil && filepath.IsLocal(relative)
}

func hasExcludeNegation(content []byte) bool {
	content = bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))
	return bytes.HasPrefix(content, []byte("!")) || bytes.Contains(content, []byte("\n!"))
}

func (state gitContext) collectWorktreeExclusions(claim *gitExclusionClaim, content []byte, separator int, notes []TransactionNote, hasNegation bool) ([]byte, int, []TransactionNote) {
	allowed := state.layout.exclusionCollectionAllowed()
	ownerlessAllowed := allowed && state.layout.localExclusionDirectory() && !hasNegation
	type removal struct {
		start, end   int
		registration string
		observedID   string
	}
	repository := state.layout.exclusionRepositoryID()
	var removals []removal
	var primary string
	var registered []string
	var sampled, verified, removedOwnerless bool
	offset := 0
	for line := range bytes.Lines(content) {
		lineStart := offset
		offset += len(line)
		marker, ok := strings.CutPrefix(strings.TrimRight(string(line), "\r\n"), worktreeExcludeBegin)
		if !ok || !strings.HasPrefix(marker, "[") || !strings.HasSuffix(marker, "]") || !validHash(marker[1:len(marker)-1]) {
			continue
		}
		begin, end := worktreeExcludeBegin+marker, worktreeExcludeEnd+marker
		start, stop, err := gitExcludeBlock(content, []byte(begin), []byte(end))
		if err != nil || start != lineStart {
			continue
		}
		patterns := exclusionBlockPatterns(content[start:stop])
		if len(patterns) == 0 {
			notes = append(notes, state.retainedExclusionNote(begin, end))
			continue
		}
		stored := patterns[0]
		encoded, found := strings.CutPrefix(stored, worktreeOwnerComment)
		if !found {
			if !sampled {
				primary, registered, verified = state.layout.exclusionWorktreeIDs()
				sampled = true
			}
			scopes := ownerlessExclusionScopes(patterns)
			matches := func(id string) bool {
				return id != "" && slices.ContainsFunc(scopes, func(scope string) bool {
					expected, _ := ownedExcludeMarkers(id, scope)
					return string(expected) == begin
				})
			}
			if matches(primary) {
				continue // Primary blocks use only the scoped markers.
			}
			// The pattern writer can replace invalid UTF-8 in a project
			// path with U+FFFD. Such a path cannot prove owner absence.
			if ownerlessAllowed && verified && len(scopes) > 0 && !strings.ContainsRune(patterns[0], '\uFFFD') &&
				!slices.ContainsFunc(registered, matches) &&
				(start != 0 || !bytes.HasPrefix(content[stop:], []byte("\xef\xbb\xbf"))) {
				removals = append(removals, removal{start: start, end: stop})
				removedOwnerless = true
			} else {
				notes = append(notes, state.retainedExclusionNote(begin, end))
			}
			continue
		}
		if !allowed || !bytes.HasPrefix(content[offset:stop], []byte(stored+"\n")) {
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
		expected, _ := ownedExcludeMarkers(id, prefix)
		if string(expected) != begin {
			continue
		}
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
		return content, separator, notes
	}
	prior := claim.checkWorktrees
	changed := diagnostic.WithAdvice(errors.New("Git worktree registrations changed during exclusion cleanup"), "retry '"+commandline.Project(state.layout.project.path, nil, "realize")+"'")
	claim.checkWorktrees = func() error {
		if prior != nil {
			if err := prior(); err != nil {
				return err
			}
		}
		if !state.layout.exclusionCollectionAllowed() {
			return changed
		}
		if removedOwnerless {
			currentPrimary, current, verified := state.layout.exclusionWorktreeIDs()
			if !verified || currentPrimary != primary || !slices.Equal(current, registered) {
				return changed
			}
		}
		for _, block := range removals {
			if block.registration == "" {
				continue
			}
			current, verified := state.layout.exclusionRegistration(block.registration)
			if !verified || current != block.observedID {
				return changed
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
	return content, separator, notes
}

// Read the slots directly because Git can omit unreadable registrations.
func (layout gitLayout) exclusionWorktreeIDs() (primary string, linked []string, verified bool) {
	common, err := namedTransactionLstat(layout.common.Path)
	if err != nil || !layout.common.matches(common) {
		return "", nil, false
	}
	primary, err = gitWorktreeIdentity(layout.common.Path, false, common)
	if err != nil {
		return "", nil, false
	}
	dir := filepath.Join(layout.common.Path, "worktrees")
	info, err := namedTransactionLstat(dir)
	if err != nil || !info.IsDir() {
		return primary, nil, errors.Is(err, os.ErrNotExist)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return primary, nil, false
	}
	for _, entry := range entries {
		id, verified := layout.exclusionRegistration(entry.Name())
		if !verified || id == "" {
			return primary, nil, false
		}
		linked = append(linked, id)
	}
	return primary, linked, true
}

func ownerlessExclusionScopes(patterns []string) []string {
	if len(patterns) == 0 || slices.ContainsFunc(patterns, func(pattern string) bool { return !strings.HasPrefix(pattern, "/") }) {
		return nil
	}
	// Each possible project scope is a directory prefix of the first
	// output. Use the stored path so a missing directory stays a candidate.
	var target strings.Builder
	escaped := false
	for _, character := range patterns[0][1:] {
		if character == '\\' && !escaped {
			escaped = true
			continue
		}
		target.WriteRune(character)
		escaped = false
	}
	name := target.String()
	if name == "" || gitExcludePattern(name) != patterns[0] {
		return nil
	}
	scopes := []string{""}
	for index, character := range name {
		if character == '/' {
			scope := name[:index+1]
			anchor := gitExcludePattern(scope)
			if validGitProjectPrefix(scope) && !slices.ContainsFunc(patterns, func(pattern string) bool {
				return !strings.HasPrefix(pattern, anchor) || len(pattern) == len(anchor)
			}) {
				scopes = append(scopes, scope)
			}
		}
	}
	return scopes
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
