package preserve

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// coexistenceSettings mirrors a Claude settings file that Tessl and ACR both
// write: Tessl owns the other hooks and re-indents the file when it installs.
func coexistenceSettings(t *testing.T) (adapter.ConfigEntry, adapter.SharedCompilation) {
	t.Helper()
	entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks", "SessionStart"}, adapter.ConfigElement, "session-start",
		`{"hooks":[{"type":"command","command":"${CLAUDE_PROJECT_DIR}/.claude/hooks/acr/session-start.sh","args":["--policy","outdated"]}]}`)
	host := []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"tessl hook run session-start"}]}]},"tessl":{"managed":true}}` + "\n")
	compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", host)},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	if compiled.Candidate.Ownership != realize.OwnershipShared || !bytes.Contains(compiled.Candidate.Content, entry.EncodedValue) {
		t.Fatalf("initial coexistence compilation = %#v", compiled)
	}
	return entry, compiled
}

func reindent(t *testing.T, content []byte) []byte {
	t.Helper()
	return reindentWith(t, content, "  ")
}

func reindentWith(t *testing.T, content []byte, indent string) []byte {
	t.Helper()
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, bytes.TrimSpace(content), "", indent); err != nil {
		t.Fatal(err)
	}
	return append(pretty.Bytes(), '\n')
}

// Cursor writes .cursor/hooks.json with Go's json.Marshal, which escapes <, > and
// & as \u003c, \u003e and \u0026. Another tool that rewrote the same entry with
// literal characters changed no value, so ACR must still own it and restore its
// rendering; a changed value must still conflict.
func TestSharedJSONEntryRewrittenWithLiteralHTMLCharactersStaysOwned(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks", "SessionStart"}, adapter.ConfigElement, "session-start",
		`{"hooks":[{"type":"command","command":"a \u0026\u0026 b \u003c c \u003e d"}]}`)
	host := []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"tessl hook run session-start"}]}]},"tessl":{"managed":true}}` + "\n")
	initial, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", host)},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil || !bytes.Contains(initial.Candidate.Content, []byte(`\u0026\u0026 b \u003c c \u003e d`)) {
		t.Fatalf("initial compilation = %s, %v; want the Go-escaped entry", initial.Candidate.Content, err)
	}
	literal := []byte(strings.NewReplacer(`\u0026`, `&`, `\u003c`, `<`, `\u003e`, `>`).Replace(string(initial.Candidate.Content)))
	previous := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", literal), Previous: &previous},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatalf("realize after another tool wrote <>& literally = %v; want the entry still owned", err)
	}
	if !bytes.Equal(compiled.Candidate.Content, initial.Candidate.Content) || len(compiled.Managed) != 1 {
		t.Fatalf("realize = %s managed %#v; want ACR's rendering restored and one managed entry", compiled.Candidate.Content, compiled.Managed)
	}
	edited := bytes.Replace(literal, []byte(`b < c`), []byte(`x < c`), 1)
	previous = configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	if _, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", edited), Previous: &previous},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	}); err == nil {
		t.Fatal("an edited command behind literal characters was accepted as owned; want a conflict")
	}
}

// Observed (#171): Tessl re-indented .claude/settings.json after ACR realized
// it, so ACR's unchanged hook entry no longer matched its ledger hash byte for
// byte and every later realize refused.
func TestSharedJSONEntryReindentedByAnotherToolStaysOwnedAndKeepsItsLayout(t *testing.T) {
	t.Parallel()
	entry, initial := coexistenceSettings(t)
	reindented := reindent(t, initial.Candidate.Content)
	previous := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", reindented), Previous: &previous},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatalf("realize after another tool re-indented the shared file: %v", err)
	}
	if !bytes.Equal(compiled.Candidate.Content, reindented) {
		t.Fatalf("realize rewrote the other tool's layout:\n%s\nwant:\n%s", compiled.Candidate.Content, reindented)
	}
	if len(compiled.Managed) != 1 || compiled.Managed[0].ManagedHash != initial.Managed[0].ManagedHash {
		t.Fatalf("managed = %#v, want the compact value's hash kept so any later layout still matches", compiled.Managed)
	}

	again := configTarget("settings.json", compiled.Candidate.Content, realize.OwnershipShared, compiled.Managed)
	repeated, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", reindented), Previous: &again},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil || !bytes.Equal(repeated.Candidate.Content, reindented) || repeated.Managed[0].ManagedHash != compiled.Managed[0].ManagedHash {
		t.Fatalf("second realize = %#v, %v; want an unchanged no-op", repeated, err)
	}

	// A second, different layout (tabs) must still match the recorded hash.
	retabbed := reindentWith(t, reindented, "\t")
	relaid, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", retabbed), Previous: &again},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil || !bytes.Equal(relaid.Candidate.Content, retabbed) {
		t.Fatalf("realize after a second layout change = %v; content:\n%s", err, relaid.Candidate.Content)
	}

	updated := entry
	updated.EncodedValue = []byte(`{"hooks":[{"type":"command","command":"${CLAUDE_PROJECT_DIR}/.claude/hooks/acr/session-start.sh","args":["--policy","install"]}]}`)
	upgraded, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", reindented), Previous: &previous},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{updated},
	})
	if err != nil || !bytes.Contains(upgraded.Candidate.Content, updated.EncodedValue) || bytes.Contains(upgraded.Candidate.Content, []byte(`"outdated"`)) {
		t.Fatalf("changed entry after re-indent = %s, %v", upgraded.Candidate.Content, err)
	}
	if !bytes.Contains(upgraded.Candidate.Content, []byte(`"command": "tessl hook run session-start"`)) {
		t.Fatalf("changed entry damaged the other tool's entry:\n%s", upgraded.Candidate.Content)
	}

	edited := bytes.Replace(reindented, []byte(`"outdated"`), []byte(`"none"`), 1)
	_, err = NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", edited), Previous: &previous},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err == nil || !strings.Contains(err.Error(), string(entry.EncodedValue)) {
		t.Fatalf("an edited owned entry after re-indent = %v, want a conflict naming the expected entry", err)
	}
}

// Finalization must agree with realization about which entries ACR owns, or a
// re-indented ACR entry becomes removable.
func TestFinalizationTreatsAReindentedACREntryAsManaged(t *testing.T) {
	t.Parallel()
	entry, initial := coexistenceSettings(t)
	compactHash := initial.Managed[0].ManagedHash

	reindented := reindent(t, initial.Candidate.Content)
	document, err := parseConfigDocument(adapter.ConfigJSON, "settings.json", reindented, false)
	if err != nil {
		t.Fatal(err)
	}
	var acrRaw []byte
	for _, location := range document.locations() {
		if bytes.Contains(location.raw, []byte("session-start.sh")) {
			acrRaw = location.raw
		}
	}
	if len(acrRaw) == 0 || bytes.Equal(acrRaw, entry.EncodedValue) {
		t.Fatalf("fixture did not re-indent the ACR entry: %q", acrRaw)
	}
	_, _, err = RemoveForeignConfigEntries(adapter.ConfigJSON, "settings.json", reindented,
		[]ForeignSelector{{Container: []string{"hooks", "SessionStart"}, Kind: adapter.ConfigElement, Raw: acrRaw}}, []string{compactHash})
	if err == nil || !strings.Contains(err.Error(), "refuse to remove ACR-managed") {
		t.Fatalf("foreign removal of a re-indented ACR entry = %v; want a refusal", err)
	}
}

func TestUninstallRejectsMalformedJSONUnicode(t *testing.T) {
	entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks", "SessionStart"}, adapter.ConfigElement, "start",
		`{"hooks":[{"type":"command","command":"start","args":["�"]}]}`)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	previous := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	for _, invalid := range []string{`\ud800`, "\xff"} {
		content := bytes.Replace(initial.Candidate.Content, []byte("�"), []byte(invalid), 1)
		result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
			Target: adapter.SharedTarget{Path: previous.Path, Observed: ptrObserved(previous.Path, content), Previous: &previous},
			Format: adapter.ConfigJSON,
		})
		if err == nil || !strings.Contains(err.Error(), CodeConfigConflict) || result.Candidate != nil {
			t.Errorf("uninstall treated %q as the recorded replacement character: %v", invalid, err)
		}
	}
}

func TestReorderedJSONUpgradeRequiresWriterDigest(t *testing.T) {
	const historical = `{"hooks":[{"type":"command","command":"start","args":[]}]}`
	const reordered = `{"hooks":[{"args":[],"command":"start","type":"command"}]}`
	const unknown = `{"hooks":[{"command":"start","type":"command","args":[]}]}`
	const upgraded = `{"matcher":"Bash","hooks":[{"type":"command","command":"start"}]}`
	entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks", "PreToolUse"}, adapter.ConfigElement, "guard", historical)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	previous := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	content := bytes.Replace(initial.Candidate.Content, []byte(historical), []byte(reordered), 1)
	entry.EncodedValue = []byte(upgraded)
	request := adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: previous.Path, Observed: ptrObserved(previous.Path, content), Previous: &previous},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	}
	result, err := NewCompiler().CompileConfig(t.Context(), request)
	if err != nil || !bytes.Contains(result.Candidate.Content, entry.EncodedValue) {
		t.Fatalf("package could not replace historical args with a matcher: %#v, %v", result, err)
	}
	request.Target.Observed = ptrObserved(previous.Path, bytes.Replace(content, []byte(`"args":[],`), nil, 1))
	if _, err := NewCompiler().CompileConfig(t.Context(), request); err == nil || !strings.Contains(err.Error(), CodeConfigConflict) {
		t.Fatalf("upgrade accepted an observed field deletion: %v", err)
	}
	request.Target.Observed = ptrObserved(previous.Path, content)
	previous.Entries[0].ManagedHash = structuredEntryHash(adapter.ConfigJSON, entry.Container, entry.Kind, entry.Key, []byte(unknown))
	if _, err := NewCompiler().CompileConfig(t.Context(), request); err == nil || !strings.Contains(err.Error(), previous.Entries[0].ManagedHash) {
		t.Fatalf("upgrade guessed a key order no adapter writes: %v", err)
	}
}

func TestForeignEmptyJSONKeysSurviveRemoval(t *testing.T) {
	entry := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "version", "1")
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	previous := configTarget("hooks.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	const content = `{"foreign":[{"":1},{}],"version":1}`
	result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: previous.Path, Observed: ptrObserved(previous.Path, []byte(content)), Previous: &previous},
		Format: adapter.ConfigJSON,
	})
	if err != nil || string(result.Candidate.Content) != `{"foreign":[{"":1},{}]}` {
		t.Fatalf("uninstall changed the foreign array: %#v, %v", result, err)
	}
}
