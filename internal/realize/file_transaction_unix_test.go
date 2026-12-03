//go:build !windows

package realize

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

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
