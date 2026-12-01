package realize

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestApplyProjectRenamedBeforeClaim(t *testing.T) {
	project := t.TempDir()
	moved := filepath.Join(t.TempDir(), "renamed")
	writeFile(t, project, "AGENTS.md", "# Before\n")
	before := treeSnapshot(t, project)
	engine := newEngine(newPlanner(fakeGitInspector{}))
	current := testLedger()
	intents := []Intent{testIntent("new.md", "# Generated\n", OwnershipGenerated)}
	finalize := func(Ledger) error { return nil }
	if _, err := engine.Run(project, current, intents, ModeDryRun, finalize); err != nil {
		t.Fatal(err)
	}
	original := beforeApplyClaim
	t.Cleanup(func() { beforeApplyClaim = original })
	beforeApplyClaim = func() {
		if err := os.Rename(project, moved); err != nil {
			t.Fatal(err)
		}
	}
	_, err := engine.Run(project, current, intents, ModeApply, finalize)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("apply error = %v, want missing project", err)
	}
	for _, want := range []string{transactionLockPath, "retry in the owning project"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("diagnostic %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), project) || strings.Contains(err.Error(), moved) {
		t.Errorf("diagnostic exposed a host path: %v", err)
	}
	if !reflect.DeepEqual(before, treeSnapshot(t, moved)) {
		t.Fatal("refusal changed the moved project tree")
	}
	_, err = engine.Run(project, current, intents, ModeCheck, finalize)
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), `open project directory for realization planning in project "."`) ||
		strings.Contains(err.Error(), project) || strings.Contains(err.Error(), moved) {
		t.Errorf("check after rename = %v, want project-relative planning failure", err)
	}
	if err := os.Rename(moved, project); err != nil {
		t.Fatal(err)
	}
	beforeApplyClaim = original
	if _, err := engine.Run(project, current, intents, ModeApply, finalize); err != nil {
		t.Fatalf("apply after restoring project: %v", err)
	}
}

func TestApplyClaimAfterProjectMoves(t *testing.T) {
	parent := t.TempDir()
	project, moved, other := filepath.Join(parent, "project"), filepath.Join(parent, "moved"), filepath.Join(parent, "other")
	writeFile(t, project, "notes.md", "owner notes\n")
	writeFile(t, other, "notes.md", "earlier notes\n")
	writeFile(t, other, transactionLockPath, "borrowed lock\n")
	seedInterruptedJournal(t, other, "notes.md", []byte("newer notes\n"))
	otherBefore, ownerBefore := treeSnapshot(t, other), treeSnapshot(t, project)

	original := beforeApplyClaim
	t.Cleanup(func() { beforeApplyClaim = original })
	beforeApplyClaim = func() {
		if err := os.Rename(project, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(other, project); err != nil {
			t.Fatal(err)
		}
	}
	engine := newEngine(newPlanner(fakeGitInspector{}))
	intents := []Intent{testIntent("generated.md", "generated\n", OwnershipGenerated)}
	finalize := func(Ledger) error { return nil }
	_, err := engine.Run(project, testLedger(), intents, ModeApply, finalize)
	if !errors.Is(err, errTransactionClaimChanged) || strings.Contains(err.Error(), parent) ||
		!strings.Contains(err.Error(), "owning project") || strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("expected a path-free owner retry, got %v", err)
	}
	if !reflect.DeepEqual(otherBefore, treeSnapshot(t, project)) || !reflect.DeepEqual(ownerBefore, treeSnapshot(t, moved)) {
		t.Fatal("claim refusal changed a checkout or its pending journal")
	}
	beforeApplyClaim = original
	plan, err := engine.Run(moved, testLedger(), intents, ModeApply, finalize)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Run(moved, plan.NextLedger, intents, ModeCheck, nil); err != nil {
		t.Fatalf("check after retry in the owner: %v", err)
	}
}

func TestApplyProjectRenameRetiresOnlyCurrentClaim(t *testing.T) {
	for _, boundary := range []string{"after planning", "after flock"} {
		for _, existing := range []string{"none", ".agents", transactionDirectory, transactionLockPath} {
			t.Run(boundary+"/"+existing, func(t *testing.T) {
				parent := t.TempDir()
				project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
				writeFile(t, project, "AGENTS.md", "# Before\n")
				if err := os.Symlink("AGENTS.md", filepath.Join(project, "alias")); err != nil {
					t.Fatal(err)
				}
				switch existing {
				case ".agents", transactionDirectory:
					if err := os.MkdirAll(filepath.Join(project, existing), 0o750); err != nil {
						t.Fatal(err)
					}
				case transactionLockPath:
					writeFile(t, project, existing, "existing lock\n")
				}
				before := treeSnapshot(t, project)
				engine := newEngine(newPlanner(fakeGitInspector{}))
				current := testLedger()
				intents := []Intent{testIntent("new.md", "# Generated\n", OwnershipGenerated)}
				finalize := func(planned Ledger) ([]StateFile, error) {
					if boundary == "after flock" {
						t.Fatal("interrupted acquisition reached finalization")
					}
					if len(planned.Targets) != 1 || planned.Targets[0].Path != "new.md" {
						t.Fatalf("expected already planned new.md, got %+v", planned.Targets)
					}
					if err := os.Rename(project, moved); err != nil {
						t.Fatal(err)
					}
					return nil, nil
				}
				want := `verify directory for transaction claim ` + transactionLockPath + ` in project "."`
				ops := defaultTransactionClaimOps()
				ops.remove = func(root *os.Root, name string) error {
					claimPath := name
					if name == filepath.Base(transactionLockPath) {
						claimPath = transactionLockPath
					}
					if _, existed := before[claimPath]; existed {
						t.Errorf("attempted to remove pre-existing claim entry %s", claimPath)
					}
					return root.Remove(name)
				}
				engine.claimOps = &ops
				if boundary == "after flock" {
					ops.flock = func(fd, operation int) error {
						if err := syscall.Flock(fd, operation); err != nil {
							return err
						}
						if operation != syscall.LOCK_UN {
							if err := os.Rename(project, moved); err != nil {
								t.Fatal(err)
							}
						}
						return nil
					}
				}
				_, err := engine.RunStateFiles(t.Context(), project, current, current, intents, ModeApply, finalize)
				if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), want) ||
					!strings.Contains(err.Error(), "--project") || strings.Contains(err.Error(), parent) {
					t.Fatalf("want path-free missing-project failure, got %v", err)
				}
				if after := treeSnapshot(t, moved); !reflect.DeepEqual(before, after) {
					t.Fatalf("refusal changed the moved tree: before=%v, after=%v", before, after)
				}
				if err := os.Rename(moved, project); err != nil {
					t.Fatal(err)
				}
				engine.claimOps = nil
				if _, err := engine.RunStateFiles(t.Context(), project, current, current, intents, ModeApply, func(Ledger) ([]StateFile, error) { return nil, nil }); err != nil {
					t.Fatalf("apply after restoring project name: %v", err)
				}
				if got := readFile(t, project, "new.md"); got != "# Generated\n" {
					t.Errorf("retry generated %q", got)
				}
			})
		}
	}
}

func TestProjectRenameBeforeJournalRetirement(t *testing.T) {
	parent := t.TempDir()
	project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
	writeFile(t, project, "keep.md", "before\n")
	writeFile(t, project, transactionDirectory+"/keep", "existing transaction directory\n")
	var replacement map[string]treeEntry
	originalHook := transactionRenameHook
	t.Cleanup(func() { transactionRenameHook = originalHook })
	transactionRenameHook = func(name string) {
		if name == "new.md" {
			if err := os.Rename(project, moved); err != nil {
				t.Fatal(err)
			}
			writeFile(t, project, "unrelated.md", "replacement\n")
			replacement = treeSnapshot(t, project)
		}
	}
	_, err := NewEngine().RunStateFiles(t.Context(), project, testLedger(), Ledger{},
		[]Intent{testIntent("new.md", "generated\n", OwnershipGenerated)}, ModeApply,
		func(Ledger) ([]StateFile, error) { return nil, nil })
	if !errors.Is(err, errTransactionClaimChanged) {
		t.Fatalf("apply returned %v, want changed project binding", err)
	}
	for _, want := range []string{"was not confirmed", transactionDirectory + "/", "retry the mutating command in the owning project", "--project"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("diagnostic %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), parent) || strings.Contains(err.Error(), "rolled back") {
		t.Errorf("diagnostic exposed the old path or claimed rollback: %v", err)
	}
	if got := readFile(t, moved, "new.md"); got != "generated\n" {
		t.Fatalf("target after interrupted completion = %q", got)
	}
	var pending *PendingTransactionError
	if _, err := inspectTransactions(moved); !errors.As(err, &pending) {
		t.Fatalf("moved owner should have a pending journal, got %v", err)
	}
	if got := treeSnapshot(t, project); !reflect.DeepEqual(got, replacement) {
		t.Fatalf("old pathname replacement changed: %v", got)
	}
	transactionRenameHook = originalHook
	if err := RecoverTransactions(t.Context(), moved); err != nil {
		t.Fatalf("retry in owner: %v", err)
	}
	if _, err := os.Stat(filepath.Join(moved, "new.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owner retry didn't roll back the target: %v", err)
	}
	if got := readFile(t, moved, transactionDirectory+"/keep"); got != "existing transaction directory\n" {
		t.Fatalf("retry changed pre-existing scaffolding: %q", got)
	}
}

func TestClaimRetirementAfterProjectRename(t *testing.T) {
	for _, name := range []string{"original lock", "replacement lock"} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
			writeFile(t, project, "AGENTS.md", "# Before\n")
			before := treeSnapshot(t, project)
			claim, err := claimTransactions(project)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { closeTestClaim(t, claim) })
			if err := os.Rename(project, moved); err != nil {
				t.Fatal(err)
			}
			writeFile(t, project, transactionLockPath, "unrelated project\n")
			unrelated := treeSnapshot(t, project)
			replaceLock := name == "replacement lock"
			if replaceLock {
				if err := os.Remove(filepath.Join(moved, transactionLockPath)); err != nil {
					t.Fatal(err)
				}
				writeFile(t, moved, transactionLockPath, "replacement in moved project\n")
				before = treeSnapshot(t, moved)
			}
			closeTestClaim(t, claim)
			if !reflect.DeepEqual(unrelated, treeSnapshot(t, project)) {
				t.Error("retirement changed the unrelated project tree")
			}
			if !reflect.DeepEqual(before, treeSnapshot(t, moved)) {
				t.Error("retirement left claim state or changed the replacement lock in the moved tree")
			}
		})
	}
}

func TestApplyProjectRenameDuringClaimRetirement(t *testing.T) {
	for _, test := range []struct {
		name, existing string
	}{
		{"new claim", ""},
		{"fresh lock in existing directory", transactionDirectory},
		{"borrowed lock", transactionLockPath},
	} {
		t.Run(test.name, func(t *testing.T) {
			parent := t.TempDir()
			project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
			writeFile(t, project, "AGENTS.md", "# Before\n")
			if err := os.Symlink("AGENTS.md", filepath.Join(project, "alias")); err != nil {
				t.Fatal(err)
			}
			switch test.existing {
			case transactionDirectory:
				if err := os.MkdirAll(filepath.Join(project, transactionDirectory), 0o750); err != nil {
					t.Fatal(err)
				}
			case transactionLockPath:
				writeFile(t, project, transactionLockPath, "existing lock\n")
			}
			before := treeSnapshot(t, project)
			finalized, renamed := false, false
			rename := func() {
				if finalized && !renamed {
					if err := os.Rename(project, moved); err != nil {
						t.Fatal(err)
					}
					renamed = true
				}
			}
			ops := defaultTransactionClaimOps()
			if test.existing == transactionLockPath {
				ops.flock = func(fd, operation int) error {
					if operation == syscall.LOCK_UN {
						rename()
					}
					return syscall.Flock(fd, operation)
				}
			} else {
				ops.lstat = func(root *os.Root, name string) (os.FileInfo, error) {
					info, err := root.Lstat(name)
					if err == nil && name == filepath.Base(transactionLockPath) {
						rename()
					}
					return info, err
				}
			}
			engine := newEngine(newPlanner(fakeGitInspector{}))
			engine.claimOps = &ops
			current := testLedger()
			plan, err := engine.RunStateFiles(t.Context(), project, current, current, nil, ModeApply, func(Ledger) ([]StateFile, error) {
				finalized = true
				return nil, nil
			})
			if err != nil || plan.HasChanges() || !renamed {
				t.Fatalf("converged apply: changes=%t, renamed=%t, error=%v", plan.HasChanges(), renamed, err)
			}
			if after := treeSnapshot(t, moved); !reflect.DeepEqual(before, after) {
				t.Fatalf("retirement changed the moved tree: before=%v, after=%v", before, after)
			}
			if err := os.Rename(moved, project); err != nil {
				t.Fatal(err)
			}
			if err := RecoverTransactions(t.Context(), project); err != nil {
				t.Fatalf("retry after restoring project: %v", err)
			}
			if after := treeSnapshot(t, project); !reflect.DeepEqual(before, after) {
				t.Fatalf("retry changed claim scaffolding: before=%v, after=%v", before, after)
			}
		})
	}
}

func closeTestClaim(t *testing.T, claim *transactionClaim) {
	t.Helper()
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
}

func requireBusyClaim(t *testing.T, project string) {
	t.Helper()
	claim, err := claimTransactions(project)
	if claim != nil {
		closeTestClaim(t, claim)
	}
	var busy *TransactionBusyError
	if !errors.As(err, &busy) {
		t.Fatalf("overlapping mutation claim accepted: error = %v", err)
	}
}

func requireOnlyBorrowedTransactionLock(t *testing.T, project string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(project, transactionDirectory))
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(transactionLockPath) || !entries[0].Type().IsRegular() {
		t.Fatalf("want only a borrowed transaction lock, got %v, %v", entries, err)
	}
}

func TestClaimReleaseKeepsSuccessorExclusive(t *testing.T) {
	project := t.TempDir()
	ops := defaultTransactionClaimOps()
	var successor *transactionClaim
	ops.flock = func(fd, operation int) error {
		err := syscall.Flock(fd, operation)
		if err == nil && operation == syscall.LOCK_UN {
			successor, err = claimTransactions(project)
		}
		return err
	}
	holder, err := claimTransactionsWithOps(project, &ops)
	if err != nil {
		t.Fatal(err)
	}
	// The holder has finished all mutations. A successor enters at unlock.
	closeTestClaim(t, holder)
	if successor == nil {
		t.Fatal("successor never acquired")
	}
	defer closeTestClaim(t, successor)
	requireBusyClaim(t, project)
}

func TestClaimFailedCreatorCannotDetachOwner(t *testing.T) {
	project := t.TempDir()
	ops := defaultTransactionClaimOps()
	var owner *transactionClaim
	ops.flock = func(fd, operation int) error {
		var err error
		owner, err = claimTransactions(project)
		if err != nil {
			return err
		}
		return syscall.Flock(fd, operation)
	}
	failed, err := claimTransactionsWithOps(project, &ops)
	if failed != nil {
		closeTestClaim(t, failed)
	}
	var busy *TransactionBusyError
	if !errors.As(err, &busy) {
		t.Fatalf("failed creator = %v", err)
	}
	defer closeTestClaim(t, owner)
	requireBusyClaim(t, project)
}

func TestClaimOpenedBeforeRetirementCannotEnterMutation(t *testing.T) {
	project := t.TempDir()
	holder, err := claimTransactions(project)
	if err != nil {
		t.Fatal(err)
	}
	ops := defaultTransactionClaimOps()
	var successor *transactionClaim
	first := true
	ops.flock = func(fd, operation int) error {
		if first && operation != syscall.LOCK_UN {
			first = false
			closeTestClaim(t, holder)
			successor, err = claimTransactions(project)
			if err != nil {
				return err
			}
		}
		return syscall.Flock(fd, operation)
	}
	contender, err := claimTransactionsWithOps(project, &ops)
	if contender != nil {
		closeTestClaim(t, contender)
	}
	defer closeTestClaim(t, successor)
	var busy *TransactionBusyError
	if !errors.As(err, &busy) {
		t.Fatalf("detached contender entered mutation: %v", err)
	}
	requireBusyClaim(t, project)
}

func TestConvergedEnginePreservesAndReusesBorrowedClaim(t *testing.T) {
	project := t.TempDir()
	parent := filepath.Join(project, ".agents")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	registry := filepath.Join(parent, "registry.lock")
	content := []byte("existing registry bytes\n")
	if err := os.WriteFile(registry, content, 0o640); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(registry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(project, transactionDirectory), 0o750); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(project, transactionLockPath)
	if err := os.WriteFile(lockPath, []byte("existing lock\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	lockBefore, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	treeBefore := treeSnapshot(t, project)
	engine := newEngine(newPlanner(fakeGitInspector{}))
	ops := defaultTransactionClaimOps()
	ops.remove = func(_ *os.Root, name string) error {
		t.Errorf("attempted to remove pre-existing claim entry %s", name)
		return nil
	}
	engine.claimOps = &ops
	finalize := func(Ledger) ([]StateFile, error) {
		requireBusyClaim(t, project)
		return []StateFile{{Path: ".agents/registry.lock", Content: content, Mode: 0o640, BeforeExists: true, BeforeContent: content, BeforeMode: 0o640}}, nil
	}
	current := testLedger()
	for _, mode := range []Mode{ModeCheck, ModeDryRun, ModeApply, ModeApply} {
		var stateFinalizer StateFinalizer
		if mode == ModeApply {
			stateFinalizer = finalize
		}
		plan, err := engine.RunStateFiles(t.Context(), project, current, Ledger{}, nil, mode, stateFinalizer)
		if err != nil || plan.HasChanges() || len(plan.TransactionNotes) != 0 {
			t.Fatalf("converged %s = %#v, %v", mode, plan, err)
		}
	}
	after, err := os.Stat(registry)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(registry)
	if err != nil || string(got) != string(content) || !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("registry changed: before=%v after=%v bytes=%q err=%v", before, after, got, err)
	}
	lockAfter, err := os.Stat(lockPath)
	if err != nil || !os.SameFile(lockBefore, lockAfter) {
		t.Fatalf("borrowed lock was replaced: after=%v err=%v", lockAfter, err)
	}
	if treeAfter := treeSnapshot(t, project); !reflect.DeepEqual(treeBefore, treeAfter) {
		t.Fatalf("claim scaffolding changed: before=%v, after=%v", treeBefore, treeAfter)
	}
}

func TestClaimMissingAndReplacedPathRetry(t *testing.T) {
	for _, replacement := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "replaced"}[replacement], func(t *testing.T) {
			project := t.TempDir()
			lockName := filepath.Join(project, transactionLockPath)
			ops := defaultTransactionClaimOps()
			first := true
			disposed := false
			var stale os.FileInfo
			ops.flock = func(fd, operation int) error {
				err := syscall.Flock(fd, operation)
				if err == nil && operation != syscall.LOCK_UN && first {
					first = false
					stale, err = os.Stat(lockName)
					if err != nil {
						return err
					}
					if err := os.Remove(lockName); err != nil {
						return err
					}
					if replacement {
						return os.WriteFile(lockName, nil, 0o600)
					}
				}
				return err
			}
			opens := 0
			ops.open = func(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
				opens++
				if opens > 1 && !disposed {
					t.Error("retried before closing stale descriptor")
				}
				return root.OpenFile(name, flags, mode)
			}
			ops.close = func(f *os.File) error { disposed = true; return f.Close() }
			claim, err := claimTransactionsWithOps(project, &ops)
			if err != nil {
				t.Fatal(err)
			}
			defer closeTestClaim(t, claim)
			current, err := claim.file.Stat()
			if err != nil {
				t.Fatal(err)
			}
			// In the missing case inode reuse after disposal is allowed, so prove a
			// new open and current identity instead of requiring a different number.
			named, err := os.Stat(lockName)
			if err != nil || !os.SameFile(current, named) || opens != 2 {
				t.Fatalf("retry did not bind current path: opens=%d err=%v", opens, err)
			}
			if replacement && os.SameFile(stale, current) {
				t.Fatal("accepted replaced inode")
			}
			requireBusyClaim(t, project)
		})
	}
}

func TestClaimDirectoryTurnover(t *testing.T) {
	for _, boundary := range []string{"parent-mkdir", "transaction-mkdir", "open", "successor-before-rmdir", "successor-after-rmdir"} {
		t.Run(boundary, func(t *testing.T) {
			project := t.TempDir()
			ops := defaultTransactionClaimOps()
			var successor *transactionClaim
			fired := false
			ops.mkdir = func(root *os.Root, name string, mode os.FileMode) error {
				match := boundary == "parent-mkdir" && filepath.Base(name) == ".agents" || boundary == "transaction-mkdir" && filepath.Base(name) == ".acr-transactions"
				if match && !fired {
					fired = true
					// The other creator wins mkdir; acquisition must revalidate EEXIST.
					if err := root.Mkdir(name, mode); err != nil {
						return err
					}
				}
				return root.Mkdir(name, mode)
			}
			ops.open = func(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
				if boundary == "open" && !fired {
					fired = true
					if err := os.Remove(root.Name()); err != nil {
						return nil, err
					}
				}
				return root.OpenFile(name, flags, mode)
			}
			ops.remove = func(root *os.Root, name string) error {
				if filepath.Base(name) == ".acr-transactions" && !fired && (boundary == "successor-before-rmdir" || boundary == "successor-after-rmdir") {
					fired = true
					if boundary == "successor-after-rmdir" {
						if err := root.Remove(name); err != nil {
							return err
						}
					}
					var err error
					successor, err = claimTransactions(project)
					if err != nil {
						return err
					}
				}
				return root.Remove(name)
			}
			claim, err := claimTransactionsWithOps(project, &ops)
			if err != nil {
				t.Fatal(err)
			}
			closeTestClaim(t, claim)
			if !fired {
				t.Fatal("schedule never ran")
			}
			if successor != nil {
				defer closeTestClaim(t, successor)
				requireBusyClaim(t, project)
			} else if err := RecoverTransactions(t.Context(), project); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestClaimRetirementPreservesReplacementAndJournal(t *testing.T) {
	for _, state := range []string{"missing", "replacement", "journal", "empty-parent"} {
		t.Run(state, func(t *testing.T) {
			project := t.TempDir()
			parent := filepath.Join(project, ".agents")
			if err := os.Mkdir(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			claim, err := claimTransactions(project)
			if err != nil {
				t.Fatal(err)
			}
			lockName := filepath.Join(project, transactionLockPath)
			var preserved string
			switch state {
			case "missing":
				if err := os.Remove(lockName); err != nil {
					t.Fatal(err)
				}
			case "replacement":
				if err := os.Remove(lockName); err != nil {
					t.Fatal(err)
				}
				preserved = lockName
			case "journal":
				preserved = filepath.Join(project, transactionDirectory, "pending", "manifest.json")
				if err := os.Mkdir(filepath.Dir(preserved), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if preserved != "" {
				if err := os.WriteFile(preserved, []byte("retain\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			closeTestClaim(t, claim)
			closeTestClaim(t, claim) // idempotent, including after path retirement
			if preserved != "" {
				got, err := os.ReadFile(preserved)
				if err != nil || string(got) != "retain\n" {
					t.Fatalf("removed foreign state: %q %v", got, err)
				}
			}
			if _, err := os.Stat(parent); err != nil {
				t.Fatalf("removed caller parent: %v", err)
			}
		})
	}
}

// Run real mutation callers across the old unlock/unlink window. The pipe-like
// channels hold B in AfterEdit while A finishes Close and C attempts mutation.
func TestClaimProductionCallersNeverOverlap(t *testing.T) {
	for _, schedule := range []string{"release", "failed-creator"} {
		t.Run(schedule, func(t *testing.T) { testClaimProductionSchedule(t, schedule) })
	}
}

func testClaimProductionSchedule(t *testing.T, schedule string) {
	project := t.TempDir()
	edit := func(name string) FileTransactionEdit {
		if err := os.WriteFile(filepath.Join(project, name), []byte("before\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return FileTransactionEdit{Path: name, Operation: "splice", Before: []byte("before\n"), After: []byte("after\n"), BeforeMode: 0o600, AfterMode: 0o600}
	}
	bEdit, cEdit := edit("b.md"), edit("c.md")
	entered := make(chan struct{})
	resume := make(chan struct{})
	finished := make(chan error, 1)
	var active atomic.Int32
	var overlap atomic.Bool
	ops := defaultTransactionClaimOps()
	startSuccessor := func() {
		go func() {
			signalled := false
			err := ApplyFileTransactionWithHooks(project, []FileTransactionEdit{bEdit}, nil, FileTransactionHooks{
				TransactionID: func() (string, error) { return "successor-b", nil },
				AfterEdit: func(int, FileTransactionEdit) error {
					if active.Add(1) != 1 {
						overlap.Store(true)
					}
					close(entered)
					signalled = true
					<-resume
					active.Add(-1)
					return nil
				},
			})
			if !signalled {
				close(entered)
			}
			finished <- err
		}()
		<-entered
	}
	ops.flock = func(fd, operation int) error {
		if schedule == "failed-creator" && operation != syscall.LOCK_UN {
			startSuccessor()
		}
		if err := syscall.Flock(fd, operation); err != nil {
			return err
		}
		if schedule == "release" && operation == syscall.LOCK_UN {
			startSuccessor()
		}
		return nil
	}
	engine := newEngine(newPlanner(fakeGitInspector{}))
	engine.claimOps = &ops
	_, holderErr := engine.Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, nil)
	cErr := ApplyFileTransactionWithHooks(project, []FileTransactionEdit{cEdit}, nil, FileTransactionHooks{
		TransactionID: func() (string, error) { return "contender-c", nil },
		BeforeEdit: func(int, FileTransactionEdit) error {
			if active.Add(1) != 1 {
				overlap.Store(true)
			}
			active.Add(-1)
			return nil
		},
	})
	close(resume)
	bErr := <-finished
	var busy *TransactionBusyError
	holderOK := holderErr == nil
	if schedule == "failed-creator" {
		holderOK = errors.As(holderErr, &busy)
	}
	if !holderOK || bErr != nil || !errors.As(cErr, &busy) || overlap.Load() {
		t.Fatalf("mutation overlap=%v holder=%v successor=%v contender=%v", overlap.Load(), holderErr, bErr, cErr)
	}
	if got := readFile(t, project, "b.md"); got != "after\n" {
		t.Fatalf("successor not applied: %q", got)
	}
	if got := readFile(t, project, "c.md"); got != "before\n" {
		t.Fatalf("contender mutated: %q", got)
	}
}

func TestClaimErrorsRetainCausesAndDisposeDescriptors(t *testing.T) {
	for _, phase := range []string{"parent-stat", "mkdir", "transaction-stat", "path-stat", "open", "descriptor-stat", "locked-stat", "locked-path-stat", "flock", "eintr", "retire-stat", "retire-path-stat", "unlink", "rmdir", "parent-retire-stat", "unlock", "close"} {
		t.Run(phase, func(t *testing.T) {
			project := t.TempDir()
			ops := defaultTransactionClaimOps()
			injected := errors.New("injected filesystem failure")
			if phase == "eintr" {
				injected = syscall.EINTR
			}
			acquired, retiring := false, false
			opened, closed, stats := 0, 0, 0
			lstat := ops.lstat
			ops.lstat = func(root *os.Root, name string) (os.FileInfo, error) {
				fail := phase == "parent-stat" && filepath.Base(name) == ".agents" || phase == "transaction-stat" && filepath.Base(name) == ".acr-transactions" || phase == "path-stat" && filepath.Base(name) == ".lock" || phase == "locked-path-stat" && acquired || phase == "retire-path-stat" && retiring || phase == "parent-retire-stat" && retiring && filepath.Base(name) == ".agents"
				if fail {
					return nil, injected
				}
				return lstat(root, name)
			}
			ops.mkdir = func(root *os.Root, name string, mode os.FileMode) error {
				if phase == "mkdir" {
					return injected
				}
				return root.Mkdir(name, mode)
			}
			ops.open = func(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
				if phase == "open" {
					return nil, injected
				}
				f, err := root.OpenFile(name, flags, mode)
				if err == nil {
					opened++
				}
				return f, err
			}
			ops.stat = func(f *os.File) (os.FileInfo, error) {
				stats++
				if phase == "descriptor-stat" && stats == 1 || phase == "locked-stat" && acquired || phase == "retire-stat" && retiring {
					return nil, injected
				}
				return f.Stat()
			}
			ops.flock = func(fd, operation int) error {
				if operation != syscall.LOCK_UN && (phase == "flock" || phase == "eintr") {
					return injected
				}
				if operation == syscall.LOCK_UN && phase == "unlock" {
					return injected
				}
				err := syscall.Flock(fd, operation)
				if err == nil && operation != syscall.LOCK_UN {
					acquired = true
				}
				return err
			}
			ops.close = func(f *os.File) error {
				closed++
				err := f.Close()
				if phase == "close" {
					return errors.Join(err, injected)
				}
				return err
			}
			ops.remove = func(root *os.Root, name string) error {
				if phase == "unlink" && name == filepath.Base(transactionLockPath) || phase == "rmdir" && name == transactionDirectory {
					return injected
				}
				return root.Remove(name)
			}
			claim, err := claimTransactionsWithOps(project, &ops)
			if err == nil {
				retiring = true
				err = claim.Close()
				closeTestClaim(t, claim)
			}
			location := transactionLockPath
			switch phase {
			case "parent-stat", "mkdir", "parent-retire-stat":
				location = ".agents:"
			case "transaction-stat", "rmdir":
				location = transactionDirectory + ":"
			}
			if !errors.Is(err, injected) || strings.Contains(err.Error(), project) || !strings.Contains(err.Error(), location) {
				t.Fatalf("lost contextual cause: %v", err)
			}
			if opened != closed {
				t.Fatalf("descriptor leak: opened=%d closed=%d", opened, closed)
			}
		})
	}
}

func TestClaimRetryExhaustionAndDisposalFailures(t *testing.T) {
	for _, phase := range []string{"missing-path", "directory-turnover", "unlock-and-close", "stat-and-close", "flock-and-close"} {
		t.Run(phase, func(t *testing.T) {
			project := t.TempDir()
			ops := defaultTransactionClaimOps()
			injectedUnlock := errors.New("unlock failure")
			injectedClose := errors.New("close failure")
			injectedStat := errors.New("stat failure")
			opens, closes := 0, 0
			ops.open = func(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
				if phase == "directory-turnover" {
					return nil, os.ErrNotExist
				}
				opens++
				return root.OpenFile(name, flags, mode)
			}
			ops.flock = func(fd, operation int) error {
				if phase == "flock-and-close" {
					return syscall.ENOLCK
				}
				if operation == syscall.LOCK_UN && phase == "unlock-and-close" {
					return injectedUnlock
				}
				err := syscall.Flock(fd, operation)
				if err == nil && operation != syscall.LOCK_UN {
					return os.Remove(filepath.Join(project, transactionLockPath))
				}
				return err
			}
			ops.stat = func(f *os.File) (os.FileInfo, error) {
				if phase == "stat-and-close" {
					return nil, injectedStat
				}
				return f.Stat()
			}
			ops.close = func(f *os.File) error {
				closes++
				err := f.Close()
				if strings.HasSuffix(phase, "-close") {
					return errors.Join(err, injectedClose)
				}
				return err
			}
			claim, err := claimTransactionsWithOps(project, &ops)
			if claim != nil {
				closeTestClaim(t, claim)
				t.Fatal("accepted unstable claim")
			}
			if err == nil || strings.Contains(err.Error(), project) || !strings.Contains(err.Error(), transactionLockPath) ||
				!strings.Contains(err.Error(), "retry after other mutations finish") {
				t.Fatalf("missing actionable failure: %v", err)
			}
			switch phase {
			case "missing-path":
				if !errors.Is(err, errTransactionClaimChanged) || opens != transactionClaimAttempts {
					t.Fatalf("unbounded/wrong retry: opens=%d err=%v", opens, err)
				}
			case "directory-turnover":
				if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "8 attempts") {
					t.Fatalf("retry lost ENOENT: %v", err)
				}
			default:
				if opens != 1 || !errors.Is(err, injectedClose) {
					t.Fatalf("retried after disposal failure: opens=%d err=%v", opens, err)
				}
				if phase == "unlock-and-close" && !errors.Is(err, injectedUnlock) || phase == "stat-and-close" && !errors.Is(err, injectedStat) || phase == "flock-and-close" && !errors.Is(err, syscall.ENOLCK) {
					t.Fatalf("lost primary error: %v", err)
				}
			}
			if opens != closes {
				t.Fatalf("descriptor leak: opens=%d closes=%d", opens, closes)
			}
		})
	}
}

func TestClaimCallersJoinPrimaryAndRetirementErrors(t *testing.T) {
	for _, caller := range []string{"engine", "recovery", "file-transaction"} {
		t.Run(caller, func(t *testing.T) {
			project := t.TempDir()
			journal := filepath.Join(project, transactionDirectory, "pending")
			if err := os.MkdirAll(journal, 0o700); err != nil {
				t.Fatal(err)
			}
			// Recovery fails in each real caller before it can mutate this bad journal.
			if err := os.WriteFile(filepath.Join(journal, journalManifestFilename), []byte("invalid"), 0o600); err != nil {
				t.Fatal(err)
			}
			ops := defaultTransactionClaimOps()
			unlockErr, closeErr := errors.New("unlock failed"), errors.New("close failed")
			closed := false
			ops.flock = func(fd, operation int) error {
				if operation == syscall.LOCK_UN {
					return unlockErr
				}
				return syscall.Flock(fd, operation)
			}
			ops.close = func(f *os.File) error { closed = true; return errors.Join(f.Close(), closeErr) }
			var err error
			switch caller {
			case "engine":
				engine := newEngine(newPlanner(fakeGitInspector{}))
				engine.claimOps = &ops
				_, err = engine.Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, nil)
			case "recovery":
				root, openErr := os.OpenRoot(project)
				if openErr != nil {
					t.Fatal(openErr)
				}
				defer root.Close()
				_, err = recoverTransactionsWithOps(t.Context(), root, &ops)
			case "file-transaction":
				err = ApplyFileTransactionWithHooks(project, nil, nil, FileTransactionHooks{claimOps: &ops})
			}
			var conflict *RecoveryConflictError
			if !errors.As(err, &conflict) || !errors.Is(err, unlockErr) || !errors.Is(err, closeErr) || !closed {
				t.Fatalf("caller lost joined failures: %v closed=%v", err, closed)
			}
			got, readErr := os.ReadFile(filepath.Join(journal, journalManifestFilename))
			if readErr != nil || string(got) != "invalid" {
				t.Fatalf("caller removed journal: %q %v", got, readErr)
			}
		})
	}
}
