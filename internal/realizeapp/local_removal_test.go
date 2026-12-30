package realizeapp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Exercise the actual no-agent Uninstall caller. Its state writer is the
// deterministic scheduling boundary: removal has observed the grant/store,
// but has not yet persisted its already-derived prune.
func TestLocalRemovalAbsentAuthorization(t *testing.T) {
	for _, parent := range []bool{false, true} {
		for _, interleave := range []bool{false, true} {
			name := "no-parent"
			if parent {
				name = "existing-parent"
			}
			if interleave {
				name += "/install-before-prune"
			} else {
				name += "/offline"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				project, source, store := t.TempDir(), t.TempDir(), t.TempDir()
				t.Setenv("ACR_STATE_HOME", store)
				manifest := "schemaVersion: 1\nname: owner/plugin\nversion: 1.0.0\nsource:\n  repository: https://github.com/owner/plugin\nartifacts:\n  rules:\n    - id: guidance\n      path: guidance.md\n      activation:\n        mode: always\n"
				for path, body := range map[string]string{"agent-plugin.yaml": manifest, "guidance.md": "original\n"} {
					if err := os.WriteFile(filepath.Join(source, path), []byte(body), 0644); err != nil {
						t.Fatal(err)
					}
				}
				resolver := dependency.NewResolver(nil)
				installer := dependency.NewService(resolver)
				if _, err := installer.InstallLocal(ctx, project, source, false); err != nil {
					t.Fatal(err)
				}
				before, err := dependency.LoadState(project)
				if err != nil {
					t.Fatal(err)
				}
				if parent {
					err = filepath.WalkDir(store, func(path string, d os.DirEntry, err error) error {
						if err != nil {
							return err
						}
						if strings.HasSuffix(path, ".json") {
							return os.Remove(path)
						}
						return nil
					})
				} else {
					err = os.RemoveAll(store)
				}
				if err != nil {
					t.Fatal(err)
				}
				if !interleave {
					if err := os.RemoveAll(source); err != nil {
						t.Fatal(err)
					}
				}
				service := NewService(resolver)
				installed, pruned := false, false
				service.writeState = func(ctx context.Context, root *os.Root, expected []realize.StateFile, state dependency.State) ([]realize.StateFile, error) {
					if interleave {
						if _, err := installer.InstallLocal(ctx, project, source, false); err != nil {
							return nil, err
						}
						installed = true
						// Prove the install finished before the stale prune, not afterward.
						pkg, cleanup, err := resolver.MaterializeLockedAt(ctx, project, before.Lock.Dependencies[0])
						_ = pkg
						if err != nil {
							return nil, err
						}
						if err := cleanup(); err != nil {
							return nil, err
						}
					}
					published, err := dependency.WriteRootStateFrom(ctx, root, expected, state)
					if err != nil {
						return nil, err
					}
					pruned = true
					return published, nil
				}
				_, removeErr := service.Uninstall(ctx, project, "github:owner/plugin", false)
				after, err := dependency.LoadState(project)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("parent=%v installCompleted=%v stalePruneCompleted=%v removal=%v", parent, installed, pruned, removeErr)
				if !interleave {
					if removeErr != nil || !pruned || len(after.Project.Dependencies) != 0 {
						t.Fatalf("offline removal: %+v %v", after, removeErr)
					}
					if !parent {
						if _, err := os.Lstat(store); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("offline removal created store: %v", err)
						}
					}
					return
				}
				if parent {
					if removeErr == nil || !strings.Contains(removeErr.Error(), "busy") || installed || pruned {
						t.Fatalf("uncoordinated removal: %v", removeErr)
					}
					if !reflect.DeepEqual(before, after) {
						t.Fatal("busy refusal changed project")
					}
				} else {
					if !installed || !pruned || len(after.Project.Dependencies) != 0 {
						t.Fatal("required install-before-stale-prune ordering missing")
					}
					if removeErr == nil || !strings.Contains(removeErr.Error(), "project operation completed") || !strings.Contains(removeErr.Error(), "concurrently") {
						t.Fatalf("missing truthful partial-state conflict: %v", removeErr)
					}
					_, cleanup, err := resolver.MaterializeLockedAt(ctx, project, before.Lock.Dependencies[0])
					if cleanup != nil {
						if e := cleanup(); e != nil {
							t.Fatal(e)
						}
					}
					if err != nil {
						t.Fatalf("concurrent writer's grant was destroyed: %v", err)
					}
				}
			})
		}
	}
}

func TestRemoveMissingLocalDirectoriesFromReport(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := t.TempDir()
	state := dependency.State{Project: dependency.Project{SchemaVersion: dependency.LocalSchemaVersion, Dependencies: []dependency.Declaration{
		{Source: "github:owner/first", Requested: dependency.RequestedLocal, Path: "first"},
		{Source: "github:owner/second", Requested: dependency.RequestedLocal, Path: "second"},
	}}, Lock: dependency.Lockfile{SchemaVersion: dependency.LocalSchemaVersion}}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	app := NewApplication(nil)
	output, stderr, exit := runCLI(t, app, "list", "--project", root, "--json")
	var envelope struct{ Result struct{ Recovery string } }
	if exit != 0 {
		t.Fatal(stderr)
	}
	if err := json.Unmarshal([]byte(output), &envelope); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(envelope.Result.Recovery, "Restore the local directory") || strings.Contains(output, "acr install ") {
		t.Fatal(output)
	}
	for line := range strings.SplitSeq(envelope.Result.Recovery, "\n") {
		if !strings.HasPrefix(line, "acr uninstall ") {
			continue
		}
		args, path, ok := strings.Cut(line, " --project ")
		if !ok || path != "'"+root+"'" {
			t.Fatalf("wrong project: %s", line)
		}
		_, stderr, exit = runCLI(t, app, append(strings.Fields(args)[1:], "--project", strings.Trim(path, "'"))...)
		if exit != 0 {
			t.Fatalf("%s: %s", line, stderr)
		}
	}
	after, err := dependency.LoadState(root)
	if err != nil || len(after.Project.Dependencies) != 0 {
		t.Fatalf("remaining declarations: %v (%v)", after.Project.Dependencies, err)
	}
}
