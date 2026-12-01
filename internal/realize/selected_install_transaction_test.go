package realize

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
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

func TestSelectedInstallTransactionRecoversAfterSIGKILL(t *testing.T) {
	if point := os.Getenv("ACR_TEST_SELECTED_INSTALL_CRASH"); point != "" {
		project, err := os.OpenRoot(os.Getenv("ACR_TEST_SELECTED_INSTALL_PROJECT"))
		if err != nil {
			t.Fatal(err)
		}
		defer project.Close()
		setFileTransactionID(t, selectedInstallID)
		transactionRenameHook = func(target string) {
			if target == point {
				if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
			}
		}
		t.Fatalf("selected install returned before SIGKILL at %s: %v", point, CommitSelectedInstall(t.Context(), project, false, selectedInstallTestEdits(t, project)))
	}
	for _, test := range []struct {
		name, point       string
		priorLock, edited bool
	}{
		{name: "blank between replacements", point: selectedInstallManifest},
		{name: "blank before retirement", point: selectedInstallLock},
		{name: "prior lock between replacements", point: selectedInstallManifest, priorLock: true},
		{name: "prior lock before retirement", point: selectedInstallLock, priorLock: true},
		{name: "third image before recovery", point: selectedInstallLock, priorLock: true, edited: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if test.priorLock {
				writeFile(t, dir, selectedInstallLock, "schemaVersion: 2\n# Preserve the original comment and permissions.\n")
				if err := os.Chmod(filepath.Join(dir, selectedInstallLock), 0o640); err != nil {
					t.Fatal(err)
				}
			}
			before := treeSnapshot(t, dir)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSelectedInstallTransactionRecoversAfterSIGKILL$")
			cmd.Env = append(os.Environ(), "ACR_TEST_SELECTED_INSTALL_CRASH="+test.point, "ACR_TEST_SELECTED_INSTALL_PROJECT="+dir)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("child did not reach %s: %v\n%s", test.point, err, output)
			}
			if status, ok := exit.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
				t.Fatalf("child did not receive SIGKILL at %s: %v\n%s", test.point, err, output)
			}
			journal, err := loadJournal(dir, selectedInstallID)
			if err != nil || len(journal.Entries) != 2 ||
				journal.Entries[0].Path != selectedInstallManifest || journal.Entries[0].BeforeExists ||
				journal.Entries[1].Path != selectedInstallLock || journal.Entries[1].BeforeExists != test.priorLock {
				t.Fatalf("canonical pair journal = %#v, %v", journal, err)
			}
			live := treeSnapshot(t, dir)
			if !strings.Contains(live[selectedInstallManifest].content, "github:example/tools#alpha") ||
				(live[selectedInstallLock] != before[selectedInstallLock]) != (test.point == selectedInstallLock) {
				t.Fatal("child stopped at the wrong replacement boundary")
			}
			if test.edited {
				writeFile(t, dir, selectedInstallLock, "# An owner edit outside the transaction.\n")
				live = treeSnapshot(t, dir)
				rolledBack, err := RecoverTransactionsWithStatus(t.Context(), dir)
				var conflict *RecoveryConflictError
				if rolledBack || !errors.As(err, &conflict) || !strings.Contains(err.Error(), selectedInstallLock) {
					t.Fatalf("recovery over third image = %t, %v", rolledBack, err)
				}
				if !reflect.DeepEqual(live, treeSnapshot(t, dir)) {
					t.Fatal("refused recovery changed project files or journal")
				}
				return
			}
			for _, want := range []bool{true, false} {
				rolledBack, err := RecoverTransactionsWithStatus(t.Context(), dir)
				if err != nil || rolledBack != want {
					t.Fatalf("recovery = %t, %v, want %t", rolledBack, err, want)
				}
				restored := treeSnapshot(t, dir)
				for _, path := range []string{selectedInstallManifest, selectedInstallLock, filepath.ToSlash(filepath.Join(transactionDirectory, selectedInstallID))} {
					if restored[path] != before[path] {
						t.Fatalf("restored %s = %#v, want %#v", path, restored[path], before[path])
					}
				}
			}
		})
	}
}

func TestSelectedInstallTransactionReportsUnconfirmedRetirement(t *testing.T) {
	dir := t.TempDir()
	project, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	setFileTransactionID(t, selectedInstallID)
	injected := errors.New("injected retirement failure")
	rename := rootedJournalRename
	t.Cleanup(func() { rootedJournalRename = rename })
	rootedJournalRename = func(root *os.Root, from, to string) error {
		if from == selectedInstallID && to == ".staging-complete-"+selectedInstallID {
			return injected
		}
		return rename(root, from, to)
	}
	edits := selectedInstallTestEdits(t, project)
	err = CommitSelectedInstall(t.Context(), project, false, edits)
	if !errors.Is(err, injected) || !strings.Contains(err.Error(), "was not confirmed") || strings.Contains(err.Error(), "were rolled back") {
		t.Fatalf("commit retirement error = %v", err)
	}
	for _, edit := range edits {
		if got := readFile(t, dir, edit.Path); got != string(edit.After) {
			t.Fatalf("%s was rolled back despite unconfirmed retirement: %q", edit.Path, got)
		}
	}
	rootedJournalRename = rename
	if rolledBack, err := RecoverRootTransactions(t.Context(), project); err != nil || !rolledBack {
		t.Fatalf("owner rollback after retirement error = %t, %v", rolledBack, err)
	}
}
