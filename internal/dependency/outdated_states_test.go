package dependency

import (
	"context"
	"testing"
)

// TestOutdatedDoesNotLookUpLatestForPinnedDeclarations keeps the pinned-only
// report from paying for a remote call it has no reason to make.
func TestOutdatedDoesNotLookUpLatestForPinnedDeclarations(t *testing.T) {
	t.Parallel()

	const source = "github:owner/sibling"
	root := t.TempDir()
	state := State{
		Project: Project{SchemaVersion: CurrentSchemaVersion, Dependencies: []Declaration{
			{Source: source, Requested: "v2.0.0"},
		}},
		Lock: Lockfile{SchemaVersion: CurrentSchemaVersion},
	}
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	remote := &perSourceGitHub{}
	report, err := NewService(NewResolver(remote)).OutdatedReport(context.Background(), root)
	if err != nil {
		t.Fatalf("OutdatedReport() error = %v", err)
	}
	if remote.latestCalls != 0 {
		t.Errorf("latest lookups = %d, want none for a pinned declaration", remote.latestCalls)
	}
	if report.Declared != 1 || report.LatestTracked != 0 || len(report.Dependencies) != 0 {
		t.Errorf("report = %#v, want one declaration, none tracking latest, no rows", report)
	}
}
