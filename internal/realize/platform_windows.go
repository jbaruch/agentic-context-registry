package realize

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/nativepath"
)

const (
	noFollowFlags         = syscall.FILE_FLAG_OPEN_REPARSE_POINT
	syncFileAccess        = os.O_RDWR
	defaultExcludeMode    = 0o666
	transactionLockRemedy = "use a supported Unix host for project commands"
	volumeNameGUID        = 1
)

var (
	kernel32      = syscall.NewLazyDLL("kernel32.dll")
	getFileInfo   = kernel32.NewProc("GetFileInformationByHandleEx")
	getFinalPath  = kernel32.NewProc("GetFinalPathNameByHandleW")
	getDriveType  = kernel32.NewProc("GetDriveTypeW")
	getVolumeInfo = kernel32.NewProc("GetVolumeInformationByHandleW")
	reopenFile    = kernel32.NewProc("ReOpenFile")
	lockFileEx    = kernel32.NewProc("LockFileEx")
	unlockFileEx  = kernel32.NewProc("UnlockFileEx")
)

type windowsFileInfo struct {
	os.FileInfo
	device, inode uint64
	change        int64
	mode          os.FileMode
	security      string
}

func (info windowsFileInfo) Mode() os.FileMode { return info.mode }

func filesystemIdentity(info os.FileInfo) (uint64, uint64, bool) {
	stat, ok := info.(windowsFileInfo)
	return stat.device, stat.inode, ok && stat.inode != 0
}

func fileChangeTime(info os.FileInfo) int64 {
	stat, _ := info.(windowsFileInfo)
	return stat.change
}

func transactionSecurity(info os.FileInfo) string {
	stat, _ := info.(windowsFileInfo)
	return stat.security
}

func sameTransactionFile(a, b os.FileInfo) bool {
	if info, ok := a.(windowsFileInfo); ok {
		a = info.FileInfo
	}
	if info, ok := b.(windowsFileInfo); ok {
		b = info.FileInfo
	}
	return os.SameFile(a, b)
}

func transactionFileInfo(file *os.File) (os.FileInfo, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	var id syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(syscall.Handle(file.Fd()), &id); err != nil {
		return nil, err
	}
	if id.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, errors.New("Windows reparse points are not supported by the transaction")
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, errors.New("Windows transaction objects must be regular files or directories")
	}
	// FILE_BASIC_INFO contains creation, access, last-write and change time
	// in that order. Keep the NTFS change stamp in its native tick units.
	var basic struct {
		Creation, Access, Write, Change int64
		Attributes                      uint32
		_                               uint32
	}
	ok, _, err := getFileInfo.Call(file.Fd(), 0, uintptr(unsafe.Pointer(&basic)), unsafe.Sizeof(basic))
	if ok == 0 {
		return nil, fmt.Errorf("query Windows file change time: %w", err)
	}
	inode := uint64(id.FileIndexHigh)<<32 | uint64(id.FileIndexLow)
	if inode == 0 || basic.Change == 0 {
		return nil, errors.New("Windows filesystem did not supply a file identity and change stamp")
	}
	mode := info.Mode()
	var security string
	if mode.IsRegular() {
		owner, sddl, err := windowsSecurity(file)
		if err != nil {
			return nil, err
		}
		security = sddl
		private, err := isWindowsPrivate(owner, security)
		if err != nil {
			return nil, err
		}
		if private {
			mode = mode&^0o777 | mode.Perm()&0o600
		}
	}
	return windowsFileInfo{info, uint64(id.VolumeSerialNumber), inode, basic.Change, mode, security}, nil
}

func rootTransactionInfo(root *os.Root, name string) (_ os.FileInfo, err error) {
	file, err := openRegular(root, name, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	return transactionFileInfo(file)
}

func namedTransactionInfo(name string, _ bool) (_ os.FileInfo, err error) {
	file, err := os.OpenFile(name, os.O_RDONLY|noFollowFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if err := verifyWindowsName(file, name); err != nil {
		return nil, err
	}
	return transactionFileInfo(file)
}

func openRegular(root *os.Root, name string, access int) (*os.File, error) {
	if err := validateNativePath(name); err != nil {
		return nil, err
	}
	file, err := root.OpenFile(name, access|noFollowFlags, 0)
	if err != nil {
		return nil, err
	}
	if err := verifyWindowsName(file, filepath.Join(root.Name(), name)); err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func verifyWindowsName(file *os.File, expected string) error {
	return verifyWindowsHandleName(file.Fd(), expected)
}

func verifyWindowsHandleName(handle uintptr, expected string) error {
	abs, err := filepath.Abs(expected)
	if err != nil {
		return err
	}
	path, err := windowsFinalPath(handle, 0) // FILE_NAME_NORMALIZED | VOLUME_NAME_DOS
	if err != nil {
		return fmt.Errorf("verify canonical Windows name %q: %w", expected, err)
	}
	actual := strings.TrimPrefix(path, `\\?\`)
	if len(abs) < 3 || abs[1] != ':' || len(actual) < 3 || !strings.EqualFold(actual[:2], abs[:2]) || actual[2:] != abs[2:] {
		return fmt.Errorf("Windows transaction path %q is not its exact local disk spelling; use the on-disk name", expected)
	}
	return nil
}

func windowsFinalPath(handle, flags uintptr) (string, error) {
	var buffer [32768]uint16
	size, _, err := getFinalPath.Call(handle, uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)), flags)
	if size == 0 {
		return "", err
	}
	if size >= uintptr(len(buffer)) {
		return "", syscall.ENAMETOOLONG
	}
	return syscall.UTF16ToString(buffer[:size]), nil
}

func validateNativePath(name string) error { return nativepath.Validate(name, "transaction") }

func nativePathKey(path string) string { return strings.ToUpper(path) }

func setTransactionLock(fd uintptr, acquire bool) error {
	var offset syscall.Overlapped
	var ok uintptr
	var err error
	if acquire {
		const exclusiveNonblocking = 3 // LOCKFILE_EXCLUSIVE_LOCK | LOCKFILE_FAIL_IMMEDIATELY
		ok, _, err = lockFileEx.Call(fd, exclusiveNonblocking, 0, 1, 0, uintptr(unsafe.Pointer(&offset)))
	} else {
		ok, _, err = unlockFileEx.Call(fd, 0, 1, 0, uintptr(unsafe.Pointer(&offset)))
	}
	if ok == 0 {
		return err
	}
	return nil
}

func isTransactionLockBusy(err error) bool {
	return errors.Is(err, syscall.Errno(33)) // ERROR_LOCK_VIOLATION
}

func isDirectoryNotEmpty(err error) bool {
	return errors.Is(err, syscall.ERROR_DIR_NOT_EMPTY) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST)
}

// Standalone checkout commands serialize the pre-journal portion of each
// mutation with a stable lock file in Git metadata. The lower-level native
// primitives still support the unscoped journal-only test/tool callers.
func claimUnscopedProject(root *os.Root) (*ProjectClaim, error) { return openProjectClaim(root) }

func claimInstallProject(root *os.Root) (*ProjectClaim, error) { return ClaimRootProject(root) }

func lockScopedProject(claim *ProjectClaim) (func() error, error) {
	root := claim.root
	info, err := windowsCheckoutInfo(root)
	if err != nil {
		return nil, err
	}
	git, err := root.OpenRoot(".git")
	if err != nil {
		return nil, err
	}
	if err := verifyProjectBinding(git, info, "verify Git directory for Windows project claim", projectMoveGuidance); err != nil {
		return nil, errors.Join(err, git.Close())
	}
	lock, err := lockWindowsClaimFile(git, "acr-project-lock")
	if err != nil {
		return nil, errors.Join(err, git.Close())
	}
	return func() error { return errors.Join(lock.Close(), git.Close()) }, nil
}

// CheckWindowsCheckout checks the scope without creating lock files.
func CheckWindowsCheckout(root *os.Root) error {
	_, err := windowsCheckoutInfo(root)
	return err
}

func windowsCheckoutInfo(root *os.Root) (os.FileInfo, error) {
	if err := preflightTransactionRoot(root); err != nil {
		return nil, err
	}
	if err := validateWindowsTransactionPaths(root, []string{
		"agents.yaml", ".agents/registry.lock", ".agents/.gitignore", appliedReceiptPath, transactionDirectory, "AGENTS.md",
	}); err != nil {
		return nil, err
	}
	info, err := rootTransactionInfo(root, ".git")
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
		return nil, fmt.Errorf("Windows project commands require a standalone Git checkout with its own .git directory: %w", errors.ErrUnsupported)
	}
	if err != nil {
		return nil, err
	}
	layout, err := discoverGitLayout(WithoutGitExclusion(context.Background()), root)
	if err != nil {
		return nil, err
	}
	if layout.prefix != "" || layout.linked || !layout.marker.matches(info) ||
		!layout.private.matches(info) || !layout.common.matches(info) {
		return nil, fmt.Errorf("Windows project commands require Git to recognize the project as a standalone worktree root with its own .git directory; verify the checkout and any Git environment overrides: %w", errors.ErrUnsupported)
	}
	return info, nil
}

// OpenWindowsSnapshotFile shares the transaction reader's exact-name and
// reparse-point checks with the native adapter snapshot.
func OpenWindowsSnapshotFile(root *os.Root, name string) (*os.File, error) {
	file, err := openRegular(root, name, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	info, err := transactionFileInfo(file)
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("Windows snapshot target %q is not a regular file", name)
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}

func openTransactionDirectory(root *os.Root) (*os.File, error) {
	return openRegular(root, transactionDirectory, os.O_RDONLY)
}

func lockExclusionDirectory(root *os.Root, _ *os.File) (*os.File, error) {
	// LockFileEx locks a range of a regular file, not a directory. Never
	// retire this shared inode while another worktree may be opening it.
	return lockWindowsClaimFile(root, windowsExclusionLock)
}

func lockWindowsClaimFile(root *os.Root, name string) (*os.File, error) {
	return lockWindowsClaimFileMode(root, name, true)
}

func lockLegacyMarker(marker string, info os.FileInfo, exclusive bool) (*os.File, error) {
	if !info.IsDir() {
		layout, err := legacyWorktreeLayout(WithoutGitExclusion(context.Background()), filepath.Dir(marker))
		if err != nil {
			return nil, err
		}
		if !layout.marker.matches(info) {
			return nil, gitMetadata(gitVerifyOperation, gitMarker, gitChanged, nil)
		}
		marker = layout.private.Path
	}
	root, err := os.OpenRoot(marker)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return lockWindowsClaimFileMode(root, "acr-legacy-exclusion-lock", exclusive)
}

func lockWindowsClaimFileMode(root *os.Root, name string, exclusive bool) (*os.File, error) {
	if err := validateWindowsTransactionPaths(root, []string{name}); err != nil {
		return nil, err
	}
	lock, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|noFollowFlags, 0o600)
	if err != nil {
		return nil, err
	}
	if err := verifyWindowsName(lock, filepath.Join(root.Name(), name)); err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	info, err := transactionFileInfo(lock)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	if !info.Mode().IsRegular() {
		return nil, errors.Join(errors.New("Windows transaction claim must be a regular file"), lock.Close())
	}
	const failImmediately = 1
	flags := uintptr(failImmediately)
	if exclusive {
		flags |= 2 // LOCKFILE_EXCLUSIVE_LOCK
	}
	var offset syscall.Overlapped
	if ok, _, err := lockFileEx.Call(lock.Fd(), flags, 0, 1, 0, uintptr(unsafe.Pointer(&offset))); ok == 0 {
		return nil, errors.Join(err, lock.Close())
	}
	current, err := rootTransactionInfo(root, name)
	if err != nil {
		return nil, errors.Join(err, lock.Close())
	}
	if !sameTransactionFile(info, current) {
		return nil, errors.Join(errTransactionClaimChanged, lock.Close())
	}
	return lock, nil
}

func reopenTransactionHandle(file *os.File, access uint32) (syscall.Handle, error) {
	handle, _, err := reopenFile.Call(file.Fd(), uintptr(access),
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, syscall.FILE_FLAG_BACKUP_SEMANTICS)
	if syscall.Handle(handle) == syscall.InvalidHandle {
		return syscall.InvalidHandle, err
	}
	return syscall.Handle(handle), nil
}

func syncTransactionDirectory(dir *os.File) (err error) {
	defer runtime.KeepAlive(dir)
	if err := verifyWindowsName(dir, dir.Name()); err != nil {
		return err
	}
	info, err := transactionFileInfo(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("Windows directory flush requires a real directory")
	}
	volumePath, err := windowsFinalPath(dir.Fd(), volumeNameGUID)
	if err != nil {
		return fmt.Errorf("resolve the held Windows directory on its volume: %w", err)
	}
	name, err := syscall.UTF16PtrFromString(volumePath)
	if err != nil {
		return err
	}
	// ReOpenFile can deny write access on a rooted directory handle. Open
	// its existing volume-qualified name without following a leaf reparse
	// point, then prove the open resolved to the held object before flushing.
	handle, err := syscall.CreateFile(name, syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, nil,
		syscall.OPEN_EXISTING, syscall.FILE_FLAG_BACKUP_SEMANTICS|noFollowFlags, 0)
	if err != nil {
		return fmt.Errorf("open Windows directory for durable flush: %w", err)
	}
	defer func() { err = errors.Join(err, syscall.CloseHandle(handle)) }()
	if err := verifyWindowsFlushHandle(handle, info, dir.Name(), volumePath); err != nil {
		return err
	}
	return syscall.FlushFileBuffers(handle)
}

func verifyWindowsFlushHandle(handle syscall.Handle, held os.FileInfo, expected, volumePath string) error {
	var id syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(handle, &id); err != nil {
		return fmt.Errorf("identify Windows directory flush handle: %w", err)
	}
	if id.FileAttributes&(syscall.FILE_ATTRIBUTE_DIRECTORY|syscall.FILE_ATTRIBUTE_REPARSE_POINT) != syscall.FILE_ATTRIBUTE_DIRECTORY {
		return errors.New("Windows directory flush requires a real directory")
	}
	device, inode, ok := filesystemIdentity(held)
	openedInode := uint64(id.FileIndexHigh)<<32 | uint64(id.FileIndexLow)
	if !ok || device != uint64(id.VolumeSerialNumber) || inode != openedInode {
		return errors.New("Windows directory flush path no longer identifies the held directory")
	}
	if err := verifyWindowsHandleName(uintptr(handle), expected); err != nil {
		return err
	}
	// A normalized volume GUID path also rules out a cross-volume match
	// if the DOS drive mapping changes or two volumes share a serial number.
	actual, err := windowsFinalPath(uintptr(handle), volumeNameGUID)
	if err != nil {
		return fmt.Errorf("verify Windows directory flush path on its volume: %w", err)
	}
	if actual != volumePath {
		return errors.New("Windows directory flush path moved or resolved to another volume")
	}
	return nil
}

func configureInspectionGit(_ *exec.Cmd) {
	// CommandContext uses Process.Kill on Windows. Only the Git leader
	// is killed, so readInspectionPipes also bounds inherited pipe drain.
}

func checkDirectoryRemovalAccess(root *os.Root, directory string) (err error) {
	file, err := openRegular(root, directory, os.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	const deleteChild = 0x40
	handle, err := reopenTransactionHandle(file, deleteChild)
	if err != nil {
		return err
	}
	return syscall.CloseHandle(handle)
}

func preflightTransactionRoot(root *os.Root) (err error) {
	dir, err := openRegular(root, ".", os.O_RDONLY)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	info, err := transactionFileInfo(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("Windows transactions require a directory root")
	}
	abs, err := filepath.Abs(root.Name())
	if err != nil {
		return err
	}
	drive, err := syscall.UTF16PtrFromString(filepath.VolumeName(abs) + "\\")
	if err != nil {
		return err
	}
	const driveFixed = 3
	if kind, _, _ := getDriveType.Call(uintptr(unsafe.Pointer(drive))); kind != driveFixed {
		return errors.New("Windows transactions require a local fixed NTFS volume")
	}
	var fsName [32]uint16
	ok, _, callErr := getVolumeInfo.Call(dir.Fd(), 0, 0, 0, 0, 0, uintptr(unsafe.Pointer(&fsName[0])), uintptr(len(fsName)))
	if ok == 0 {
		return fmt.Errorf("identify Windows transaction filesystem: %w", callErr)
	}
	if syscall.UTF16ToString(fsName[:]) != "NTFS" {
		return errors.New("Windows transactions require NTFS")
	}
	return syncTransactionDirectory(dir)
}

func namedTransactionStat(name string) (os.FileInfo, error) { return namedTransactionInfo(name, true) }
func namedTransactionLstat(name string) (os.FileInfo, error) {
	return namedTransactionInfo(name, false)
}

func syncClaimAncestors(root *os.Root) error {
	for _, parent := range []string{".agents", "."} {
		if err := syncRootDirectory(root, parent); err != nil {
			return err
		}
	}
	return nil
}

func replacementIdentity(root *os.Root, name string, file *os.File) (*os.File, error) {
	// NTFS can finalize write timestamps when the last writer closes.
	// Keep a read-only handle to the same object across that close and
	// across rename so the recorded generation is the installed one.
	hold, err := openRegular(root, name, os.O_RDONLY)
	if err != nil {
		return file, err
	}
	written, err := file.Stat()
	readOnly, readErr := hold.Stat()
	if err := errors.Join(err, readErr); err != nil {
		return file, errors.Join(err, hold.Close())
	}
	if !os.SameFile(written, readOnly) {
		return file, errors.Join(errTransactionClaimChanged, hold.Close())
	}
	if err := file.Close(); err != nil {
		return file, errors.Join(err, hold.Close())
	}
	return hold, nil
}

func preflightFileEdits(root *os.Root, edits []FileTransactionEdit) error {
	paths := make([]string, 0, len(edits))
	for _, edit := range edits {
		if err := validateFileTransactionEdit(edit); err != nil {
			return err
		}
		if edit.LinkTarget != "" {
			return fmt.Errorf("Windows transaction cannot mutate link %q", edit.Path)
		}
		if !edit.BeforeAbsent && !supportedWindowsMode(os.FileMode(edit.BeforeMode)) {
			return fmt.Errorf("Windows transaction cannot safely roll back existing file mode %03o for %q", edit.BeforeMode, edit.Path)
		}
		if edit.Operation == "splice" && !supportedWindowsMode(os.FileMode(edit.AfterMode)) {
			return fmt.Errorf("Windows transaction cannot faithfully set file mode %03o for %q", edit.AfterMode, edit.Path)
		}
		if !edit.GitExclusion {
			paths = append(paths, edit.Path)
		}
	}
	return validateWindowsTransactionPaths(root, paths)
}

func preflightEnginePaths(root *os.Root, current, applied Ledger, intents []Intent, retained []Ledger) error {
	var paths []string
	for _, ledger := range append([]Ledger{current, applied}, retained...) {
		for _, target := range ledger.Targets {
			paths = append(paths, target.Path)
		}
	}
	for _, intent := range intents {
		paths = append(paths, intent.Path)
	}
	for _, name := range paths {
		if err := ValidateRealizationPath(name); err != nil {
			return err
		}
		if ValidateTargetPath(name) == nil {
			if err := ValidateTargetLocation(root, name); err != nil {
				return err
			}
		}
	}
	return validateWindowsTransactionPaths(root, paths)
}

func preflightRecoveryPaths(root *os.Root, manifest journalManifest) error {
	paths := make([]string, 0, len(manifest.Entries)+len(manifest.Directories))
	for _, entry := range manifest.Entries {
		if isFileTransactionRemoval(entry.Operation) && entry.OriginalRemoval == nil {
			return fmt.Errorf("Windows recovery cannot verify the original object and ACL for %q; preserve the journal", entry.Path)
		}
		if entry.SymlinkTarget != "" || entry.BeforeExists && !entry.AfterExists &&
			entry.RemovedImage == "" && entry.Operation != vendorPromotion && entry.Operation != vendorRetirement && entry.Operation != vendorCleanup {
			return fmt.Errorf("Windows recovery cannot reconstruct the original object and ACL for %q", entry.Path)
		}
		if !entry.GitExclusion {
			paths = append(paths, entry.Path)
		}
	}
	for _, dir := range manifest.Directories {
		if !dir.GitExclusion {
			paths = append(paths, dir.Path)
		}
	}
	return validateWindowsTransactionPaths(root, paths)
}

func validateWindowsTransactionPaths(root *os.Root, paths []string) error {
	seen := make(map[string]string)
	for _, name := range paths {
		if err := validateRelativePath(name); err != nil {
			return err
		}
		top, _, _ := strings.Cut(name, "/")
		for _, reserved := range []string{".agents", ".git", "agents.yaml"} {
			if top != reserved && nativePathKey(top) == nativePathKey(reserved) {
				return fmt.Errorf("Windows transaction path %q aliases protected name %q", name, reserved)
			}
		}
		prefix := ""
		for _, step := range strings.Split(name, "/") {
			if prefix != "" {
				prefix += "/"
			}
			prefix += step
			key := nativePathKey(prefix)
			if prior, ok := seen[key]; ok {
				if prior != prefix {
					return fmt.Errorf("Windows transaction paths %q and %q have conflicting native case", prior, prefix)
				}
				continue
			}
			seen[key] = prefix
			if _, err := rootTransactionInfo(root, prefix); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

const inspectionGitExecutable = "git.exe"

func physicalGitDirectory(_ context.Context, name string) (string, error) {
	// Discovery already binds this exact spelling to the held directory.
	return filepath.Abs(name)
}

func setInspectionPipeDeadlines(_, _ *os.File, _ <-chan struct{}) error {
	return nil // Windows os.Pipe handles do not support SetReadDeadline.
}

func readInspectionPipes(ctx context.Context, stdout, stderr *os.File, outDone, errDone <-chan error) (err error) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for outDone != nil || errDone != nil {
		var interrupted error
		select {
		case readErr := <-outDone:
			err = errors.Join(err, readErr)
			outDone = nil
		case readErr := <-errDone:
			err = errors.Join(err, readErr)
			errDone = nil
		case <-timer.C:
			interrupted = exec.ErrWaitDelay
		case <-ctx.Done():
			interrupted = ctx.Err()
		}
		if interrupted != nil {
			// Go closes Windows pipe handles with CancelIoEx. Join the
			// readers even on timeout before accessing their buffers.
			closeErr := errors.Join(stdout.Close(), stderr.Close())
			if outDone != nil {
				<-outDone
			}
			if errDone != nil {
				<-errDone
			}
			return errors.Join(err, interrupted, closeErr)
		}
	}
	return err
}

const windowsExclusionLock = "acr-exclusion-lock"

func preflightGitExclusionRoot(root *os.Root) error {
	if err := validateWindowsTransactionPaths(root, []string{gitExcludeName, gitExcludeReceipt, gitExclusionJournal, windowsExclusionLock}); err != nil {
		return err
	}
	return preflightTransactionRoot(root)
}

// The existing byte-only realization-prune journal does not carry an ACL.
// Whole-file transaction removals instead keep the original rooted object.
const allowsReconstructedRemoval = false

func restoreJournalSymlink(_ *os.Root, entry journalEntry) error {
	// preflightRecoveryPaths normally refuses this before recovery writes.
	return fmt.Errorf("Windows recovery cannot restore the original symbolic link and ACL for %q", entry.Path)
}

func preflightPlanMutations(mutations []preparedOperation) error {
	for _, mutation := range mutations {
		op := mutation.operation
		if mutation.snapshot.exists && !supportedWindowsMode(mutation.snapshot.mode.Perm()) {
			return fmt.Errorf("Windows transaction cannot safely roll back existing file mode %03o for %q", mutation.snapshot.mode.Perm(), op.Path)
		}
		if !op.remove && !supportedWindowsMode(os.FileMode(op.Mode)) {
			return fmt.Errorf("Windows transaction cannot faithfully set file mode %03o for %q", op.Mode, op.Path)
		}
		if mutation.snapshot.exists && !op.GitExclusion {
			if err := preflightRollbackFile(mutation.root, mutation.path, mutation.snapshot.mode, mutation.snapshot.generation, mutation.snapshot.security); err != nil {
				return err
			}
		}
	}
	return nil
}

func preflightRollbackFile(root *os.Root, name string, mode os.FileMode, generation fileGeneration, security string) error {
	// Mode bits do not establish NTFS access. Probe the same open used by
	// rollback, without writing the file or changing its ACL.
	file, err := openMatchedFileForSync(root, name, mode, generation, security)
	if err != nil {
		return fmt.Errorf("cannot verify durable Windows rollback access for %s; keep the file stable and verify read/write access before retrying: %w", diagnostic.Token(name), diagnostic.FilesystemCause(err))
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close the Windows rollback access probe for %s: %w", diagnostic.Token(name), diagnostic.FilesystemCause(err))
	}
	return nil
}

func gitWorktreeFileIdentity(info os.FileInfo) (string, bool) {
	device, inode, ok := filesystemIdentity(info)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%d:%d", device, inode), true
}
