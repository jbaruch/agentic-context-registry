package dependency

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"go.yaml.in/yaml/v4"
)

func TestNPMVersionStateAndSchemas(t *testing.T) {
	t.Parallel()
	projectSchema := compileDependencySchema(t, "agents.schema.json")
	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	for _, test := range []struct {
		name       string
		change     func(*Declaration, *LockedDependency)
		badProject bool
		badLock    bool
		badState   bool
	}{
		{name: "exact version"},
		{name: "latest", change: func(d *Declaration, l *LockedDependency) { d.Requested, l.Requested = "latest", "latest" }},
		{name: "rollback hold", change: func(d *Declaration, l *LockedDependency) {
			d.Requested, l.Requested = "latest", "latest"
			d.Hold = &Hold{Pin: "1.2.3", Rejected: "2.0.0"}
			l.Hold = &LockHold{RejectedTag: "2.0.0"}
		}},
		{name: "unsupported request", badProject: true, badLock: true, badState: true, change: func(d *Declaration, l *LockedDependency) {
			d.Requested, l.Requested = "^1.2.3", "^1.2.3"
		}},
		{name: "unsupported artifact selection", badProject: true, badState: true, change: func(d *Declaration, _ *LockedDependency) {
			d.Extra = map[string]any{"artifacts": []string{"one"}}
		}},
		{name: "unrecognized scheme", badProject: true, badLock: true, badState: true, change: func(d *Declaration, l *LockedDependency) {
			d.Source, l.Source = "unknown:scope/package", "unknown:scope/package"
		}},
		{name: "ambiguous native components", badProject: true, badLock: true, badState: true, change: func(d *Declaration, l *LockedDependency) {
			d.Source, l.Source = "npm:scope__other/package", "npm:scope__other/package"
		}},
		{name: "name exceeds npm length limit", badProject: true, badLock: true, badState: true, change: func(d *Declaration, l *LockedDependency) {
			d.Source = "npm:acme/" + strings.Repeat("a", 209)
			l.Source = d.Source
		}},
		{name: "noncanonical locked version", badLock: true, badState: true, change: func(_ *Declaration, l *LockedDependency) {
			l.PackageVersion = "01.2.3"
		}},
		{name: "request and lock disagree", badState: true, change: func(_ *Declaration, l *LockedDependency) {
			l.PackageVersion = "1.2.4"
		}},
		{name: "fake GitHub identity", badLock: true, badState: true, change: func(_ *Declaration, l *LockedDependency) {
			l.Commit = strings.Repeat("a", 40)
			l.Tag, l.ReleaseID = "1.2.3", 1
		}},
		{name: "fake GitHub barrier", badLock: true, badState: true, change: func(d *Declaration, l *LockedDependency) {
			d.Requested, l.Requested = "latest", "latest"
			d.Hold = &Hold{Pin: "1.2.3", Rejected: "2.0.0"}
			l.Hold = &LockHold{RejectedTag: "2.0.0", RejectedReleaseID: 2}
		}},
		{name: "barrier cannot precede pin", badState: true, change: func(d *Declaration, l *LockedDependency) {
			d.Requested, l.Requested = "latest", "latest"
			d.Hold = &Hold{Pin: "1.2.3", Rejected: "1.2.2"}
			l.Hold = &LockHold{RejectedTag: "1.2.2"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			declaration := Declaration{Source: "npm:acme-tools/demo.core", Requested: "1.2.3"}
			locked := LockedDependency{Source: declaration.Source, Requested: declaration.Requested, Kind: ResolutionVersion,
				PackageVersion: "1.2.3", ContentHash: "sha256:" + strings.Repeat("a", 64)}
			if test.change != nil {
				test.change(&declaration, &locked)
			}
			state := State{
				Project: Project{SchemaVersion: NPMProjectSchemaVersion, Dependencies: []Declaration{declaration}},
				Lock:    Lockfile{SchemaVersion: NPMLockSchemaVersion, Dependencies: []LockedDependency{locked}},
			}
			projectSchemaInput := map[string]any{"schemaVersion": NPMProjectSchemaVersion, "dependencies": []any{declaration}}
			if declaration.Extra != nil {
				projectSchemaInput["dependencies"] = []any{map[string]any{"source": declaration.Source, "requested": declaration.Requested, "artifacts": declaration.Extra["artifacts"]}}
			}
			if err := validateDependencySchema(t, projectSchema, projectSchemaInput); (err != nil) != test.badProject {
				t.Errorf("project schema result: %v", err)
			}
			if err := validateDependencySchema(t, lockSchema, state.Lock); (err != nil) != test.badLock {
				t.Errorf("lock schema result: %v", err)
			}
			if _, _, err := MarshalState(state); (err != nil) != test.badState {
				t.Errorf("state runtime result: %v", err)
			}
		})
	}
}

func TestNPMPersistedVersionFloors(t *testing.T) {
	t.Parallel()
	check := persistedVersionCheck(t)
	const source = "npm:acme/demo"
	state := State{
		Project: Project{SchemaVersion: 10, Dependencies: []Declaration{{Source: source, Requested: "latest"}}},
		Lock: Lockfile{SchemaVersion: 8, Dependencies: []LockedDependency{{Source: source, Requested: "latest",
			Kind: ResolutionVersion, PackageVersion: "1.2.3", ContentHash: "sha256:" + strings.Repeat("a", 64)}}},
	}
	check(t, state, "", "")
	for v := 1; v < 10; v++ {
		t.Run(fmt.Sprintf("declaration-v%d", v), func(t *testing.T) {
			sample := state
			sample.Project.SchemaVersion = v
			check(t, sample, ProjectFilename, "set schemaVersion 10")
		})
	}
	_, selected := selectedSourceFixture(t)
	ledger, err := realize.DecodeLedger(selected)
	if err != nil {
		t.Fatal(err)
	}
	ledger.Targets[0].Entries[0].Source = source
	ownership, err := realize.EncodeLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	retained := State{Project: Project{SchemaVersion: 2}, Lock: Lockfile{SchemaVersion: 8, Realization: ownership}}
	check(t, retained, "", "")
	for v := 1; v < 8; v++ {
		t.Run(fmt.Sprintf("resolution-v%d", v), func(t *testing.T) {
			sample := state
			sample.Lock.SchemaVersion = v
			// A tracked selected GitHub ledger still requires the npm row's higher lock grade.
			sample.Lock.Realization, sample.Lock.RealizationHash = selected, state.Lock.Dependencies[0].ContentHash
			check(t, sample, LockFilename, "set schemaVersion 8")
		})
		t.Run(fmt.Sprintf("retained-ownership-v%d", v), func(t *testing.T) {
			sample := retained
			sample.Lock.SchemaVersion = v
			check(t, sample, LockFilename, "set schemaVersion 8")
		})
	}
	for v := 1; v < 4; v++ {
		t.Run(fmt.Sprintf("ledger-v%d", v), func(t *testing.T) {
			sample := retained
			sample.Lock.Realization = mapsClone(ownership)
			sample.Lock.Realization["schemaVersion"] = v
			check(t, sample, LockFilename, "set schemaVersion 4 in the realization ledger")
		})
	}
}

func TestNPMOwnerWritesMinimumVersions(t *testing.T) {
	t.Parallel()
	state, selected := selectedSourceFixture(t)
	ledger, err := realize.DecodeLedger(selected)
	if err != nil {
		t.Fatal(err)
	}
	const source = "npm:acme/demo"
	npmTarget := ledger.Targets[0]
	npmTarget.Path = ".agents/skills/acr____npm__acme__demo__review/SKILL.md"
	npmTarget.Entries = slices.Clone(npmTarget.Entries)
	npmTarget.Entries[0].Source = source
	npm := Declaration{Source: source, Requested: "latest"}
	npmRow := LockedDependency{Source: source, Requested: "latest", Kind: ResolutionVersion, PackageVersion: "1.2.3",
		ContentHash: state.Lock.Dependencies[0].ContentHash}
	root := t.TempDir()
	write := func(projectVersion, lockVersion, ledgerVersion int) {
		t.Helper()
		if err := WriteState(root, cloneState(state)); err != nil {
			t.Fatal(err)
		}
		var project Project
		var lock Lockfile
		for file, out := range map[string]any{ProjectFilename: &project, LockFilename: &lock} {
			if err := yaml.Unmarshal([]byte(readTestFile(t, filepath.Join(root, file))), out); err != nil {
				t.Fatal(err)
			}
		}
		grade, _ := lock.Realization["schemaVersion"].(int)
		if project.SchemaVersion != projectVersion || lock.SchemaVersion != lockVersion || grade != ledgerVersion {
			t.Fatalf("persisted versions = %d/%d/%d, want %d/%d/%d", project.SchemaVersion, lock.SchemaVersion, grade, projectVersion, lockVersion, ledgerVersion)
		}
	}
	selectedRow := state.Lock.Dependencies[0]
	state.Project.Dependencies = append(state.Project.Dependencies, npm)
	state.Lock.Dependencies = nil
	write(10, 2, 0)
	state.Project.SharedSkills, state.Project.TrackRealized = true, true
	state.Lock.Dependencies = []LockedDependency{selectedRow, npmRow}
	state.Lock.RealizationHash = npmRow.ContentHash
	ledger.Targets = append(ledger.Targets, npmTarget)
	for range 2 {
		state.Lock.Realization = selected
		write(10, 8, 3)
		state.Lock.Realization, err = realize.EncodeLedger(ledger)
		if err != nil {
			t.Fatal(err)
		}
		write(10, 8, 4)
		slices.Reverse(state.Project.Dependencies)
		slices.Reverse(state.Lock.Dependencies)
		slices.Reverse(ledger.Targets)
	}
	state.Project.SchemaVersion, state.Lock.SchemaVersion = 10, 8
	state.Project.Dependencies = state.Project.Dependencies[:1]
	state.Lock.Dependencies = state.Lock.Dependencies[:1]
	write(9, 8, 4)
	state.Lock.Realization = selected
	write(9, 7, 3)
}
