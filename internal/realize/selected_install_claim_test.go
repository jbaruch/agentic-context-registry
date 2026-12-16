package realize

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
)

const (
	selectedInstallManifest = "agents.yaml"
	selectedInstallLock     = ".agents/registry.lock"
	selectedInstallID       = "selected-first-install"
)

func selectedInstallTestEdits(t *testing.T, project *os.Root) []FileTransactionEdit {
	t.Helper()
	const projectAfter = "schemaVersion: 9\nagents: [codex]\nfreshness: none\ndependencies:\n  - source: github:example/tools#alpha\n    requested: latest\n"
	const lockAfter = "schemaVersion: 7\ndependencies:\n  - source: github:example/tools#alpha\n    requested: latest\n"
	edits := []FileTransactionEdit{
		{Path: selectedInstallManifest, Operation: "splice", BeforeAbsent: true, After: []byte(projectAfter), AfterMode: 0o644},
		{Path: selectedInstallLock, Operation: "splice", BeforeAbsent: true, After: []byte(lockAfter), AfterMode: 0o644},
	}
	before, err := snapshotJournalFile(project, selectedInstallLock)
	if err != nil {
		t.Fatal(err)
	}
	edits[1].BeforeAbsent = !before.exists
	edits[1].Before = before.content
	edits[1].BeforeMode = uint32(before.mode.Perm())
	return edits
}

func TestSelectedInstallTransactionFencesStateWriter(t *testing.T) {
	injected := errors.New("injected failure after manifest publication")
	for _, test := range []struct {
		name     string
		applyErr error
		nested   bool
	}{
		{name: "commit"},
		{name: "rollback", applyErr: injected},
		{name: "unreadable outer Git metadata", nested: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if test.nested {
				skipWhenPermissionsDoNotBind(t)
				initGit(t, dir)
				outer := dir
				dir = filepath.Join(outer, "nested")
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				initGit(t, dir)
				makeGitDirectorySearchOnly(t, filepath.Join(outer, ".git"))
			}
			project, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer project.Close()
			before := treeSnapshot(t, dir)
			edits := selectedInstallTestEdits(t, project)
			atBoundary := false
			err = commitSelectedInstall(t.Context(), project, false, edits, FileTransactionHooks{
				AfterEdit: func(index int, edit FileTransactionEdit) error {
					if index != 0 {
						return nil
					}
					atBoundary = true
					if edit.Path != selectedInstallManifest || readFile(t, dir, edit.Path) != string(edit.After) {
						t.Fatal("selector declaration was not published at the first boundary")
					}
					if _, err := project.Lstat(selectedInstallLock); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("lock at first publication = %v, want absence", err)
					}
					synctest.Test(t, func(t *testing.T) {
						release, err := ClaimRootStateMutationContext(contentionContext(t), project)
						if release != nil {
							t.Fatalf("second writer acquired the held claim: %v", release())
						}
						var busy *TransactionBusyError
						if !errors.As(err, &busy) {
							t.Fatalf("second writer at first publication = %v, want transaction_busy", err)
						}
					})
					return test.applyErr
				},
			})
			if !atBoundary || !errors.Is(err, test.applyErr) {
				t.Fatalf("selected commit after contention = %v, want %v", err, test.applyErr)
			}
			if test.applyErr != nil {
				if !strings.Contains(err.Error(), "were rolled back") || !reflect.DeepEqual(before, treeSnapshot(t, dir)) {
					t.Fatalf("selected commit did not restore the project after %v", err)
				}
			} else {
				for _, edit := range edits {
					if got := readFile(t, dir, edit.Path); got != string(edit.After) {
						t.Fatalf("committed %s = %q, want %q", edit.Path, got, edit.After)
					}
				}
			}
			synctest.Test(t, func(t *testing.T) {
				release, err := ClaimRootStateMutationContext(contentionContext(t), project)
				if err != nil {
					t.Fatalf("second writer could not claim settled state: %v", err)
				}
				if err := release(); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestSelectedInstallTransactionClaimReleaseFailureKeepsCommittedPair(t *testing.T) {
	for _, fixture := range []struct {
		name, diagnostic string
		pending          bool
	}{
		{"claim release", transactionLockPath, false},
		{"journal retirement", "was not confirmed", true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			project, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer project.Close()
			edits := selectedInstallTestEdits(t, project)
			setFileTransactionID(t, selectedInstallID)
			injected := errors.New("injected retirement failure")
			ops := defaultTransactionClaimOps()
			rename := rootedJournalRename
			t.Cleanup(func() { rootedJournalRename = rename })
			if fixture.pending {
				rootedJournalRename = func(root *os.Root, from, to string) error {
					if from == selectedInstallID && to == ".staging-complete-"+selectedInstallID {
						return injected
					}
					return rename(root, from, to)
				}
			} else {
				ops.remove = func(root *os.Root, name string) error {
					if name == filepath.Base(transactionLockPath) {
						return injected
					}
					return root.Remove(name)
				}
			}
			err = commitSelectedInstall(t.Context(), project, false, edits, FileTransactionHooks{claimOps: &ops})
			if !errors.Is(err, injected) || !strings.Contains(err.Error(), fixture.diagnostic) ||
				strings.Contains(err.Error(), "were rolled back") || strings.Contains(err.Error(), "was not confirmed") != fixture.pending {
				t.Fatalf("commit returned the wrong failure: %v", err)
			}
			for _, edit := range edits {
				live, err := snapshotJournalFile(project, edit.Path)
				if err != nil || !live.exists || string(live.content) != string(edit.After) || uint32(live.mode.Perm()) != edit.AfterMode {
					t.Fatalf("failure changed replaced %s: %#v, %v", edit.Path, live, err)
				}
			}
			notes, err := InspectRootTransactions(project)
			var pending *PendingTransactionError
			if fixture.pending {
				if !errors.As(err, &pending) || pending.ID != selectedInstallID {
					t.Fatalf("unconfirmed commit lost its pending journal: %v", err)
				}
			} else if err != nil || len(notes) != 0 {
				t.Fatalf("claim release failure left journal residue: %v, %v", notes, err)
			}
			rootedJournalRename = rename
			if rolledBack, err := RecoverRootTransactions(t.Context(), project); err != nil || rolledBack != fixture.pending {
				t.Fatalf("owner retry = %t, %v; want rollback=%t", rolledBack, err, fixture.pending)
			}
		})
	}
}
