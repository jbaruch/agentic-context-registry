package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestCompileGeneratedFileCreatesFromMissingTarget(t *testing.T) {
	t.Parallel()

	project := mapSnapshot{}
	sources := []adapterRender{{
		Descriptor: testDescriptor("fixture", "1.0.0"),
		Outputs: []Output{{
			Target: "generated/rule.md", Kind: OutputGeneratedFile, Mode: 0o644,
			File: &GeneratedFile{Owner: OwnerRef{Source: "github:owner/pkg", ArtifactID: "rule-a", SourcePath: "rules/a.md", Kind: ArtifactRule}, Content: []byte("managed\n")},
		}},
	}}
	intents, err := compileOutputs(context.Background(), project, realize.Ledger{}, nil, sources)
	if err != nil || len(intents) != 1 {
		t.Fatalf("compileOutputs() = %#v, %v", intents, err)
	}
	intent := intents[0]
	if intent.Ownership != realize.OwnershipGenerated || string(intent.Content) != "managed\n" || intent.ObservedHash != "" || intent.ManagedIntact || len(intent.PreservedContent) != 0 {
		t.Fatalf("compiled intent = %#v, want plain generated-only create with no merge-binding fields", intent)
	}
	if len(intent.Entries) != 1 || intent.Entries[0].Adapter != "fixture" || intent.Entries[0].AdapterVersion != "1.0.0" || intent.Entries[0].ArtifactKind != realize.ArtifactFile {
		t.Fatalf("compiled entries = %#v", intent.Entries)
	}
}

func TestCompileGeneratedFileRejectsUnmanagedExistingTarget(t *testing.T) {
	t.Parallel()

	project := mapSnapshot{"rules.md": []byte("hand-authored\n")}
	sources := []adapterRender{{
		Descriptor: testDescriptor("fixture", "1.0.0"),
		Outputs: []Output{{
			Target: "rules.md", Kind: OutputGeneratedFile, Mode: 0o644,
			File: &GeneratedFile{Owner: OwnerRef{Source: "github:owner/pkg", ArtifactID: "rule-a", SourcePath: "rules/a.md", Kind: ArtifactRule}, Content: []byte("managed\n")},
		}},
	}}
	// The planner compares every unowned whole file before writing any of them.
	intents, err := compileOutputs(context.Background(), project, realize.Ledger{}, nil, sources)
	if err != nil || len(intents) != 1 || intents[0].RecoverGenerated || intents[0].ObservedHash == "" {
		t.Fatalf("unowned target received overwrite authority: %#v, %v", intents, err)
	}
	var malformed *MalformedOutputError

	shared := realize.Ledger{Targets: []realize.Target{{Path: "rules.md", Ownership: realize.OwnershipShared}}}
	intents, err = compileOutputs(context.Background(), project, shared, nil, sources)
	if !errors.As(err, &malformed) || malformed.Target != "rules.md" || len(intents) != 0 {
		t.Fatalf("compileOutputs() = %#v, %v, want *MalformedOutputError for shared target and no intents", intents, err)
	}
}

func TestCompileRejectsMalformedTaggedUnion(t *testing.T) {
	t.Parallel()

	sources := []adapterRender{{
		Descriptor: testDescriptor("fixture", "1.0.0"),
		Outputs: []Output{{
			Target: "x.md", Kind: OutputGeneratedFile,
			File:   &GeneratedFile{Content: []byte("a")},
			Config: &ConfigMerge{Format: ConfigJSON},
		}},
	}}
	_, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, nil, sources)
	var malformed *MalformedOutputError
	if !errors.As(err, &malformed) {
		t.Fatalf("compileOutputs() error = %v, want *MalformedOutputError for a multi-payload output", err)
	}
}

func TestCompileRejectsMismatchedKindsForSameTarget(t *testing.T) {
	t.Parallel()

	sources := []adapterRender{{
		Descriptor: testDescriptor("fixture", "1.0.0"),
		Outputs: []Output{
			{Target: "shared.md", Kind: OutputGeneratedFile, File: &GeneratedFile{Content: []byte("a")}},
			{Target: "shared.md", Kind: OutputMarkdownInclude, Markdown: []MarkdownInsertion{{BlockID: "a", Body: []byte("b")}}},
		},
	}}
	_, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, testCompiler(), sources)
	var malformed *MalformedOutputError
	if !errors.As(err, &malformed) {
		t.Fatalf("compileOutputs() error = %v, want *MalformedOutputError for mismatched kinds", err)
	}
}

func TestCompileRejectsDuplicateGeneratedFileTarget(t *testing.T) {
	t.Parallel()

	sources := []adapterRender{{
		Descriptor: testDescriptor("fixture", "1.0.0"),
		Outputs: []Output{
			{Target: "same.md", Kind: OutputGeneratedFile, File: &GeneratedFile{Content: []byte("a")}},
			{Target: "same.md", Kind: OutputGeneratedFile, File: &GeneratedFile{Content: []byte("b")}},
		},
	}}
	_, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, nil, sources)
	var malformed *MalformedOutputError
	if !errors.As(err, &malformed) {
		t.Fatalf("compileOutputs() error = %v, want *MalformedOutputError for a duplicate generated-file target", err)
	}
}

func TestCompileMarkdownFailsClosedWithoutCompiler(t *testing.T) {
	t.Parallel()

	sources := []adapterRender{{
		Descriptor: testDescriptor("fixture", "1.0.0"),
		Outputs:    []Output{{Target: "AGENTS.md", Kind: OutputMarkdownInclude, Markdown: []MarkdownInsertion{{BlockID: "a", Body: []byte("b")}}}},
	}}
	_, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, nil, sources)
	if err == nil || !strings.Contains(err.Error(), "none is registered") {
		t.Fatalf("compileOutputs() error = %v, want fail-closed rejection", err)
	}
}

func TestCompileConfigFailsClosedWithoutCompiler(t *testing.T) {
	t.Parallel()

	sources := []adapterRender{{
		Descriptor: testDescriptor("fixture", "1.0.0"),
		Outputs: []Output{{
			Target: "hooks.json", Kind: OutputConfigMerge,
			Config: &ConfigMerge{Format: ConfigJSON, Entries: []ConfigEntry{{Container: []string{"hooks"}, Kind: ConfigField, Key: "a", EncodedValue: jsonValue("x")}}},
		}},
	}}
	_, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, nil, sources)
	if err == nil || !strings.Contains(err.Error(), "none is registered") {
		t.Fatalf("compileOutputs() error = %v, want fail-closed rejection", err)
	}
}

func TestCompileMarkdownWithCompilerMergesIntoExistingSharedTargetAndPreserves(t *testing.T) {
	t.Parallel()

	observed := "# team notes\nuser wrote this\n"
	project := mapSnapshot{"AGENTS.md": []byte(observed)}
	owner := OwnerRef{Source: "github:owner/pkg", ArtifactID: "rule-a", SourcePath: "rules/a.md", Kind: ArtifactRule}
	sources := []adapterRender{{
		Descriptor: testDescriptor("fixture", "1.0.0"),
		Outputs:    []Output{{Target: "AGENTS.md", Kind: OutputMarkdownInclude, Mode: 0o644, Markdown: []MarkdownInsertion{{Owner: owner, BlockID: "block-a", Body: []byte("managed\n")}}}},
	}}
	intents, err := compileOutputs(context.Background(), project, realize.Ledger{}, testCompiler(), sources)
	if err != nil || len(intents) != 1 {
		t.Fatalf("compileOutputs() = %#v, %v", intents, err)
	}
	intent := intents[0]
	if intent.Ownership != realize.OwnershipShared || intent.ObservedHash != hashContent([]byte(observed)) || !intent.ManagedIntact || len(intent.PreservedContent) != 1 {
		t.Fatalf("compiled intent = %#v, want a shared merge bound to the observed file with preserved content", intent)
	}
	if !strings.Contains(string(intent.Content), observed) || !strings.Contains(string(intent.Content), "block-a") {
		t.Fatalf("compiled content = %q, want both preserved and managed bytes", intent.Content)
	}

	// AC1 (interface level): a genuinely preservation-bound merge must still
	// be accepted by the engine, proving the new engine-side guard rejects
	// only whole-file replacement, never a correct compiled merge.
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(observed), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := realize.NewPlanner().Plan(root, realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}, []realize.Intent{intent})
	if err != nil || plan.HasConflicts() {
		t.Fatalf("Plan() = %#v, %v, want a conflict-free promotion", plan, err)
	}
}

func TestCompileOutputsSortedByTarget(t *testing.T) {
	t.Parallel()

	sources := []adapterRender{{
		Descriptor: testDescriptor("fixture", "1.0.0"),
		Outputs: []Output{
			{Target: "z.md", Kind: OutputGeneratedFile, File: &GeneratedFile{Content: []byte("z")}},
			{Target: "a.md", Kind: OutputGeneratedFile, File: &GeneratedFile{Content: []byte("a")}},
		},
	}}
	intents, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, nil, sources)
	if err != nil || len(intents) != 2 || intents[0].Path != "a.md" || intents[1].Path != "z.md" {
		t.Fatalf("compileOutputs() = %#v, %v", intents, err)
	}
}

// The following tests cover the SharedCompiler request/response seam
// (SharedTarget carrying Observed/Previous, and SharedCompilation carrying
// Action/Candidate/Managed/Proof): partial removal, final removal, a
// tampered old entry, and a JSON array element located by managedHash
// rather than by array position.

func TestCompileMarkdownDetectsTamperedOldEntry(t *testing.T) {
	t.Parallel()

	owner := OwnerRef{Source: "github:owner/a", ArtifactID: "rule-a", SourcePath: "rules/a.md", Kind: ArtifactRule}
	// The ledger recorded "original body" as the managed block's hash, but
	// the file on disk now carries different bytes inside that same block:
	// someone hand-edited managed content.
	observed := "<!-- ACR:BEGIN block-a -->\nhand-edited body\n<!-- ACR:END block-a -->\n"
	previous := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{{
		Path: "AGENTS.md", Mode: 0o644, Ownership: realize.OwnershipShared, OutputHash: hashContent([]byte(observed)),
		Entries: []realize.Entry{{Source: owner.Source, ArtifactID: owner.ArtifactID, ArtifactKind: realize.ArtifactManagedBlock, SourcePath: owner.SourcePath, Adapter: "adapter-a", AdapterVersion: "1.0.0", ManagedHash: hashContent([]byte("original body\n"))}},
	}}}
	sources := []adapterRender{{
		Descriptor: testDescriptor("adapter-a", "1.0.0"),
		Outputs:    []Output{{Target: "AGENTS.md", Kind: OutputMarkdownInclude, Mode: 0o644, Markdown: []MarkdownInsertion{{Owner: owner, BlockID: "block-a", Body: []byte("from A v2\n")}}}},
	}}
	project := mapSnapshot{"AGENTS.md": []byte(observed)}

	intents, err := compileOutputs(context.Background(), project, previous, testCompiler(), sources)
	if err != nil || len(intents) != 1 {
		t.Fatalf("compileOutputs() = %#v, %v", intents, err)
	}
	if intents[0].ManagedIntact {
		t.Fatalf("intent = %#v, want ManagedIntact=false for a tampered old entry", intents[0])
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(observed), 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := realize.NewPlanner().Plan(root, previous, intents)
	if err != nil {
		t.Fatal(err)
	}
	assertConflictContains(t, plan, "not bound to intact managed content")
	written, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil || string(written) != observed {
		t.Fatalf("tampered file changed = %q, %v", written, err)
	}
}

func assertConflictContains(t *testing.T, plan realize.Plan, want string) {
	t.Helper()
	if !plan.HasConflicts() {
		t.Fatalf("plan has no conflict: %#v", plan)
	}
	for _, operation := range plan.Operations {
		if operation.Kind == realize.OperationConflict && strings.Contains(operation.Reason, want) {
			return
		}
	}
	t.Fatalf("conflicts = %#v, want reason containing %q", plan.Operations, want)
}

// F4 (reviewer): the old sort/duplicate key omitted a separator between the
// joined container and Key and omitted Kind entirely, so structurally
// distinct tuples like (["ab"], "c") and (["a"], "bc") compared equal.
// canonicalEntryKey's length-prefixed encoding must not collide.

func TestCanonicalEntryKeyPermutationsProduceATotalOrder(t *testing.T) {
	t.Parallel()

	type tuple struct {
		container []string
		kind      ConfigEntryKind
		key       string
	}
	tuples := []tuple{
		{[]string{"ab"}, ConfigField, "c"},
		{[]string{"a"}, ConfigField, "bc"},
		{[]string{"hooks"}, ConfigField, "mine"},
		{[]string{"hooks"}, ConfigElement, "mine"},
		{[]string{"a", "b"}, ConfigField, "c"},
		{[]string{"a"}, ConfigField, "b\x00c"},
	}
	keys := make(map[string]int, len(tuples))
	for index, candidate := range tuples {
		key := CanonicalEntryKey(candidate.container, candidate.kind, candidate.key)
		if previous, collided := keys[key]; collided {
			t.Fatalf("canonicalEntryKey collision between tuple %d and %d: %q", previous, index, key)
		}
		keys[key] = index
	}
}

// Tester advisory: compileOutputs rejects reserved, parent-traversal, and
// absolute targets itself, as defense in depth alongside the engine's own
// authoritative rejection (realize.Planner.ValidateTargetPath).
func TestCompileOutputsRejectsUnsafeTargetsBeforeTheEngine(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"reserved agents.yaml":  "agents.yaml",
		"reserved .agents":      ".agents",
		"reserved .agents/lock": ".agents/registry.lock",
		"reserved .git":         ".git",
		"reserved .git/config":  ".git/config",
		"parent traversal":      "../outside.md",
		"absolute path":         "/etc/passwd",
	}
	for name, target := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sources := []adapterRender{{
				Descriptor: testDescriptor("hostile", "1.0.0"),
				Outputs:    []Output{generatedOutput(target, "escaped\n")},
			}}
			_, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, nil, sources)
			var malformed *MalformedOutputError
			if !errors.As(err, &malformed) {
				t.Fatalf("compileOutputs(context.Background(),%q) error = %v, want *MalformedOutputError", target, err)
			}
		})
	}
}

// F1b (reviewer): a previously shared config target with no current
// contributor used to have its format guessed from the file extension,
// which fails for a valid extensionless or nonstandard-named target. The
// format must instead come from a trusted, caller-supplied
// TargetOptions.ConfigFormat, or compileOutputs must fail closed.

func TestCompileConfigFinalRemovalOfExtensionlessTargetUsesTrustedFormat(t *testing.T) {
	t.Parallel()

	owner := OwnerRef{Source: "github:owner/a", ArtifactID: "hook-a", SourcePath: "hooks/a.sh", Kind: ArtifactHook}
	value := map[string]any{"event": "SessionStart", "id": "mine"}
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	// Match the test compiler's own json.MarshalIndent + trailing-newline
	// serialization exactly, so its "preserve the whole observed blob"
	// removal proof is a genuine byte-for-byte round trip, the same way a
	// real preservation-aware compiler would leave untouched bytes in place.
	rendered, err := json.MarshalIndent(map[string]any{"hooks": map[string]any{"mine": value}}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	observedContent := append(rendered, '\n')
	const target = "hooks-config" // deliberately no .json/.toml extension
	previous := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{{
		Path: target, Mode: 0o644, Ownership: realize.OwnershipShared, OutputHash: hashContent(observedContent),
		Entries: []realize.Entry{{Source: owner.Source, ArtifactID: owner.ArtifactID, ArtifactKind: realize.ArtifactStructuredEntry, SourcePath: owner.SourcePath, Adapter: "adapter-a", AdapterVersion: "1.0.0", ManagedHash: hashContent(encoded)}},
	}}}

	// No current output at all for the target: pure revisit, final removal.
	options := map[string]TargetOptions{target: {ConfigFormat: ConfigJSON}}
	intents, err := compileOutputs(context.Background(), mapSnapshot{target: observedContent}, previous, testCompiler(), nil, options)
	if err != nil || len(intents) != 1 {
		t.Fatalf("compileOutputs() = %#v, %v, want a trusted-format final removal", intents, err)
	}
	if intents[0].Action != realize.ActionRemove || len(intents[0].Entries) != 0 {
		t.Fatalf("intent = %#v, want a final removal with no remaining entries", intents[0])
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, target), observedContent, 0o644); err != nil {
		t.Fatal(err)
	}
	var applied realize.Ledger
	plan, err := realize.NewEngine().Run(root, previous, intents, realize.ModeApply, func(ledger realize.Ledger) error {
		applied = ledger
		return nil
	})
	if err != nil || !plan.HasChanges() {
		t.Fatalf("Run(apply) = %#v, %v", plan, err)
	}
	if len(applied.Targets) != 0 {
		t.Fatalf("applied ledger = %#v, want the target dropped", applied)
	}
}

func TestCompileConfigRevisitWithoutTrustedFormatFailsClosed(t *testing.T) {
	t.Parallel()

	owner := OwnerRef{Source: "github:owner/a", ArtifactID: "hook-a", SourcePath: "hooks/a.sh", Kind: ArtifactHook}
	encoded := jsonValue(map[string]any{"event": "SessionStart"})
	const target = "hooks-config"
	previous := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{{
		Path: target, Mode: 0o644, Ownership: realize.OwnershipShared, OutputHash: hashContent([]byte("{}")),
		Entries: []realize.Entry{{Source: owner.Source, ArtifactID: owner.ArtifactID, ArtifactKind: realize.ArtifactStructuredEntry, SourcePath: owner.SourcePath, Adapter: "adapter-a", AdapterVersion: "1.0.0", ManagedHash: hashContent(encoded)}},
	}}}

	// No current output and no TargetOptions.ConfigFormat: compileOutputs
	// must refuse to guess from the extensionless path rather than silently
	// picking JSON or TOML.
	_, err := compileOutputs(context.Background(), mapSnapshot{target: []byte("{}")}, previous, testCompiler(), nil)
	var malformed *MalformedOutputError
	if !errors.As(err, &malformed) {
		t.Fatalf("compileOutputs() error = %v, want *MalformedOutputError for a missing trusted format", err)
	}
}

func TestCompileConfigRejectsMismatchedTrustedFormat(t *testing.T) {
	t.Parallel()

	owner := OwnerRef{Source: "github:owner/a", ArtifactID: "hook-a", SourcePath: "hooks/a.sh", Kind: ArtifactHook}
	sources := []adapterRender{{
		Descriptor: testDescriptor("adapter-a", "1.0.0"),
		Outputs: []Output{{
			Target: "hooks.json", Kind: OutputConfigMerge, Mode: 0o644,
			Config: &ConfigMerge{Format: ConfigJSON, Entries: []ConfigEntry{{Owner: owner, Container: []string{"hooks"}, Kind: ConfigField, Key: "a", EncodedValue: jsonValue("v")}}},
		}},
	}}
	// The caller's trusted format disagrees with what this run actually
	// renders; that is a real inconsistency, not something to silently
	// paper over.
	options := map[string]TargetOptions{"hooks.json": {ConfigFormat: ConfigTOML}}
	_, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, testCompiler(), sources, options)
	var malformed *MalformedOutputError
	if !errors.As(err, &malformed) {
		t.Fatalf("compileOutputs() error = %v, want *MalformedOutputError for mismatched trusted format", err)
	}
}

// NEW-1 (reviewer): descriptors were indexed only by Source+ArtifactID, and
// ManagedResult carried no block/config identity, so two adapters
// legitimately contributing the SAME package artifact to the SAME target
// under distinct block IDs would have the second descriptor silently
// overwrite the first, and both resulting ledger entries would be stamped
// with one adapter.
func TestCompileMarkdownKeepsDistinctProvenanceForIdenticalOwnerFromTwoAdapters(t *testing.T) {
	t.Parallel()

	sharedOwner := OwnerRef{Source: "github:owner/shared-pkg", ArtifactID: "shared-artifact", SourcePath: "shared/path.md", Kind: ArtifactRule}
	sources := []adapterRender{
		{
			Descriptor: testDescriptor("adapter-a", "1.0.0"),
			Outputs:    []Output{{Target: "AGENTS.md", Kind: OutputMarkdownInclude, Mode: 0o644, Markdown: []MarkdownInsertion{{Owner: sharedOwner, BlockID: "block-from-a", Body: []byte("from A\n")}}}},
		},
		{
			Descriptor: testDescriptor("adapter-b", "1.0.0"),
			Outputs:    []Output{{Target: "AGENTS.md", Kind: OutputMarkdownInclude, Mode: 0o644, Markdown: []MarkdownInsertion{{Owner: sharedOwner, BlockID: "block-from-b", Body: []byte("from B\n")}}}},
		},
	}

	intents, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, testCompiler(), sources)
	if err != nil || len(intents) != 1 || len(intents[0].Entries) != 2 {
		t.Fatalf("compileOutputs() = %#v, %v, want one intent with two distinct entries", intents, err)
	}

	byHash := make(map[string]realize.Entry, 2)
	for _, entry := range intents[0].Entries {
		if entry.Source != sharedOwner.Source || entry.ArtifactID != sharedOwner.ArtifactID {
			t.Fatalf("entry = %#v, want the shared owner on both entries", entry)
		}
		byHash[entry.ManagedHash] = entry
	}
	fromA, ok := byHash[hashContent([]byte("from A\n"))]
	if !ok || fromA.Adapter != "adapter-a" {
		t.Fatalf("entry for A's block = %#v, want Adapter=\"adapter-a\"", fromA)
	}
	fromB, ok := byHash[hashContent([]byte("from B\n"))]
	if !ok || fromB.Adapter != "adapter-b" {
		t.Fatalf("entry for B's block = %#v, want Adapter=\"adapter-b\"", fromB)
	}
}

func TestCompileConfigKeepsDistinctProvenanceForIdenticalOwnerFromTwoAdapters(t *testing.T) {
	t.Parallel()

	sharedOwner := OwnerRef{Source: "github:owner/shared-pkg", ArtifactID: "shared-artifact", SourcePath: "shared/path.md", Kind: ArtifactHook}
	sources := []adapterRender{
		{
			Descriptor: testDescriptor("adapter-a", "1.0.0"),
			Outputs: []Output{{
				Target: "hooks.json", Kind: OutputConfigMerge, Mode: 0o644,
				Config: &ConfigMerge{Format: ConfigJSON, Entries: []ConfigEntry{{Owner: sharedOwner, Container: []string{"hooks"}, Kind: ConfigField, Key: "from-a", EncodedValue: jsonValue("a")}}},
			}},
		},
		{
			Descriptor: testDescriptor("adapter-b", "1.0.0"),
			Outputs: []Output{{
				Target: "hooks.json", Kind: OutputConfigMerge, Mode: 0o644,
				Config: &ConfigMerge{Format: ConfigJSON, Entries: []ConfigEntry{{Owner: sharedOwner, Container: []string{"hooks"}, Kind: ConfigField, Key: "from-b", EncodedValue: jsonValue("b")}}},
			}},
		},
	}

	intents, err := compileOutputs(context.Background(), mapSnapshot{}, realize.Ledger{}, testCompiler(), sources)
	if err != nil || len(intents) != 1 || len(intents[0].Entries) != 2 {
		t.Fatalf("compileOutputs() = %#v, %v, want one intent with two distinct entries", intents, err)
	}
	byHash := make(map[string]realize.Entry, 2)
	for _, entry := range intents[0].Entries {
		byHash[entry.ManagedHash] = entry
	}
	fromA, ok := byHash[hashContent(jsonValue("a"))]
	if !ok || fromA.Adapter != "adapter-a" {
		t.Fatalf("entry for A's key = %#v, want Adapter=\"adapter-a\"", fromA)
	}
	fromB, ok := byHash[hashContent(jsonValue("b"))]
	if !ok || fromB.Adapter != "adapter-b" {
		t.Fatalf("entry for B's key = %#v, want Adapter=\"adapter-b\"", fromB)
	}
}
