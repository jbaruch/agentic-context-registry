package realize

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"go.yaml.in/yaml/v4"
)

const (
	transactionDirectory    = ".agents/.acr-transactions"
	transactionLockPath     = transactionDirectory + "/.lock"
	journalSchemaVersion    = 1
	journalManifestFilename = "manifest.json"
	// Version 2 adds vendor-promote and vendor-retire entries. Journals
	// without them stay version 1, which older releases can still recover.
	vendorJournalSchemaVersion = 2
	// Version 3 adds exclusionEdit to file journals, with or without vendor operations.
	exclusionJournalSchemaVersion = 3
)

var (
	transactionID                                = randomTransactionID
	transactionRenameHook                        = func(string) {}
	journalFileWriter                            = writeSyncedFile
	journalDirectorySync                         = syncDirectory
	journalRename                                = os.Rename
	transactionWriter     operationWriter        = writeOperation
	transactionParents    parentDirectoryCreator = ensureParentDirectories
)

// PendingTransactionError prevents read-only commands from planning against
// a half-applied tree.
type PendingTransactionError struct {
	ID            string
	SchemaVersion int
}

func (err *PendingTransactionError) Error() string {
	return fmt.Sprintf("pending_transaction: transaction %s (schemaVersion %d) requires a mutating command to recover", err.ID, err.SchemaVersion)
}

// RecoveryConflictError means recovery could not prove a safe before/after
// state. The journal and current target are intentionally preserved.
type RecoveryConflictError struct {
	ID     string
	Detail string
}

func (err *RecoveryConflictError) Error() string {
	id := err.ID
	if id == "" {
		id = "<id>"
	}
	journal := path.Join(transactionDirectory, id)
	return fmt.Sprintf("recovery_conflict: %s; reconcile %s and affected targets to the journal before-state or a verifiable journal after-state, then retry", err.Detail, journal)
}

// UnsupportedJournalVersionError fails closed for in-flight formats this
// binary cannot safely interpret.
type UnsupportedJournalVersionError struct{ Version int }

func (err *UnsupportedJournalVersionError) Error() string {
	return fmt.Sprintf("unsupported_journal_version: schemaVersion %d is not supported; run the matching ACR version", err.Version)
}

// TransactionBusyError reports a live mutating process holding the claim.
type TransactionBusyError struct{ Path string }

func (err *TransactionBusyError) Error() string {
	return fmt.Sprintf("transaction_busy: another ACR mutation holds %s", err.Path)
}

// TransactionLockUnavailableError reports a filesystem without working flock.
type TransactionLockUnavailableError struct {
	Path string
	Err  error
}

func (err *TransactionLockUnavailableError) Error() string {
	return fmt.Sprintf("transaction_lock_unavailable: lock %s: %v; use a filesystem mount with working flock", err.Path, err.Err)
}

func (err *TransactionLockUnavailableError) Unwrap() error { return err.Err }

type journalManifest struct {
	SchemaVersion int                `json:"schemaVersion"`
	ID            string             `json:"id"`
	Entries       []journalEntry     `json:"entries"`
	Directories   []journalDirectory `json:"directories,omitempty"`
}

type journalDirectory struct {
	Path         string `json:"path"`
	GitExclusion bool   `json:"gitExclusion,omitempty"`
	PhysicalRoot string `json:"physicalRoot,omitempty"`
	PhysicalPath string `json:"physicalPath,omitempty"`
	Device       uint64 `json:"device"`
	Inode        uint64 `json:"inode"`
}

type journalEntry struct {
	Path          string                   `json:"path"`
	Operation     string                   `json:"operation,omitempty"`
	BeforeExists  bool                     `json:"beforeExists"`
	BeforeHash    string                   `json:"beforeHash,omitempty"`
	BeforeSize    int64                    `json:"beforeSize,omitempty"`
	BeforeMode    uint32                   `json:"beforeMode,omitempty"`
	SymlinkTarget string                   `json:"symlinkTarget,omitempty"`
	BeforeImage   string                   `json:"beforeImage,omitempty"`
	RemovedImage  string                   `json:"removedImage,omitempty"`
	AfterExists   bool                     `json:"afterExists"`
	AfterHash     string                   `json:"afterHash,omitempty"`
	AfterMode     uint32                   `json:"afterMode,omitempty"`
	GitExclusion  bool                     `json:"gitExclusion,omitempty"`
	PhysicalRoot  string                   `json:"physicalRoot,omitempty"`
	PhysicalPath  string                   `json:"physicalPath,omitempty"`
	ExclusionEdit *gitExclusionJournalEdit `json:"exclusionEdit,omitempty"`
}

// transactionClaimOps is copied into each acquisition and its retirement.
// Tests coordinate filesystem boundaries without changing other callers.
type transactionClaimOps struct {
	lstat  func(string) (os.FileInfo, error)
	mkdir  func(string, os.FileMode) error
	open   func(string, int, os.FileMode) (*os.File, error)
	stat   func(*os.File) (os.FileInfo, error)
	flock  func(int, int) error
	close  func(*os.File) error
	remove func(string) error
	rmdir  func(string) error
}

func defaultTransactionClaimOps() transactionClaimOps {
	return transactionClaimOps{os.Lstat, os.Mkdir, os.OpenFile, (*os.File).Stat, syscall.Flock, (*os.File).Close, os.Remove, syscall.Rmdir}
}

type transactionClaim struct {
	file          *os.File
	ops           transactionClaimOps
	lockName      string
	txRoot        string
	agentsRoot    string
	createdParent os.FileInfo
	exclusion     gitExclusionClaim
}

// RecoverTransactions acquires the project mutation claim and restores a
// pending journal. Application services call it before loading dependency
// state so a half-written registry.lock never becomes planning input.
func RecoverTransactions(ctx context.Context, projectDirectory string) error {
	_, err := RecoverTransactionsWithStatus(ctx, projectDirectory)
	return err
}

// RecoverTransactionsWithStatus also reports whether a pending journal was
// rolled back, independently of subsequent cleanup errors.
func RecoverTransactionsWithStatus(ctx context.Context, projectDirectory string) (rolledBack bool, err error) {
	return recoverTransactionsWithOps(ctx, projectDirectory, nil)
}

func recoverTransactionsWithOps(ctx context.Context, projectDirectory string, ops *transactionClaimOps) (_ bool, err error) {
	claim, err := claimTransactionsWithOps(projectDirectory, ops)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	rolledBack, err := recoverPendingTransaction(ctx, projectDirectory, &claim.exclusion)
	if err != nil {
		return false, err
	}
	return rolledBack, cleanStagingTransactions(projectDirectory)
}

// Close ends mutation authority before retiring the pathname. Another caller
// may acquire a new inode immediately after unlink; only empty-directory
// cleanup and descriptor disposal may follow that boundary.
func (claim *transactionClaim) Close() error {
	if claim == nil || claim.file == nil {
		return nil
	}
	exclusionErr := claim.exclusion.close()
	file := claim.file
	claim.file = nil
	matched, inspectErr := claim.ops.matches(file, claim.lockName)
	var retireErr, directoryErr error
	if inspectErr == nil && matched {
		if err := claim.ops.remove(claim.lockName); err != nil && !errors.Is(err, os.ErrNotExist) {
			retireErr = claimError("retire", claim.lockName, err)
		}
		if retireErr == nil {
			directoryErr = claim.ops.removeEmptyDirectory(claim.txRoot)
			if claim.createdParent != nil {
				info, err := claim.ops.lstat(claim.agentsRoot)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					directoryErr = errors.Join(directoryErr, claimError("inspect created parent", claim.agentsRoot, err))
				} else if err == nil && os.SameFile(info, claim.createdParent) {
					directoryErr = errors.Join(directoryErr, claim.ops.removeEmptyDirectory(claim.agentsRoot))
				}
			}
		}
	}
	return errors.Join(exclusionErr, inspectErr, retireErr, directoryErr, claim.ops.dispose(file, claim.lockName, true))
}

func claimTransactions(projectDirectory string) (*transactionClaim, error) {
	return claimTransactionsWithOps(projectDirectory, nil)
}

// ClaimSetupMutation admits a setup write only when it cannot strand journal
// recovery. The caller holds the returned claim through the state write. This
// never recovers or cleans a pending transaction.
func ClaimSetupMutation(projectDirectory string, requestsTracking bool) (func() error, error) {
	return claimSetupMutation(projectDirectory, requestsTracking, nil)
}

func claimSetupMutation(projectDirectory string, requestsTracking bool, ops *transactionClaimOps) (func() error, error) {
	projectDirectory, err := filepath.Abs(projectDirectory)
	if err != nil {
		return nil, fmt.Errorf("locate the project before writing setup state: %w", err)
	}
	// Refuse an existing incompatible journal without even retiring its stale
	// lock. Recheck under the claim in case a transaction started in between.
	if err := checkSetupMutation(projectDirectory, requestsTracking); err != nil {
		return nil, err
	}
	claim, err := claimTransactionsWithOps(projectDirectory, ops)
	if err != nil {
		return nil, err
	}
	if err := checkSetupMutation(projectDirectory, requestsTracking); err != nil {
		return nil, errors.Join(err, claim.Close())
	}
	return claim.Close, nil
}

func checkSetupMutation(projectDirectory string, requestsTracking bool) error {
	_, err := inspectTransactions(projectDirectory)
	var pending *PendingTransactionError
	if !errors.As(err, &pending) {
		return err
	}
	manifest, err := loadJournal(projectDirectory, pending.ID)
	if err != nil {
		return err
	}
	exclusion, receiptIgnore := manifest.exclusionRecoveryTargets()
	var target string
	// Setup serializes and writes both dependency state files, regardless of
	// which selection changed or whether tracking was requested.
	for _, entry := range manifest.Entries {
		if entry.Path == "agents.yaml" || entry.Path == ".agents/registry.lock" {
			target = entry.Path
			break
		}
	}
	if target == "" && requestsTracking {
		switch {
		case exclusion:
			target = gitExcludePath
		case receiptIgnore:
			target = ".agents/.gitignore"
		}
	}
	if target == "" {
		return nil
	}
	var policy string
	if exclusion || receiptIgnore {
		policy = " with tracking disabled"
	}
	return &RecoveryConflictError{ID: pending.ID, Detail: fmt.Sprintf("a pending transaction may restore %s and blocks this setup write; run 'acr realize' without --track in the owning project %q%s before retrying setup", target, projectDirectory, policy)}
}

const transactionClaimAttempts = 8

var errTransactionClaimChanged = errors.New("transaction claim changed during acquisition")

func claimTransactionsWithOps(projectDirectory string, injected *transactionClaimOps) (*transactionClaim, error) {
	ops := defaultTransactionClaimOps()
	if injected != nil {
		ops = *injected
	}
	txRoot := filepath.Join(projectDirectory, filepath.FromSlash(transactionDirectory))
	agentsRoot := filepath.Join(projectDirectory, ".agents")
	lockName := filepath.Join(projectDirectory, filepath.FromSlash(transactionLockPath))
	var createdParent os.FileInfo
	var retryErr error
	for attempt := 0; attempt < transactionClaimAttempts; attempt++ {
		parent, created, err := ops.ensureDirectory(agentsRoot, 0o755)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, errTransactionClaimChanged) {
				retryErr = err
				continue
			}
			return nil, err
		}
		if created {
			createdParent = parent
		}
		if _, _, err := ops.ensureDirectory(txRoot, 0o700); err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, errTransactionClaimChanged) {
				retryErr = err
				continue
			}
			return nil, err
		}
		current, err := ops.lstat(lockName)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, claimError("inspect", lockName, err)
		}
		if err == nil && !current.Mode().IsRegular() {
			return nil, fmt.Errorf("transaction claim %s must be a regular file, not a symlink or special file", lockName)
		}
		// O_NOFOLLOW closes the lstat/open symlink gap; O_NONBLOCK avoids waiting
		// on a FIFO substituted between those operations. Stat still requires a file.
		file, err := ops.open(lockName, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
		if err != nil {
			err = claimCreationError("open", lockName, err)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, errTransactionClaimChanged) {
				retryErr = err
				continue
			}
			return nil, err
		}
		opened, err := ops.stat(file)
		if err != nil {
			return nil, errors.Join(claimError("stat descriptor", lockName, err), ops.dispose(file, lockName, false))
		}
		if !opened.Mode().IsRegular() {
			return nil, errors.Join(fmt.Errorf("transaction claim %s must be a regular file", lockName), ops.dispose(file, lockName, false))
		}
		if err := ops.flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			var lockErr error = &TransactionLockUnavailableError{Path: transactionLockPath, Err: err}
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				lockErr = &TransactionBusyError{Path: transactionLockPath}
			}
			// Failed acquisition owns only its descriptor, never the pathname. Leave
			// inert residue for a later successful owner instead of detaching a rival.
			return nil, errors.Join(lockErr, ops.dispose(file, lockName, false))
		}
		matched, inspectErr := ops.matches(file, lockName)
		if inspectErr != nil || !matched {
			disposeErr := ops.dispose(file, lockName, true)
			if inspectErr != nil || disposeErr != nil {
				return nil, errors.Join(inspectErr, disposeErr)
			}
			retryErr = errTransactionClaimChanged
			continue
		}
		return &transactionClaim{file: file, ops: ops, lockName: lockName, txRoot: txRoot, agentsRoot: agentsRoot, createdParent: createdParent}, nil
	}
	return nil, claimError(fmt.Sprintf("retry acquisition after %d attempts", transactionClaimAttempts), lockName, retryErr)
}

// Darwin/APFS can return EINVAL when open(O_CREAT) or mkdir races rmdir.
// These creation calls use fixed valid flags/modes. Mark only their EINVAL
// for bounded turnover retry, preserving the actual errno. A later lstat
// cannot establish the race: another claimant may already have recreated it.
// EINVAL from inspection, locking, or disposal remains a terminal error.
func claimCreationError(operation, filename string, err error) error {
	if errors.Is(err, syscall.EINVAL) {
		err = fmt.Errorf("%w: %w", errTransactionClaimChanged, err)
	}
	return claimError(operation, filename, err)
}

func claimError(operation, filename string, err error) error {
	return fmt.Errorf("%s transaction claim %s: %w; check filesystem permissions and retry after other mutations finish", operation, filename, err)
}

func (ops transactionClaimOps) ensureDirectory(filename string, mode os.FileMode) (os.FileInfo, bool, error) {
	info, err := ops.lstat(filename)
	created := false
	if errors.Is(err, os.ErrNotExist) {
		err = ops.mkdir(filename, mode)
		created = err == nil
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, false, claimCreationError("create directory", filename, err)
		}
		info, err = ops.lstat(filename)
	}
	if err != nil {
		return nil, false, claimError("inspect directory", filename, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("transaction claim directory %s must be a directory, not a symlink or special file", filename)
	}
	return info, created, nil
}

func (ops transactionClaimOps) matches(file *os.File, filename string) (bool, error) {
	opened, err := ops.stat(file)
	if err != nil {
		return false, claimError("stat locked descriptor", filename, err)
	}
	current, err := ops.lstat(filename)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, claimError("inspect locked path", filename, err)
	}
	return opened.Mode().IsRegular() && current.Mode().IsRegular() && os.SameFile(opened, current), nil
}

func (ops transactionClaimOps) dispose(file *os.File, filename string, locked bool) error {
	var unlockErr, closeErr error
	if locked {
		if err := ops.flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
			unlockErr = claimError("unlock", filename, err)
		}
	}
	// Always close, including when unlock failed. Never retry an acquisition
	// whose old descriptor could not be disposed of successfully.
	if err := ops.close(file); err != nil {
		closeErr = claimError("close", filename, err)
	}
	return errors.Join(unlockErr, closeErr)
}

func (ops transactionClaimOps) removeEmptyDirectory(filename string) error {
	err := ops.rmdir(filename)
	if err == nil || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
		return nil
	}
	return claimError("remove empty directory", filename, err)
}

func inspectTransactions(projectDirectory string) ([]TransactionNote, error) {
	agentsRoot := filepath.Join(projectDirectory, ".agents")
	if info, err := os.Lstat(agentsRoot); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspect transaction parent .agents: %w", err)
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("transaction parent .agents must be a directory, not a symlink or special file")
	}
	txRoot := filepath.Join(projectDirectory, filepath.FromSlash(transactionDirectory))
	if info, err := os.Lstat(txRoot); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("inspect transaction directory: %w", err)
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("transaction directory must be a directory, not a symlink or special file")
	}
	entries, err := os.ReadDir(txRoot)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect transaction directory: %w", err)
	}
	var notes []TransactionNote
	var pending []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if strings.HasPrefix(entry.Name(), ".staging-") {
			notes = append(notes, TransactionNote{Code: "stale_transaction_staging", Path: path.Join(transactionDirectory, entry.Name())})
			continue
		}
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		pending = append(pending, entry.Name())
	}
	sort.Strings(pending)
	if len(pending) > 1 {
		return nil, &RecoveryConflictError{Detail: "multiple canonical journals exist: " + strings.Join(pending, ", ")}
	}
	if len(pending) == 1 {
		manifest, err := loadJournal(projectDirectory, pending[0])
		if err != nil {
			return nil, err
		}
		return nil, &PendingTransactionError{ID: pending[0], SchemaVersion: manifest.SchemaVersion}
	}
	sort.Slice(notes, func(i, j int) bool { return notes[i].Path < notes[j].Path })
	return notes, nil
}

func cleanStagingTransactions(projectDirectory string) error {
	root := filepath.Join(projectDirectory, filepath.FromSlash(transactionDirectory))
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect transaction staging: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ".staging-") {
			if strings.HasPrefix(entry.Name(), ".staging-complete-") {
				// Keep the retired journal until its rename is durable. The
				// shared exclusion fence depends on this even during cleanup.
				if err := journalDirectorySync(root); err != nil {
					return fmt.Errorf("sync transaction directory %q before removing retired journal: %w", root, err)
				}
			}
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				return fmt.Errorf("remove stale transaction staging %q: %w", entry.Name(), err)
			}
		}
	}
	return nil
}

func recoverPendingTransaction(ctx context.Context, projectDirectory string, claim *gitExclusionClaim) (bool, error) {
	_, err := inspectTransactions(projectDirectory)
	var pending *PendingTransactionError
	if err == nil {
		return false, nil
	}
	if !errors.As(err, &pending) {
		return false, err
	}
	manifest, err := loadJournal(projectDirectory, pending.ID)
	if err != nil {
		return false, err
	}
	if err := recoverJournal(ctx, projectDirectory, claim, pending.ID, manifest); err != nil {
		return false, err
	}
	return true, nil
}

func recoverJournal(ctx context.Context, projectDirectory string, claim *gitExclusionClaim, id string, manifest journalManifest) error {
	journalDir := filepath.Join(projectDirectory, filepath.FromSlash(path.Join(transactionDirectory, id)))
	type recovery struct {
		entry     journalEntry
		before    []byte
		root      *os.Root
		restore   bool
		discard   bool
		from      string
		to        string
		gitBefore fileSnapshot
		receipt   fileSnapshot
	}
	projectRoot, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return WrapProjectAccessError(projectDirectory, "open project directory for transaction recovery", err)
	}
	defer projectRoot.Close()
	journalRoot, err := os.OpenRoot(journalDir)
	if err != nil {
		return &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("open journal %s: %v", id, err)}
	}
	defer journalRoot.Close()
	exclusionRoot, exclusionPath, err := recoveryGitExclusion(ctx, projectRoot, projectDirectory, manifest)
	if err != nil {
		return &RecoveryConflictError{ID: id, Detail: err.Error()}
	}
	if exclusionRoot != "" {
		if err := claim.acquire(ctx, exclusionRoot, projectDirectory, id); err != nil {
			return err
		}
		if manifest.SchemaVersion == exclusionJournalSchemaVersion && !claim.hasJournal {
			return &RecoveryConflictError{ID: id, Detail: "Git exclusion journal has no matching shared fence; restore the original fence before retrying"}
		}
	}
	var recoveries []recovery
	for index, entry := range manifest.Entries {
		switch entry.Operation {
		case vendorPromotion:
			stage := path.Join(transactionDirectory, id, vendorStageName(index))
			preserved := recoveredVendorPath(id, index)
			// A live occupant is foreign when the recorded tree is already
			// in staging or has been moved out during rollback.
			location, err := vendorTreeLocation(projectRoot, preserved, stage, entry.Path)
			if err != nil {
				return &RecoveryConflictError{ID: id, Detail: err.Error()}
			}
			// The before-state is absence. An absent promotion is rolled back,
			// as is a preserved one, which may have been edited since it moved.
			if location == "" || location == preserved {
				continue
			}
			if err := requireVendorTree(projectRoot, location, entry.AfterHash); err != nil {
				return &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("%v; to roll it back, delete %q or move it outside %s", err, location, transactionDirectory)}
			}
			recoveries = append(recoveries, recovery{entry: entry, root: projectRoot, restore: location == entry.Path, discard: location == stage, from: location, to: preserved})
			continue
		case vendorRetirement:
			preserved := recoveredVendorPath(id, index)
			// Rollback never overwrites this tree, so edits travel with it.
			location, err := vendorTreeLocation(projectRoot, preserved, entry.Path)
			if err != nil {
				return &RecoveryConflictError{ID: id, Detail: err.Error()}
			}
			if location == "" {
				// Only a package is declared by the state being restored.
				if isLegacyVendorPath(entry.Path) {
					continue
				}
				return &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("recorded vendor tree %q is missing; return it to that path", entry.Path)}
			}
			recoveries = append(recoveries, recovery{entry: entry, root: projectRoot, restore: location == preserved, from: location, to: entry.Path})
			continue
		}
		root, target, err := journalLocation(projectRoot, claim.root, exclusionPath, entry)
		if err != nil {
			return &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
		current, err := snapshotJournalFile(root, target)
		if err != nil {
			return &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
		var before []byte
		if entry.BeforeExists {
			before, err = journalRoot.ReadFile(entry.BeforeImage)
			if err != nil || int64(len(before)) != entry.BeforeSize || contentHash(before) != entry.BeforeHash {
				return &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("before-image for %s is missing or corrupt", entry.Path)}
			}
		}
		matchesBefore := current.exists == entry.BeforeExists && (!current.exists || current.hash == entry.BeforeHash && uint32(current.mode.Perm()) == entry.BeforeMode && current.symlinkTarget == entry.SymlinkTarget)
		matchesAfter := current.exists == entry.AfterExists && (!current.exists || current.hash == entry.AfterHash && uint32(current.mode.Perm()) == entry.AfterMode && current.symlinkTarget == "")
		if entry.GitExclusion {
			edit := entry.ExclusionEdit
			if !matchesBefore {
				var reason string
				switch {
				case !matchesAfter:
					reason = "matches neither journal before-state nor after-state"
				case edit == nil || edit.AfterGeneration == (fileGeneration{}):
					reason = "has the journal after-state but no recorded installation generation"
				case current.generation != edit.AfterGeneration:
					reason = "has the journal after-state but a different file generation"
				}
				if reason != "" {
					return &RecoveryConflictError{ID: id, Detail: gitExclusionRecoveryDetail(filepath.Join(root.Name(), target), journalDir, reason)}
				}
			}
			if edit == nil {
				continue // Legacy entries can only be accepted at their before-state.
			}
			receipt, err := inspectGitExclusionReceiptRecovery(root, edit.Receipt)
			if err != nil {
				return &RecoveryConflictError{ID: id, Detail: err.Error()}
			}
			recoveries = append(recoveries, recovery{entry: entry, before: before, root: root, restore: !matchesBefore,
				gitBefore: fileSnapshot{exists: current.exists, hash: current.hash, mode: current.mode, generation: current.generation}, receipt: receipt})
			continue
		}
		if !matchesBefore && !matchesAfter {
			return &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("%s matches neither journal before-state nor after-state", entry.Path)}
		}
		recoveries = append(recoveries, recovery{entry: entry, before: before, root: root, restore: matchesAfter})
	}
	// Recheck the shared exclusion at its write boundary before changing local
	// targets. The claim coordinates ACR writers, not external editors.
	for _, item := range recoveries {
		if !item.entry.GitExclusion {
			continue
		}
		if item.restore {
			// The manifest rename may be visible even if its directory sync was
			// interrupted. Make the recorded generation durable before using it.
			if err := journalDirectorySync(journalDir); err != nil {
				return &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("sync Git exclusion installation proof in journal %q: %v", journalDir, err)}
			}
		}
		if err := rollbackGitExclusion(journalDir, item.root, item.entry, item.before, item.gitBefore, item.receipt, item.restore, claim.preparing != nil); err != nil {
			return &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
	}
	for _, item := range recoveries {
		if item.entry.GitExclusion || !item.restore {
			continue
		}
		if item.entry.Operation == vendorPromotion {
			if err := preserveVendorTree(item.root, item.from, item.to); err != nil {
				return fmt.Errorf("roll back vendor promotion %q: %w", item.entry.Path, err)
			}
			continue
		}
		if item.entry.Operation == vendorRetirement {
			if _, err := ensureParentDirectories(item.root, item.to); err != nil {
				return fmt.Errorf("recreate parents for retired vendor tree %q: %w", item.entry.Path, err)
			}
			if err := moveVendorTree(item.root, item.from, item.to); err != nil {
				return fmt.Errorf("restore retired vendor tree %q: %w", item.entry.Path, err)
			}
			continue
		}
		target := item.entry.Path
		if item.entry.BeforeExists {
			if _, err := ensureParentDirectories(item.root, target); err != nil {
				return fmt.Errorf("recreate parents for %q during transaction recovery: %w", item.entry.Path, err)
			}
			if isFileTransactionRemoval(item.entry.Operation) && item.entry.RemovedImage != "" {
				removedRoot, openErr := os.OpenRoot(journalDir)
				if openErr == nil {
					removedState, inspectErr := snapshotJournalFile(removedRoot, item.entry.RemovedImage)
					closeErr := removedRoot.Close()
					if inspectErr == nil && closeErr == nil && removedState.exists && removedState.hash == item.entry.BeforeHash && uint32(removedState.mode.Perm()) == item.entry.BeforeMode && removedState.symlinkTarget == item.entry.SymlinkTarget {
						removedTarget := path.Join(transactionDirectory, id, item.entry.RemovedImage)
						if renameErr := projectRoot.Rename(removedTarget, target); renameErr == nil {
							continue
						}
					}
				}
			}
			if item.entry.SymlinkTarget != "" {
				if err := item.root.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("remove %q before transaction symlink recovery: %w", item.entry.Path, err)
				}
				if err := item.root.Symlink(item.entry.SymlinkTarget, target); err != nil {
					return fmt.Errorf("restore symlink %q from transaction journal: %w", item.entry.Path, err)
				}
			} else if err := writeFileAtomic(item.root, target, item.before, os.FileMode(item.entry.BeforeMode)); err != nil {
				return fmt.Errorf("restore %q from transaction journal: %w", item.entry.Path, err)
			}
		} else if err := item.root.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %q during transaction recovery: %w", item.entry.Path, err)
		}
	}
	directories := append([]journalDirectory(nil), manifest.Directories...)
	sort.Slice(directories, func(i, j int) bool {
		return strings.Count(directories[i].Path, "/") > strings.Count(directories[j].Path, "/")
	})
	for _, directory := range directories {
		entry := journalEntry{Path: directory.Path, GitExclusion: directory.GitExclusion, PhysicalRoot: directory.PhysicalRoot, PhysicalPath: directory.PhysicalPath}
		root, target, err := journalLocation(projectRoot, claim.root, exclusionPath, entry)
		if err != nil {
			return &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
		info, err := root.Lstat(target)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect transaction-created directory %q: %w", directory.Path, err)
		}
		device, inode, ok := filesystemIdentity(info)
		if !ok || !info.IsDir() || device != directory.Device || inode != directory.Inode {
			continue
		}
		if err := root.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
			return fmt.Errorf("remove transaction-created directory %q: %w", directory.Path, err)
		}
	}
	for _, item := range recoveries {
		// Only staging is deleted with the journal. Moved trees stay reachable.
		if !item.discard {
			continue
		}
		if err := requireVendorTree(item.root, item.from, item.entry.AfterHash); err != nil {
			return &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
	}
	if err := removeEmptyVendorRecoveryDirectory(projectRoot, id); err != nil {
		return err
	}
	if manifest.SchemaVersion == exclusionJournalSchemaVersion {
		if err := verifyAndSyncOwnerRollback(projectRoot, id, manifest); err != nil {
			return fmt.Errorf("verify and sync owner rollback before retiring journal %q: %w", journalDir, err)
		}
	}
	if claim.preparing != nil {
		if _, err := claim.verifyFenceBefore(*claim.preparing, true); err != nil {
			return err
		}
	}
	if exclusionRoot != "" {
		if err := claim.sync(); err != nil {
			return err
		}
	}
	if err := retireJournal(journalDir, claim); err != nil {
		return fmt.Errorf("remove recovered transaction journal: %w", err)
	}
	return nil
}

func applyPlanJournaled(ctx context.Context, projectDirectory string, plan Plan, finalize Finalizer, vendors VendorTreeChanges, claim *gitExclusionClaim) error {
	projectRoot, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return WrapProjectAccessError(projectDirectory, "open project directory for journaled realization", err)
	}
	defer projectRoot.Close()
	var mutations []preparedOperation
	for _, operation := range plan.Operations {
		if operation.Kind == OperationPreserve {
			continue
		}
		if !operation.GitExclusion && !operation.stateFile {
			if err := ValidateRealizationPath(operation.Path); err != nil {
				return fmt.Errorf("planned operation path: %w", err)
			}
		}
		root, target, err := resolveOperationLocation(projectRoot, claim.root, operation)
		if err != nil {
			return err
		}
		snapshot, err := snapshotFile(root, target)
		if err != nil {
			return err
		}
		if !matchesBeforeState(operation, snapshot) {
			return fmt.Errorf("target %q changed after planning; rerun realization to produce a fresh plan", operation.Path)
		}
		if operation.exclusionChange != nil {
			if err := operation.exclusionChange.recheck(root, target); err != nil {
				return err
			}
		}
		if !operation.remove && contentHash(operation.content) != operation.AfterHash {
			return fmt.Errorf("planned content hash for %q is inconsistent", operation.Path)
		}
		if operation.afterApply != nil || (!operation.remove && needsWrite(snapshot, operation)) || (operation.remove && snapshot.exists) {
			mutations = append(mutations, preparedOperation{operation: operation, root: root, path: target, snapshot: snapshot})
		}
	}
	for _, vendor := range vendors.Retirements {
		if err := requireVendorTree(projectRoot, vendor.path, vendor.hash); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	id, journalDir, err := createJournal(ctx, projectDirectory, mutations, vendors, claim)
	if err != nil {
		return err
	}
	for index, vendor := range vendors.Installs {
		prepared := preparedOperation{operation: Operation{Path: vendor.Path}, root: projectRoot, path: vendor.Path}
		created, err := transactionParents(projectRoot, vendor.Path)
		if err != nil {
			return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("create vendor parents for %q: %w", vendor.Path, err))
		}
		if err := recordCreatedDirectories(projectDirectory, journalDir, prepared, created); err != nil {
			return recoverApplyFailure(projectDirectory, journalDir, claim, err)
		}
		for _, directory := range created {
			if err := journalDirectorySync(filepath.Join(projectDirectory, filepath.FromSlash(path.Dir(directory.path)))); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("sync vendor parent of %q: %w", directory.path, err))
			}
		}
		stage := path.Join(transactionDirectory, id, vendorStageName(index))
		if err := moveVendorTree(projectRoot, stage, vendor.Path); err != nil {
			return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("promote vendor package %q: %w", vendor.Path, err))
		}
		transactionRenameHook(vendor.Path)
	}
	for _, prepared := range mutations {
		if prepared.operation.afterApply != nil {
			content, err := prepared.operation.afterApply()
			if err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("capture applied evidence: %w", err))
			}
			prepared.operation.content = content
			prepared.operation.AfterHash = contentHash(content)
			// Persist the actual after-hash before writing the receipt so crash
			// recovery recognizes either its old or its fully bound new bytes.
			manifest, err := loadJournal(projectDirectory, filepath.Base(journalDir))
			if err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, claim, err)
			}
			for i := range manifest.Entries {
				if manifest.Entries[i].Path == prepared.operation.Path {
					manifest.Entries[i].AfterHash = prepared.operation.AfterHash
				}
			}
			encoded, err := marshalJournal(manifest)
			if err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, claim, err)
			}
			if err := journalFileWriter(filepath.Join(journalDir, journalManifestFilename), encoded, 0o600); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, claim, err)
			}
		}
		if !prepared.operation.remove {
			created, err := transactionParents(prepared.root, prepared.path)
			if err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("create parents for %s: %w", diagnostic.Token(prepared.operation.Path), err))
			}
			if err := recordCreatedDirectories(projectDirectory, journalDir, prepared, created); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("record parents for %q: %w", prepared.operation.Path, err))
			}
		}
		physical := prepared.operation
		physical.Path = prepared.path
		if physical.exclusionChange != nil {
			if err := applyGitExclusion(journalDir, claim, physical.Path, physical.content, os.FileMode(physical.Mode), physical.exclusionChange); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("apply %s: %w", gitExcludePath, err))
			}
			continue
		}
		if _, err := transactionWriter(prepared.root, physical); err != nil {
			return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("apply %s %s: %w", prepared.operation.Kind, diagnostic.Token(prepared.operation.Path), err))
		}
		if physical.GitExclusion {
			if err := claim.sync(); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, claim, err)
			}
		}
		transactionRenameHook(prepared.operation.Path)
	}
	if finalize != nil {
		if err := finalize(plan.NextLedger); err != nil {
			return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("persist realization ledger: %w", err))
		}
	}
	for index, vendor := range vendors.Retirements {
		if err := requireVendorTree(projectRoot, vendor.path, vendor.hash); err != nil {
			return recoverApplyFailure(projectDirectory, journalDir, claim, err)
		}
		preserved := recoveredVendorPath(id, len(vendors.Installs)+index)
		if err := preserveVendorTree(projectRoot, vendor.path, preserved); err != nil {
			return recoverApplyFailure(projectDirectory, journalDir, claim, fmt.Errorf("retire vendor tree %q: %w", vendor.path, err))
		}
		transactionRenameHook(vendor.path)
		if err := requireVendorTree(projectRoot, preserved, vendor.hash); err != nil {
			return recoverApplyFailure(projectDirectory, journalDir, claim, err)
		}
	}
	if err := retireJournal(journalDir, claim); err != nil {
		return fmt.Errorf("remove completed transaction journal: %w", err)
	}
	return nil
}

func retireJournal(journalDir string, claim *gitExclusionClaim) error {
	parent := filepath.Dir(journalDir)
	if claim.preparing != nil {
		// Retain the exact rolled-back journal until the fence records proof.
		// The separate name also keeps normal staging cleanup from deleting it.
		retired := filepath.Join(parent, exclusionRetirementPrefix+filepath.Base(journalDir))
		if err := journalRename(journalDir, retired); err != nil {
			return err
		}
		transactionRenameHook(exclusionRetirementPrefix)
		return journalDirectorySync(parent)
	}
	retired := filepath.Join(parent, ".staging-complete-"+filepath.Base(journalDir))
	if err := journalRename(journalDir, retired); err != nil {
		return err
	}
	if err := journalDirectorySync(parent); err != nil {
		return err
	}
	if err := os.RemoveAll(retired); err != nil {
		return err
	}
	if err := journalDirectorySync(parent); err != nil {
		return err
	}
	if claim.hasJournal {
		return claim.clearJournal()
	}
	return nil
}

func recoverApplyFailure(projectDirectory, journalDir string, claim *gitExclusionClaim, applyErr error) error {
	// Rollback still needs to run after an interrupted apply. Git's own
	// inspection deadline bounds the lookup during recovery.
	if _, err := recoverPendingTransaction(context.Background(), projectDirectory, claim); err != nil {
		return &IncompleteRecoveryError{ApplyErr: applyErr, RecoveryErr: err, JournalDir: journalDir}
	}
	return fmt.Errorf("%w; all filesystem changes were rolled back", applyErr)
}

// IncompleteRecoveryError reports an apply failure whose automatic recovery
// did not finish — a target that matches neither the planned after-state nor
// the recorded before-image, which is what a concurrent write looks like.
//
// It is typed so a caller can tell an incomplete recovery from a complete
// rollback. Claiming every file was restored when the journal is still
// pending sends an operator looking for a problem that is right there on disk.
// The journal is preserved for reconciliation; recovery never overwrites the
// conflicting content to make itself succeed.
type IncompleteRecoveryError struct {
	ApplyErr    error
	RecoveryErr error
	JournalDir  string
}

func (err *IncompleteRecoveryError) Error() string {
	return fmt.Sprintf("%v; automatic recovery failed: %v; journal preserved at %s", err.ApplyErr, err.RecoveryErr, err.JournalDir)
}

// Unwrap exposes the original apply failure, so a caller inspecting for a
// transaction conflict still finds it.
func (err *IncompleteRecoveryError) Unwrap() error { return err.ApplyErr }

func createJournal(ctx context.Context, projectDirectory string, mutations []preparedOperation, vendors VendorTreeChanges, claim *gitExclusionClaim) (string, string, error) {
	id, err := transactionID()
	if err != nil {
		return "", "", err
	}
	if id == "" || strings.Contains(id, "/") || strings.HasPrefix(id, ".") {
		return "", "", fmt.Errorf("invalid generated transaction ID %q", id)
	}
	parent := filepath.Join(projectDirectory, filepath.FromSlash(transactionDirectory))
	staging := filepath.Join(parent, ".staging-"+id)
	canonical := filepath.Join(parent, id)
	if err := os.Mkdir(staging, 0o700); err != nil {
		return "", "", fmt.Errorf("create transaction staging: %w", err)
	}
	removeStaging := true
	defer func() {
		if removeStaging {
			// A failed removal leaves inert staging for the next mutating run and must not replace the journal error.
			_ = os.RemoveAll(staging)
		}
	}()
	if err := os.Mkdir(filepath.Join(staging, "before"), 0o700); err != nil {
		return "", "", err
	}
	manifest := journalManifest{SchemaVersion: journalSchemaVersion, ID: id, Entries: make([]journalEntry, 0, len(vendors.Installs)+len(vendors.Retirements)+len(mutations))}
	if len(vendors.Installs)+len(vendors.Retirements) != 0 {
		manifest.SchemaVersion = vendorJournalSchemaVersion
	}
	seenVendors := make(map[string]bool, len(vendors.Installs)+len(vendors.Retirements))
	for index, vendor := range vendors.Installs {
		if err := validateVendorTreeRoot(vendor.Path); err != nil {
			return "", "", err
		}
		if seenVendors[vendor.Path] {
			return "", "", fmt.Errorf("duplicate vendor promotion target %q", vendor.Path)
		}
		seenVendors[vendor.Path] = true
		hash, err := stageVendorTree(staging, vendorStageName(index), vendor.Files)
		if err != nil {
			return "", "", fmt.Errorf("stage vendor package %q: %w", vendor.Path, err)
		}
		manifest.Entries = append(manifest.Entries, journalEntry{Path: vendor.Path, Operation: vendorPromotion, AfterExists: true, AfterHash: hash})
	}
	for _, vendor := range vendors.Retirements {
		validPath := isLegacyVendorPath(vendor.path) || validateVendorTreeRoot(vendor.path) == nil
		if !validPath || !validHash(vendor.hash) || seenVendors[vendor.path] {
			return "", "", fmt.Errorf("invalid or duplicate vendor retirement target %q", vendor.path)
		}
		seenVendors[vendor.path] = true
		manifest.Entries = append(manifest.Entries, journalEntry{Path: vendor.path, Operation: vendorRetirement, BeforeExists: true, BeforeHash: vendor.hash})
	}
	for index, mutation := range mutations {
		entry := journalEntry{
			Path: mutation.operation.Path, BeforeExists: mutation.snapshot.exists,
			BeforeHash: mutation.snapshot.hash, BeforeSize: int64(len(mutation.snapshot.content)), BeforeMode: uint32(mutation.snapshot.mode.Perm()),
			AfterExists: !mutation.operation.remove, AfterHash: mutation.operation.AfterHash, AfterMode: mutation.operation.Mode,
			GitExclusion: mutation.operation.GitExclusion, PhysicalRoot: mutation.operation.physicalRoot, PhysicalPath: mutation.operation.physicalPath,
			ExclusionEdit: mutation.operation.exclusionChange.journalEdit(),
		}
		if entry.ExclusionEdit != nil {
			manifest.SchemaVersion = exclusionJournalSchemaVersion
		}
		if mutation.snapshot.exists {
			entry.BeforeImage = fmt.Sprintf("before/%06d", index)
			if err := journalFileWriter(filepath.Join(staging, filepath.FromSlash(entry.BeforeImage)), mutation.snapshot.content, 0o600); err != nil {
				return "", "", err
			}
		}
		manifest.Entries = append(manifest.Entries, entry)
	}
	encoded, err := marshalJournal(manifest)
	if err != nil {
		return "", "", err
	}
	if err := journalFileWriter(filepath.Join(staging, journalManifestFilename), encoded, 0o600); err != nil {
		return "", "", err
	}
	if err := journalDirectorySync(filepath.Join(staging, "before")); err != nil {
		return "", "", err
	}
	if err := journalDirectorySync(staging); err != nil {
		return "", "", err
	}
	if err := claim.publishJournal(ctx, manifest.Entries, projectDirectory, canonical); err != nil {
		return "", "", err
	}
	if err := journalRename(staging, canonical); err != nil {
		return "", "", fmt.Errorf("commit transaction journal: %w", err)
	}
	removeStaging = false
	if err := journalDirectorySync(parent); err != nil {
		return "", "", err
	}
	return id, canonical, nil
}

func marshalJournal(manifest journalManifest) ([]byte, error) {
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func recordCreatedDirectories(projectDirectory, journalDir string, mutation preparedOperation, created []rootedDirectory) error {
	if len(created) == 0 {
		return nil
	}
	manifest, err := loadJournal(projectDirectory, filepath.Base(journalDir))
	if err != nil {
		return err
	}
	for _, directory := range created {
		device, inode, ok := filesystemIdentity(directory.info)
		if !ok {
			return fmt.Errorf("cannot identify created directory %q", directory.path)
		}
		logical := directory.path
		if mutation.operation.GitExclusion {
			logical = mutation.operation.Path + ":parent:" + directory.path
		}
		manifest.Directories = append(manifest.Directories, journalDirectory{
			Path: logical, GitExclusion: mutation.operation.GitExclusion,
			PhysicalRoot: mutation.operation.physicalRoot, PhysicalPath: directory.path,
			Device: device, Inode: inode,
		})
	}
	sort.Slice(manifest.Directories, func(i, j int) bool { return manifest.Directories[i].Path < manifest.Directories[j].Path })
	encoded, err := marshalJournal(manifest)
	if err != nil {
		return err
	}
	return journalFileWriter(filepath.Join(journalDir, journalManifestFilename), encoded, 0o600)
}

func filesystemIdentity(info os.FileInfo) (uint64, uint64, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(stat.Dev), uint64(stat.Ino), true
}

func loadJournal(projectDirectory, id string) (journalManifest, error) {
	filename := filepath.Join(projectDirectory, filepath.FromSlash(path.Join(transactionDirectory, id, journalManifestFilename)))
	return loadJournalAt(filename, id)
}

func loadJournalAt(filename, id string) (journalManifest, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("canonical journal %s has no readable manifest", id)}
	}
	// Dispatch before interpreting fields that a newer format may have added.
	version, err := journalVersion(data)
	if err != nil {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("decode journal %s manifest: %v", id, err)}
	}
	switch version {
	case journalSchemaVersion, vendorJournalSchemaVersion:
		var legacy struct {
			Entries legacyJournalEntries `json:"entries"`
		}
		if err := json.Unmarshal(data, &legacy); err != nil {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("decode journal %s entries: %v", id, err)}
		}
	case exclusionJournalSchemaVersion:
	default:
		return journalManifest{}, &UnsupportedJournalVersionError{Version: version}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var manifest journalManifest
	if err := decoder.Decode(&manifest); err != nil {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("decode journal %s manifest: %v", id, err)}
	}
	if err := requireJSONEOF(decoder); err != nil {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("decode journal %s manifest: %v", id, err)}
	}
	if manifest.SchemaVersion != version {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "journal schemaVersion changed between dispatch and decoding"}
	}
	if manifest.ID != id {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal directory %s disagrees with manifest ID %s", id, manifest.ID)}
	}
	vendorJournal := manifest.SchemaVersion != journalSchemaVersion
	exclusionJournal := manifest.SchemaVersion == exclusionJournalSchemaVersion
	hasExclusionEdit := false
	for _, entry := range manifest.Entries {
		if entry.GitExclusion && (entry.Path != gitExcludePath || entry.PhysicalPath != "exclude" ||
			!filepath.IsAbs(entry.PhysicalRoot) || filepath.Clean(entry.PhysicalRoot) != entry.PhysicalRoot ||
			(entry.Operation != "" && entry.Operation != "splice") || entry.SymlinkTarget != "" ||
			exclusionJournal && entry.ExclusionEdit == nil) {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "journal Git exclusion does not match the fixed location or supported operation"}
		}
		if edit := entry.ExclusionEdit; edit != nil {
			valid := exclusionJournal && !hasExclusionEdit && entry.GitExclusion && entry.AfterExists &&
				validHash(entry.AfterHash) && entry.AfterMode <= 0o777 && entry.BeforeMode <= 0o777 &&
				(entry.BeforeExists && validHash(entry.BeforeHash) && entry.BeforeSize >= 0 && entry.BeforeSize <= maxTargetBytes &&
					edit.BeforeGeneration.Inode != 0 && edit.BeforeGeneration.Ctime != 0 ||
					!entry.BeforeExists && entry.BeforeHash == "" && entry.BeforeSize == 0 && entry.BeforeMode == 0 &&
						entry.BeforeImage == "" && edit.BeforeGeneration == (fileGeneration{}))
			if receipt := edit.Receipt; receipt != nil {
				valid = valid && (len(receipt.Before) == 0 && receipt.BeforeMode == 0 ||
					decodeGitSeparatorReceipt(receipt.Before) != (gitSeparatorReceipt{}) && receipt.BeforeMode <= 0o777) &&
					(receipt.AfterHash == "" || receipt.AfterReady && validHash(receipt.AfterHash)) &&
					(!receipt.AfterReady || edit.AfterGeneration != (fileGeneration{})) &&
					(receipt.RollbackHash == "" || len(receipt.Before) != 0 && validHash(receipt.RollbackHash))
			}
			if !valid {
				return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "journal contains an invalid Git exclusion receipt transition"}
			}
			hasExclusionEdit = true
		}
		if vendorJournal && entry.Operation == vendorPromotion {
			if validateVendorTreeRoot(entry.Path) != nil || entry.GitExclusion || entry.BeforeExists || !entry.AfterExists || !validHash(entry.AfterHash) {
				return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal contains invalid vendor promotion for %q", entry.Path)}
			}
			continue
		}
		if vendorJournal && entry.Operation == vendorRetirement {
			validPath := isLegacyVendorPath(entry.Path) || validateVendorTreeRoot(entry.Path) == nil
			if !validPath || entry.GitExclusion || !entry.BeforeExists || entry.AfterExists || !validHash(entry.BeforeHash) {
				return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal contains invalid vendor retirement for %q", entry.Path)}
			}
			continue
		}
		invalidPath := entry.Path == ""
		if !invalidPath && !entry.GitExclusion {
			if entry.Operation == "" {
				invalidPath = entry.Path != "agents.yaml" && entry.Path != ".agents/registry.lock" && entry.Path != ".agents/.acr-applied.json" && entry.Path != ".agents/.gitignore" && ValidateRealizationPath(entry.Path) != nil
			} else if entry.Operation == "vendor-remove" {
				invalidPath = validateVendorRemovalPath(entry.Path) != nil
			} else {
				invalidPath = validateFileTransactionPath(entry.Path) != nil
			}
		}
		if invalidPath {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal contains invalid target path %q", entry.Path)}
		}
		if entry.BeforeExists && (entry.BeforeImage == "" || entry.BeforeHash == "" ||
			entry.BeforeMode == 0 && entry.ExclusionEdit == nil) {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal entry %s has incomplete before-image metadata", entry.Path)}
		}
		if entry.BeforeImage != "" && (ValidateTargetPath(entry.BeforeImage) != nil || path.Dir(entry.BeforeImage) != "before") {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal entry %s has invalid before-image path %q", entry.Path, entry.BeforeImage)}
		}
		if entry.Operation != "" && entry.Operation != "remove" && entry.Operation != "vendor-remove" && entry.Operation != "splice" {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal entry %s has unsupported operation %q", entry.Path, entry.Operation)}
		}
		if entry.RemovedImage != "" && (!isFileTransactionRemoval(entry.Operation) || ValidateTargetPath(entry.RemovedImage) != nil || path.Dir(entry.RemovedImage) != "removed") {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal entry %s has invalid removed image", entry.Path)}
		}
	}
	if exclusionJournal && !hasExclusionEdit {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "schemaVersion 3 requires Git exclusion metadata"}
	}
	for _, directory := range manifest.Directories {
		if directory.Path == "" || (!directory.GitExclusion && ValidateRealizationDirectoryPath(directory.Path) != nil && !isVendorPromotionParent(directory.Path, manifest.Entries)) {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal contains invalid created directory %q", directory.Path)}
		}
		if directory.Device == 0 || directory.Inode == 0 {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal created directory %q has no filesystem identity", directory.Path)}
		}
	}
	return manifest, nil
}

// Inspect the top-level keys without decoding any body fields. The normal
// struct decoder would silently accept duplicate and case-insensitive keys.
func journalVersion(data []byte) (int, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return 0, errors.New("journal manifest must be a JSON object")
	}
	var version *int
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return 0, err
		}
		if name, ok := key.(string); ok && strings.EqualFold(name, "schemaVersion") {
			if name != "schemaVersion" || version != nil {
				return 0, errors.New("journal must contain exactly one case-exact schemaVersion")
			}
			if err := decoder.Decode(&version); err != nil || version == nil {
				return 0, errors.New("journal schemaVersion must be an integer")
			}
			continue
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return 0, err
		}
	}
	if _, err := decoder.Token(); err != nil {
		return 0, err
	}
	if err := requireJSONEOF(decoder); err != nil {
		return 0, err
	}
	if version == nil {
		return 0, errors.New("journal is missing schemaVersion")
	}
	return *version, nil
}

// Check every occurrence of entries in a legacy manifest, even one shadowed
// by a duplicate key. RawMessage distinguishes absence from explicit null.
type legacyJournalEntries struct{}

func (*legacyJournalEntries) UnmarshalJSON(data []byte) error {
	var entries []struct {
		ExclusionEdit json.RawMessage `json:"exclusionEdit"`
	}
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.ExclusionEdit != nil {
			return errors.New("exclusionEdit requires schemaVersion 3; drain draft journals with their matching safe ACR build")
		}
	}
	return nil
}

func requireJSONEOF(decoder *json.Decoder) error {
	var extra any
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return errors.New("unexpected trailing JSON value")
	}
	return err
}

func (manifest journalManifest) exclusionRecoveryTargets() (usesGitExclusion, usesReceiptIgnore bool) {
	for _, entry := range manifest.Entries {
		usesGitExclusion = usesGitExclusion || entry.GitExclusion
		usesReceiptIgnore = usesReceiptIgnore || entry.Path == ".agents/.gitignore"
	}
	for _, directory := range manifest.Directories {
		usesGitExclusion = usesGitExclusion || directory.GitExclusion
	}
	return usesGitExclusion, usesReceiptIgnore
}

func recoveryGitExclusion(ctx context.Context, projectRoot *os.Root, projectDirectory string, manifest journalManifest) (string, string, error) {
	usesGitExclusion, usesReceiptIgnore := manifest.exclusionRecoveryTargets()
	if !usesGitExclusion && !usesReceiptIgnore {
		return "", "", nil
	}
	// Check the live opt-in even for recovery called before dependency state
	// can be loaded, or from a command other than realize. A journal from a
	// tracked realization never contains this edit.
	tracked := skipsGitExclusion(ctx)
	if !tracked {
		project, err := snapshotFile(projectRoot, "agents.yaml")
		if err != nil {
			return "", "", fmt.Errorf("inspect agents.yaml before Git exclusion recovery: %w", err)
		}
		if project.exists {
			var policy struct {
				Track bool `yaml:"track_realized"`
			}
			// Malformed YAML has no effective opt-in. Preserve the ability
			// to restore the valid before-image of a default transaction.
			if err := yaml.Unmarshal(project.content, &policy); err == nil {
				tracked = policy.Track
			}
		}
	}
	if tracked {
		return "", "", errors.New("a pending transaction may restore the Git exclusion file or ACR's local ignore rule; finish its recovery with tracked mode disabled before retrying tracked realization")
	}
	if !usesGitExclusion {
		return "", "", nil
	}
	root, target, err := resolveGitExclude(ctx, projectDirectory)
	if err != nil {
		return "", "", fmt.Errorf("recompute project Git exclusion location: %w", err)
	}
	return root, target, nil
}

func journalLocation(projectRoot, exclusionRoot *os.Root, exclusionPath string, entry journalEntry) (*os.Root, string, error) {
	if !entry.GitExclusion {
		return projectRoot, entry.Path, nil
	}
	if !filepath.IsAbs(entry.PhysicalRoot) || filepath.Clean(entry.PhysicalRoot) != entry.PhysicalRoot {
		return nil, "", fmt.Errorf("invalid Git exclusion root for %s", entry.Path)
	}
	if err := ValidateTargetPath(entry.PhysicalPath); err != nil {
		return nil, "", fmt.Errorf("invalid Git exclusion path for %s", entry.Path)
	}
	if exclusionRoot == nil || entry.PhysicalRoot != exclusionRoot.Name() || entry.PhysicalPath != exclusionPath {
		return nil, "", fmt.Errorf("journal Git exclusion location for %s does not match this project", entry.Path)
	}
	return exclusionRoot, entry.PhysicalPath, nil
}

func writeSyncedFile(filename string, content []byte, mode os.FileMode) error {
	temporary := filename + ".tmp"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	defer os.Remove(temporary)
	written, writeErr := file.Write(content)
	if writeErr == nil && written != len(content) {
		writeErr = io.ErrShortWrite
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(temporary, filename); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(filename))
}

func syncDirectory(directory string) error {
	file, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

func randomTransactionID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate transaction ID: %w", err)
	}
	return hex.EncodeToString(value[:]), nil
}
