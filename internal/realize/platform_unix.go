//go:build !windows

package realize

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	noFollowFlags         = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	syncFileAccess        = os.O_RDONLY
	defaultExcludeMode    = 0o644
	transactionLockRemedy = "use a filesystem mount with working flock"
)

func openRegular(root *os.Root, name string, access int) (*os.File, error) {
	return root.OpenFile(name, access|noFollowFlags, 0)
}

func rootTransactionInfo(root *os.Root, name string) (os.FileInfo, error) { return root.Lstat(name) }
func transactionFileInfo(file *os.File) (os.FileInfo, error)              { return file.Stat() }
func namedTransactionInfo(name string, follow bool) (os.FileInfo, error) {
	if follow {
		return os.Stat(name)
	}
	return os.Lstat(name)
}

func sameTransactionFile(a, b os.FileInfo) bool { return os.SameFile(a, b) }

func filesystemIdentity(info os.FileInfo) (uint64, uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(stat.Dev), uint64(stat.Ino), true
}

func setTransactionLock(fd uintptr, acquire bool) error {
	operation := syscall.LOCK_UN
	if acquire {
		operation = syscall.LOCK_EX | syscall.LOCK_NB
	}
	return syscall.Flock(int(fd), operation)
}

func isTransactionLockBusy(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

func isDirectoryNotEmpty(err error) bool {
	return errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}

func claimUnscopedProject(root *os.Root) (*ProjectClaim, error) { return ClaimRootProject(root) }

func lockProjectDirectory(dir *os.File) error   { return setTransactionLock(dir.Fd(), true) }
func unlockProjectDirectory(dir *os.File) error { return setTransactionLock(dir.Fd(), false) }

func openTransactionDirectory(root *os.Root) (*os.File, error) {
	return root.OpenFile(transactionDirectory, os.O_RDONLY|syscall.O_DIRECTORY, 0)
}

func lockExclusionDirectory(_ *os.Root, dir *os.File) (*os.File, error) {
	return nil, setTransactionLock(dir.Fd(), true)
}

func lockLegacyMarker(marker string, _ os.FileInfo, exclusive bool) (*os.File, error) {
	dir, err := os.OpenFile(marker, os.O_RDONLY|noFollowFlags, 0)
	if err != nil {
		return nil, err
	}
	mode := syscall.LOCK_SH
	if exclusive {
		mode = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(dir.Fd()), mode|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return dir, nil
}

func syncTransactionDirectory(dir *os.File) error { return dir.Sync() }

func configureInspectionGit(command *exec.Cmd) {
	// Git can fork an fsmonitor hook that inherits the output pipes.
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		err := syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

func checkDirectoryRemovalAccess(root *os.Root, directory string) error {
	return syscall.Access(filepath.Join(root.Name(), filepath.FromSlash(directory)), 0o3)
}

func prepareTransactionReplacement(_ *os.Root, _ string, file *os.File, mode os.FileMode) error {
	return file.Chmod(mode)
}

func createTransactionTemporary(root *os.Root, name string, _ os.FileMode) (*os.File, error) {
	return root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
}

func transactionSecurity(os.FileInfo) string { return "" }

func validateNativePath(string) error  { return nil }
func nativePathKey(path string) string { return path }

func namedTransactionStat(name string) (os.FileInfo, error)  { return os.Stat(name) }
func namedTransactionLstat(name string) (os.FileInfo, error) { return os.Lstat(name) }

func preflightTransactionRoot(*os.Root) error { return nil }

func verifyPrivateJournalFile(os.FileInfo) error { return nil }

func readPrivateJournalFile(root *os.Root, name string) ([]byte, error) { return root.ReadFile(name) }

func syncClaimAncestors(*os.Root) error { return nil }

func preflightFileEdits(*os.Root, []FileTransactionEdit) error                { return nil }
func preflightEnginePaths(*os.Root, Ledger, Ledger, []Intent, []Ledger) error { return nil }
func preflightRecoveryPaths(_ *os.Root, manifest journalManifest) error {
	for _, entry := range manifest.Entries {
		if entry.OriginalRemoval != nil {
			return fmt.Errorf("recover the original file for %q on the Windows volume where its journal was created", entry.Path)
		}
	}
	return nil
}

func replacementIdentity(_ *os.Root, _ string, file *os.File) (*os.File, error) { return file, nil }

const inspectionGitExecutable = "git"

func physicalGitDirectory(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitInspectionTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, "/bin/pwd", "-P")
	command.Dir = name
	output, err := command.Output()
	if contextErr := ctx.Err(); contextErr != nil {
		err = contextErr
	}
	return strings.TrimSuffix(string(output), "\n"), err
}

func setInspectionPipeDeadlines(stdout, stderr *os.File, _ <-chan struct{}) error {
	deadline := time.Now().Add(time.Second)
	return errors.Join(stdout.SetReadDeadline(deadline), stderr.SetReadDeadline(deadline))
}

func readInspectionPipes(_ context.Context, _, _ *os.File, outDone, errDone <-chan error) error {
	return errors.Join(<-outDone, <-errDone)
}

func preflightGitExclusionRoot(*os.Root) error { return nil }

const allowsReconstructedRemoval = true

// Prepare the link beside its destination so a failed mode change leaves the
// recorded after-state available for the next recovery attempt.
func restoreJournalSymlink(root *os.Root, entry journalEntry) error {
	dir, err := root.Open(path.Dir(entry.Path))
	if err != nil {
		return err
	}
	defer dir.Close()
	fd := int(dir.Fd())
	temp, err := transactionTemporaryName(".")
	if err != nil {
		return err
	}
	if err := unix.Symlinkat(entry.SymlinkTarget, fd, temp); err != nil {
		return err
	}
	defer unix.Unlinkat(fd, temp, 0)
	var info unix.Stat_t
	if err := unix.Fstatat(fd, temp, &info, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	// Linux normally creates fixed-mode 0777 symlinks. macOS honors umask.
	if uint32(info.Mode)&0o777 != entry.BeforeMode {
		if err := unix.Fchmodat(fd, temp, entry.BeforeMode, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return fmt.Errorf("set recorded symlink mode: %w", err)
		}
	}
	return unix.Renameat(fd, temp, fd, path.Base(entry.Path))
}

func preflightPlanMutations([]preparedOperation) error                            { return nil }
func verifyRealizationRemovalStreams(*os.Root, string, journalFileSnapshot) error { return nil }
func preflightRollbackFile(*os.Root, string, os.FileMode, fileGeneration, string) error {
	return nil
}

func gitWorktreeFileIdentity(info os.FileInfo) (string, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	// Retain the historical formatting of the native dev_t, including
	// platforms where it is signed, for existing Git exclusion blocks.
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), true
}

func lockScopedProject(claim *ProjectClaim) (func() error, error) {
	if err := lockProjectDirectory(claim.directory); err != nil {
		return nil, err
	}
	directory := claim.directory
	return func() error { return unlockProjectDirectory(directory) }, nil
}

func claimInstallProject(root *os.Root) (*ProjectClaim, error) { return claimUnscopedProject(root) }

func CheckWindowsCheckout(*os.Root) error { return nil }
