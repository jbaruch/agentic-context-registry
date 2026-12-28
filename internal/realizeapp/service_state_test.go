package realizeapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestEmptyPlanStillWritesState(t *testing.T) {
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex"}, Freshness: "none"},
		Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
	}
	service := NewService(noPackageLoader{})
	for _, mode := range []realize.Mode{realize.ModeDryRun, realize.ModeApply} {
		t.Run(string(mode), func(t *testing.T) {
			project := t.TempDir()
			result, err := service.RunState(context.Background(), project, state, nil, mode)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(result.Agents, state.Project.Agents) || !result.Plan.HasChanges() || result.Plan.LedgerChanged {
				t.Fatalf("state-only realization = %#v", result)
			}
			if mode == realize.ModeDryRun {
				for _, path := range []string{dependency.ProjectFilename, dependency.LockFilename} {
					if _, err := os.Stat(filepath.Join(project, path)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("dry-run left %s: %v", path, err)
					}
				}
				return
			}
			loaded, err := dependency.LoadState(project)
			if err != nil || !reflect.DeepEqual(loaded.Project.Agents, state.Project.Agents) || loaded.Project.Freshness != "none" {
				t.Fatalf("persisted project = %#v, %v", loaded.Project, err)
			}
		})
	}
}

func TestRealizationRejectsConcurrentDependencyStateChange(t *testing.T) {
	project := t.TempDir()
	expected := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex"}, Freshness: "none"},
		Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
	}
	if err := dependency.WriteState(project, expected); err != nil {
		t.Fatal(err)
	}
	live := expected
	live.Project.Extra = map[string]any{"concurrent": "preserved"}
	if err := dependency.WriteState(project, live); err != nil {
		t.Fatal(err)
	}
	persistedLive, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}

	claim, err := realize.ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Close()
	_, err = NewService(noPackageLoader{}).ApplyStateFromWithVendorTrees(context.Background(), claim, expected, expected, nil, nil)
	var changed *ConcurrentStateChangeError
	if !errors.As(err, &changed) {
		t.Fatalf("state publication error = %v, want ConcurrentStateChangeError", err)
	}
	loaded, loadErr := dependency.LoadState(project)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if !reflect.DeepEqual(loaded, persistedLive) {
		t.Fatalf("concurrent state = %#v, want preserved %#v", loaded, persistedLive)
	}
}

func TestAutomaticRealizationRefusesReplacedLock(t *testing.T) {
	root, _, service := sharedSkillFixture(t, []string{"codex"}, true, firstSource)
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	resolved := dependency.ChangeResult{Dependencies: state.Lock.Dependencies}
	state, _, err = dependency.PruneDependency(state, firstSource)
	if err != nil {
		t.Fatal(err)
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	before := hashProjectTree(t, root)
	_, err = service.run(context.Background(), root, nil, realize.ModeApply, false, true, &resolved, nil)
	var changed *ConcurrentStateChangeError
	if !errors.As(err, &changed) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("wanted refusal without writes after lock replacement, got %v", err)
	}
}
