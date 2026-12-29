package preserve

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

func TestManagedHookGroupsBindsNamedHandlers(t *testing.T) {
	const raw = `{"Stop":[{"type":"command","command":"echo Stop"}]}`
	hash := structuredEntryHash(adapter.ConfigJSON, nil, adapter.ConfigField, "example", []byte(raw))
	config := []byte(`{"example":` + raw + `,"personal":` + raw + "}")
	groups, err := ManagedHookGroups(adapter.ConfigJSON, ".agent/hooks.json", config, []string{hash})
	if err != nil || len(groups["example"]) != 1 || !groups["example"][0] || len(groups["personal"]) != 1 || groups["personal"][0] {
		t.Fatalf("expected only the ledger-owned name to match: %v, %v", groups, err)
	}
}

func TestAcrOwnershipSurvivesTesslSiblingRemoval(t *testing.T) {
	t.Parallel()
	content := []byte("{\n  \"hooks\": [\n    {\"command\":\"tessl hook run\"},\n    {\"command\":\"acr hook run\"}\n  ],\n  \"theme\": \"dark\"\n}\n")
	document, err := parseConfigDocument(adapter.ConfigJSON, ".claude/settings.json", content, false)
	if err != nil {
		t.Fatal(err)
	}
	var acrHash string
	for _, location := range document.locations() {
		if bytes.Contains(location.raw, []byte("acr hook run")) {
			acrHash = structuredEntryHash(adapter.ConfigJSON, location.container, location.kind, location.key, location.raw)
		}
	}
	if acrHash == "" {
		t.Fatal("did not locate ACR sibling")
	}
	result, removed, err := RemoveForeignConfigEntries(adapter.ConfigJSON, ".claude/settings.json", content, []ForeignSelector{{Container: []string{"hooks"}, Kind: adapter.ConfigElement, Raw: []byte(`{"command":"tessl hook run"}`)}}, []string{acrHash})
	if err != nil {
		t.Fatal(err)
	}
	if len(removed) != 1 || !json.Valid(result) || bytes.Contains(result, []byte("tessl hook run")) || !bytes.Contains(result, []byte("acr hook run")) || !bytes.Contains(result, []byte(`"theme": "dark"`)) {
		t.Fatalf("foreign splice changed a sibling:\n%s\nremoved=%#v", result, removed)
	}
}

func TestJSONSplicePreservesWhitespaceOutsideMembers(t *testing.T) {
	t.Parallel()
	const input = "{\r\n  \"first\":1 \t, \n\"keep\":2 ,\t\"middle\":3  , \"hooks\":[ 1 \t,\r\n 2,  3 ,\n4\t, 5 , 6   ], \"last\":7\r\n}"
	const want = "{\r\n   \t \n\"keep\":2 \t  , \"hooks\":[  \t\r\n   3 \n\t, 5     ] \r\n}"
	var selectors []ForeignSelector
	for _, key := range []string{"first", "middle", "last"} {
		selectors = append(selectors, ForeignSelector{Kind: adapter.ConfigField, Key: key})
	}
	for _, value := range []string{"1", "2", "4", "6"} {
		selectors = append(selectors, ForeignSelector{Kind: adapter.ConfigElement, Container: []string{"hooks"}, Raw: []byte(value)})
	}
	got, _, err := RemoveForeignConfigEntries(adapter.ConfigJSON, "hooks.json", []byte(input), selectors, nil)
	if err != nil || string(got) != want {
		t.Fatalf("splice = %q, %v\nwant     %q", got, err, want)
	}
}
