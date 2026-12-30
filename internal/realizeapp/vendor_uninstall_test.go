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

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

const vendorUninstallSource = "vendor:example/orphan"

type vendorUninstallRemote struct{}

func (vendorUninstallRemote) LatestRelease(context.Context, dependency.Repository) (dependency.Release, error) {
	panic("vendor uninstall contacted GitHub")
}

func (vendorUninstallRemote) ReleaseByTag(context.Context, dependency.Repository, string) (dependency.Release, error) {
	panic("vendor uninstall contacted GitHub")
}

func (vendorUninstallRemote) ResolveCommit(context.Context, dependency.Repository, string) (string, error) {
	panic("vendor uninstall contacted GitHub")
}

func (vendorUninstallRemote) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	panic("vendor uninstall contacted GitHub")
}

func (vendorUninstallRemote) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	panic("vendor uninstall contacted GitHub")
}

func vendorUninstallFixture(t *testing.T) (string, *Application) {
	t.Helper()
	project := t.TempDir()
	vendorRoot := filepath.Join(project, ".agents", "vendor", "example", "orphan")
	writeFixture(t, filepath.Join(vendorRoot, ".tessl-plugin", "plugin.json"), []byte(`{"name":"example/orphan","version":"legacy","rules":["rules"]}`), 0o644)
	writeFixture(t, filepath.Join(vendorRoot, "rules", "guidance.md"), []byte("Original vendored guidance.\n"), 0o644)
	hash, err := dependency.HashVendorTree(vendorRoot)
	if err != nil {
		t.Fatal(err)
	}
	state := dependency.State{
		Project: dependency.Project{
			SchemaVersion: dependency.CurrentSchemaVersion,
			Agents:        []string{"codex"},
			Freshness:     "none",
			Dependencies:  []dependency.Declaration{{Source: vendorUninstallSource, Requested: "vendored"}},
		},
		Lock: dependency.Lockfile{
			SchemaVersion: dependency.CurrentSchemaVersion,
			Dependencies: []dependency.LockedDependency{{
				Source: vendorUninstallSource, Requested: "vendored", Kind: dependency.ResolutionVendor,
				PackageVersion: "legacy", ContentHash: hash,
			}},
		},
	}
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(dependency.NewResolver(vendorUninstallRemote{})), fallback: cli.UnavailableApplication{}}
	realizeProject(t, application, project)
	return project, application
}

func TestVendorUninstallRequiresUsableLockBeforeCleanup(t *testing.T) {
	for _, status := range []string{"missing", "damaged"} {
		t.Run(status, func(t *testing.T) {
			project, application := vendorUninstallFixture(t)
			lock := filepath.Join(project, dependency.LockFilename)
			if status == "damaged" {
				writeFixture(t, lock, []byte("dependencies: ["), 0644)
			} else if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, filepath.Join(project, ".agents/.acr-transactions/.staging-old/file"), []byte("staged"), 0600)
			before := hashProjectTree(t, project)
			_, stderr, exit := runCLI(t, application, "uninstall", vendorUninstallSource, "--project", project)
			if exit != cli.ExitConflict || !strings.Contains(stderr, "Nothing was written") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatalf("uninstall with %s lock: %d %s", status, exit, stderr)
			}
		})
	}
}

func TestVendorUninstallRemovesHandEditedOwnedTreeLast(t *testing.T) {
	const relative = ".agents/vendor/example/orphan"
	for _, tc := range []struct {
		name     string
		files    int
		emptyDir bool
	}{
		{name: "hand-edited tree", files: 2},
		{name: "absent tree"},
		{name: "empty tree", emptyDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project, application := vendorUninstallFixture(t)
			vendorRoot := filepath.Join(project, filepath.FromSlash(relative))
			if tc.files != 0 {
				writeFixture(t, filepath.Join(vendorRoot, "rules", "guidance.md"), []byte("Hand-edited vendored guidance.\n"), 0o600)
				before := hashProjectTree(t, project)
				stdout, stderr, exit := runCLI(t, application, "uninstall", vendorUninstallSource, "--lock-only", "--dry-run", "--project", project)
				if exit != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, relative) {
					t.Fatalf("vendor text preview: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
				}
				stdout, stderr, exit = runCLI(t, application, "uninstall", vendorUninstallSource, "--dry-run", "--json", "--project", project)
				var preview struct {
					Result UninstallResult `json:"result"`
				}
				if err := json.Unmarshal([]byte(stdout), &preview); exit != cli.ExitSuccess || stderr != "" || err != nil {
					t.Fatalf("vendor JSON preview: exit=%d stdout=%q stderr=%q decode=%v", exit, stdout, stderr, err)
				}
				if tree := preview.Result.VendorTreeRemoval; !preview.Result.Changed || tree == nil || tree.Path != relative || tree.Files != tc.files {
					t.Fatalf("vendor preview = %+v, removal = %+v", preview.Result, tree)
				}
				if !reflect.DeepEqual(before, hashProjectTree(t, project)) {
					t.Fatal("vendor preview changed the project")
				}
			} else {
				if err := os.RemoveAll(vendorRoot); err != nil {
					t.Fatal(err)
				}
				if tc.emptyDir {
					if err := os.MkdirAll(vendorRoot, 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}

			stdout, stderr, exit := runCLI(t, application, "uninstall", vendorUninstallSource, "--json", "--project", project)
			var envelope struct {
				OK      bool            `json:"ok"`
				Command string          `json:"command"`
				Result  UninstallResult `json:"result"`
			}
			if err := json.Unmarshal([]byte(stdout), &envelope); exit != cli.ExitSuccess || stderr != "" || err != nil {
				t.Fatalf("vendor uninstall: exit=%d stdout=%q stderr=%q decode=%v", exit, stdout, stderr, err)
			}
			tree := envelope.Result.VendorTreeRemoval
			if !envelope.OK || envelope.Command != "uninstall" || !envelope.Result.Changed ||
				envelope.Result.Removed == nil || envelope.Result.Removed.Source != vendorUninstallSource ||
				tree == nil || tree.Path != relative || tree.Files != tc.files {
				t.Fatalf("vendor uninstall envelope = %+v, removal = %+v", envelope, tree)
			}
			if _, err := os.Stat(filepath.Join(project, ".agents", "vendor")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("empty vendor parent survived uninstall: %v", err)
			}
			state, err := dependency.LoadState(project)
			if err != nil || len(state.Project.Dependencies) != 0 || len(state.Lock.Dependencies) != 0 {
				t.Fatalf("vendor state survived uninstall: %+v, err=%v", state, err)
			}
			if _, stderr, exit := runCLI(t, application, "check", "--project", project); exit != cli.ExitSuccess || stderr != "" {
				t.Fatalf("check after uninstall: exit=%d stderr=%q", exit, stderr)
			}
		})
	}
}

type auxiliarySnapshot struct {
	content string
	info    os.FileInfo
}

func snapshotAuxiliaries(t *testing.T, project string) map[string]auxiliarySnapshot {
	t.Helper()
	files := make(map[string]auxiliarySnapshot)
	for _, name := range []string{appliedPath, appliedIgnorePath} {
		info, err := os.Stat(filepath.Join(project, name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = auxiliarySnapshot{content: string(readFile(t, filepath.Join(project, name))), info: info}
	}
	return files
}

func assertAuxiliariesUnchanged(t *testing.T, project string, before map[string]auxiliarySnapshot) {
	t.Helper()
	for name, after := range snapshotAuxiliaries(t, project) {
		want := before[name]
		if after.content != want.content || after.info.Mode() != want.info.Mode() || !os.SameFile(after.info, want.info) || !after.info.ModTime().Equal(want.info.ModTime()) {
			t.Fatalf("restoration wrote auxiliary %s", name)
		}
	}
}

func TestVendorUninstallPreparationFailurePreservesState(t *testing.T) {
	project, application := vendorUninstallFixture(t)
	injected := errors.New("injected state preparation failure")
	want := hashProjectTree(t, project)
	edited := false
	application.service.marshalState = func(dependency.State) ([]byte, []byte, error) {
		for _, name := range []string{appliedIgnorePath, appliedPath} {
			writeFixture(t, filepath.Join(project, name), []byte("operator edit before realization wrote state\n"), 0o600)
		}
		afterEdit := hashProjectTree(t, project)
		for _, name := range []string{appliedIgnorePath, appliedPath} {
			want[name] = afterEdit[name]
		}
		edited = true
		return nil, nil, injected
	}
	_, err := application.service.Uninstall(context.Background(), project, vendorUninstallSource, false)
	if !errors.Is(err, injected) {
		t.Fatalf("uninstall did not report the preparation error: %v", err)
	}
	if !edited || !reflect.DeepEqual(want, hashProjectTree(t, project)) {
		t.Fatal("failed preparation changed auxiliary edits despite never writing them")
	}
}
