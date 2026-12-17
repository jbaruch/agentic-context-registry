package preserve

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func compileMarkdown(request adapter.MarkdownCompileRequest) (adapter.SharedCompilation, error) {
	target := request.Target
	var projectBlock *adapter.MarkdownInsertion
	for i := range request.Desired {
		if request.Desired[i].IsProjectHost() {
			projectBlock = &request.Desired[i]
			break
		}
	}
	// An absent generated-only file has no bytes to preserve. The planner
	// still has the ledger and will create the target from current insertions.
	if target.Observed == nil && target.Previous != nil && (target.Previous.Ownership == realize.OwnershipGenerated || projectBlock != nil) &&
		len(request.Desired) > 0 && len(target.Retained) == 0 {
		target.Previous = nil
	}
	content := []byte(nil)
	if target.Observed != nil {
		content = target.Observed.Content
	}
	blocks, err := parseMarkdownBlocks(target.Path, content)
	if err != nil {
		return adapter.SharedCompilation{}, err
	}

	desired := make(map[string]adapter.MarkdownInsertion, len(request.Desired))
	for _, insertion := range request.Desired {
		if insertion.AdapterID == "" {
			return adapter.SharedCompilation{}, conflict(CodeMarkerConflict, target.Path, "managed insertion has no trusted adapter identity")
		}
		expected := adapter.CanonicalMarkdownBlockID(insertion.Owner, insertion.AdapterID)
		if insertion.BlockID != expected {
			return adapter.SharedCompilation{}, conflict(CodeMarkerConflict, target.Path, fmt.Sprintf("block ID %q does not match canonical ID %q", insertion.BlockID, expected))
		}
		if _, duplicate := desired[insertion.BlockID]; duplicate {
			return adapter.SharedCompilation{}, conflict(CodeMarkerConflict, target.Path, fmt.Sprintf("desired marker %s occurs more than once", insertion.BlockID))
		}
		if err := validateManagedBody(insertion.Body); err != nil {
			return adapter.SharedCompilation{}, conflict(CodeMarkerConflict, target.Path, fmt.Sprintf("block %s: %v", insertion.BlockID, err))
		}
		desired[insertion.BlockID] = insertion
	}
	owned, err := bindMarkdownOwnership(target, blocks, desired)
	if err != nil {
		return adapter.SharedCompilation{}, err
	}
	fragments := markdownUnmanagedFragments(content, blocks)
	if projectBlock != nil && (nonEmptyFragments(fragments) || target.Observed != nil && target.Previous != nil && target.Previous.Ownership == realize.OwnershipShared) {
		return adapter.SharedCompilation{}, conflict(CodeOwnershipConflict, target.Path, "move project edits into AGENTS.source.md, remove the reviewed working copy and run acr realize")
	}
	ownership, promoted, err := classifyTarget(target, fragments)
	if err != nil {
		return adapter.SharedCompilation{}, err
	}

	kept := make(map[string]bool, len(target.Retained))
	for _, entry := range target.Retained {
		owner := adapter.OwnerRef{Source: entry.Source, ArtifactID: entry.ArtifactID}
		block, ok := owned[adapter.CanonicalMarkdownBlockID(owner, entry.Adapter)]
		if !ok {
			return adapter.SharedCompilation{}, conflict(CodeOwnershipConflict, target.Path, "missing retained Markdown block")
		}
		kept[block.id] = true
	}
	var candidate bytes.Buffer
	managed := make([]adapter.ManagedResult, 0, len(desired))
	used := make(map[string]bool, len(desired))
	if projectBlock != nil {
		raw, err := renderMarkdownBlock(*projectBlock, "none", firstEOL(content))
		if err != nil {
			return adapter.SharedCompilation{}, err
		}
		if _, err := parseMarkdownBlocks(target.Path, raw); err != nil {
			return adapter.SharedCompilation{}, conflict(CodeMarkerConflict, target.Path, fmt.Sprintf("edit marker-like lines in AGENTS.source.md: %v", err))
		}
		candidate.Write(raw)
		managed = append(managed, managedMarkdownResult(*projectBlock, raw))
		used[projectBlock.BlockID] = true
	}
	cursor := 0
	for _, block := range blocks {
		candidate.Write(content[cursor:block.start])
		insertion, keep := desired[block.id]
		if kept[block.id] {
			candidate.Write(content[block.start:block.end])
		} else if keep && !used[block.id] {
			raw, renderErr := renderMarkdownBlock(insertion, block.prefix, block.eol)
			if renderErr != nil {
				return adapter.SharedCompilation{}, renderErr
			}
			candidate.Write(raw)
			managed = append(managed, managedMarkdownResult(insertion, raw))
			used[block.id] = true
		}
		cursor = block.end
	}
	candidate.Write(content[cursor:])

	var additions []adapter.MarkdownInsertion
	for id, insertion := range desired {
		if !used[id] {
			additions = append(additions, insertion)
		}
	}
	sort.Slice(additions, func(left, right int) bool { return additions[left].BlockID < additions[right].BlockID })
	eol := firstEOL(content)
	for _, insertion := range additions {
		prefix := "none"
		if candidate.Len() != 0 {
			current := candidate.Bytes()
			if current[len(current)-1] != '\n' {
				if bytes.Equal(eol, []byte("\r\n")) {
					prefix = "crlf"
				} else {
					prefix = "lf"
				}
			}
		}
		raw, renderErr := renderMarkdownBlock(insertion, prefix, eol)
		if renderErr != nil {
			return adapter.SharedCompilation{}, renderErr
		}
		candidate.Write(raw)
		managed = append(managed, managedMarkdownResult(insertion, raw))
	}
	sort.Slice(managed, func(left, right int) bool { return managed[left].Identity < managed[right].Identity })

	// bindMarkdownOwnership has verified every marker against a current
	// insertion. Incremental installs can leave these blocks in a different
	// order from a fresh render. Every byte outside them is a fragment.
	if target.Previous == nil && len(blocks) > 0 && len(fragments) == 0 {
		ownership = realize.OwnershipGenerated
	}
	if err := verifyPreservedOrder(candidate.Bytes(), fragments); err != nil {
		return adapter.SharedCompilation{}, conflict(CodeOwnershipConflict, target.Path, err.Error())
	}
	proof := adapter.PreservationProof{ManagedIntact: true, PreservedContent: cloneFragments(fragments)}
	mode := uint32(0o644)
	if target.Observed != nil {
		proof.ObservedHash = target.Observed.Hash
		mode = uint32(target.Observed.Mode.Perm())
	}
	action := realize.ActionEnsure
	if len(request.Desired) == 0 && len(target.Retained) == 0 && target.Previous != nil {
		action = realize.ActionRemove
	}
	// A final removal hands the target back: the ledger stops owning it, so
	// the candidate carries unmanaged ownership rather than the shared
	// ownership it had while a managed block was present. compileConfig
	// makes the same transition for the equivalent shape.
	candidateOwnership := ownership
	if action == realize.ActionRemove {
		candidateOwnership = realize.OwnershipUnmanaged
	}
	var candidateFile *adapter.CandidateFile
	if action != realize.ActionRemove || candidate.Len() != 0 {
		candidateFile = &adapter.CandidateFile{Path: target.Path, Content: candidate.Bytes(), Mode: fs.FileMode(mode), Ownership: candidateOwnership}
	}
	compilation := adapter.SharedCompilation{Action: action, Candidate: candidateFile, Managed: managed, Proof: proof}
	if promoted && action == realize.ActionEnsure {
		compilation.Notices = []adapter.Notice{{
			Code: "shared_file_requires_commit", Path: target.Path,
			Message: "commit the now-authoritative shared file; ACR did not stage it",
		}}
	}
	return compilation, nil
}

// bindMarkdownOwnership returns the blocks the ledger owns and refuses every
// other block unless this run rewrites it.
//
// A ledger entry binds a block to the exact bytes ACR wrote, so an owned block
// whose hash differs was edited and conflicts. A block without a ledger entry
// is adopted only when a current insertion carries its ID: the ID hashes the
// source, artifact and adapter the parser already checked against the marker,
// so the span names the very contribution this run writes. That is the shared
// file committed from another checkout, where the ledger is local and absent:
// a fresh clone or linked worktree. Its body may be older package content, and
// without a ledger nothing tells that apart from an edit inside the markers, so
// adoption rewrites the span to the desired bytes. Text outside the markers is
// preserved as always. A block no current insertion claims stays a conflict.
func bindMarkdownOwnership(target adapter.SharedTarget, blocks []markdownBlock, desired map[string]adapter.MarkdownInsertion) (map[string]markdownBlock, error) {
	byID := make(map[string]markdownBlock, len(blocks))
	for _, block := range blocks {
		byID[block.id] = block
	}
	var entries []realize.Entry
	if target.Previous != nil {
		entries = target.Previous.Entries
	}
	owned := make(map[string]markdownBlock, len(entries))
	for _, entry := range entries {
		if entry.ArtifactKind != realize.ArtifactManagedBlock {
			return nil, conflict(CodeMarkerConflict, target.Path, fmt.Sprintf("ledger entry %s is not a managed Markdown block", entry.ArtifactID))
		}
		owner := adapter.OwnerRef{Source: entry.Source, ArtifactID: entry.ArtifactID}
		id := adapter.CanonicalMarkdownBlockID(owner, entry.Adapter)
		block, exists := byID[id]
		if !exists {
			return nil, conflict(CodeMarkerConflict, target.Path, fmt.Sprintf("ledger-owned marker %s is missing", id))
		}
		if block.source != entry.Source || block.artifactID != entry.ArtifactID || block.adapterID != entry.Adapter {
			return nil, conflict(CodeMarkerConflict, target.Path, fmt.Sprintf("marker %s attribution does not match the ledger", id))
		}
		if hashBytes(block.raw) != entry.ManagedHash {
			return nil, conflict(CodeMarkerConflict, target.Path, fmt.Sprintf("ledger-owned marker %s was edited", id))
		}
		owned[id] = block
	}
	for _, block := range blocks {
		_, isOwned := owned[block.id]
		_, isDesired := desired[block.id]
		if !isOwned && !isDesired {
			return nil, conflict(CodeMarkerConflict, target.Path, fmt.Sprintf("ACR-looking block %s has no matching ledger ownership and no current contributor", block.id))
		}
	}
	return owned, nil
}

// MarkdownRetainsUnmanagedContent reports whether content carries any byte
// outside the ACR-managed blocks named by managedHashes.
//
// Finalization asks this after removing a Tessl-managed span. A host is shared
// because it held content ACR does not own; once the splice takes the last of
// it, the host is wholly ACR-owned and a ledger left at shared ownership makes
// every later realization refuse the merge for want of unmanaged content to
// preserve.
//
// A block that carries ACR's markers but no ledger hash is not ACR's, so it
// counts as unmanaged content and keeps the host shared. The emptiness test is
// byte presence, exactly as the planner's own preservation guard measures it:
// a lone separator line is unmanaged content and the host stays shared.
func MarkdownRetainsUnmanagedContent(filename string, content []byte, managedHashes []string) (bool, error) {
	blocks, err := parseMarkdownBlocks(filename, content)
	if err != nil {
		return false, err
	}
	managed := make(map[string]struct{}, len(managedHashes))
	for _, digest := range managedHashes {
		managed[digest] = struct{}{}
	}
	owned := make([]markdownBlock, 0, len(blocks))
	for _, block := range blocks {
		if _, ok := managed[hashBytes(block.raw)]; !ok {
			return true, nil
		}
		owned = append(owned, block)
	}
	for _, fragment := range markdownUnmanagedFragments(content, owned) {
		if len(fragment) != 0 {
			return true, nil
		}
	}
	return false, nil
}

func markdownUnmanagedFragments(content []byte, blocks []markdownBlock) [][]byte {
	var fragments [][]byte
	cursor := 0
	for _, block := range blocks {
		if block.start > cursor {
			fragments = append(fragments, append([]byte(nil), content[cursor:block.start]...))
		}
		cursor = block.end
	}
	if cursor < len(content) {
		fragments = append(fragments, append([]byte(nil), content[cursor:]...))
	}
	return fragments
}

// MarkdownProjectPrefix inspects the prose outside marker spans before setup
// decides whether migration is needed.
func MarkdownProjectPrefix(filename string, content []byte) ([]byte, error) {
	blocks, err := parseMarkdownBlocks(filename, content)
	if err != nil {
		return nil, err
	}
	prefix := content
	if len(blocks) > 0 {
		prefix = content[:blocks[0].start]
		cursor := blocks[0].end
		for _, block := range blocks[1:] {
			if len(bytes.TrimSpace(content[cursor:block.start])) != 0 {
				return nil, conflict(CodeOwnershipConflict, filename, "project prose occurs between or after managed blocks")
			}
			cursor = block.end
		}
		if len(bytes.TrimSpace(content[cursor:])) != 0 {
			return nil, conflict(CodeOwnershipConflict, filename, "project prose occurs after managed blocks")
		}
	}
	if filename == "CLAUDE.md" {
		directives, _ := scanIncludeDirectives(filename, prefix)
		for _, directive := range directives {
			if path.Clean(directive.token) == "AGENTS.md" {
				return nil, conflict(CodeOwnershipConflict, filename, "project prose includes an @AGENTS.md forwarding import")
			}
		}
	}
	return prefix, nil
}

// VerifyMarkdownProjectOwnership checks that the ledger accounts for every
// marker span before setup extracts project prose.
func VerifyMarkdownProjectOwnership(filename string, content []byte, previous *realize.Target) error {
	blocks, err := parseMarkdownBlocks(filename, content)
	if err != nil {
		return err
	}
	_, err = bindMarkdownOwnership(adapter.SharedTarget{Path: filename, Previous: previous}, blocks, nil)
	return err
}

func renderMarkdownBlock(insertion adapter.MarkdownInsertion, prefix string, eol []byte) ([]byte, error) {
	var out bytes.Buffer
	switch prefix {
	case "none":
	case "lf":
		out.WriteByte('\n')
	case "crlf":
		out.WriteString("\r\n")
	default:
		return nil, fmt.Errorf("unsupported managed prefix %q", prefix)
	}
	fmt.Fprintf(&out, "<!-- acr:begin id=%s source=%s artifact=%s adapter=%s prefix=%s -->", insertion.BlockID, insertion.Owner.Source, insertion.Owner.ArtifactID, insertion.AdapterID, prefix)
	out.Write(eol)
	body := normalizeManagedBody(insertion.Body, eol)
	out.Write(body)
	if len(body) == 0 || !bytes.HasSuffix(body, eol) {
		out.Write(eol)
	}
	fmt.Fprintf(&out, "<!-- acr:end id=%s -->", insertion.BlockID)
	out.Write(eol)
	return out.Bytes(), nil
}

func validateManagedBody(body []byte) error {
	for _, line := range markerLineSpans(body) {
		physical := body[line.start:line.contentEnd]
		if beginMarkerPattern.Match(physical) || endMarkerPattern.Match(physical) {
			return fmt.Errorf("body contains a complete managed marker line")
		}
	}
	return nil
}

func normalizeManagedBody(body, eol []byte) []byte {
	normalized := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	normalized = bytes.ReplaceAll(normalized, []byte("\r"), []byte("\n"))
	if bytes.Equal(eol, []byte("\n")) {
		return append([]byte(nil), normalized...)
	}
	return bytes.ReplaceAll(normalized, []byte("\n"), eol)
}

func managedMarkdownResult(insertion adapter.MarkdownInsertion, raw []byte) adapter.ManagedResult {
	return adapter.ManagedResult{
		Owner: insertion.Owner, Kind: realize.ArtifactManagedBlock,
		ManagedHash: hashBytes(raw), Identity: insertion.BlockID,
	}
}

func hashBytes(content []byte) string {
	digest := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func cloneFragments(fragments [][]byte) [][]byte {
	cloned := make([][]byte, len(fragments))
	for index, fragment := range fragments {
		cloned[index] = append([]byte(nil), fragment...)
	}
	return cloned
}

func verifyPreservedOrder(candidate []byte, fragments [][]byte) error {
	offset := 0
	for _, fragment := range fragments {
		if len(fragment) == 0 {
			continue
		}
		index := bytes.Index(candidate[offset:], fragment)
		if index < 0 {
			return fmt.Errorf("candidate does not retain an unmanaged byte fragment")
		}
		offset += index + len(fragment)
	}
	return nil
}
