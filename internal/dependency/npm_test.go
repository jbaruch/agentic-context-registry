package dependency

import (
	"strings"
	"testing"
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
			d.Source, l.Source = "tessl:scope/package", "tessl:scope/package"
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
				Project: Project{SchemaVersion: BaselineSchemaVersion, Dependencies: []Declaration{declaration}},
				Lock:    Lockfile{SchemaVersion: BaselineSchemaVersion, Dependencies: []LockedDependency{locked}},
			}
			projectSchemaInput := map[string]any{"schemaVersion": BaselineSchemaVersion, "dependencies": []any{declaration}}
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
