package realize

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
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
	}{
		{name: "commit"},
		{name: "rollback", applyErr: injected},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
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
					release, err := ClaimRootStateMutation(project)
					if release != nil {
						t.Fatalf("second writer acquired the held claim: %v", release())
					}
					var busy *TransactionBusyError
					if !errors.As(err, &busy) {
						t.Fatalf("second writer at first publication = %v, want transaction_busy", err)
					}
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
			release, err := ClaimRootStateMutation(project)
			if err != nil {
				t.Fatalf("second writer could not claim settled state: %v", err)
			}
			if err := release(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSelectedInstallTransactionClaimReleaseFailureKeepsCommittedPair(t *testing.T) {
	dir := t.TempDir()
	project, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	edits := selectedInstallTestEdits(t, project)
	injected := errors.New("injected claim retirement failure")
	ops := defaultTransactionClaimOps()
	ops.remove = func(root *os.Root, name string) error {
		if name == filepath.Base(transactionLockPath) {
			return injected
		}
		return root.Remove(name)
	}
	err = commitSelectedInstall(t.Context(), project, false, edits, FileTransactionHooks{claimOps: &ops})
	if !errors.Is(err, injected) || !strings.Contains(err.Error(), transactionLockPath) ||
		strings.Contains(err.Error(), "were rolled back") || strings.Contains(err.Error(), "was not confirmed") {
		t.Fatalf("commit returned the wrong claim release failure: %v", err)
	}
	for _, edit := range edits {
		live, err := snapshotJournalFile(project, edit.Path)
		if err != nil || !live.exists || string(live.content) != string(edit.After) || uint32(live.mode.Perm()) != edit.AfterMode {
			t.Fatalf("claim release failure changed committed %s: %#v, %v", edit.Path, live, err)
		}
	}
	if notes, err := InspectRootTransactions(project); err != nil || len(notes) != 0 {
		t.Fatalf("claim release failure left a pending or staged journal: %v, %v", notes, err)
	}
	if rolledBack, err := RecoverRootTransactions(t.Context(), project); err != nil || rolledBack {
		t.Fatalf("owner retry after confirmed commit = %t, %v", rolledBack, err)
	}
}
