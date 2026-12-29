package preserve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

// ForeignSelector identifies a non-ACR config entry by positive structural
// evidence. Fields bind by key; array elements bind by their exact raw value.
// Table selects one whole TOML table named by Container — its header line and
// every field it declares — because removing the fields alone would leave an
// orphan header behind; Kind, Key and Raw are unused then.
type ForeignSelector struct {
	Container []string
	Kind      adapter.ConfigEntryKind
	Key       string
	Raw       []byte
	Table     bool
}

// ForeignSplice records the byte range and identity removed from a config.
type ForeignSplice struct {
	Container []string
	Kind      adapter.ConfigEntryKind
	Key       string
	Raw       []byte
}

// EmptyForeignArray identifies a retained empty array field under a known
// foreign-owned container.
type EmptyForeignArray struct {
	Container []string
	Key       string
}

// FindEmptyForeignArrays returns empty array fields beneath one exact
// container. They are evidence worth reporting, but not enough evidence to
// delete a container that may also carry operator-owned structure.
func FindEmptyForeignArrays(format adapter.ConfigFormat, filename string, content []byte, container []string) ([]EmptyForeignArray, error) {
	document, err := parseConfigDocument(format, filename, content, false)
	if err != nil {
		return nil, err
	}
	var result []EmptyForeignArray
	for _, location := range document.locations() {
		if location.kind != adapter.ConfigField || !sameContainer(location.container, container) {
			continue
		}
		compact := bytes.Map(func(character rune) rune {
			if character == ' ' || character == '\t' || character == '\r' || character == '\n' {
				return -1
			}
			return character
		}, location.raw)
		if bytes.Equal(compact, []byte("[]")) {
			result = append(result, EmptyForeignArray{Container: append([]string(nil), location.container...), Key: location.key})
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return strings.Join(result[i].Container, "\x00")+"\x00"+result[i].Key < strings.Join(result[j].Container, "\x00")+"\x00"+result[j].Key
	})
	return result, nil
}

// RenderHookGroup serializes one expected command with the same field order,
// quoting and host line endings as the native config writers.
func RenderHookGroup(agent, event, matcher, command string, args []string, content []byte) ([]byte, error) {
	switch agent {
	case "codex":
		return renderNativeTOMLHookEntry(adapter.ConfigEntry{
			Container: []string{"hooks", event}, Kind: adapter.ConfigElement,
			Representation: adapter.ConfigEntryTOMLHookTables, EncodedValue: adapter.TOMLCommandHookValueWithTimeout(matcher, command, 0),
		}, firstEOL(content))
	case "cursor":
		return json.Marshal(jsonHook{Command: command})
	case "github":
		return json.Marshal(jsonHook{Type: "command", Bash: command})
	case "claude-code", "gemini":
		return json.Marshal(jsonHook{Matcher: matcher, Hooks: []jsonHook{{Type: "command", Command: command, Args: args}}})
	default:
		return nil, fmt.Errorf("no hook writer for %q", agent)
	}
}

// ManagedHookGroups reports ledger matches in event order or by top-level hook name for Antigravity.
func ManagedHookGroups(format adapter.ConfigFormat, filename string, content []byte, managedHashes []string) (map[string][]bool, error) {
	if len(managedHashes) == 0 {
		return nil, nil
	}
	document, err := parseConfigDocument(format, filename, content, false)
	if err != nil {
		return nil, err
	}
	managed := make(map[string]struct{}, len(managedHashes))
	for _, digest := range managedHashes {
		managed[digest] = struct{}{}
	}
	groups := make(map[string][]bool)
	for _, location := range document.locations() {
		if location.kind == adapter.ConfigField && len(location.container) == 0 {
			groups[location.key] = []bool{ownedByAny(format, location, managed)}
		} else if location.kind == adapter.ConfigElement && len(location.container) == 2 && location.container[0] == "hooks" {
			event := location.container[1]
			groups[event] = append(groups[event], ownedByAny(format, location, managed))
		}
	}
	return groups, nil
}

// FindForeignHookGroups passes complete source spans to the caller for
// matching against the expected rendering for that event.
func FindForeignHookGroups(format adapter.ConfigFormat, filename string, content []byte, matches func(event string, raw []byte) bool) ([]ForeignSelector, error) {
	document, err := parseConfigDocument(format, filename, content, false)
	if err != nil {
		return nil, err
	}
	var result []ForeignSelector
	for _, location := range document.locations() {
		if location.kind != adapter.ConfigElement || len(location.container) != 2 || location.container[0] != "hooks" {
			continue
		}
		if !matches(location.container[1], location.raw) {
			continue
		}
		if location.tableContinuation() != "" {
			return nil, conflict(CodeConfigConflict, filename, fmt.Sprintf("mixed hook group at %s, separate the foreign command from other handlers, fields and comments before retrying", strings.Join(location.container, ".")))
		}
		result = append(result, ForeignSelector{Container: location.container, Kind: location.kind, Raw: location.raw})
	}
	return result, nil
}

// ConfigTableAddressable reports whether container is written as its own TOML
// table header, the only representation a table removal can address.
//
// The same object can be written as an inline table under a parent header. The
// decoded value is identical, and the entry is just as positively identified,
// but there is no header and no per-field location to splice, so finalization
// must refuse that layout rather than fail while planning.
func ConfigTableAddressable(format adapter.ConfigFormat, filename string, content []byte, container []string) (bool, error) {
	if format != adapter.ConfigTOML {
		return true, nil
	}
	document, err := parseConfigDocument(format, filename, content, false)
	if err != nil {
		return false, err
	}
	_, _, ok := document.tableSpan(container)
	return ok, nil
}

// RemoveForeignConfigEntries removes positively identified foreign entries
// with the same offset-preserving parser used for ACR ownership. A selector
// that resolves to an ACR-managed entry is always refused.
func RemoveForeignConfigEntries(format adapter.ConfigFormat, filename string, content []byte, selectors []ForeignSelector, managedHashes []string) ([]byte, []ForeignSplice, error) {
	document, err := parseConfigDocument(format, filename, content, false)
	if err != nil {
		return nil, nil, err
	}
	managed := make(map[string]struct{}, len(managedHashes))
	for _, digest := range managedHashes {
		managed[digest] = struct{}{}
	}
	locations := document.locations()
	var removed []ForeignSplice
	var tableEdits []configEdit
	used := make(map[*configLocation]struct{})
	for _, selector := range selectors {
		if selector.Table {
			spans, fields, ok := document.tableSpan(selector.Container)
			if !ok {
				return nil, nil, fmt.Errorf("foreign config evidence did not match table %s in %q", strings.Join(selector.Container, "."), filename)
			}
			for _, field := range fields {
				if ownedByAny(format, field, managed) || field.managed {
					return nil, nil, fmt.Errorf("refuse to remove ACR-managed config entry %s in %q", adapter.CanonicalEntryKey(field.container, field.kind, field.key), filename)
				}
				used[field] = struct{}{}
			}
			tableEdits = append(tableEdits, spans...)
			var raw []byte
			for _, span := range spans {
				raw = append(raw, content[span.start:span.end]...)
			}
			removed = append(removed, ForeignSplice{
				Container: append([]string(nil), selector.Container...), Kind: adapter.ConfigField, Raw: raw,
			})
			continue
		}
		var matches []*configLocation
		for _, location := range locations {
			if !sameContainer(location.container, selector.Container) || location.kind != selector.Kind {
				continue
			}
			switch selector.Kind {
			case adapter.ConfigField:
				if location.key == selector.Key {
					matches = append(matches, location)
				}
			case adapter.ConfigElement:
				if len(selector.Raw) != 0 && bytes.Equal(location.raw, selector.Raw) {
					matches = append(matches, location)
				}
			}
		}
		if len(matches) == 0 {
			return nil, nil, fmt.Errorf("foreign config evidence did not match %s in %q", foreignIdentity(selector), filename)
		}
		if len(matches) != 1 {
			return nil, nil, conflict(CodeConfigConflict, filename, fmt.Sprintf(
				"Found %d identical entries at %s. Review the duplicates and keep only the intended entry.",
				len(matches), strings.Join(selector.Container, ".")))
		}
		location := matches[0]
		if table := location.tableContinuation(); table != "" {
			return nil, nil, fmt.Errorf("refuse to remove %s in %q: the hook continues at %s outside its removable span, review the descendant table before retrying", foreignIdentity(selector), filename, table)
		}
		if _, duplicate := used[location]; duplicate {
			return nil, nil, fmt.Errorf("foreign config evidence repeats %s in %q", foreignIdentity(selector), filename)
		}
		used[location] = struct{}{}
		if ownedByAny(format, location, managed) || location.managed {
			return nil, nil, fmt.Errorf("refuse to remove ACR-managed config entry %s in %q", foreignIdentity(selector), filename)
		}
		removed = append(removed, ForeignSplice{Container: append([]string(nil), location.container...), Kind: location.kind, Key: location.key, Raw: append([]byte(nil), location.raw...)})
	}
	edits := foreignRemovalEdits(format, content, used, tableEdits)
	result, err := applyConfigEdits(content, edits)
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(removed, func(i, j int) bool { return foreignSpliceKey(removed[i]) < foreignSpliceKey(removed[j]) })
	return result, removed, nil
}

// foreignRemovalEdits turns selected locations into byte edits. A table span
// already covers the fields inside it, so those fields are dropped from the
// per-field edit set: applyConfigEdits refuses overlapping ranges.
func foreignRemovalEdits(format adapter.ConfigFormat, content []byte, locations map[*configLocation]struct{}, tables []configEdit) []configEdit {
	if len(tables) != 0 {
		remaining := make(map[*configLocation]struct{}, len(locations))
		for location := range locations {
			covered := false
			for _, table := range tables {
				// The table's edits are derived from these very field ranges,
				// split around comments the table does not own, so a field's
				// range need not sit inside one edit — any overlap means the
				// table already covers it and a second edit would collide.
				if location.removeStart < table.end && table.start < location.removeEnd {
					covered = true
					break
				}
			}
			if !covered {
				remaining[location] = struct{}{}
			}
		}
		locations = remaining
	}
	switch format {
	case adapter.ConfigJSON:
		removed := make(map[*jsonNode]map[int]bool)
		for location := range locations {
			markJSONRemoval(removed, location.formatData.(*jsonMember))
		}
		return append(jsonRemovalEdits(removed), tables...)
	case adapter.ConfigTOML:
		fields := make(map[*tomlField]bool)
		elements := make(map[*tomlArray]map[int]bool)
		nativeGroups := make(map[*tomlNativeHookGroup]bool)
		for location := range locations {
			markTOMLRemoval(location, fields, elements, nativeGroups)
		}
		var edits []configEdit
		for field := range fields {
			edits = append(edits, configEdit{start: field.location.removeStart, end: field.location.removeEnd})
		}
		edits = append(edits, tomlArrayRemovalEdits(content, elements)...)
		for group := range nativeGroups {
			edits = append(edits, configEdit{start: group.start, end: group.end})
		}
		return append(edits, tables...)
	default:
		return tables
	}
}

func foreignIdentity(selector ForeignSelector) string {
	if selector.Kind == adapter.ConfigField {
		return adapter.CanonicalEntryKey(selector.Container, selector.Kind, selector.Key)
	}
	return adapter.CanonicalEntryKey(selector.Container, selector.Kind, "")
}

func foreignSpliceKey(value ForeignSplice) string {
	return adapter.CanonicalEntryKey(value.Container, value.Kind, value.Key) + "\x00" + string(value.Raw)
}
