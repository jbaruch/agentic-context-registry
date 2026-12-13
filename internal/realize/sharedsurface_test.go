package realize

import (
	"strconv"
	"strings"
	"testing"
)

// sharedTarget is a coordinator-owned ledger target. Its adapter identity
// and version mirror adapter.SharedSkillsAdapter and
// adapter.SharedSkillsVersion, which this package cannot reference:
// internal/adapter imports internal/realize, so reading the constants here
// would close an import cycle. This package validates adapterVersion only
// for non-emptiness, so the literals are a readable stand-in, not an
// oracle; move them when the shared surface's own version moves.
func sharedTarget(path string) Target {
	return Target{
		Path: path, Owner: OwnerCoordinator, Mode: 0o644, Ownership: OwnershipGenerated,
		OutputHash: contentHash([]byte("managed\n")),
		Entries: []Entry{{
			Source: "vendor:example/pkg", ArtifactID: "review", ArtifactKind: ArtifactFile,
			SourcePath: "skills/review/SKILL.md", Adapter: "coordinator", AdapterVersion: "4",
			ManagedHash: contentHash([]byte("managed\n")),
		}},
	}
}

// TestSharedSurfacePathPredicate proves the adapter boundary keeps refusing
// every .agents path while the realization engine accepts exactly the
// coordinator-owned entries.
func TestSharedSurfacePathPredicate(t *testing.T) {
	t.Parallel()

	accepted := []string{".agents/skills/acr__example__pkg__review", ".agents/skills/acr__example__pkg__review/SKILL.md"}
	for _, path := range accepted {
		if err := ValidateSharedSurfacePath(path); err != nil {
			t.Fatalf("ValidateSharedSurfacePath(%q) = %v, want acceptance", path, err)
		}
		if err := ValidateRealizationPath(path); err != nil {
			t.Fatalf("ValidateRealizationPath(%q) = %v, want acceptance", path, err)
		}
		if err := ValidateTargetPath(path); err == nil {
			t.Fatalf("ValidateTargetPath(%q) accepted a shared-surface path; the adapter boundary must keep refusing it", path)
		}
	}
	refused := []string{
		".agents/registry.lock", ".agents/vendor/example/pkg/SKILL.md", ".agents/.acr-transactions/x",
		".agents/skills", ".agents/skills/tessl__review", ".agents/skills/acr__", "agents.yaml", ".git/config",
	}
	for _, path := range refused {
		if err := ValidateRealizationPath(path); err == nil {
			t.Fatalf("ValidateRealizationPath(%q) accepted a reserved path", path)
		}
	}
	for _, ancestor := range []string{".agents", ".agents/skills"} {
		if err := ValidateRealizationDirectoryPath(ancestor); err != nil {
			t.Fatalf("ValidateRealizationDirectoryPath(%q) = %v, want acceptance of a created ancestor", ancestor, err)
		}
	}
}

// TestLedgerVersionIsGraded is D32 and D33: version 1 loads unchanged and is
// rewritten as 1, a coordinator target requires version 2, and an unknown
// version is refused loudly rather than partially read.
func TestLedgerVersionIsGraded(t *testing.T) {
	t.Parallel()

	plain := testLedger(testTarget("docs/guide.md", "managed\n", OwnershipGenerated))
	plain.SchemaVersion = BaselineLedgerSchemaVersion
	encoded, err := EncodeLedger(plain)
	if err != nil {
		t.Fatal(err)
	}
	if encoded["schemaVersion"] != BaselineLedgerSchemaVersion {
		t.Fatalf("encoded schemaVersion = %v, want %d", encoded["schemaVersion"], BaselineLedgerSchemaVersion)
	}
	decoded, err := DecodeLedger(encoded)
	if err != nil || decoded.SchemaVersion != BaselineLedgerSchemaVersion {
		t.Fatalf("DecodeLedger() = %#v, %v", decoded, err)
	}

	shared := Ledger{SchemaVersion: SharedSurfaceLedgerSchemaVersion, Targets: []Target{sharedTarget(".agents/skills/acr__example__pkg__review/SKILL.md")}}
	oldShared := Ledger{SchemaVersion: BaselineLedgerSchemaVersion, Targets: shared.Targets}
	misplaced, unowned := shared.Targets[0], shared.Targets[0]
	misplaced.Path = "docs/guide.md"
	unowned.Owner = ""
	future := plain
	future.SchemaVersion = CurrentLedgerSchemaVersion + 1
	npm := testLedger(testTarget(".codex/skills/demo/SKILL.md", "notes", OwnershipGenerated))
	npm.SchemaVersion = NPMLedgerSchemaVersion
	npm.Targets[0].Entries[0].Source = "npm:acme/" + strings.Repeat("a", 208)
	tooLong := testLedger(testTarget(".codex/skills/demo/SKILL.md", "notes", OwnershipGenerated))
	tooLong.SchemaVersion = NPMLedgerSchemaVersion
	tooLong.Targets[0].Entries[0].Source = npm.Targets[0].Entries[0].Source + "a"
	for _, fixture := range []struct {
		name   string
		ledger Ledger
		want   string
	}{
		{"v1 shared target", oldShared, "schemaVersion 2"},
		{"v2 shared target", shared, ""},
		{"shared owner outside surface", Ledger{SchemaVersion: shared.SchemaVersion, Targets: []Target{misplaced}}, "outside"},
		{"surface without owner", Ledger{SchemaVersion: shared.SchemaVersion, Targets: []Target{unowned}}, "records no owner"},
		{"future version", future, "unsupported realization schemaVersion " + strconv.Itoa(future.SchemaVersion)},
		{"maximum npm name", npm, ""},
		{"oversized npm name", tooLong, "source"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			if fixture.want != "" {
				if err := ValidateLedger(fixture.ledger); err == nil || !strings.Contains(err.Error(), fixture.want) {
					t.Fatalf("ValidateLedger() = %v, want %q", err, fixture.want)
				}
				return
			}
			encoded, err := EncodeLedger(fixture.ledger)
			if err != nil || encoded["schemaVersion"] != fixture.ledger.SchemaVersion {
				t.Fatalf("EncodeLedger() = %#v, %v", encoded, err)
			}
		})
	}
}
