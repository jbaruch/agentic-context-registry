package preserve

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const (
	CodeDuplicateConfigEntry = "duplicate_config_entry"
	CodeConfigConflict       = "config_conflict"
)

type configLocation struct {
	container   []string
	kind        adapter.ConfigEntryKind
	key         string
	raw         []byte
	valueStart  int
	valueEnd    int
	removeStart int
	removeEnd   int
	ownerKey    string
	managed     bool
	formatData  any
}

type configEdit struct {
	start int
	end   int
	data  []byte
}

type configDocument interface {
	locations() []*configLocation
	validateDesired(adapter.ConfigEntry) error
	apply(desired []adapter.ConfigEntry, previous map[string]*configLocation) ([]byte, map[string][]byte, error)
	// written returns the bytes apply stores for a desired entry, which is
	// what an entry ACR wrote earlier still reads as.
	written(adapter.ConfigEntry) ([]byte, error)
	unmanagedFragments(desired []adapter.ConfigEntry, wasShared bool) [][]byte
	// tableSpan reports the disjoint byte ranges covering one whole named
	// table and the field locations inside it. Only TOML has tables: a JSON
	// object member is already one removable field, so the JSON document
	// reports none.
	tableSpan(container []string) ([]configEdit, []*configLocation, bool)
}

func compileConfig(request adapter.ConfigCompileRequest) (adapter.SharedCompilation, error) {
	// A missing generated-only config can be rebuilt from the desired entries.
	// The planner still uses the existing ledger to recreate the target.
	if request.Target.Observed == nil && request.Target.Previous != nil && request.Target.Previous.Ownership == realize.OwnershipGenerated &&
		len(request.Desired) > 0 && len(request.Target.Retained) == 0 {
		request.Target.Previous = nil
	}
	if request.Format != adapter.ConfigJSON && request.Format != adapter.ConfigTOML {
		return adapter.SharedCompilation{}, conflict(CodeConfigConflict, request.Target.Path, fmt.Sprintf("unsupported config format %q", request.Format))
	}
	if err := validateDesiredConfig(request.Target.Path, request.Format, request.Desired); err != nil {
		return adapter.SharedCompilation{}, err
	}
	content := []byte(nil)
	if request.Target.Observed != nil {
		content = request.Target.Observed.Content
	}
	document, err := parseConfigDocument(request.Format, request.Target.Path, content, request.Target.Observed == nil)
	if err != nil {
		return adapter.SharedCompilation{}, err
	}
	for _, desired := range request.Desired {
		if err := document.validateDesired(desired); err != nil {
			return adapter.SharedCompilation{}, conflict(CodeConfigConflict, request.Target.Path, err.Error())
		}
	}
	previous, err := bindConfigOwnership(request.Target, request.Format, document, request.Desired)
	if err != nil {
		return adapter.SharedCompilation{}, err
	}
	retained := make(map[string]*configLocation, len(request.Target.Retained))
	for _, entry := range request.Target.Retained {
		key := configOwnerKey(entry.Source, entry.ArtifactID, entry.Adapter)
		location, ok := previous[key]
		if !ok {
			return adapter.SharedCompilation{}, conflict(CodeConfigConflict, request.Target.Path, "missing retained config entry")
		}
		retained[key] = location
		delete(previous, key)
	}
	// Once only user hooks remain, their schema version belongs to them.
	// Release the field in place so the byte-range editor preserves its spelling.
	if len(request.Desired) == 0 && request.Target.Previous != nil && slices.ContainsFunc(document.locations(), func(loc *configLocation) bool {
		return !loc.managed && loc.kind == adapter.ConfigElement && len(loc.container) == 2 && loc.container[0] == "hooks"
	}) {
		for _, entry := range request.Target.Previous.Entries {
			key := configOwnerKey(entry.Source, entry.ArtifactID, entry.Adapter)
			if loc := previous[key]; loc != nil && adapter.IsHookVersionEntry(entry) {
				loc.managed = false
				delete(previous, key)
			}
		}
	}
	candidate, rawByIdentity, err := applyConfigEntries(request, document, previous)
	if err != nil {
		return adapter.SharedCompilation{}, err
	}

	if len(retained) != 0 {
		if err := verifyRetainedConfig(request, candidate, retained); err != nil {
			return adapter.SharedCompilation{}, err
		}
	}
	action := realize.ActionEnsure
	if len(request.Desired) == 0 && len(retained) == 0 && request.Target.Previous != nil {
		action = realize.ActionRemove
	}
	wasShared := request.Target.Previous != nil && request.Target.Previous.Ownership == realize.OwnershipShared
	unmanaged := document.unmanagedFragments(request.Desired, wasShared)
	managedIntact := true
	if request.Target.Previous != nil && request.Target.Previous.Ownership == realize.OwnershipGenerated &&
		request.Target.Observed != nil && request.Target.Observed.Hash != request.Target.Previous.OutputHash && !nonEmptyFragments(unmanaged) {
		managedIntact = false
	}
	ownership, promoted, err := classifyTarget(request.Target, unmanaged)
	if err != nil {
		return adapter.SharedCompilation{}, err
	}
	// Prove ownership of the input, before additions. Incremental installs
	// can leave handlers in a different order from a fresh render.
	if request.Target.Previous == nil && request.Target.Observed != nil && len(previous) > 0 {
		if completeHookConfig(document, request.Desired, previous) {
			ownership = realize.OwnershipGenerated
		} else if len(previous) == len(request.Desired) {
			fresh, err := compileConfig(adapter.ConfigCompileRequest{Target: adapter.SharedTarget{Path: request.Target.Path}, Format: request.Format, Desired: request.Desired})
			if err == nil && fresh.Candidate != nil && bytes.Equal(fresh.Candidate.Content, content) {
				ownership = realize.OwnershipGenerated
			}
		}
	}
	proofFragments := unmanaged
	if ownership == realize.OwnershipGenerated {
		proofFragments = nil
	} else if !nonEmptyFragments(unmanaged) {
		switch doc := document.(type) {
		case *jsonDocument:
			// Preserve the object around empty hook arrays across uninstall and reinstall.
			if request.Target.Previous == nil || action == realize.ActionRemove {
				root := doc.root
				proofFragments = [][]byte{content[root.start:root.openEnd], content[root.closeStart:root.end]}
			}
		case *tomlDocument:
			if action == realize.ActionRemove && len(candidate) == 0 {
				// A tracked file must remain a usable input on reinstall.
				candidate = doc.eol
			} else if len(bytes.TrimSpace(content)) == 0 {
				proofFragments = [][]byte{content}
			}
		}
	}
	if err := verifyPreservedOrder(candidate, proofFragments); err != nil {
		return adapter.SharedCompilation{}, conflict(CodeConfigConflict, request.Target.Path, err.Error())
	}

	managed := make([]adapter.ManagedResult, 0, len(request.Desired))
	for _, entry := range request.Desired {
		identity := adapter.CanonicalEntryKey(entry.Container, entry.Kind, entry.Key)
		raw, exists := rawByIdentity[identity]
		if !exists {
			return adapter.SharedCompilation{}, conflict(CodeConfigConflict, request.Target.Path, fmt.Sprintf("compiled config entry %q has no owned raw value", identity))
		}
		managed = append(managed, adapter.ManagedResult{
			Owner: entry.Owner, Kind: realize.ArtifactStructuredEntry,
			ManagedHash: structuredEntryHash(request.Format, entry.Container, entry.Kind, entry.Key, raw),
			Identity:    identity,
		})
	}
	sort.Slice(managed, func(left, right int) bool { return managed[left].Identity < managed[right].Identity })

	proof := adapter.PreservationProof{
		ManagedIntact: managedIntact, PreservedContent: cloneFragments(proofFragments),
		ManagedOnly: wasShared && len(proofFragments) == 0,
	}
	mode := fs.FileMode(0o644)
	if request.Target.Observed != nil {
		proof.ObservedHash = request.Target.Observed.Hash
		mode = request.Target.Observed.Mode.Perm()
	}
	candidateOwnership := ownership
	if action == realize.ActionRemove {
		candidateOwnership = realize.OwnershipUnmanaged
	}
	var candidateFile *adapter.CandidateFile
	if action != realize.ActionRemove || len(candidate) != 0 {
		candidateFile = &adapter.CandidateFile{Path: request.Target.Path, Content: candidate, Mode: mode, Ownership: candidateOwnership}
	}
	compilation := adapter.SharedCompilation{Action: action, Candidate: candidateFile, Managed: managed, Proof: proof}
	if promoted && action == realize.ActionEnsure {
		compilation.Notices = []adapter.Notice{{
			Code: "shared_file_requires_commit", Path: request.Target.Path,
			Message: "commit the now-authoritative shared file; ACR did not stage it",
		}}
	}
	return compilation, nil
}

func applyConfigEntries(request adapter.ConfigCompileRequest, document configDocument, previous map[string]*configLocation) ([]byte, map[string][]byte, error) {
	// An event array emptied by a move has no surviving owner. Keeping it
	// makes the next run classify our own empty array as project content.
	if request.Format == adapter.ConfigJSON && len(request.Target.Retained) == 0 && len(request.Desired) != 0 &&
		request.Target.Previous != nil && request.Target.Previous.Ownership == realize.OwnershipGenerated &&
		request.Target.Observed != nil && request.Target.Observed.Hash == request.Target.Previous.OutputHash {
		for _, loc := range previous {
			if loc.kind == adapter.ConfigElement && !slices.ContainsFunc(request.Desired, func(e adapter.ConfigEntry) bool { return sameContainer(e.Container, loc.container) }) && completeHookConfig(document, nil, previous) {
				return renderNewJSON(request.Desired)
			}
		}
	}
	return document.apply(request.Desired, previous)
}

func verifyRetainedConfig(request adapter.ConfigCompileRequest, candidate []byte, retained map[string]*configLocation) error {
	target := request.Target
	target.Previous = &realize.Target{Entries: target.Retained}
	document, err := parseConfigDocument(request.Format, target.Path, candidate, false)
	if err != nil {
		return err
	}
	after, err := bindConfigOwnership(target, request.Format, document, nil)
	if err != nil {
		return err
	}
	for key, before := range retained {
		if !bytes.Equal(before.raw, after[key].raw) {
			return conflict(CodeConfigConflict, target.Path, "removal would change a retained config entry")
		}
	}
	return nil
}

func validateDesiredConfig(path string, format adapter.ConfigFormat, desired []adapter.ConfigEntry) error {
	seen := make(map[string]bool, len(desired))
	seenOwners := make(map[string]bool, len(desired))
	elementValues := make(map[string]bool)
	for _, entry := range desired {
		if entry.AdapterID == "" {
			return conflict(CodeConfigConflict, path, "structured entry has no trusted adapter identity")
		}
		if entry.Kind != adapter.ConfigField && entry.Kind != adapter.ConfigElement {
			return conflict(CodeConfigConflict, path, fmt.Sprintf("structured entry %q has unsupported kind %q", entry.Key, entry.Kind))
		}
		switch entry.Representation {
		case "":
		case adapter.ConfigEntryTOMLHookTables:
			if format != adapter.ConfigTOML || entry.Kind != adapter.ConfigElement {
				return conflict(CodeConfigConflict, path, fmt.Sprintf("structured entry %q declares TOML hook tables for an incompatible format or kind", entry.Key))
			}
		default:
			return conflict(CodeConfigConflict, path, fmt.Sprintf("structured entry %q has unsupported representation %q", entry.Key, entry.Representation))
		}
		identity := adapter.CanonicalEntryKey(entry.Container, entry.Kind, entry.Key)
		if seen[identity] {
			return conflict(CodeDuplicateConfigEntry, path, fmt.Sprintf("desired structured entry %q occurs more than once", identity))
		}
		seen[identity] = true
		owner := desiredOwnerKey(entry)
		if seenOwners[owner] {
			return conflict(CodeDuplicateConfigEntry, path, "one adapter repeats ownership for the same package artifact")
		}
		seenOwners[owner] = true
		if entry.Kind == adapter.ConfigElement {
			valueKey := fmt.Sprintf("%s\x00%s\x00%s", format, adapter.CanonicalEntryKey(entry.Container, entry.Kind, ""), entry.EncodedValue)
			if elementValues[valueKey] {
				return conflict(CodeDuplicateConfigEntry, path, "identical managed array elements in one container are ambiguous")
			}
			elementValues[valueKey] = true
		}
	}
	return nil
}

func parseConfigDocument(format adapter.ConfigFormat, path string, content []byte, missing bool) (configDocument, error) {
	switch format {
	case adapter.ConfigJSON:
		return parseJSONDocument(path, content, missing)
	case adapter.ConfigTOML:
		return parseTOMLDocument(path, content, missing)
	default:
		return nil, conflict(CodeConfigConflict, path, fmt.Sprintf("unsupported config format %q", format))
	}
}

// bindConfigOwnership returns the entries the ledger owns plus the entries
// this run adopts.
//
// A ledger entry binds an owner to the exact value ACR wrote, so an owned entry
// with no match was edited or removed and conflicts. Unowned values must
// match exactly unless the target has no ledger and the adapter recognizes
// its own namespaced command at this location.
func bindConfigOwnership(target adapter.SharedTarget, format adapter.ConfigFormat, document configDocument, desired []adapter.ConfigEntry) (map[string]*configLocation, error) {
	locations := document.locations()
	var entries []realize.Entry
	if target.Previous != nil {
		entries = target.Previous.Entries
	}
	previous := make(map[string]*configLocation, len(entries))
	for _, entry := range entries {
		if entry.ArtifactKind != realize.ArtifactStructuredEntry {
			return nil, conflict(CodeConfigConflict, target.Path, fmt.Sprintf("ledger entry %s is not a structured config entry", entry.ArtifactID))
		}
		var matches []*configLocation
		for _, location := range locations {
			if ownedEntryMatches(format, location, entry.ManagedHash) {
				matches = append(matches, location)
			}
		}
		ownerKey := configOwnerKey(entry.Source, entry.ArtifactID, entry.Adapter)
		if len(matches) == 0 {
			return nil, conflict(CodeConfigConflict, target.Path, fmt.Sprintf("ledger-owned structured entry %s was edited or removed: restore the managed entry so it matches the recorded content%s", entry.ArtifactID, expectedEntry(desired, ownerKey)))
		}
		if len(matches) > 1 {
			return nil, conflict(CodeDuplicateConfigEntry, target.Path, fmt.Sprintf("more than one current entry matches managed hash %s", entry.ManagedHash))
		}
		matches[0].managed = true
		matches[0].ownerKey = ownerKey
		previous[ownerKey] = matches[0]
	}
	for _, entry := range desired {
		ownerKey := desiredOwnerKey(entry)
		if _, owned := previous[ownerKey]; owned {
			continue
		}
		raw, err := document.written(entry)
		if err != nil {
			return nil, conflict(CodeConfigConflict, target.Path, err.Error())
		}
		managedHash := structuredEntryHash(format, entry.Container, entry.Kind, entry.Key, raw)
		var matches []*configLocation
		for _, location := range locations {
			if location.managed {
				continue
			}
			matched := ownedEntryMatches(format, location, managedHash)
			if !matched && target.Previous == nil && location.kind == entry.Kind && slices.Equal(location.container, entry.Container) && (entry.Kind == adapter.ConfigElement || entry.Key == location.key) {
				value := location.raw
				if compact, changed := compactJSON(format, value); changed {
					value = compact
				}
				matched, err = adapter.MatchesHookSignature(entry, raw, value)
				if err != nil {
					return nil, conflict(CodeConfigConflict, target.Path, err.Error())
				}
			}
			if matched {
				matches = append(matches, location)
			}
		}
		if len(matches) > 1 {
			return nil, diagnostic.WithAdvice(conflict(CodeDuplicateConfigEntry, target.Path, fmt.Sprintf("%d existing entries match the entry ACR would write for %s", len(matches), entry.Owner.ArtifactID)), "keep one")
		}
		if len(matches) == 1 {
			matches[0].managed = true
			matches[0].ownerKey = ownerKey
			previous[ownerKey] = matches[0]
		}
	}
	return previous, nil
}

// entryHashes returns every managed hash that identifies a current entry: its
// exact raw value and, for JSON, its whitespace-compacted value and its
// canonical value. Another tool that rewrites a shared JSON file, such as a
// formatter re-indenting .claude/settings.json, changes an entry's whitespace without
// changing its value. Another tool may also write <, > and & literally where
// Cursor's json.Marshal wrote \u003c, \u003e and \u0026, which changes no value.
// ACR records the Go-marshaled form, so any layout of an unchanged entry still
// carries the recorded hash. Every ownership check uses this one matcher.
func entryHashes(format adapter.ConfigFormat, location *configLocation) []string {
	hashes := []string{structuredEntryHash(format, location.container, location.kind, location.key, location.raw)}
	if compact, changed := compactJSON(format, location.raw); changed {
		hashes = append(hashes, structuredEntryHash(format, location.container, location.kind, location.key, compact))
	}
	if canonical, changed := canonicalJSON(format, location.raw); changed {
		hashes = append(hashes, structuredEntryHash(format, location.container, location.kind, location.key, canonical))
	}
	return hashes
}

// canonicalJSON returns raw compacted with <, > and & escaped as \u003c,
// \u003e and \u0026, the spelling Go's json.Marshal writes into ledgers, and whether
// that differs from raw. Only JSON has this form here.
func canonicalJSON(format adapter.ConfigFormat, raw []byte) ([]byte, bool) {
	if format != adapter.ConfigJSON {
		return nil, false
	}
	var compact, escaped bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return nil, false
	}
	json.HTMLEscape(&escaped, compact.Bytes())
	return escaped.Bytes(), !bytes.Equal(escaped.Bytes(), raw)
}

// ManagedSessionStartCommand checks a retained Claude or Cursor handler in
// isolation. Hash the decoded value in its native writer's field order so
// reformatting an operator's shared JSON file cannot change dispatch.
func ManagedSessionStartCommand(path string, content []byte, managedHash string) (string, error) {
	document, err := parseJSONDocument(path, content, false)
	if err != nil {
		return "", err
	}
	var matched string
	var hasEntries bool
	for _, location := range document.locations() {
		if location.kind != adapter.ConfigElement || len(location.container) != 2 || location.container[0] != "hooks" {
			continue
		}
		if location.container[1] != "SessionStart" && location.container[1] != "sessionStart" {
			continue
		}
		hasEntries = true
		var value map[string]any
		decoder := json.NewDecoder(bytes.NewReader(location.raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			continue
		}
		var command string
		switch location.container[1] {
		case "SessionStart":
			hooks, _ := value["hooks"].([]any)
			if len(hooks) != 1 {
				continue
			}
			handler, _ := hooks[0].(map[string]any)
			command, _ = handler["command"].(string)
			if len(handler) != 2 || handler["type"] != "command" {
				continue
			}
			// Claude's writer emits type before command. Keep every other
			// member in the digest, including any operator additions.
			hooks[0] = struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			}{"command", command}
		case "sessionStart":
			command, _ = value["command"].(string)
		}
		raw, err := json.Marshal(value)
		if command != "" && err == nil && structuredEntryHash(adapter.ConfigJSON, location.container, location.kind, location.key, raw) == managedHash {
			if matched != "" {
				return "", conflict(CodeDuplicateConfigEntry, path, "multiple retained SessionStart entries match the freshness hook")
			}
			matched = command
		}
	}
	if hasEntries && matched == "" {
		return "", conflict(CodeOwnershipConflict, path, "cannot identify the retained freshness hook among the SessionStart entries")
	}
	return matched, nil
}

func ownedEntryMatches(format adapter.ConfigFormat, location *configLocation, managedHash string) bool {
	return slices.Contains(entryHashes(format, location), managedHash)
}

func ownedByAny(format adapter.ConfigFormat, location *configLocation, managed map[string]struct{}) bool {
	for _, digest := range entryHashes(format, location) {
		if _, owned := managed[digest]; owned {
			return true
		}
	}
	return false
}

// compactJSON returns raw without insignificant whitespace, and whether that
// differs from raw. Only JSON has a canonical compact form here.
func compactJSON(format adapter.ConfigFormat, raw []byte) ([]byte, bool) {
	if format != adapter.ConfigJSON {
		return nil, false
	}
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, raw); err != nil {
		return nil, false
	}
	return buffer.Bytes(), !bytes.Equal(buffer.Bytes(), raw)
}

// expectedEntry names where the current release would write an owner's entry
// and what it would write, so a real conflict can be resolved by hand.
func expectedEntry(desired []adapter.ConfigEntry, ownerKey string) string {
	for _, entry := range desired {
		if desiredOwnerKey(entry) == ownerKey {
			where := "the document root"
			if len(entry.Container) > 0 {
				where = strings.Join(entry.Container, ".")
			}
			return fmt.Sprintf("; ACR would write %s in %s", entry.EncodedValue, where)
		}
	}
	return ""
}

func configOwnerKey(source, artifactID, adapterID string) string {
	return source + "\x00" + artifactID + "\x00" + adapterID
}

func desiredOwnerKey(entry adapter.ConfigEntry) string {
	return configOwnerKey(entry.Owner.Source, entry.Owner.ArtifactID, entry.AdapterID)
}

func structuredEntryHash(format adapter.ConfigFormat, container []string, kind adapter.ConfigEntryKind, key string, raw []byte) string {
	var payload bytes.Buffer
	payload.WriteString("acr-config-entry-v1\x00")
	writeHashPart(&payload, []byte(format))
	var containerCount [8]byte
	binary.BigEndian.PutUint64(containerCount[:], uint64(len(container)))
	payload.Write(containerCount[:])
	for _, segment := range container {
		writeHashPart(&payload, []byte(segment))
	}
	writeHashPart(&payload, []byte(kind))
	if kind == adapter.ConfigField {
		writeHashPart(&payload, []byte(key))
	}
	writeHashPart(&payload, raw)
	return hashBytes(payload.Bytes())
}

func writeHashPart(buffer *bytes.Buffer, value []byte) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	buffer.Write(length[:])
	buffer.Write(value)
}

func applyConfigEdits(content []byte, edits []configEdit) ([]byte, error) {
	sort.Slice(edits, func(left, right int) bool {
		if edits[left].start != edits[right].start {
			return edits[left].start > edits[right].start
		}
		return edits[left].end > edits[right].end
	})
	result := append([]byte(nil), content...)
	lastStart := len(content) + 1
	for _, edit := range edits {
		if edit.start < 0 || edit.end < edit.start || edit.end > len(content) || edit.end > lastStart {
			return nil, fmt.Errorf("overlapping or invalid config edit [%d:%d]", edit.start, edit.end)
		}
		result = append(result[:edit.start], append(append([]byte(nil), edit.data...), result[edit.end:]...)...)
		lastStart = edit.start
	}
	return result, nil
}

// completeHookConfig requires every leaf of the original document to be a
// bound handler. Empty containers, comments and fields such as notify = []
// can be absent from unmanagedFragments, so an empty proof is insufficient.
func completeHookConfig(document configDocument, desired []adapter.ConfigEntry, previous map[string]*configLocation) bool {
	for _, entry := range desired {
		if previous[desiredOwnerKey(entry)] != nil && entry.Owner.Kind != adapter.ArtifactHook {
			return false
		}
	}
	switch doc := document.(type) {
	case *jsonDocument:
		var covered func(*jsonNode) bool
		covered = func(node *jsonNode) bool {
			for _, member := range node.members {
				if !member.location.managed && (node.kind != jsonObject || !covered(member.value)) {
					return false
				}
			}
			return len(node.members) > 0
		}
		_, changed := compactJSON(adapter.ConfigJSON, bytes.TrimSuffix(doc.content, []byte("\n")))
		return !changed && covered(doc.root)
	case *tomlDocument:
		offset := 0
		for _, group := range doc.nativeHookGroups {
			if !group.location.managed || group.start != offset {
				return false
			}
			offset = group.end
		}
		return offset == len(doc.content)
	}
	return false
}

// RecoverHookOwnership checks a missing lock's candidate entries against the
// live native handlers. A whole config is recoverable only when the entries
// account for the entire document. Otherwise the normal shared compiler must
// preserve everything outside those handlers.
func RecoverHookOwnership(target realize.Target, observed adapter.ObservedFile, format adapter.ConfigFormat, hooksRoot string) (realize.Ownership, error) {
	document, err := parseConfigDocument(format, target.Path, observed.Content, false)
	if err != nil {
		return "", err
	}
	previous, err := bindConfigOwnership(adapter.SharedTarget{Path: target.Path, Previous: &target}, format, document, nil)
	if err != nil {
		return "", err
	}
	for _, e := range target.Entries {
		location := previous[configOwnerKey(e.Source, e.ArtifactID, e.Adapter)]
		name, err := adapter.NativeArtifactName(e.Source, e.ArtifactID)
		if err != nil {
			return "", err
		}
		if location.kind == adapter.ConfigElement && len(location.container) == 2 && location.container[0] == "hooks" && bytes.Contains(location.raw, []byte(hooksRoot+"/"+name+"/")) {
			continue
		}
		if e.Adapter == "antigravity" && location.kind == adapter.ConfigField && len(location.container) == 0 && location.key == name && bytes.Contains(location.raw, []byte(hooksRoot+"/"+name+"/")) {
			continue
		}
		if adapter.IsHookVersionEntry(e) && len(location.container) == 0 && location.key == "version" && string(location.raw) == "1" {
			continue
		}
		return "", conflict(CodeConfigConflict, target.Path, "recorded entry does not identify its native hook")
	}
	if observed.Hash == target.OutputHash && completeHookConfig(document, nil, previous) {
		return realize.OwnershipGenerated, nil
	}
	// A receipt for a generated config proves its handlers, but promotion to
	// shared also requires evidence for the project content the edit added.
	if target.Ownership == realize.OwnershipGenerated && observed.Hash != target.OutputHash &&
		!nonEmptyFragments(document.unmanagedFragments(nil, false)) {
		return "", conflict(CodeConfigConflict, target.Path, "edited config has no verifiable project content")
	}
	return realize.OwnershipShared, nil
}

// NativeHookReference identifies a namespace in a native handler and whether
// the handler matches one of the supplied ownership hashes.
type NativeHookReference struct {
	Name     string
	Recorded bool
}

// InspectNativeHooks lists referenced ACR namespaces and reports whether any native
// handlers remain. Mentions in comments and unrelated project settings do
// not represent active hooks.
func InspectNativeHooks(path string, content []byte, format adapter.ConfigFormat, hooksRoot string, entries []realize.Entry) ([]NativeHookReference, bool, error) {
	if len(content) == 0 {
		return nil, false, nil
	}
	doc, err := parseConfigDocument(format, path, content, false)
	if err != nil {
		return nil, false, err
	}
	var refs []NativeHookReference
	var hasHooks bool
	for _, loc := range doc.locations() {
		// Antigravity groups event arrays under a hook name instead of "hooks".
		if loc.kind != adapter.ConfigElement || len(loc.container) != 2 || (loc.container[0] != "hooks" && hooksRoot != ".agent/hooks") {
			continue
		}
		hasHooks = true
		owner := loc
		if len(entries) != 0 && hooksRoot == ".agent/hooks" {
			// Antigravity owns a top-level named hook, including all its handlers.
			for _, field := range doc.locations() {
				if len(field.container) == 0 && field.key == loc.container[0] {
					owner = field
					break
				}
			}
		}
		recorded := slices.ContainsFunc(entries, func(e realize.Entry) bool { return ownedEntryMatches(format, owner, e.ManagedHash) })
		raw := loc.raw
		if format == adapter.ConfigJSON && bytes.ContainsRune(raw, '\\') {
			var value any
			if err := json.Unmarshal(raw, &value); err != nil {
				return nil, false, err
			}
			raw, err = json.Marshal(value)
			if err != nil {
				return nil, false, err
			}
		}
		for _, m := range nativeHookPath.FindAllSubmatch(raw, -1) {
			if string(m[1]) == hooksRoot {
				ref := NativeHookReference{Name: string(m[2]), Recorded: recorded}
				if !slices.Contains(refs, ref) {
					refs = append(refs, ref)
				}
			}
		}
	}
	return refs, hasHooks, nil
}

var nativeHookPath = regexp.MustCompile(`(\.[a-z]+/hooks)/(acr__[A-Za-z0-9@._-]+)/`)
