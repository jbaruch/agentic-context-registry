package realize

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func contentionContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

func claimTransactions(projectDirectory string) (*transactionClaim, error) {
	return claimTransactionsWithOps(context.Background(), projectDirectory, nil)
}

func claimTransactionsWithOps(ctx context.Context, projectDirectory string, injected *transactionClaimOps) (_ *transactionClaim, err error) {
	project, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return nil, claimError("open project directory for", transactionLockPath, err)
	}
	return acquireTransactions(ctx, project, injected)
}

func TestApplyRollsBackWhenRetainedInputDisappears(t *testing.T) {
	project := t.TempDir()
	writeFile(t, project, "retained.md", "original input")
	retained := filepath.Join(project, "retained.md")
	engine := newEngine(newPlanner(fakeGitInspector{})).WithInputCheck(func() error {
		_, err := os.Stat(retained)
		return err
	})
	original := transactionRenameHook
	t.Cleanup(func() { transactionRenameHook = original })
	transactionRenameHook = func(path string) {
		if path == "generated.md" {
			if err := os.Remove(retained); err != nil {
				t.Fatal(err)
			}
		}
	}
	intents := []Intent{testIntent("generated.md", "generated", OwnershipGenerated)}
	_, err := engine.Run(project, testLedger(), intents, ModeApply, func(Ledger) error { return nil })
	if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("expected rollback after the retained input disappeared, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(project, "generated.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("generated output survived rollback: %v", err)
	}
}

func TestApplyClaimAfterProjectMoves(t *testing.T) {
	for _, fixture := range []struct {
		name        string
		replacement bool
		cause       error
	}{
		{"missing owner path", false, os.ErrNotExist},
		{"replacement with pending journal", true, errTransactionClaimChanged},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			parent := t.TempDir()
			project, moved, other := filepath.Join(parent, "project"), filepath.Join(parent, "moved"), filepath.Join(parent, "other")
			writeFile(t, project, "notes.md", "owner notes\n")
			ownerBefore := treeSnapshot(t, project)
			var otherBefore = treeSnapshot(t, project)
			if fixture.replacement {

				writeFile(t, other, "notes.md", "earlier notes\n")
				writeFile(t, other, transactionLockPath, "borrowed lock\n")
				seedInterruptedJournal(t, other, "notes.md", []byte("newer notes\n"))
				otherBefore = treeSnapshot(t, other)
			}

			original := beforeApplyClaim
			t.Cleanup(func() { beforeApplyClaim = original })
			beforeApplyClaim = func() {
				if err := os.Rename(project, moved); err != nil {
					t.Fatal(err)
				}
				if fixture.replacement {
					if err := os.Rename(other, project); err != nil {
						t.Fatal(err)
					}
				}
			}
			engine := newEngine(newPlanner(fakeGitInspector{}))
			intents := []Intent{testIntent("generated.md", "generated\n", OwnershipGenerated)}
			finalize := func(Ledger) error { return nil }
			_, err := engine.Run(project, testLedger(), intents, ModeApply, finalize)
			if !errors.Is(err, fixture.cause) || strings.Contains(err.Error(), parent) ||
				!strings.Contains(err.Error(), "owning project") || strings.Contains(err.Error(), "rolled back") {
				t.Fatalf("expected a path-free owner retry, got %v", err)
			}
			if fixture.replacement && !reflect.DeepEqual(otherBefore, treeSnapshot(t, project)) || !reflect.DeepEqual(ownerBefore, treeSnapshot(t, moved)) {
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
		})
	}
}

func TestApplyProjectRenameRetiresOnlyCurrentClaim(t *testing.T) {
	for _, fixture := range []struct{ boundary, existing string }{
		{"after planning", "none"},
		{"after planning", ".agents"},
		{"after flock", "none"},
		{"after flock", transactionDirectory},
		{"after flock", transactionLockPath},
		{"during retirement", "none"},
		{"during retirement", transactionLockPath},
	} {
		t.Run(fixture.boundary+"/"+fixture.existing, func(t *testing.T) {
			parent := t.TempDir()
			project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
			writeFile(t, project, "AGENTS.md", "# Before\n")
			if err := os.Symlink("AGENTS.md", filepath.Join(project, "alias")); err != nil {
				t.Fatal(err)
			}
			switch fixture.existing {
			case ".agents", transactionDirectory:
				if err := os.MkdirAll(filepath.Join(project, fixture.existing), 0o750); err != nil {
					t.Fatal(err)
				}
			case transactionLockPath:
				writeFile(t, project, fixture.existing, "existing lock\n")
			}
			before := treeSnapshot(t, project)
			engine := newEngine(newPlanner(fakeGitInspector{}))
			current := testLedger()
			intents := []Intent{testIntent("new.md", "# Generated\n", OwnershipGenerated)}
			finalized, renamed := false, false
			rename := func() {
				if !renamed {
					if err := os.Rename(project, moved); err != nil {
						t.Fatal(err)
					}
					renamed = true
				}
			}
			finalize := func(planned Ledger) ([]StateFile, error) {
				finalized = true
				if fixture.boundary == "during retirement" {
					return nil, nil
				}
				if fixture.boundary == "after flock" {
					t.Fatal("interrupted acquisition reached finalization")
				}
				if len(planned.Targets) != 1 || planned.Targets[0].Path != "new.md" {
					t.Fatalf("expected already planned new.md, got %+v", planned.Targets)
				}
				rename()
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
			if fixture.boundary == "after flock" {
				ops.lock = func(fd uintptr, acquire bool) error {
					if err := setTransactionLock(fd, acquire); err != nil {
						return err
					}
					if acquire {
						if err := os.Rename(project, moved); err != nil {
							t.Fatal(err)
						}
					}
					return nil
				}
			}
			if fixture.boundary == "during retirement" {
				intents = nil
				if fixture.existing == transactionLockPath {
					ops.lock = func(fd uintptr, acquire bool) error {
						if !acquire && finalized {
							rename()
						}
						return setTransactionLock(fd, acquire)
					}
				} else {
					ops.lstat = func(root *os.Root, name string) (os.FileInfo, error) {
						info, err := root.Lstat(name)
						if err == nil && finalized && name == filepath.Base(transactionLockPath) {
							rename()
						}
						return info, err
					}
				}
			}
			plan, err := engine.RunStateFiles(t.Context(), project, current, current, intents, ModeApply, finalize)
			if fixture.boundary == "during retirement" {
				if err != nil || plan.HasChanges() || !renamed {
					t.Fatalf("converged apply: changes=%t, renamed=%t, error=%v", plan.HasChanges(), renamed, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), want) ||
				!strings.Contains(err.Error(), "--project") || strings.Contains(err.Error(), parent) {
				t.Fatalf("want path-free missing-project failure, got %v", err)
			}
			if after := treeSnapshot(t, moved); !reflect.DeepEqual(before, after) {
				t.Fatalf("refusal changed the moved tree: before=%v, after=%v", before, after)
			}
			if err := os.Rename(moved, project); err != nil {
				t.Fatal(err)
			}
			if fixture.boundary == "during retirement" {
				if err := RecoverTransactions(t.Context(), project); err != nil {
					t.Fatalf("retry after restoring project: %v", err)
				}
				if after := treeSnapshot(t, project); !reflect.DeepEqual(before, after) {
					t.Fatalf("retry changed claim scaffolding: before=%v, after=%v", before, after)
				}
				return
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

func closeTestClaim(t *testing.T, claim *transactionClaim) {
	t.Helper()
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
}

func requireBusyClaim(t *testing.T, project string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	claim, err := claimTransactionsWithOps(ctx, project, nil)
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
	for _, fixture := range []struct {
		name                       string
		replacement, owner, retire bool
	}{
		{"missing path", false, false, false},
		{"replaced path", true, false, false},
		{"creator lost flock", false, true, false},
		{"stale contender meets successor", true, true, true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			project := t.TempDir()
			lockName := filepath.Join(project, transactionLockPath)
			ops := defaultTransactionClaimOps()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first := true
			disposed := false
			var stale os.FileInfo
			var owner, holder *transactionClaim
			if fixture.retire {
				var err error
				holder, err = claimTransactions(project)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { closeTestClaim(t, holder) })
			}
			ops.lock = func(fd uintptr, acquire bool) error {
				if fixture.owner && acquire && first {
					if holder != nil {
						closeTestClaim(t, holder)
					}
					var err error
					owner, err = claimTransactions(project)
					if err != nil {
						return err
					}
					t.Cleanup(func() { closeTestClaim(t, owner) })
					first = false
				}
				err := setTransactionLock(fd, acquire)
				if acquire && isTransactionLockBusy(err) {
					cancel()
				}
				if err == nil && acquire && first {
					first = false
					stale, err = os.Stat(lockName)
					if err != nil {
						return err
					}
					if err := os.Remove(lockName); err != nil {
						return err
					}
					if fixture.replacement {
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
			claim, err := claimTransactionsWithOps(ctx, project, &ops)
			if fixture.owner {
				if claim != nil {
					closeTestClaim(t, claim)
					t.Fatal("contender acquired a claim with another live owner")
				}
				var busy *TransactionBusyError
				if !errors.As(err, &busy) || owner == nil || !disposed {
					t.Fatalf("contender = %v, owner=%v, disposed=%t", err, owner != nil, disposed)
				}
				requireBusyClaim(t, project)
				return
			}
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
			if fixture.replacement && os.SameFile(stale, current) {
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
			claim, err := claimTransactionsWithOps(t.Context(), project, &ops)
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
	for _, state := range []string{"missing", "replacement", "journal", "empty-parent", "successor at unlock"} {
		t.Run(state, func(t *testing.T) {
			project := t.TempDir()
			parent := filepath.Join(project, ".agents")
			if err := os.Mkdir(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			ops := defaultTransactionClaimOps()
			var successor *transactionClaim
			if state == "successor at unlock" {
				ops.lock = func(fd uintptr, acquire bool) error {
					err := setTransactionLock(fd, acquire)
					if err == nil && !acquire {
						successor, err = claimTransactions(project)
					}
					return err
				}
			}
			claim, err := claimTransactionsWithOps(t.Context(), project, &ops)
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
			if state == "successor at unlock" {
				if successor == nil {
					t.Fatal("successor never acquired")
				}
				defer closeTestClaim(t, successor)
				requireBusyClaim(t, project)
			}
			if _, err := os.Stat(parent); err != nil {
				t.Fatalf("removed caller parent: %v", err)
			}
		})
	}
}

// The outer claim must cover acquisition through retirement of the transient
// claim, including the point where .lock no longer exists.
func TestClaimProductionCallersNeverOverlap(t *testing.T) {
	for _, schedule := range []string{"acquire", "release"} {
		t.Run(schedule, func(t *testing.T) { testClaimProductionSchedule(t, schedule) })
	}
}

func testClaimProductionSchedule(t *testing.T, schedule string) {
	project := t.TempDir()
	const name = "note.md"
	if err := os.WriteFile(filepath.Join(project, name), []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	edits := []FileTransactionEdit{{Path: name, Operation: "splice", Before: []byte("before\n"), After: []byte("after\n"), BeforeMode: 0o600, AfterMode: 0o600}}
	ops := defaultTransactionClaimOps()
	var contenderErr error
	ops.lock = func(fd uintptr, acquire bool) error {
		if err := setTransactionLock(fd, acquire); err != nil {
			return err
		}
		if (schedule == "release") == !acquire {
			root, err := OpenProjectRoot(project)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			synctest.Test(t, func(t *testing.T) {
				contenderErr = ApplyRootFileTransaction(contentionContext(t), root, edits)
			})
		}
		return nil
	}
	engine := newEngine(newPlanner(fakeGitInspector{}))
	engine.claimOps = &ops
	if _, err := engine.Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, nil); err != nil {
		t.Fatal(err)
	}
	var busy *TransactionBusyError
	if !errors.As(contenderErr, &busy) || readFile(t, project, name) != "before\n" {
		t.Fatalf("competing transaction did not preserve the file: %v", contenderErr)
	}
	if err := ApplyFileTransaction(project, edits); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, project, name); got != "after\n" {
		t.Fatalf("successor not applied: %q", got)
	}
}

func TestClaimRetryExhaustionAndDisposalFailures(t *testing.T) {
	for _, phase := range []string{"missing-path", "directory-turnover", "unlock-and-close", "stat-and-close", "flock-and-close", "unlink", "rmdir", "close"} {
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
			ops.lock = func(fd uintptr, acquire bool) error {
				if phase == "flock-and-close" {
					return syscall.ENOLCK
				}
				if !acquire && phase == "unlock-and-close" {
					return injectedUnlock
				}
				err := setTransactionLock(fd, acquire)
				if err == nil && acquire && (phase == "missing-path" || phase == "unlock-and-close") {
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
				if strings.HasSuffix(phase, "close") {
					return errors.Join(err, injectedClose)
				}
				return err
			}
			injectedRemove := errors.New("remove failure")
			ops.remove = func(root *os.Root, name string) error {
				if phase == "unlink" && name == filepath.Base(transactionLockPath) ||
					phase == "rmdir" && name == transactionDirectory {
					return injectedRemove
				}
				return root.Remove(name)
			}
			claim, err := claimTransactionsWithOps(t.Context(), project, &ops)
			if phase == "unlink" || phase == "rmdir" || phase == "close" {
				if err != nil {
					t.Fatal(err)
				}
				err = claim.Close()
				want := injectedRemove
				if phase == "close" {
					want = injectedClose
				}
				if !errors.Is(err, want) || strings.Contains(err.Error(), project) || opens != 1 || closes != 1 {
					t.Fatalf("claim retirement error=%v, opened=%d, closed=%d", err, opens, closes)
				}
				return
			}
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
	for _, fixture := range []struct {
		name, caller string
		pending      bool
	}{
		{"engine with invalid journal", "engine", true},
		{"engine with no pending journal", "engine", false},
		{"recovery with invalid journal", "recovery", true},
		{"file transaction with invalid journal", "file-transaction", true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			project := t.TempDir()
			journal := filepath.Join(project, transactionDirectory, "pending")
			if fixture.pending {
				if err := os.MkdirAll(journal, 0o700); err != nil {
					t.Fatal(err)
				}
				// Recovery fails in each real caller before it can mutate this bad journal.
				if err := os.WriteFile(filepath.Join(journal, journalManifestFilename), []byte("invalid"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ops := defaultTransactionClaimOps()
			unlockErr, closeErr := errors.New("unlock failed"), errors.New("close failed")
			closed := false
			ops.lock = func(fd uintptr, acquire bool) error {
				if !acquire {
					return unlockErr
				}
				return setTransactionLock(fd, acquire)
			}
			ops.close = func(f *os.File) error { closed = true; return errors.Join(f.Close(), closeErr) }
			var err error
			switch fixture.caller {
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
			if errors.As(err, &conflict) != fixture.pending || !errors.Is(err, unlockErr) || !errors.Is(err, closeErr) || !closed {
				t.Fatalf("caller lost joined failures: %v closed=%v", err, closed)
			}
			if fixture.pending {
				got, readErr := os.ReadFile(filepath.Join(journal, journalManifestFilename))
				if readErr != nil || string(got) != "invalid" {
					t.Fatalf("caller removed journal: %q %v", got, readErr)
				}
			}
		})
	}
}
