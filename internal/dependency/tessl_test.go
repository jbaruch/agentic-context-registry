package dependency

import (
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestTesslExactStateAndSchema(t *testing.T) {
	t.Parallel()
	projectSchema := compileDependencySchema(t, "agents.schema.json")
	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	for _, version := range []struct {
		value string
		valid bool
	}{
		{"1.2.3", true}, {"1.2.3-beta.1+test.3", true}, {"1.2.3-0", true},
		{"latest", false}, {"1.2", false}, {"1.2.03", false}, {"1.2.3-01", false}, {"1.2.3+bad/segment", false},
	} {
		t.Run(version.value, func(t *testing.T) {
			project := Project{SchemaVersion: TesslProjectSchemaVersion, Dependencies: []Declaration{
				{Source: "tessl:acme/demo", Requested: version.value},
			}}
			lock := Lockfile{SchemaVersion: TesslLockSchemaVersion, Dependencies: []LockedDependency{
				{Source: "tessl:acme/demo", Requested: version.value, Kind: ResolutionVersion,
					PackageVersion: version.value, ContentHash: "sha256:" + strings.Repeat("a", 64)},
			}}
			for label, err := range map[string]error{
				"project schema": validateDependencySchema(t, projectSchema, project),
				"lock schema":    validateDependencySchema(t, lockSchema, lock),
				"runtime state":  validateState(project, lock),
			} {
				if (err == nil) != version.valid {
					t.Errorf("%s validity for %q, error = %v, want valid %t", label, version.value, err, version.valid)
				}
			}
		})
	}
}

func TestTesslRetainedOwnershipGradesLock(t *testing.T) {
	t.Parallel()
	sum := "sha256:" + strings.Repeat("a", 64)
	ledger := realize.Ledger{SchemaVersion: realize.TesslLedgerSchemaVersion, Targets: []realize.Target{{
		Path: ".codex/skills/acr____tessl__acme__demo__sample/SKILL.md", Ownership: realize.OwnershipGenerated,
		Mode: 0o644, OutputHash: sum, Entries: []realize.Entry{{
			Source: "tessl:acme/demo", ArtifactID: "sample", SourcePath: "skills/sample/SKILL.md",
			Adapter: "codex", AdapterVersion: "1.0.0", ArtifactKind: realize.ArtifactFile, ManagedHash: sum,
		}},
	}}}
	encoded, err := realize.EncodeLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	project := Project{SchemaVersion: BaselineSchemaVersion}
	lock := Lockfile{SchemaVersion: TesslLockSchemaVersion, Realization: encoded}
	if err := validateState(project, lock); err != nil {
		t.Fatal(err)
	}
	if err := validateDependencySchema(t, lockSchema, lock); err != nil {
		t.Fatal(err)
	}
	lock.SchemaVersion--
	if err := validateState(project, lock); err == nil {
		t.Fatal("runtime accepted under-stamped Tessl ownership without a lock row")
	}
	if err := validateDependencySchema(t, lockSchema, lock); err == nil {
		t.Fatal("schema accepted under-stamped Tessl ownership without a lock row")
	}
}
