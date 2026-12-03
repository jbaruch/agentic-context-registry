//go:build !windows

package realize

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestProjectClaimReleaseAllowsSuccessorWithDuplicatedDescriptor(t *testing.T) {
	project := t.TempDir()
	claim, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := claim.Close(); err != nil {
			t.Error(err)
		}
	})
	// A concurrent fork can temporarily keep a copy open until exec.
	copyFD, err := syscall.Dup(int(claim.directory.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(copyFD)
	t.Cleanup(func() {
		if err := syscall.Close(copyFD); err != nil {
			t.Error(err)
		}
	})
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
	successor, err := ClaimProject(project)
	if err != nil {
		t.Fatalf("released claim still barred a successor: %v", err)
	}
	if err := successor.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectClaimRefusesReplacedDirectory(t *testing.T) {
	project := filepath.Join(t.TempDir(), "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	claim, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := claim.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := os.Rename(project, project+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := claim.Recover(t.Context()); !errors.Is(err, errTransactionClaimChanged) {
		t.Fatalf("recovery accepted a replaced project: %v", err)
	}
	if _, err := NewEngine().ApplyClaimed(t.Context(), claim, testLedger(), Ledger{}, nil, nil, nil); !errors.Is(err, errTransactionClaimChanged) {
		t.Fatalf("apply accepted a replaced project: %v", err)
	}
	if entries, err := os.ReadDir(project); err != nil || len(entries) != 0 {
		t.Fatalf("refused calls left entries %v: %v", entries, err)
	}
}

func TestProjectClaimFencesOpenedStateWriters(t *testing.T) {
	project := t.TempDir()
	held, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	root, err := OpenProjectRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for name, mutate := range map[string]func() error{
		"ordinary state write": func() error {
			closeClaim, err := ClaimRootStateMutation(root)
			if err == nil {
				return closeClaim()
			}
			return err
		},
		"local state transaction": func() error { return ApplyRootFileTransaction(t.Context(), root, nil) },
		"first selected install":  func() error { return CommitSelectedInstall(t.Context(), root, false, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			var busy *TransactionBusyError
			err := mutate()
			if !errors.As(err, &busy) {
				t.Fatalf("contending state writer returned %v", err)
			}
			if got := err.Error(); got != "transaction_busy: another ACR mutation holds project directory" {
				t.Fatalf("unexpected contention diagnostic: %q", got)
			}
			if entries, err := os.ReadDir(project); err != nil || len(entries) != 0 {
				t.Fatalf("contending writer left %v, err=%v", entries, err)
			}
		})
	}
}

func TestProjectClaimLockUnavailableDiagnostic(t *testing.T) {
	err := transactionLockError(projectClaimLabel, syscall.ENOLCK)
	var unavailable *TransactionLockUnavailableError
	if !errors.As(err, &unavailable) || !errors.Is(err, syscall.ENOLCK) {
		t.Fatalf("expected lock unavailable with ENOLCK, got %v", err)
	}
	want := "transaction_lock_unavailable: lock project directory: " + syscall.ENOLCK.Error() + "; use a filesystem mount with working flock"
	if got := err.Error(); got != want {
		t.Fatalf("lock diagnostic = %q, want %q", got, want)
	}
}

func TestConvergedApplyRequiresSharedGitClaim(t *testing.T) {
	project := t.TempDir()
	initGit(t, project)
	root, err := OpenProjectRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	layout, err := requireGitLayout(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	var sibling gitExclusionClaim
	if err := sibling.lock(root, layout); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sibling.close(); err != nil {
			t.Error(err)
		}
	})
	claim, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := claim.Close(); err != nil {
			t.Error(err)
		}
	})
	directory := filepath.Join(project, transactionDirectory)
	for _, scaffold := range []string{"absent", "empty"} {
		if scaffold == "empty" {
			if err := os.MkdirAll(directory, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(directory, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(directory, 0o700); err != nil {
					t.Error(err)
				}
			})
		}
		if _, err := claim.Recover(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, err := NewEngine().ApplyClaimed(t.Context(), claim, testLedger(), Ledger{}, nil, nil, nil)
		var busy *TransactionBusyError
		if !errors.As(err, &busy) || busy.Path != gitExclusionMetadata {
			t.Fatalf("%s scaffold: want competing Git exclusion claim, got %v", scaffold, err)
		}
		if scaffold == "absent" {
			if _, err := os.Lstat(filepath.Join(project, ".agents")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused project created a journal claim: %v", err)
			}
		}
		if _, err := os.Lstat(filepath.Join(project, transactionLockPath)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s scaffold: refused apply left a journal lock: %v", scaffold, err)
		}
	}
}

func TestConvergedApplyRechecksIdleScaffold(t *testing.T) {
	for _, change := range []string{"staging", "replacement"} {
		t.Run(change, func(t *testing.T) {
			project := t.TempDir()
			scaffold := filepath.Join(project, transactionDirectory)
			if err := os.MkdirAll(scaffold, 0o700); err != nil {
				t.Fatal(err)
			}
			claim, err := ClaimProject(project)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := claim.Close(); err != nil {
					t.Error(err)
				}
			})
			engine := newEngine(newPlanner(fakeGitInspector{}))
			if change == "replacement" {
				// Model refusal to lock the replacement without depending on test privileges.
				ops := defaultTransactionClaimOps()
				ops.open = func(*os.Root, string, int, os.FileMode) (*os.File, error) { return nil, os.ErrPermission }
				engine.claimOps = &ops
			}
			staging := filepath.Join(scaffold, ".staging-test")
			changed := false
			finalize := func(Ledger) ([]StateFile, error) {
				if changed {
					return nil, nil
				}
				changed = true
				if change == "staging" {
					return nil, os.Mkdir(staging, 0o700)
				}
				if err := os.Rename(scaffold, scaffold+"-old"); err != nil {
					t.Fatal(err)
				}
				return nil, os.Mkdir(scaffold, 0o700)
			}
			plan, err := engine.ApplyClaimed(t.Context(), claim, testLedger(), Ledger{}, nil, finalize, nil)
			if !changed {
				t.Fatalf("apply did not reach planning before the scaffold change: %v", err)
			}
			if change == "replacement" {
				if !errors.Is(err, os.ErrPermission) {
					t.Fatalf("want journal lock refusal after scaffold replacement, got %v", err)
				}
				return
			}
			if err != nil || plan.HasChanges() {
				t.Fatalf("want converged apply after staging cleanup, got %v, %v", plan, err)
			}
			if _, err := os.Lstat(staging); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("apply did not clean staging that appeared during planning: %v", err)
			}
		})
	}
}
