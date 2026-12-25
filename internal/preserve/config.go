package preserve

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"reflect"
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
	hashes      []string // cached for this immutable parsed value
	reordered   []string // cached digests of the value's other key orders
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
	candidate, rawByIdentity, err := document.apply(request.Desired, previous)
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
	if target.Observed == nil && len(entries) != 0 {
		var artifacts []string
		for _, entry := range entries {
			artifacts = append(artifacts, entry.ArtifactID)
		}
		return nil, conflict(CodeConfigConflict, target.Path, fmt.Sprintf("ledger-owned config file is missing: restore the file containing %s and retry", strings.Join(artifacts, ", ")))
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
			return nil, conflict(CodeConfigConflict, target.Path, fmt.Sprintf("ledger-owned structured entry %s was edited or removed: restore the managed entry so it matches the recorded content%s", entry.ArtifactID, configDifference(format, document, entry, desired)))
		}
		if len(matches) > 1 {
			return nil, conflict(CodeDuplicateConfigEntry, target.Path, fmt.Sprintf("more than one current entry matches %s (managed hash %s)", entry.ArtifactID, entry.ManagedHash))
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
			if location.managed || location.tableContinuation() != "" {
				continue
			}
			matched := ownedEntryMatches(format, location, managedHash) || sameJSONValue(format, location, entry, raw)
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

// maxKeyOrders bounds the key orders tried for one entry. The largest JSON
// hook entry, a five-member handler inside a two-member group, needs 240.
const maxKeyOrders = 4096

// reorderedJSONHashes returns the digests of location re-rendered compactly,
// as json.Marshal writes, in each key order a struct could have had. A ledger
// keeps only the digest of what ACR wrote, so this recognises an unchanged
// entry after a foreign tool reordered its keys without the current
// contribution. Objects at the same path with the same members share one
// order, as elements of one struct type do. An object with more than five
// members is tried only in sorted order, which is how json.Marshal writes a
// map; entries past the bound match only as written.
func reorderedJSONHashes(format adapter.ConfigFormat, location *configLocation) []string {
	if location.reordered != nil || format != adapter.ConfigJSON {
		return location.reordered
	}
	location.reordered = []string{}
	shapes := map[string]int{}
	var orders [][][]string
	root, ok := parseOrderedJSON(bytes.TrimSpace(location.raw), "$", shapes, &orders)
	if !ok || len(orders) == 0 {
		return location.reordered
	}
	total := 1
	for _, candidates := range orders {
		total *= len(candidates)
		if total > maxKeyOrders {
			return location.reordered
		}
	}
	choice := make([]int, len(orders))
	for range total {
		var out bytes.Buffer
		root.render(&out, orders, choice)
		location.reordered = append(location.reordered, structuredEntryHash(format, location.container, location.kind, location.key, out.Bytes()))
		for i := range choice {
			if choice[i]++; choice[i] < len(orders[i]) {
				break
			}
			choice[i] = 0
		}
	}
	return location.reordered
}

type orderedJSON struct {
	scalar []byte
	items  []*orderedJSON
	fields map[string]*orderedJSON
	shape  int // index into the key orders; -1 unless an object
}

func parseOrderedJSON(raw []byte, path string, shapes map[string]int, orders *[][][]string) (*orderedJSON, bool) {
	node := &orderedJSON{shape: -1}
	if len(raw) == 0 {
		return nil, false
	}
	switch raw[0] {
	case '{':
		var members map[string]json.RawMessage
		if json.Unmarshal(raw, &members) != nil {
			return nil, false
		}
		keys := slices.Sorted(maps.Keys(members))
		node.fields = make(map[string]*orderedJSON, len(keys))
		for _, key := range keys {
			child, ok := parseOrderedJSON(bytes.TrimSpace(members[key]), path+"."+key, shapes, orders)
			if !ok {
				return nil, false
			}
			node.fields[key] = child
		}
		id := path + "\x00" + strings.Join(keys, "\x00")
		shape, seen := shapes[id]
		if !seen {
			shape = len(*orders)
			shapes[id] = shape
			candidates := [][]string{keys}
			if len(keys) <= 5 {
				candidates = keyPermutations(keys)
			}
			*orders = append(*orders, candidates)
		}
		node.shape = shape
	case '[':
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return nil, false
		}
		node.items = []*orderedJSON{}
		for _, item := range items {
			child, ok := parseOrderedJSON(bytes.TrimSpace(item), path+"[]", shapes, orders)
			if !ok {
				return nil, false
			}
			node.items = append(node.items, child)
		}
	default:
		var value any
		if !decodeJSONNumbers(raw, &value) {
			return nil, false
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, false
		}
		node.scalar = encoded
	}
	return node, true
}

func (node *orderedJSON) render(out *bytes.Buffer, orders [][][]string, choice []int) {
	switch {
	case node.shape >= 0:
		out.WriteByte('{')
		for i, key := range orders[node.shape][choice[node.shape]] {
			if i > 0 {
				out.WriteByte(',')
			}
			name, _ := json.Marshal(key)
			out.Write(name)
			out.WriteByte(':')
			node.fields[key].render(out, orders, choice)
		}
		out.WriteByte('}')
	case node.items != nil:
		out.WriteByte('[')
		for i, item := range node.items {
			if i > 0 {
				out.WriteByte(',')
			}
			item.render(out, orders, choice)
		}
		out.WriteByte(']')
	default:
		out.Write(node.scalar)
	}
}

func keyPermutations(keys []string) [][]string {
	if len(keys) <= 1 {
		return [][]string{slices.Clone(keys)}
	}
	var result [][]string
	for i, first := range keys {
		rest := append(slices.Clone(keys[:i]), keys[i+1:]...)
		for _, tail := range keyPermutations(rest) {
			result = append(result, append([]string{first}, tail...))
		}
	}
	return result
}

// sameJSONAddress reports whether location is an unmanaged slot where entry
// would be written.
func sameJSONAddress(format adapter.ConfigFormat, location *configLocation, entry adapter.ConfigEntry) bool {
	return format == adapter.ConfigJSON && !location.managed && location.kind == entry.Kind && slices.Equal(location.container, entry.Container) && (entry.Kind != adapter.ConfigField || location.key == entry.Key)
}

// sameJSONValue reports whether location holds the entry at its address with
// the JSON value raw, whatever the key order or layout.
func sameJSONValue(format adapter.ConfigFormat, location *configLocation, entry adapter.ConfigEntry, raw []byte) bool {
	if !sameJSONAddress(format, location, entry) {
		return false
	}
	return sameJSONBytes(location.raw, raw)
}

// sameJSONBytes compares two JSON values by content, so key order and layout
// do not matter.
func sameJSONBytes(a, b []byte) bool {
	var have, want any
	return decodeJSONNumbers(a, &have) && decodeJSONNumbers(b, &want) && reflect.DeepEqual(have, want)
}

func decodeJSONNumbers(raw []byte, value *any) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(value) == nil && !decoder.More()
}

// entryHashes includes the exact bytes and equivalent spellings emitted by
// ACR's writers. Realization and foreign removal use the same ownership proof.
func entryHashes(format adapter.ConfigFormat, location *configLocation) []string {
	if location.hashes != nil {
		return location.hashes
	}
	hashes := []string{structuredEntryHash(format, location.container, location.kind, location.key, location.raw)}
	if compact, changed := compactJSON(format, location.raw); changed {
		hashes = append(hashes, structuredEntryHash(format, location.container, location.kind, location.key, compact))
	}
	if canonical, changed := canonicalJSON(format, location.raw); changed {
		hashes = append(hashes, structuredEntryHash(format, location.container, location.kind, location.key, canonical))
	}
	if format == adapter.ConfigTOML {
		if rendered := canonicalTOMLHook(location); rendered != nil {
			// Existing ledgers hash the line endings of the original host.
			for _, spelling := range [][]byte{rendered, bytes.ReplaceAll(rendered, []byte("\n"), []byte("\r\n"))} {
				if !bytes.Equal(spelling, location.raw) {
					hashes = append(hashes, structuredEntryHash(format, location.container, location.kind, location.key, spelling))
				}
			}
		}
	}
	location.hashes = hashes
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

// ownedEntryMatches is the ownership proof shared by realization, removal and
// foreign removal: location holds the value a ledger digest records, in any
// spelling or key order ACR's writers produce.
func ownedEntryMatches(format adapter.ConfigFormat, location *configLocation, managedHash string) bool {
	return location.tableContinuation() == "" && ownedByAny(format, location, map[string]struct{}{managedHash: {}})
}

func ownedByAny(format adapter.ConfigFormat, location *configLocation, managed map[string]struct{}) bool {
	for _, digests := range [][]string{entryHashes(format, location), reorderedJSONHashes(format, location)} {
		for _, digest := range digests {
			if _, owned := managed[digest]; owned {
				return true
			}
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
