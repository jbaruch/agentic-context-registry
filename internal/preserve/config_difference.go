package preserve

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/pelletier/go-toml/v2"
)

// A ledger keeps a digest, not a copy of the old value. Compare fields only
// when the current contribution can reproduce that digest.
func configDifference(format adapter.ConfigFormat, document configDocument, recorded realize.Entry, desired []adapter.ConfigEntry) string {
	noMatch := "; no current entry matches recorded hash " + recorded.ManagedHash
	owner := configOwnerKey(recorded.Source, recorded.ArtifactID, recorded.Adapter)
	for _, entry := range desired {
		if desiredOwnerKey(entry) != owner {
			continue
		}
		container := strings.Join(entry.Container, ".")
		if container == "" {
			container = "the document root"
		}
		advice := fmt.Sprintf("; ACR would write %s in %s", entry.EncodedValue, container)
		path := strings.Join(entry.Container, ".")
		if entry.Kind == adapter.ConfigField {
			path = strings.TrimPrefix(path+"."+entry.Key, ".")
		}
		expected := &configLocation{container: entry.Container, kind: entry.Kind, key: entry.Key, raw: entry.EncodedValue}
		if !ownedEntryMatches(format, expected, recorded.ManagedHash) {
			return noMatch + advice
		}
		if path == "" {
			path = "$"
		}
		want := decodedEntry(format, expected)
		var details []string
		index := -1
		for _, observed := range document.locations() {
			if observed.kind != entry.Kind || !sameContainer(observed.container, entry.Container) || (entry.Kind == adapter.ConfigField && observed.key != entry.Key) {
				continue
			}
			index++
			where := path
			if entry.Kind == adapter.ConfigElement {
				// Another element is a neighbour, not the edited entry,
				// unless it has the entry's matcher.
				if !sameMatcher(want, decodedEntry(format, observed)) {
					continue
				}
				where = fmt.Sprintf("%s[%d]", path, index)
			}
			if table := observed.tableContinuation(); table != "" {
				details = append(details, where+" continues outside the entry span at "+table)
				continue
			}
			diff := firstValueDifference(where, want, decodedEntry(format, observed))
			if diff == "" {
				if format == adapter.ConfigTOML && hasTOMLComment(tomlEntryDocument(observed)) {
					diff = where + " contains a comment within the entry"
				} else {
					diff = where + " has a different serialized representation"
				}
			}
			details = append(details, diff)
		}
		if len(details) == 0 {
			return fmt.Sprintf("; no current %s at %s", entry.Kind, path) + advice
		}
		return "; compared with the recorded entry: " + strings.Join(details, "; ") + advice
	}
	return noMatch
}

// sameMatcher reports whether two decoded array elements select the same
// events. An element without a matcher matches only another without one.
func sameMatcher(want, got any) bool {
	expected, ok := want.(map[string]any)
	actual, isMap := got.(map[string]any)
	return ok && isMap && reflect.DeepEqual(expected["matcher"], actual["matcher"])
}

func decodedEntry(format adapter.ConfigFormat, location *configLocation) any {
	if format == adapter.ConfigJSON {
		var value any
		decoder := json.NewDecoder(bytes.NewReader(location.raw))
		decoder.UseNumber()
		if decoder.Decode(&value) == nil {
			return value
		}
	} else if _, native := location.formatData.(*tomlNativeHookGroup); native {
		var decoded struct{ Hooks map[string][]map[string]any }
		if toml.Unmarshal(location.raw, &decoded) == nil {
			if groups := decoded.Hooks[location.container[1]]; len(groups) == 1 {
				return groups[0]
			}
		}
	} else {
		var decoded map[string]any
		if toml.Unmarshal(append([]byte("value = "), location.raw...), &decoded) == nil {
			return decoded["value"]
		}
	}
	return nil
}

func firstValueDifference(path string, want, got any) string {
	switch expected := want.(type) {
	case map[string]any:
		if actual, ok := got.(map[string]any); ok {
			for _, key := range slices.Sorted(maps.Keys(expected)) {
				child := path + "." + key
				value, exists := actual[key]
				if !exists {
					return child + " is missing"
				}
				if diff := firstValueDifference(child, expected[key], value); diff != "" {
					return diff
				}
			}
			for _, key := range slices.Sorted(maps.Keys(actual)) {
				if _, exists := expected[key]; !exists {
					return path + "." + key + " is additional"
				}
			}
			return ""
		}
	case []any:
		if actual, ok := got.([]any); ok {
			if len(expected) != len(actual) {
				return fmt.Sprintf("%s has %d elements, expected %d", path, len(actual), len(expected))
			}
			for i := range expected {
				if diff := firstValueDifference(fmt.Sprintf("%s[%d]", path, i), expected[i], actual[i]); diff != "" {
					return diff
				}
			}
			return ""
		}
	}
	if !reflect.DeepEqual(want, got) {
		return path + " differs"
	}
	return ""
}
