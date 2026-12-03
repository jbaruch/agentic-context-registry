package realize

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestFileTransactionMoveDoesNotClaimRollback(t *testing.T) {
	parent := t.TempDir()
	project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
	const filename = "tessl.json"
	writeFile(t, project, filename, "{}\n")
	injected := errors.New("finalization interrupted")
	var replacement map[string]treeEntry
	err := ApplyFileTransactionWithHooks(project, []FileTransactionEdit{{
		Path: filename, Operation: "remove", Before: []byte("{}\n"), BeforeMode: 0o644,
	}}, nil, FileTransactionHooks{AfterEdit: func(int, FileTransactionEdit) error {
		if err := os.Rename(project, moved); err != nil {
			t.Fatal(err)
		}
		writeFile(t, project, filename, "replacement\n")
		replacement = treeSnapshot(t, project)
		return injected
	}})
	var incomplete *IncompleteRecoveryError
	if !errors.Is(err, injected) || !errors.As(err, &incomplete) || !strings.Contains(err.Error(), "--project") ||
		strings.Contains(err.Error(), "were rolled back") || strings.Contains(err.Error(), parent) {
		t.Fatalf("file transaction should report unconfirmed recovery without host paths, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(moved, filename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file transaction unexpectedly restored removal in moved project: %v", err)
	}
	if err := RecoverTransactions(t.Context(), moved); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, moved, filename); got != "{}\n" {
		t.Fatalf("owner retry didn't restore the removal: %q", got)
	}
	if !reflect.DeepEqual(replacement, treeSnapshot(t, project)) {
		t.Fatal("transaction or retry changed the replacement")
	}
}

func setFileTransactionID(t *testing.T, id string) {
	t.Helper()
	original := transactionID
	transactionID = func() (string, error) { return id, nil }
	t.Cleanup(func() { transactionID = original })
}

func TestRemovalBeforeImageIsStagedBeforeAnyRename(t *testing.T) {
	project := t.TempDir()
	filename := filepath.Join(project, "tessl.json")
	content := []byte("manifest\n")
	if err := os.WriteFile(filename, content, 0o640); err != nil {
		t.Fatal(err)
	}
	setFileTransactionID(t, "tx-staging")
	original := fileTransactionRename
	defer func() { fileTransactionRename = original }()
	checked := false
	fileTransactionRename = func(root *os.Root, oldname, newname string) error {
		manifestData, err := os.ReadFile(filepath.Join(project, transactionDirectory, "tx-staging", journalManifestFilename))
		if err != nil {
			t.Fatalf("read committed manifest before rename: %v", err)
		}
		var manifest journalManifest
		if err := json.Unmarshal(manifestData, &manifest); err != nil {
			t.Fatal(err)
		}
		if len(manifest.Entries) != 1 {
			t.Fatalf("journal entries = %#v", manifest.Entries)
		}
		entry := manifest.Entries[0]
		if entry.Operation != "remove" || entry.BeforeHash != contentHash(content) || entry.BeforeSize != int64(len(content)) || entry.BeforeMode != 0o640 || entry.RemovedImage == "" {
			t.Fatalf("removal journal entry = %#v", entry)
		}
		before, err := os.ReadFile(filepath.Join(project, transactionDirectory, "tx-staging", filepath.FromSlash(entry.BeforeImage)))
		if err != nil || string(before) != string(content) {
			t.Fatalf("before-image = %q, %v", before, err)
		}
		checked = true
		return original(root, oldname, newname)
	}
	edit := FileTransactionEdit{Path: "tessl.json", Operation: "remove", Before: content, BeforeMode: 0o640}
	if err := ApplyFileTransaction(project, []FileTransactionEdit{edit}); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("removal ran without observing the staging barrier")
	}
}

func TestRemovalFallsBackToBeforeImageOnEXDEV(t *testing.T) {
	project := t.TempDir()
	filename := filepath.Join(project, "tessl.json")
	content := []byte("manifest\n")
	if err := os.WriteFile(filename, content, 0o644); err != nil {
		t.Fatal(err)
	}
	setFileTransactionID(t, "tx-exdev")
	original := fileTransactionRename
	defer func() { fileTransactionRename = original }()
	fileTransactionRename = func(*os.Root, string, string) error { return syscall.EXDEV }
	edit := FileTransactionEdit{Path: "tessl.json", Operation: "remove", Before: content, BeforeMode: 0o644}
	if err := ApplyFileTransaction(project, []FileTransactionEdit{edit}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("EXDEV fallback retained target: %v", err)
	}
}

func TestRemovalRecoveryRestoresSymlinkFromRemovedArea(t *testing.T) {
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".agents", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	const target = "../../.tessl/plugins/example/orphan/skills/review"
	link := filepath.Join(project, ".agents", "skills", "tessl__review")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	original, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := claimTransactions(project)
	if err != nil {
		t.Fatal(err)
	}
	setFileTransactionID(t, "tx-link")
	edit := FileTransactionEdit{Path: ".agents/skills/tessl__review", Operation: "remove", BeforeMode: uint32(original.Mode().Perm()), LinkTarget: target}
	id, err := createFileTransactionJournal(t.Context(), claim, []FileTransactionEdit{edit}, transactionID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest, err := loadJournal(project, id); err != nil || manifest.SchemaVersion != 1 {
		t.Fatalf("file-only writer must retain v1: version %d, error %v", manifest.SchemaVersion, err)
	}
	removed := filepath.Join(project, transactionDirectory, id, "removed", "000000")
	if err := os.Rename(link, removed); err != nil {
		t.Fatal(err)
	}
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
	rename := fileTransactionRename
	t.Cleanup(func() { fileTransactionRename = rename })
	fileTransactionRename = func(*os.Root, string, string) error { return syscall.EACCES }
	for range 2 {
		if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project); rolledBack || !errors.Is(err, syscall.EACCES) {
			t.Fatalf("staged rename failure: rolledBack=%t, err=%v", rolledBack, err)
		}
		if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination after failed rename: %v", err)
		}
		if staged, err := os.Lstat(removed); err != nil || !os.SameFile(original, staged) {
			t.Fatalf("original symlink missing from journal: %v", err)
		}
	}
	fileTransactionRename = rename
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project); !rolledBack || err != nil {
		t.Fatalf("retry after clearing rename failure: rolledBack=%t, err=%v", rolledBack, err)
	}
	if _, err := os.Stat(filepath.Join(project, transactionDirectory, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal after successful retry: %v", err)
	}
	restored, err := os.Readlink(link)
	if err != nil || restored != target {
		t.Fatalf("restored link = %q, %v", restored, err)
	}
	info, err := os.Lstat(link)
	if err != nil || !os.SameFile(original, info) || original.Mode() != info.Mode() {
		t.Fatalf("recovery did not return the staged symlink with its original mode: %v", err)
	}
}

func TestSymlinkRemovalRollbackAfterEXDEV(t *testing.T) {
	project := t.TempDir()
	const id = "tx-link-exdev"
	const name = ".agents/skills/tessl__review"
	link := filepath.Join(project, name)
	const target = "inert.txt"
	referent := filepath.Join(filepath.Dir(link), target)
	writeFile(t, filepath.Dir(link), target, "inert\n")
	if err := os.Chmod(referent, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		// Force the recorded mode to differ from a freshly recreated link.
		info, err := os.Lstat(link)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Fchmodat(unix.AT_FDCWD, link, uint32(info.Mode().Perm())^0o055, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	rename := fileTransactionRename
	syncDir := rootedJournalDirectorySync
	t.Cleanup(func() {
		fileTransactionRename = rename
		rootedJournalDirectorySync = syncDir
	})
	fileTransactionRename = func(*os.Root, string, string) error { return syscall.EXDEV }
	err = ApplyFileTransactionWithHooks(project, []FileTransactionEdit{{Path: name, Operation: "remove", LinkTarget: target}}, nil, FileTransactionHooks{
		TransactionID: func() (string, error) { return id, nil },
		AfterEdit: func(int, FileTransactionEdit) error {
			rootedJournalDirectorySync = func(dir *os.File) error {
				if filepath.Clean(dir.Name()) == filepath.Dir(link) {
					return syscall.EIO
				}
				return syncDir(dir)
			}
			return syscall.ENOSPC
		},
	})
	var incomplete *IncompleteRecoveryError
	if !errors.Is(err, syscall.ENOSPC) || !errors.As(err, &incomplete) || !errors.Is(incomplete.RecoveryErr, syscall.EIO) {
		t.Fatalf("want apply ENOSPC and rollback sync EIO, got %v", err)
	}
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project); rolledBack || !errors.Is(err, syscall.EIO) {
		t.Fatalf("retry during sync failure: rolledBack=%t, err=%v", rolledBack, err)
	}
	journal := filepath.Join(project, transactionDirectory, id)
	if manifest, err := loadJournal(project, id); err != nil || manifest.SchemaVersion != 1 || readFile(t, journal, "before/000000") != target {
		t.Fatalf("expected retained v1 journal and before-image: %v", err)
	}
	rootedJournalDirectorySync = syncDir
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project); !rolledBack || err != nil {
		t.Fatalf("retry after clearing sync failure: rolledBack=%t, err=%v", rolledBack, err)
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Fatalf("restored link text = %q, %v", got, err)
	}
	if got, err := os.Lstat(link); err != nil || got.Mode() != before.Mode() {
		t.Fatalf("restored link = %v, %v; want mode %v", got, err, before.Mode())
	}
	if got, err := os.Stat(referent); err != nil || got.Mode().Perm() != 0o640 || readFile(t, filepath.Dir(link), target) != "inert\n" {
		t.Fatalf("symlink referent changed: %v, %v", got, err)
	}
	if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal after successful retry: %v", err)
	}
}
