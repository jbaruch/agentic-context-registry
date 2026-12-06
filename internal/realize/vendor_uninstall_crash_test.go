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

type ordinaryVendorUninstallLoader struct {
	project, survivor string
}

func (loader ordinaryVendorUninstallLoader) MaterializeLocked(ctx context.Context, lock dependency.LockedDependency) (dependency.MaterializedPackage, func() error, error) {
	if loader.survivor == "" {
		return dependency.MaterializedPackage{}, nil, errors.New("state-only uninstall must not materialize a package")
	}
	if lock.Source == orphanSource {
		pkg := uninstallRulePackage(filepath.Join(loader.project, orphanVendor))
		return pkg, func() error { return nil }, nil
	}
	return (uninstallSurvivorLoader{root: loader.survivor}).MaterializeLocked(ctx, lock)
}

func ordinaryVendorUninstallFixture(t *testing.T, agents bool) (project, survivor string) {
	t.Helper()
	project = t.TempDir()
	writeVendorFixture(t, project, orphanVendor+"/notes.md", "Vendored package guidance.\n", 0o644)
	writeVendorFixture(t, project, vendorRoot+"neighbor/notes.md", "Keep the neighboring tree.\n", 0o644)
	writeVendorFixture(t, project, "AGENTS.md", "# Operator notes\n", 0o644)
	hash, err := dependency.HashVendorTree(filepath.Join(project, orphanVendor))
	if err != nil {
		t.Fatal(err)
	}
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.VendorSchemaVersion, Freshness: "none", Dependencies: []dependency.Declaration{
			{Source: orphanSource, Requested: "vendored"}, {Source: survivorSource, Requested: "latest"},
		}},
		Lock: dependency.Lockfile{SchemaVersion: dependency.VendorSchemaVersion, Dependencies: []dependency.LockedDependency{
			{Source: orphanSource, Requested: "vendored", Kind: dependency.ResolutionVendor, PackageVersion: "legacy", ContentHash: hash},
			{Source: survivorSource, Requested: "latest", Kind: dependency.ResolutionRelease, ReleaseID: 1,
				Tag: "v1.0.0", PackageVersion: "1.0.0", Commit: strings.Repeat("a", 40), ContentHash: "sha256:" + strings.Repeat("b", 64)},
		}},
	}
	if agents {
		state.Project.Agents = []string{"codex"}
		survivor = t.TempDir()
		writeVendorFixture(t, survivor, "notes.md", "Keep the survivor guidance.\n", 0o644)
	}
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	if agents {
		svc := realizeapp.NewService(ordinaryVendorUninstallLoader{project: project, survivor: survivor})
		if _, err := svc.Run(t.Context(), project, nil, realize.ModeApply); err != nil {
			t.Fatal(err)
		}
	}
	return project, survivor
}

func assertOrdinaryVendorUninstallState(t *testing.T, project string, removed bool) {
	t.Helper()
	state, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	want := 2
	if removed {
		want = 1
	}
	if len(state.Project.Dependencies) != want || len(state.Lock.Dependencies) != want ||
		(removed && (state.Project.Dependencies[0].Source != survivorSource || state.Lock.Dependencies[0].Source != survivorSource)) {
		t.Fatalf("expected only the requested dependency to be pruned (removed=%t): %+v", removed, state)
	}
}

func TestOrdinaryVendorUninstallInterruption(t *testing.T) {
	if point := os.Getenv("ACR_TEST_UNINSTALL_CRASH_POINT"); point != "" {
		project := os.Getenv("ACR_TEST_UNINSTALL_PROJECT")
		svc := realizeapp.NewService(ordinaryVendorUninstallLoader{project: project, survivor: os.Getenv("ACR_TEST_UNINSTALL_SURVIVOR")})
		realize.ArmVendorMigrationCrash(point)
		_, err := svc.Uninstall(t.Context(), project, orphanSource, false)
		t.Fatalf("uninstall returned before reaching %s: %v", point, err)
	}
	for _, agents := range []bool{false, true} {
		for _, point := range []string{dependency.ProjectFilename, "vendor-ownership-commit", orphanVendor, "retire"} {
			t.Run(fmt.Sprintf("agents=%t/%s", agents, point), func(t *testing.T) {
				project, survivor := ordinaryVendorUninstallFixture(t, agents)
				const exclude = ".git/info/exclude"
				const excludeContents = "# Operator exclusions\n/operator-local/\n"
				if !agents {
					if output, err := exec.Command("git", "init", "-q", project).CombinedOutput(); err != nil {
						t.Fatalf("git init: %v: %s", err, output)
					}
					writeVendorFixture(t, project, exclude, excludeContents, 0o644)
				}
				beforeProject := readVendorContents(t, project, dependency.ProjectFilename)
				beforeLock := readVendorContents(t, project, dependency.LockFilename)
				beforeRules := readVendorContents(t, project, "AGENTS.md")
				svc := realizeapp.NewService(ordinaryVendorUninstallLoader{project: project, survivor: survivor})
				cmd := exec.Command(os.Args[0], "-test.run=^TestOrdinaryVendorUninstallInterruption$")
				cmd.Env = append(os.Environ(), "ACR_TEST_UNINSTALL_CRASH_POINT="+point, "ACR_TEST_UNINSTALL_PROJECT="+project, "ACR_TEST_UNINSTALL_SURVIVOR="+survivor)
				output, err := cmd.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
					t.Fatalf("uninstall did not reach %s: %v\n%s", point, err, output)
				}
				assertOrdinaryVendorUninstallState(t, project, true)
				preCommit := point == dependency.ProjectFilename
				assertVendorPathExists(t, project, orphanVendor, preCommit || point == "vendor-ownership-commit")
				if point != "retire" {
					phase := realize.PendingCommittedCleanup
					if preCommit {
						phase = realize.PendingRollback
					}
					_, err := svc.Uninstall(t.Context(), project, orphanSource, true)
					var pending *realize.PendingTransactionError
					if !errors.As(err, &pending) || pending.Phase != phase || pending.SchemaVersion != 8 {
						t.Fatalf("dry-run did not report the expected pending uninstall journal: %v", err)
					}
				}
				result, err := svc.Uninstall(t.Context(), project, orphanSource, false)
				if preCommit {
					if err == nil || !strings.Contains(err.Error(), "Uninstall was not applied") || result.Changed {
						t.Fatalf("interrupted prune was not reported as rolled back: %+v, %v", result, err)
					}
					assertVendorContents(t, project, dependency.ProjectFilename, beforeProject)
					assertVendorContents(t, project, dependency.LockFilename, beforeLock)
					assertVendorContents(t, project, "AGENTS.md", beforeRules)
					assertVendorPathExists(t, project, orphanVendor, true)
					if _, err := svc.Uninstall(t.Context(), project, orphanSource, false); err != nil {
						t.Fatal(err)
					}
				} else {
					var notDeclared *dependency.NotDeclaredError
					if !errors.As(err, &notDeclared) || result.Changed {
						t.Fatalf("committed cleanup did not finish before checking the declaration: %+v, %v", result, err)
					}
				}
				assertOrdinaryVendorUninstallState(t, project, true)
				assertVendorPathExists(t, project, orphanVendor, false)
				assertVendorContents(t, project, vendorRoot+"neighbor/notes.md", "Keep the neighboring tree.\n")
				if agents {
					rules := readVendorContents(t, project, "AGENTS.md")
					if !strings.Contains(rules, "Keep the survivor guidance.") || strings.Contains(rules, "Vendored package guidance.") {
						t.Fatalf("wrong surviving rules: %s", rules)
					}
				} else {
					assertVendorContents(t, project, "AGENTS.md", beforeRules)
					assertVendorPathExists(t, project, ".agents/.acr-applied.json", false)
					assertVendorPathExists(t, project, ".agents/.gitignore", false)
					assertVendorContents(t, project, exclude, excludeContents)
					assertVendorPathExists(t, project, ".git/info/acr-exclusion-journal", false)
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
}

func TestOrdinaryVendorUninstallCancellationAfterCommit(t *testing.T) {
	for _, agents := range []bool{false, true} {
		t.Run(fmt.Sprintf("agents=%t", agents), func(t *testing.T) {
			project, survivor := ordinaryVendorUninstallFixture(t, agents)
			svc := realizeapp.NewService(ordinaryVendorUninstallLoader{project: project, survivor: survivor})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			realize.OnVendorCleanupCommit(t, cancel)
			if _, err := svc.Uninstall(ctx, project, orphanSource, false); err != nil || ctx.Err() == nil {
				t.Fatalf("uninstall did not complete after commit and cancellation: %v (context %v)", err, ctx.Err())
			}
			assertOrdinaryVendorUninstallState(t, project, true)
			assertVendorPathExists(t, project, orphanVendor, false)
		})
	}
}

func TestOrdinaryVendorUninstallResumesAfterCleanupError(t *testing.T) {
	for _, agents := range []bool{false, true} {
		t.Run(fmt.Sprintf("agents=%t", agents), func(t *testing.T) {
			project, survivor := ordinaryVendorUninstallFixture(t, agents)
			svc := realizeapp.NewService(ordinaryVendorUninstallLoader{project: project, survivor: survivor})
			injected := errors.New("sync interrupted during vendor cleanup")
			t.Cleanup(realize.FailVendorCleanupSync(func() error { return injected }))
			if _, err := svc.Uninstall(t.Context(), project, orphanSource, false); !errors.Is(err, injected) {
				t.Fatalf("uninstall did not report the cleanup error: %v", err)
			}
			assertOrdinaryVendorUninstallState(t, project, true)
			var pending *realize.PendingTransactionError
			if _, err := svc.Uninstall(t.Context(), project, orphanSource, true); !errors.As(err, &pending) || pending.Phase != realize.PendingCommittedCleanup {
				t.Fatalf("uninstall did not leave committed cleanup pending: %v", err)
			}
			rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), project)
			if err != nil || rolledBack {
				t.Fatalf("committed cleanup did not roll forward: rolledBack=%t, err=%v", rolledBack, err)
			}
			assertOrdinaryVendorUninstallState(t, project, true)
			assertVendorPathExists(t, project, orphanVendor, false)
		})
	}
}

func TestOrdinaryVendorUninstallSyncsPrunedParents(t *testing.T) {
	for _, syncParent := range []string{"vendor", ".agents"} {
		t.Run(syncParent, func(t *testing.T) {
			project, survivor := ordinaryVendorUninstallFixture(t, false)
			neighbor := "neighbor"
			if syncParent == "vendor" {
				neighbor = ".agents/vendor/other"
			}
			if err := os.Rename(filepath.Join(project, vendorRoot+"neighbor"), filepath.Join(project, neighbor)); err != nil {
				t.Fatal(err)
			}
			pruned := strings.TrimSuffix(vendorRoot, "/")
			if syncParent == ".agents" {
				pruned = ".agents/vendor"
			}
			var restoreSync func()
			realize.OnVendorMigrationRename(t, func(target string) {
				if target == orphanVendor && restoreSync == nil {
					restoreSync = realize.FailRollbackParentSync(syncParent)
					t.Cleanup(restoreSync)
				}
			})
			svc := realizeapp.NewService(ordinaryVendorUninstallLoader{project: project, survivor: survivor})
			if _, err := svc.Uninstall(t.Context(), project, orphanSource, false); !errors.Is(err, syscall.EIO) {
				t.Fatalf("uninstall error = %v, want parent sync failure", err)
			}
			assertVendorPathExists(t, project, pruned, false)

			rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), project)
			if rolledBack || !errors.Is(err, syscall.EIO) {
				t.Fatalf("recovery after parent removal = %t, %v, want forward cleanup and EIO", rolledBack, err)
			}
			var pending *realize.PendingTransactionError
			if _, err := svc.Uninstall(t.Context(), project, orphanSource, true); !errors.As(err, &pending) || pending.Phase != realize.PendingCommittedCleanup {
				t.Fatalf("uninstall did not leave committed cleanup pending: %v", err)
			}

			restoreSync()
			if rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), project); rolledBack || err != nil {
				t.Fatalf("recovery after clearing sync failure = %t, %v, want successful forward cleanup", rolledBack, err)
			}
			assertOrdinaryVendorUninstallState(t, project, true)
			assertVendorPathExists(t, project, pruned, false)
			assertVendorContents(t, project, neighbor+"/notes.md", "Keep the neighboring tree.\n")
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

func (loader uninstallSurvivorLoader) MaterializeLocked(_ context.Context, lock dependency.LockedDependency) (dependency.MaterializedPackage, func() error, error) {
	if lock.Source != survivorSource {
		return dependency.MaterializedPackage{}, nil, fmt.Errorf("unexpected materialization of %q", lock.Source)
	}
	pkg := uninstallRulePackage(loader.root)
	if loader.other {
		other := "darwin"
		if runtime.GOOS == other {
			other = "linux"
		}
		pkg.Manifest.OS = []string{other}
	}
	return pkg, func() error { return nil }, nil
}

func uninstallRulePackage(root string) dependency.MaterializedPackage {
	return dependency.MaterializedPackage{Root: root, Manifest: manifest.Manifest{
		SchemaVersion: manifest.CurrentSchemaVersion, Artifacts: manifest.Artifacts{
			Rules: []manifest.RuleArtifact{{ID: "notes", Path: "notes.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}},
		},
	}}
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
