//go:build unix

package realize_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
)

const (
	orphanVendor   = vendorRoot + "orphan"
	orphanSource   = "vendor:zeta/orphan"
	survivorSource = "github:example/benign"
)

type uninstallSurvivorLoader struct {
	root  string
	other bool
}

func (loader uninstallSurvivorLoader) MaterializeLocked(_ context.Context, lock dependency.LockedDependency) (dependency.MaterializedPackage, func() error, error) {
	if lock.Source != survivorSource {
		return dependency.MaterializedPackage{}, nil, fmt.Errorf("unexpected materialization of %q", lock.Source)
	}
	pkg := manifest.Manifest{SchemaVersion: manifest.CurrentSchemaVersion, Artifacts: manifest.Artifacts{
		Rules: []manifest.RuleArtifact{{ID: "notes", Path: "notes.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}},
	}}
	if loader.other {
		other := "darwin"
		if runtime.GOOS == other {
			other = "linux"
		}
		pkg.OS = []string{other}
	}
	return dependency.MaterializedPackage{Root: loader.root, Manifest: pkg}, func() error { return nil }, nil
}

func TestUninstallVendorDeclarationWithoutLockRow(t *testing.T) {
	if point := os.Getenv("ACR_TEST_ORPHAN_CRASH_POINT"); point != "" {
		realize.ArmVendorMigrationCrash(point)
		project := os.Getenv("ACR_TEST_ORPHAN_PROJECT")
		svc := realizeapp.NewService(uninstallSurvivorLoader{root: os.Getenv("ACR_TEST_ORPHAN_SURVIVOR"), other: true})
		_, err := svc.Uninstall(t.Context(), project, orphanSource, false)
		t.Fatalf("uninstall returned before reaching %s: %v", point, err)
	}
	for _, point := range []string{"normal", dependency.ProjectFilename, "vendor-ownership-commit", orphanVendor, "retire"} {
		t.Run(point, func(t *testing.T) {
			project, pkg := t.TempDir(), t.TempDir()
			writeVendorFixture(t, pkg, "notes.md", "Keep the survivor guidance.\n", 0o644)
			state := dependency.State{
				Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex"},
					Dependencies: []dependency.Declaration{{Source: survivorSource, Requested: "latest"}}},
				Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.LockedDependency{{
					Source: survivorSource, Requested: "latest", Kind: dependency.ResolutionRelease, ReleaseID: 1,
					Tag: "v1.0.0", PackageVersion: "1.0.0", Commit: strings.Repeat("a", 40), ContentHash: "sha256:" + strings.Repeat("b", 64),
				}}},
			}
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			writeVendorFixture(t, project, "AGENTS.md", "# Operator notes\n", 0o644)
			if _, err := realizeapp.NewService(uninstallSurvivorLoader{root: pkg}).Run(t.Context(), project, nil, realize.ModeApply); err != nil {
				t.Fatal(err)
			}
			state, err := dependency.LoadState(project)
			if err != nil {
				t.Fatal(err)
			}
			prunedProject, _, err := dependency.MarshalState(state)
			if err != nil {
				t.Fatal(err)
			}
			state.Project.SchemaVersion = dependency.VendorSchemaVersion
			state.Project.Dependencies = append(state.Project.Dependencies, dependency.Declaration{Source: orphanSource, Requested: "vendored"})
			originalProject, lock, err := dependency.MarshalState(state)
			if err != nil {
				t.Fatal(err)
			}
			// Neither normalizing this valid YAML nor replacing its inode is required.
			lock = append([]byte("# Operator annotation\n"), lock...)
			writeVendorFixture(t, project, dependency.ProjectFilename, string(originalProject), 0o640)
			writeVendorFixture(t, project, dependency.LockFilename, string(lock), 0o640)
			lockPath := filepath.Join(project, dependency.LockFilename)
			for _, filename := range []string{lockPath, filepath.Join(project, dependency.ProjectFilename)} {
				if err := os.Chmod(filename, 0o640); err != nil {
					t.Fatal(err)
				}
			}
			lockInfo := uninstallFixtureStat(t, lockPath)
			writeVendorFixture(t, project, orphanVendor+"/notes.md", "Benign orphan notes.\n", 0o644)
			writeVendorFixture(t, project, vendorRoot+"neighbor/notes.md", "Keep the neighboring tree.\n", 0o644)
			originalTree := uninstallFixtureStat(t, filepath.Join(project, orphanVendor))
			rules, err := os.ReadFile(filepath.Join(project, "AGENTS.md"))
			if err != nil || !bytes.Contains(rules, []byte("Keep the survivor guidance.")) {
				t.Fatalf("survivor was not realized: %s, %v", rules, err)
			}

			svc := realizeapp.NewService(uninstallSurvivorLoader{root: pkg, other: true})
			preview, err := svc.Uninstall(t.Context(), project, orphanSource, true)
			if err != nil || !preview.Changed || preview.Removed != nil || preview.VendorTreeRemoval == nil ||
				preview.VendorTreeRemoval.Path != orphanVendor || preview.VendorTreeRemoval.Files != 1 || len(preview.Plan.Operations) != 1 ||
				preview.Plan.Operations[0].Path != dependency.ProjectFilename {
				t.Fatalf("preview = %+v, %v", preview, err)
			}
			assertVendorContents(t, project, dependency.ProjectFilename, string(originalProject))
			assertVendorContents(t, project, orphanVendor+"/notes.md", "Benign orphan notes.\n")
			assertVendorContents(t, project, dependency.LockFilename, string(lock))
			if !os.SameFile(lockInfo, uninstallFixtureStat(t, lockPath)) {
				t.Fatal("preview replaced the registry lock")
			}
			if point == "normal" {
				applied, err := svc.Uninstall(t.Context(), project, orphanSource, false)
				if err != nil {
					t.Fatal(err)
				}
				if got, want := uninstallReportJSON(t, applied), uninstallReportJSON(t, preview); got != want {
					t.Fatalf("apply diverged from preview: got %s, want %s", got, want)
				}
			} else {
				cmd := exec.Command(os.Args[0], "-test.run=^TestUninstallVendorDeclarationWithoutLockRow$")
				cmd.Env = append(os.Environ(), "ACR_TEST_ORPHAN_CRASH_POINT="+point, "ACR_TEST_ORPHAN_PROJECT="+project, "ACR_TEST_ORPHAN_SURVIVOR="+pkg)
				output, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("uninstall did not reach %s: %v\n%s", point, err, output)
				}
				assertVendorContents(t, project, dependency.ProjectFilename, string(prunedProject))
				assertVendorContents(t, project, dependency.LockFilename, string(lock))
				if !os.SameFile(lockInfo, uninstallFixtureStat(t, lockPath)) {
					t.Fatal("interrupted apply replaced the registry lock")
				}
				assertVendorPathExists(t, project, orphanVendor, point == dependency.ProjectFilename || point == "vendor-ownership-commit")
				if point != "retire" {
					phase := realize.PendingCommittedCleanup
					if point == dependency.ProjectFilename {
						phase = realize.PendingRollback
					}
					pending := assertOrphanPendingV7(t, project, phase)
					if point == orphanVendor {
						assertOrphanCleanupRejectsModeDrift(t, project, pending.ID, lock)
					}
				}
				if point == "vendor-ownership-commit" {
					assertOrphanCleanupChecksOwnership(t, project, originalProject, prunedProject, lock)
					pending := assertOrphanPendingV7(t, project, realize.PendingCommittedCleanup)
					_, err := svc.Uninstall(t.Context(), project, orphanSource, true)
					var refused *realize.PendingTransactionError
					if !errors.As(err, &refused) || refused.ID != pending.ID || refused.Phase != pending.Phase {
						t.Fatalf("dry-run did not preserve the committed cleanup diagnostic: %v", err)
					}
					assertVendorPathExists(t, project, orphanVendor, true)
					assertOrphanPendingV7(t, project, realize.PendingCommittedCleanup)
					result, err := svc.Uninstall(t.Context(), project, orphanSource, false)
					var notDeclared *dependency.NotDeclaredError
					if !errors.As(err, &notDeclared) || result.Changed {
						t.Fatalf("finishing committed cleanup falsely applied or rolled back the uninstall: %+v, %v", result, err)
					}
					assertVendorPathExists(t, project, orphanVendor, false)
				}
				if point == "retire" {
					staged, err := filepath.Glob(filepath.Join(project, transactionRoot, ".staging-complete-*", "vendor-*", "notes.md"))
					if err != nil || len(staged) != 1 {
						t.Fatalf("retired package files = %v, %v", staged, err)
					}
					if err := os.Remove(staged[0]); err != nil {
						t.Fatal(err)
					}
				}
				wantRollback := point == dependency.ProjectFilename
				if rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), project); err != nil || rolledBack != wantRollback {
					t.Fatalf("recovery rolled back = %t, want %t, error %v", rolledBack, wantRollback, err)
				}
				if wantRollback {
					assertVendorContents(t, project, dependency.ProjectFilename, string(originalProject))
					if uninstallFixtureStat(t, filepath.Join(project, dependency.ProjectFilename)).Mode().Perm() != 0o640 ||
						!os.SameFile(originalTree, uninstallFixtureStat(t, filepath.Join(project, orphanVendor))) {
						t.Fatal("rollback did not preserve declaration mode and original vendor tree")
					}
					if _, err := svc.Uninstall(t.Context(), project, orphanSource, false); err != nil {
						t.Fatal(err)
					}
				}
			}
			assertVendorPathExists(t, project, orphanVendor, false)
			assertVendorContents(t, project, vendorRoot+"neighbor/notes.md", "Keep the neighboring tree.\n")
			assertVendorContents(t, project, dependency.ProjectFilename, string(prunedProject))
			assertVendorContents(t, project, dependency.LockFilename, string(lock))
			assertVendorContents(t, project, "AGENTS.md", string(rules))
			if current := uninstallFixtureStat(t, lockPath); !os.SameFile(lockInfo, current) || current.Mode() != lockInfo.Mode() {
				t.Fatal("uninstall or recovery replaced the lock or changed its mode")
			}
			root, err := os.OpenRoot(project)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			if notes, err := realize.InspectRootTransactions(root); err != nil || len(notes) != 0 {
				t.Fatalf("cleanup left transaction residue: %v, %v", notes, err)
			}
		})
	}
}

func assertOrphanPendingV7(t *testing.T, project string, phase realize.PendingTransactionPhase) *realize.PendingTransactionError {
	t.Helper()
	root, err := os.OpenRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	_, err = realize.InspectRootTransactions(root)
	var pending *realize.PendingTransactionError
	if !errors.As(err, &pending) || pending.SchemaVersion != 7 || pending.Phase != phase {
		t.Fatalf("expected a v7 journal in phase %v, got %+v (%v)", phase, pending, err)
	}
	return pending
}

func assertOrphanCleanupRejectsModeDrift(t *testing.T, project, id string, lock []byte) {
	t.Helper()
	journal := filepath.Join(transactionRoot, id)
	manifest := filepath.Join(journal, "manifest.json")
	original := readVendorContents(t, project, manifest)
	staged := filepath.Join(journal, "vendor-000000", "notes.md")
	assertVendorContents(t, project, staged, "Benign orphan notes.\n")
	lockPath := filepath.Join(project, dependency.LockFilename)
	mode := uninstallFixtureStat(t, lockPath).Mode().Perm()
	if err := os.Chmod(lockPath, 0o600); err != nil {
		t.Fatal(err)
	}
	err := realize.RecoverTransactions(t.Context(), project)
	var conflict *realize.RecoveryConflictError
	if !errors.As(err, &conflict) || !strings.Contains(err.Error(), "retained lock's recorded mode") {
		t.Fatalf("recovery accepted mode-only lock drift: %v", err)
	}
	assertVendorContents(t, project, staged, "Benign orphan notes.\n")
	assertVendorContents(t, project, manifest, original)
	assertVendorContents(t, project, dependency.LockFilename, string(lock))
	if got := uninstallFixtureStat(t, lockPath).Mode().Perm(); got != 0o600 {
		t.Fatalf("recovery changed the lock mode to %04o", got)
	}
	if err := os.Chmod(lockPath, mode); err != nil {
		t.Fatal(err)
	}
}

func assertOrphanCleanupChecksOwnership(t *testing.T, project string, originalProject, prunedProject, lock []byte) {
	t.Helper()
	for _, edit := range []struct {
		name          string
		swap, restore []byte
	}{
		{dependency.ProjectFilename, originalProject, prunedProject},
		{dependency.LockFilename, append([]byte("# Changed after commit\n"), lock...), lock},
	} {
		mode := uninstallFixtureStat(t, filepath.Join(project, edit.name)).Mode().Perm()
		writeVendorFixture(t, project, edit.name, string(edit.swap), mode)
		err := realize.RecoverTransactions(t.Context(), project)
		var conflict *realize.RecoveryConflictError
		if !errors.As(err, &conflict) || !conflict.Actionable() || !strings.Contains(err.Error(), edit.name) {
			t.Fatalf("recovery accepted changed %s: %v", edit.name, err)
		}
		assertVendorContents(t, project, orphanVendor+"/notes.md", "Benign orphan notes.\n")
		assertVendorContents(t, project, edit.name, string(edit.swap))
		writeVendorFixture(t, project, edit.name, string(edit.restore), mode)
	}
}

func uninstallFixtureStat(t *testing.T, name string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func uninstallReportJSON(t *testing.T, report realizeapp.UninstallResult) string {
	t.Helper()
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
