package preserve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestJSONConfigMergePreservesUnownedKeysValuesAndOrder(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks"}, adapter.ConfigField, "managed", `{"event":"Stop"}`)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	content := []byte("{\r\n  \"before\": {\"x\": 1},\r\n  \"hooks\": {\"managed\": {\"event\":\"Stop\"}},\r\n  \"after\": [true, null]\r\n}\r\n")
	previous := configTarget("settings.json", content, realize.OwnershipShared, initial.Managed)
	observed := observedFile("settings.json", content)
	entry.EncodedValue = []byte(`{"event":"SessionEnd"}`)
	compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed, Previous: &previous},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := compiled.Candidate.Content
	before := []byte(`"before": {"x": 1}`)
	after := []byte(`"after": [true, null]`)
	if !bytes.Contains(got, before) || !bytes.Contains(got, after) || bytes.Index(got, before) > bytes.Index(got, after) || !bytes.Contains(got, entry.EncodedValue) {
		t.Fatalf("merged JSON = %s", got)
	}
	if !json.Valid(got) || compiled.Candidate.Ownership != realize.OwnershipShared || !bytes.Contains(got, []byte("\r\n")) {
		t.Fatalf("compilation = %#v", compiled)
	}

	missing := []byte("{\n  \"user\": {\"keep\": true}\n}\n")
	missingObserved := observedFile("settings.json", missing)
	created, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &missingObserved}, Format: adapter.ConfigJSON,
		Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(created.Candidate.Content, []byte(`"user": {"keep": true}`)) || !bytes.Contains(created.Candidate.Content, []byte(`"hooks":{"managed":`)) || !json.Valid(created.Candidate.Content) {
		t.Fatalf("created container JSON = %s", created.Candidate.Content)
	}
}

func TestJSONConfigRemovalLeavesOnlyUnownedEntries(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "managed", `{"v":1}`)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	content := []byte("{\n  \"user\": {\"keep\": true},\n  \"managed\": {\"v\":1},\n  \"tail\": 2\n}\n")
	previous := configTarget("settings.json", content, realize.OwnershipShared, initial.Managed)
	observed := observedFile("settings.json", content)
	removed, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed, Previous: &previous}, Format: adapter.ConfigJSON,
	})
	if err != nil {
		t.Fatal(err)
	}
	if removed.Action != realize.ActionRemove || removed.Candidate == nil || bytes.Contains(removed.Candidate.Content, []byte(`"managed"`)) || !bytes.Contains(removed.Candidate.Content, []byte(`{"keep": true}`)) || !json.Valid(removed.Candidate.Content) {
		t.Fatalf("removed JSON = %#v, %s", removed, removed.Candidate.Content)
	}

	first := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "first", `1`)
	second := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "second", `2`)
	pair := compileMissingConfig(t, adapter.ConfigJSON, first, second)
	adjacent := []byte(`{"first":1,"second":2,"user":3}` + "\n")
	adjacentPrevious := configTarget("settings.json", adjacent, realize.OwnershipShared, pair.Managed)
	adjacentObserved := observedFile("settings.json", adjacent)
	both, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &adjacentObserved, Previous: &adjacentPrevious}, Format: adapter.ConfigJSON,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(both.Candidate.Content)); got != `{"user":3}` {
		t.Fatalf("multi-member removal = %s", got)
	}
}

func TestJSONConfigArrayElementUsesManagedHashNotPosition(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigElement, "managed-key", `{"id":"managed"}`)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	content := []byte(`[{"id":"user"},{"id":"managed"}]` + "\n")
	previous := configTarget("settings.json", content, realize.OwnershipShared, initial.Managed)
	observed := observedFile("settings.json", content)
	entry.EncodedValue = []byte(`{"id":"managed","v":2}`)
	updated, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed, Previous: &previous},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(updated.Candidate.Content, []byte(`{"id":"user"}`)) || !bytes.Contains(updated.Candidate.Content, entry.EncodedValue) || bytes.Index(updated.Candidate.Content, []byte("user")) > bytes.Index(updated.Candidate.Content, []byte("managed")) {
		t.Fatalf("updated JSON array = %s", updated.Candidate.Content)
	}
}

func TestJSONConfigRejectsEscapeEquivalentDuplicateKeys(t *testing.T) {
	t.Parallel()
	content := []byte(`{"a":1,"\u0061":2}`)
	observed := observedFile("settings.json", content)
	_, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed}, Format: adapter.ConfigJSON,
		Desired: []adapter.ConfigEntry{testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "managed", `true`)},
	})
	if err == nil || !strings.Contains(err.Error(), CodeDuplicateConfigEntry) {
		t.Fatalf("duplicate JSON error = %v", err)
	}
}

func TestGeneratedJSONPromotionPreservesUserEntry(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "managed", `1`)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	previous := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipGenerated, initial.Managed)
	content := []byte(`{"managed":1,"user":{"keep":true}}` + "\n")
	observed := observedFile("settings.json", content)
	promoted, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed, Previous: &previous},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	if promoted.Candidate.Ownership != realize.OwnershipShared || len(promoted.Notices) != 1 || !bytes.Contains(promoted.Candidate.Content, []byte(`{"keep":true}`)) {
		t.Fatalf("promotion = %#v", promoted)
	}
	unmanagedSpan := []byte(`{"keep":true}`)
	if len(promoted.Proof.PreservedContent) != 1 || len(promoted.Proof.PreservedContent[0]) < len(unmanagedSpan) || !bytes.Equal(promoted.Proof.PreservedContent[0], unmanagedSpan) {
		t.Fatalf("promotion proof = %q, want exact unmanaged value span %q", promoted.Proof.PreservedContent, unmanagedSpan)
	}

	shared := configTarget("settings.json", promoted.Candidate.Content, realize.OwnershipShared, promoted.Managed)
	withoutUser := []byte(`{"managed":1}` + "\n")
	sticky, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: ptrObserved("settings.json", withoutUser), Previous: &shared},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sticky.Candidate == nil || sticky.Candidate.Ownership != realize.OwnershipShared {
		t.Fatalf("sticky compilation = %#v, want shared ownership", sticky)
	}
	if len(sticky.Proof.PreservedContent) != 0 || len(sticky.Notices) != 0 {
		t.Fatalf("sticky proof/notices = %q/%#v, want no synthesized fragment or promotion", sticky.Proof.PreservedContent, sticky.Notices)
	}
	assertConfigCompilationConflictsWithoutWrite(t, "settings.json", withoutUser, shared, sticky)
}

func TestGeneratedConfigReformatWithoutUnmanagedContentConflicts(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		format      adapter.ConfigFormat
		path        string
		reformatted []byte
	}{
		"json": {format: adapter.ConfigJSON, path: "settings.json", reformatted: []byte("{\n  \"managed\": 1\n}\n")},
		"toml": {format: adapter.ConfigTOML, path: "settings.toml", reformatted: []byte("managed=1\n")},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			entry := testConfigEntry(test.format, nil, adapter.ConfigField, "managed", `1`)
			initial := compileMissingConfig(t, test.format, entry)
			previous := configTarget(test.path, initial.Candidate.Content, realize.OwnershipGenerated, initial.Managed)
			observed := observedFile(test.path, test.reformatted)
			compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
				Target: adapter.SharedTarget{Path: test.path, Observed: &observed, Previous: &previous},
				Format: test.format, Desired: []adapter.ConfigEntry{entry},
			})
			if err != nil {
				t.Fatal(err)
			}
			if compiled.Proof.ManagedIntact || len(compiled.Proof.PreservedContent) != 0 {
				t.Fatalf("reformat proof = %#v, want non-intact with no fabricated fragments", compiled.Proof)
			}
			if compiled.Candidate == nil || compiled.Candidate.Ownership != realize.OwnershipGenerated || len(compiled.Notices) != 0 {
				t.Fatalf("reformat compilation = %#v, want generated ownership without promotion notice", compiled)
			}

			assertConfigCompilationConflictsWithoutWrite(t, test.path, test.reformatted, previous, compiled)
		})
	}
}

func TestStructuredConfigDemotionAndForcePreserveOwnershipChecks(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "managed", `1`)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	shared := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	cleanObserved := observedFile("settings.json", initial.Candidate.Content)
	demoted, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &cleanObserved, Previous: &shared, ExplicitDemotion: true},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil || demoted.Candidate.Ownership != realize.OwnershipGenerated {
		t.Fatalf("clean config demotion = %#v, %v", demoted, err)
	}

	withUser := []byte(`{"managed":1,"user":2}` + "\n")
	withUserTarget := configTarget("settings.json", withUser, realize.OwnershipShared, initial.Managed)
	withUserObserved := observedFile("settings.json", withUser)
	_, err = NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &withUserObserved, Previous: &withUserTarget, ExplicitDemotion: true, Force: true},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err == nil || !strings.Contains(err.Error(), "zero unmanaged") {
		t.Fatalf("forced demotion error = %v", err)
	}

	edited := []byte(`{"managed":9}` + "\n")
	editedObserved := observedFile("settings.json", edited)
	_, err = NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.json", Observed: &editedObserved, Previous: &shared, Force: true},
		Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{entry},
	})
	if err == nil || !strings.Contains(err.Error(), "was edited or removed") {
		t.Fatalf("forced edited-entry error = %v", err)
	}
}

func TestTOMLConfigMergePreservesCommentsKeysAndOrder(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigTOML, []string{"hooks"}, adapter.ConfigField, "managed", `{ event = "Stop" }`)
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	content := []byte("# user comment\r\nbefore = 1\r\n\r\n[hooks]\r\nmanaged = { event = \"Stop\" } # keep inline\r\nafter = 2\r\n")
	previous := configTarget("settings.toml", content, realize.OwnershipShared, initial.Managed)
	observed := observedFile("settings.toml", content)
	entry.EncodedValue = []byte(`{ event = "SessionEnd" }`)
	updated, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.toml", Observed: &observed, Previous: &previous},
		Format: adapter.ConfigTOML, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := updated.Candidate.Content
	for _, preserved := range [][]byte{[]byte("# user comment"), []byte("before = 1"), []byte("# keep inline"), []byte("after = 2")} {
		if !bytes.Contains(got, preserved) {
			t.Fatalf("merged TOML lost %q: %s", preserved, got)
		}
	}
	if bytes.Index(got, []byte("before")) > bytes.Index(got, []byte("after")) || !bytes.Contains(got, entry.EncodedValue) || !bytes.Contains(got, []byte("\r\n")) {
		t.Fatalf("merged TOML = %s", got)
	}

	edited := []byte("[hooks]\nmanaged = { event = \"Other\" }\n")
	editedObserved := observedFile("settings.toml", edited)
	_, err = NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.toml", Observed: &editedObserved, Previous: &previous, Force: true},
		Format: adapter.ConfigTOML, Desired: []adapter.ConfigEntry{entry},
	})
	if err == nil || !strings.Contains(err.Error(), "was edited or removed") {
		t.Fatalf("edited TOML entry error = %v", err)
	}
}

func TestTOMLNativeHookArrayTablesRoundTripAndRemoveByManagedHash(t *testing.T) {
	t.Parallel()

	entry := testConfigEntry(adapter.ConfigTOML, []string{"hooks", "SessionStart"}, adapter.ConfigElement, "owner-key", `{ hooks = [{ type = "command", command = "echo ready", timeout = 600 }] }`)
	entry.Representation = adapter.ConfigEntryTOMLHookTables
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	want := "[[hooks.SessionStart]]\n[[hooks.SessionStart.hooks]]\ntype = \"command\"\ntimeout = 600\ncommand = \"echo ready\"\n"
	if got := string(initial.Candidate.Content); got != want {
		t.Fatalf("native hook TOML = %q, want %q", got, want)
	}

	previous := configTarget("config.toml", initial.Candidate.Content, realize.OwnershipGenerated, initial.Managed)
	observed := observedFile("config.toml", initial.Candidate.Content)
	second, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "config.toml", Observed: &observed, Previous: &previous},
		Format: adapter.ConfigTOML, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(second.Candidate.Content, initial.Candidate.Content) {
		t.Fatalf("second native hook compilation = %q, want byte-identical", second.Candidate.Content)
	}

	removed, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "config.toml", Observed: &observed, Previous: &previous},
		Format: adapter.ConfigTOML,
	})
	if err != nil {
		t.Fatal(err)
	}
	if removed.Action != realize.ActionRemove || removed.Candidate != nil {
		t.Fatalf("native hook removal = %#v, want whole-target removal", removed)
	}

	edited := bytes.Replace(initial.Candidate.Content, []byte("timeout = 600"), []byte("timeout = 30"), 1)
	editedObserved := observedFile("config.toml", edited)
	_, err = NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "config.toml", Observed: &editedObserved, Previous: &previous},
		Format: adapter.ConfigTOML,
	})
	var conflictErr *ConflictError
	if !errors.As(err, &conflictErr) || conflictErr.Code != CodeConfigConflict {
		t.Fatalf("CompileConfig() error = %v, want typed %s rejecting the edited stored timeout", err, CodeConfigConflict)
	}
}

func TestMissingTOMLConfigWithPreviousOwnership(t *testing.T) {
	t.Parallel()

	const path = ".codex/config.toml"
	entry := testConfigEntry(adapter.ConfigTOML, nil, adapter.ConfigField, "notify", `["echo", "ready"]`)
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	request := adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: path},
		Format: adapter.ConfigTOML, Desired: []adapter.ConfigEntry{entry},
	}

	t.Run("generated-only", func(t *testing.T) {
		request := request
		previous := configTarget(path, initial.Candidate.Content, realize.OwnershipGenerated, initial.Managed)
		request.Target.Previous = &previous
		got, err := NewCompiler().CompileConfig(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		if got.Action != realize.ActionEnsure || got.Candidate == nil ||
			got.Candidate.Ownership != realize.OwnershipGenerated ||
			!bytes.Equal(got.Candidate.Content, initial.Candidate.Content) {
			t.Fatalf("CompileConfig() = %#v, want the original generated config", got)
		}
	})

	t.Run("shared", func(t *testing.T) {
		request := request
		previous := configTarget(path, initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
		request.Target.Previous = &previous
		_, err := NewCompiler().CompileConfig(context.Background(), request)
		var conflictErr *ConflictError
		if !errors.As(err, &conflictErr) || conflictErr.Code != CodeConfigConflict {
			t.Fatalf("CompileConfig() error = %v, want typed %s for missing shared config", err, CodeConfigConflict)
		}
	})

	t.Run("generated-only-no-desired", func(t *testing.T) {
		request := request
		previous := configTarget(path, initial.Candidate.Content, realize.OwnershipGenerated, initial.Managed)
		request.Target.Previous = &previous
		request.Desired = nil
		got, err := NewCompiler().CompileConfig(context.Background(), request)
		var conflictErr *ConflictError
		if !errors.As(err, &conflictErr) || conflictErr.Code != CodeConfigConflict {
			t.Fatalf("CompileConfig() action = %q, error = %v, want typed %s with no desired entries", got.Action, err, CodeConfigConflict)
		}
	})

	t.Run("generated-only-retained-notify", func(t *testing.T) {
		request := request
		previous := configTarget(path, initial.Candidate.Content, realize.OwnershipGenerated, initial.Managed)
		request.Target.Previous = &previous
		request.Target.Retained = previous.Entries
		request.Desired = []adapter.ConfigEntry{
			testConfigEntry(adapter.ConfigTOML, nil, adapter.ConfigField, "model", `"example-model"`),
		}
		_, err := NewCompiler().CompileConfig(context.Background(), request)
		var conflictErr *ConflictError
		if !errors.As(err, &conflictErr) || conflictErr.Code != CodeConfigConflict {
			t.Fatalf("CompileConfig() error = %v, want typed %s for missing retained config", err, CodeConfigConflict)
		}
		if !strings.Contains(conflictErr.Message, "notify") {
			t.Fatalf("CompileConfig() message = %q, want it to name the missing retained notify entry", conflictErr.Message)
		}
	})
}

func TestTOMLConfigArrayElementUsesManagedHashNotPosition(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigTOML, []string{"plugins"}, adapter.ConfigElement, "managed-key", `"managed"`)
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	content := []byte("plugins = [\"user\", \"managed\"]\n")
	previous := configTarget("settings.toml", content, realize.OwnershipShared, initial.Managed)
	observed := observedFile("settings.toml", content)
	entry.EncodedValue = []byte(`"managed-v2"`)
	updated, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.toml", Observed: &observed, Previous: &previous},
		Format: adapter.ConfigTOML, Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(updated.Candidate.Content, []byte(`"user"`)) || !bytes.Contains(updated.Candidate.Content, entry.EncodedValue) || bytes.Index(updated.Candidate.Content, []byte("user")) > bytes.Index(updated.Candidate.Content, []byte("managed-v2")) {
		t.Fatalf("updated TOML array = %s", updated.Candidate.Content)
	}

	trailing := []byte("plugins = [\"user\",]\n")
	trailingObserved := observedFile("settings.toml", trailing)
	appended, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.toml", Observed: &trailingObserved}, Format: adapter.ConfigTOML,
		Desired: []adapter.ConfigEntry{entry},
	})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(appended.Candidate.Content, []byte(",,")) || !bytes.Contains(appended.Candidate.Content, []byte(`"user","managed-v2"`)) {
		t.Fatalf("TOML trailing-comma append = %s", appended.Candidate.Content)
	}
}

func TestTOMLConfigRejectsDottedKeyOnlyInsertionContainer(t *testing.T) {
	t.Parallel()
	content := []byte("hooks.user = true\n")
	observed := observedFile("settings.toml", content)
	_, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.toml", Observed: &observed}, Format: adapter.ConfigTOML,
		Desired: []adapter.ConfigEntry{testConfigEntry(adapter.ConfigTOML, []string{"hooks"}, adapter.ConfigField, "managed", `true`)},
	})
	if err == nil || !strings.Contains(err.Error(), CodeConfigConflict) || !strings.Contains(err.Error(), "exists only through dotted keys") {
		t.Fatalf("dotted-key-only insertion error = %v", err)
	}
}

func TestTOMLConfigRemovalKeepsUnownedCommentsAndFields(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigTOML, nil, adapter.ConfigField, "managed", `1`)
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	content := []byte("# keep\nuser = 2\nmanaged = 1\n")
	previous := configTarget("settings.toml", content, realize.OwnershipShared, initial.Managed)
	observed := observedFile("settings.toml", content)
	removed, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings.toml", Observed: &observed, Previous: &previous}, Format: adapter.ConfigTOML,
	})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(removed.Candidate.Content, []byte("managed =")) || !bytes.Contains(removed.Candidate.Content, []byte("# keep")) || !bytes.Contains(removed.Candidate.Content, []byte("user = 2")) {
		t.Fatalf("removed TOML = %s", removed.Candidate.Content)
	}
}

func compileMissingConfig(t *testing.T, format adapter.ConfigFormat, entries ...adapter.ConfigEntry) adapter.SharedCompilation {
	t.Helper()
	compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: "settings." + string(format)}, Format: format, Desired: entries,
	})
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

func testConfigEntry(_ adapter.ConfigFormat, container []string, kind adapter.ConfigEntryKind, key, raw string) adapter.ConfigEntry {
	owner := adapter.OwnerRef{Source: "github:owner/pkg", ArtifactID: "hook-" + strings.ReplaceAll(key, "_", "-"), SourcePath: "hooks/entry.sh", Kind: adapter.ArtifactHook}
	return adapter.ConfigEntry{
		Owner: owner, Container: append([]string(nil), container...), Kind: kind, Key: key,
		EncodedValue: []byte(raw), AdapterID: "test-adapter",
	}
}

func configTarget(path string, content []byte, ownership realize.Ownership, managed []adapter.ManagedResult) realize.Target {
	entries := make([]realize.Entry, 0, len(managed))
	for _, result := range managed {
		entries = append(entries, realize.Entry{
			Source: result.Owner.Source, ArtifactID: result.Owner.ArtifactID, SourcePath: result.Owner.SourcePath,
			ArtifactKind: result.Kind, Adapter: "test-adapter", AdapterVersion: "1.0.0", ManagedHash: result.ManagedHash,
		})
	}
	return realize.Target{Path: path, Mode: 0o644, Ownership: ownership, OutputHash: hashBytes(content), Entries: entries}
}

func assertConfigCompilationConflictsWithoutWrite(t *testing.T, path string, content []byte, previous realize.Target, compiled adapter.SharedCompilation) {
	t.Helper()
	root := t.TempDir()
	filename := filepath.Join(root, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, content, 0o644); err != nil {
		t.Fatal(err)
	}
	intent := realize.Intent{
		Action: compiled.Action, Path: path,
		ObservedHash: compiled.Proof.ObservedHash, ManagedIntact: compiled.Proof.ManagedIntact,
		PreservedContent: compiled.Proof.PreservedContent,
	}
	if compiled.Candidate != nil {
		intent.Content = compiled.Candidate.Content
		intent.Mode = uint32(compiled.Candidate.Mode.Perm())
		intent.Ownership = compiled.Candidate.Ownership
		intent.Entries = configTarget(path, compiled.Candidate.Content, compiled.Candidate.Ownership, compiled.Managed).Entries
	}
	finalized := false
	plan, err := realize.NewEngine().Run(root, realize.Ledger{
		SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{previous},
	}, []realize.Intent{intent}, realize.ModeApply, func(realize.Ledger) error {
		finalized = true
		return nil
	})
	var conflict *realize.ConflictError
	if err == nil || !errors.As(err, &conflict) || !plan.HasConflicts() || finalized {
		t.Fatalf("real compiler intent plan = %#v, finalized = %t, err = %v; want conflict", plan, finalized, err)
	}
	for _, operation := range plan.Operations {
		if operation.Kind == realize.OperationPromote {
			t.Fatalf("real compiler intent promoted without unmanaged content: %#v", plan)
		}
	}
	got, readErr := os.ReadFile(filename)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("conflicting real compiler intent changed tree: got %q, want %q", got, content)
	}
}

// A fresh clone or linked worktree has no ledger for a committed shared config,
// so each entry the run writes must be recognised by where it sits and what it
// holds.
func TestConfigAdoptsEntriesTheRunWritesWithoutLedger(t *testing.T) {
	t.Parallel()
	nativeHook := testConfigEntry(adapter.ConfigTOML, []string{"hooks", "SessionStart"}, adapter.ConfigElement, "owner-key", `{ hooks = [{ type = "command", command = "echo ready", timeout = 600 }] }`)
	nativeHook.Representation = adapter.ConfigEntryTOMLHookTables
	jsonHook := testConfigEntry(adapter.ConfigJSON, []string{"hooks", "Stop"}, adapter.ConfigElement, "owner-key", `{"command":"echo ready","args":[]}`)
	for _, test := range []struct {
		name    string
		format  adapter.ConfigFormat
		entry   adapter.ConfigEntry
		content string
	}{
		{
			name: "JSON array element", format: adapter.ConfigJSON, entry: jsonHook,
			content: `{"user":true,"hooks":{"Stop":[{"command":"mine"},{"command":"echo ready","args":[]}]}}`,
		},
		{
			name: "JSON array element another tool re-indented", format: adapter.ConfigJSON, entry: jsonHook,
			content: "{\n  \"user\": true,\n  \"hooks\": {\"Stop\": [{\n    \"command\": \"echo ready\",\n    \"args\": []\n  }]}\n}\n",
		},
		{
			name: "JSON field", format: adapter.ConfigJSON,
			entry:   testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "version", `1`),
			content: `{"user":true,"version":1}`,
		},
		{
			name: "TOML hook tables", format: adapter.ConfigTOML, entry: nativeHook,
			content: "# project\nmodel = \"gpt\"\n[[hooks.SessionStart]]\n[[hooks.SessionStart.hooks]]\ntype = \"command\"\ntimeout = 600\ncommand = \"echo ready\"\n",
		},
		{
			name: "TOML field", format: adapter.ConfigTOML,
			entry:   testConfigEntry(adapter.ConfigTOML, nil, adapter.ConfigField, "managed", `"value"`),
			content: "user = true\nmanaged = \"value\"\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			path := "settings." + string(test.format)
			observed := observedFile(path, []byte(test.content))
			compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
				Target: adapter.SharedTarget{Path: path, Observed: &observed}, Format: test.format,
				Desired: []adapter.ConfigEntry{test.entry},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := string(compiled.Candidate.Content); got != test.content {
				t.Fatalf("candidate = %q, want the committed bytes %q", got, test.content)
			}
			if len(compiled.Managed) != 1 || compiled.Managed[0].Owner != test.entry.Owner || compiled.Candidate.Ownership != realize.OwnershipShared {
				t.Fatalf("compilation = %#v, want one adopted entry in a shared target", compiled)
			}

			// The recorded ownership must bind the adopted entry on the next run.
			previous := configTarget(path, compiled.Candidate.Content, realize.OwnershipShared, compiled.Managed)
			again, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
				Target: adapter.SharedTarget{Path: path, Observed: &observed, Previous: &previous}, Format: test.format,
				Desired: []adapter.ConfigEntry{test.entry},
			})
			if err != nil || string(again.Candidate.Content) != test.content {
				t.Fatalf("second compilation = %#v, %v; want the same bytes", again, err)
			}
		})
	}

	t.Run("entry missing from an existing ledger", func(t *testing.T) {
		t.Parallel()
		owned := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "owned", `1`)
		added := testConfigEntry(adapter.ConfigJSON, []string{"hooks"}, adapter.ConfigElement, "added", `{"command":"echo ready"}`)
		initial := compileMissingConfig(t, adapter.ConfigJSON, owned)
		content := []byte(`{"owned":1,"user":true,"hooks":[{"command":"echo ready"}]}`)
		previous := configTarget("settings.json", content, realize.OwnershipShared, initial.Managed)
		observed := observedFile("settings.json", content)
		compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
			Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed, Previous: &previous},
			Format: adapter.ConfigJSON, Desired: []adapter.ConfigEntry{owned, added},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(compiled.Candidate.Content, content) || len(compiled.Managed) != 2 {
			t.Fatalf("compilation = %s with %d managed entries, want the same bytes and both entries owned", compiled.Candidate.Content, len(compiled.Managed))
		}
	})
}

func TestConfigAdoptionLeavesOtherValuesUnmanaged(t *testing.T) {
	t.Parallel()

	t.Run("array element with another value is kept beside the new one", func(t *testing.T) {
		t.Parallel()
		entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks"}, adapter.ConfigElement, "owner-key", `{"command":"echo ready"}`)
		content := []byte(`{"hooks":[{"command":"echo older"}]}`)
		observed := observedFile("settings.json", content)
		compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
			Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed}, Format: adapter.ConfigJSON,
			Desired: []adapter.ConfigEntry{entry},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(compiled.Candidate.Content), `{"hooks":[{"command":"echo older"},{"command":"echo ready"}]}`; got != want {
			t.Fatalf("candidate = %s, want %s", got, want)
		}
	})

	t.Run("ledger-owned duplicate elements conflict", func(t *testing.T) {
		t.Parallel()
		entry := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigElement, "owned", `{"id":"acr"}`)
		initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
		copied := []byte(`[{"id":"acr"},{"id":"acr"}]` + "\n")
		previous := configTarget("settings.json", copied, realize.OwnershipShared, initial.Managed)
		observed := observedFile("settings.json", copied)
		_, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
			Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed, Previous: &previous}, Format: adapter.ConfigJSON,
			Desired: []adapter.ConfigEntry{entry},
		})
		if err == nil || !strings.Contains(err.Error(), CodeDuplicateConfigEntry) {
			t.Fatalf("copied identical array elements error = %v, want %s", err, CodeDuplicateConfigEntry)
		}
	})

	t.Run("force cannot absorb an unowned field", func(t *testing.T) {
		t.Parallel()
		entry := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "user", `2`)
		observed := observedFile("settings.json", []byte(`{"user":1}`+"\n"))
		_, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
			Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed, Force: true}, Format: adapter.ConfigJSON,
			Desired: []adapter.ConfigEntry{entry},
		})
		if err == nil || !strings.Contains(err.Error(), "already exists without matching ownership") {
			t.Fatalf("force-absorb JSON error = %v", err)
		}
	})

	t.Run("field with another value conflicts", func(t *testing.T) {
		t.Parallel()
		entry := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "version", `1`)
		observed := observedFile("settings.json", []byte(`{"version":2}`))
		_, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
			Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed}, Format: adapter.ConfigJSON,
			Desired: []adapter.ConfigEntry{entry},
		})
		var conflict *ConflictError
		if !errors.As(err, &conflict) || conflict.Code != CodeConfigConflict {
			t.Fatalf("error = %v, want %s", err, CodeConfigConflict)
		}
	})

	t.Run("two copies of the written entry are ambiguous", func(t *testing.T) {
		t.Parallel()
		entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks"}, adapter.ConfigElement, "owner-key", `{"command":"echo ready"}`)
		observed := observedFile("settings.json", []byte(`{"hooks":[{"command":"echo ready"},{"command":"echo ready"}]}`))
		_, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
			Target: adapter.SharedTarget{Path: "settings.json", Observed: &observed}, Format: adapter.ConfigJSON,
			Desired: []adapter.ConfigEntry{entry},
		})
		var conflict *ConflictError
		if !errors.As(err, &conflict) || conflict.Code != CodeDuplicateConfigEntry {
			t.Fatalf("error = %v, want %s", err, CodeDuplicateConfigEntry)
		}
	})
}

// The preservation proof lists no fragment for an unowned empty TOML array, so
// whole-target adoption must not rest on the proof being empty.
func TestConfigWholeTargetAdoptionRequiresTheExactRender(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigTOML, []string{"hooks", "SessionStart"}, adapter.ConfigElement, "owner-key", `{ hooks = [{ type = "command", command = "echo ready", timeout = 600 }] }`)
	entry.Representation = adapter.ConfigEntryTOMLHookTables
	rendered := string(compileMissingConfig(t, adapter.ConfigTOML, entry).Candidate.Content)
	for _, test := range []struct {
		name, content string
		want          realize.Ownership
	}{
		{name: "only what ACR renders", content: rendered, want: realize.OwnershipGenerated},
		{name: "project empty array beside it", content: "notify = []\n" + rendered, want: realize.OwnershipShared},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			observed := observedFile("settings.toml", []byte(test.content))
			compiled, err := NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
				Target: adapter.SharedTarget{Path: "settings.toml", Observed: &observed}, Format: adapter.ConfigTOML,
				Desired: []adapter.ConfigEntry{entry},
			})
			if err != nil {
				t.Fatal(err)
			}
			if compiled.Candidate.Ownership != test.want || string(compiled.Candidate.Content) != test.content {
				t.Fatalf("ownership = %s, content = %q; want %s and unchanged bytes", compiled.Candidate.Ownership, compiled.Candidate.Content, test.want)
			}
		})
	}
}
