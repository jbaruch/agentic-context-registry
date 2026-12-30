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
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"go.yaml.in/yaml/v4"
)

const (
	// MaxNativeComponentBytes bounds ACR-generated selected plugin names on disk.
	MaxNativeComponentBytes = 255

	transactionDirectory    = ".agents/.acr-transactions"
	transactionLockPath     = transactionDirectory + "/.lock"
	journalSchemaVersion    = 1
	journalManifestFilename = "manifest.json"
	// Version 2 carries vendor directory operations. Journals
	// without them stay version 1, which older releases can still recover.
	vendorJournalSchemaVersion = 2
	// Version 3 adds exclusionEdit to file journals, with or without vendor operations.
	exclusionJournalSchemaVersion = 3
	// Version 4 adds post-commit vendor cleanup, with or without exclusionEdit.
	vendorCleanupJournalSchemaVersion = 4
	// Version 5 adds last-applied receipt rollback proof to cleanup journals.
	appliedRollbackJournalSchemaVersion = 5
	// Version 6 adds original file identity and security to Windows removals.
	originalRemovalJournalSchemaVersion = 6
	// Version 7 binds cleanup to a retained lock and a declaration change.
	retainedLockJournalSchemaVersion = 7
	// Version 8 binds forward-only uninstall cleanup to both state images
	// and can record an absent package for empty-parent cleanup only.
	uninstallCleanupJournalSchemaVersion = 8
)

var (
	// Only the first component beneath the native surface is generated. A
	// skill's descendants and script basenames come from the package.
	selectedNativeComponent = regexp.MustCompile(`^\.[^/]+/(?:skills|scripts|hooks|rules)/(acr___[a-z0-9._-]+)(?:/|$)`)

	transactionID                                     = randomTransactionID
	transactionRenameHook                             = func(string) {}
	journalDirectorySync                              = syncDirectory
	journalRename                                     = os.Rename
	rootedJournalRename                               = (*os.Root).Rename
	rootedJournalDirectorySync                        = syncTransactionDirectory
	rootedJournalFileWriter                           = writeFileAtomic
	transactionWriter          operationWriter        = writeOperation
	transactionParents         parentDirectoryCreator = ensureTransactionParents
)

// PendingTransactionPhase identifies the recovery path recorded by a validated journal.
type PendingTransactionPhase uint8

const (
	PendingRollback PendingTransactionPhase = iota + 1
	PendingCommittedCleanup
)

// PendingTransactionError prevents planning against an incomplete transaction.
type PendingTransactionError struct {
	ID                string
	SchemaVersion     int
	Phase             PendingTransactionPhase
	detail            string
	project           string
	committedLockHash string
}

// Actionable reports whether this refusal already names a recovery action.
func (err *PendingTransactionError) Actionable() bool {
	return err.Phase == PendingRollback || err.detail != ""
}

func (err *PendingTransactionError) Error() string {
	if err.detail != "" {
		return err.detail
	}
	return fmt.Sprintf("pending_transaction: transaction %s (schemaVersion %d) requires a mutating command to recover. Recover with the appropriate mutating ACR command in the verified owning project. For interrupted setup, run plain '%s' there before retrying setup.", err.ID, err.SchemaVersion, cli.ProjectCommand(err.project, "acr", "realize"))
}

// RecoveryConflictError means recovery could not verify the state it needs.
// The journal and current target are intentionally preserved.
type RecoveryConflictError struct {
	textDetail       string
	ID               string
	Detail           string
	cause            error
	committedCleanup bool
	project          string
}

func (err RecoveryConflictError) withDetail(format string, args ...any) *RecoveryConflictError {
	err.Detail = diagnostic.Messagef(false, format, args...)
	err.textDetail = diagnostic.Textf(format, args...)
	return &err
}

func (err *RecoveryConflictError) Error() string       { return err.message(false) }
func (err *RecoveryConflictError) TextMessage() string { return err.message(true) }
func (err *RecoveryConflictError) message(human bool) string {
	id := err.ID
	if id == "" {
		id = "<id>"
	}
	journal := path.Join(transactionDirectory, id)
	detail := err.Detail
	if human {
		detail = diagnostic.Escape(detail)
		if err.textDetail != "" {
			detail = err.textDetail
		}
	}
	if err.committedCleanup {
		return diagnostic.Messagef(human, "recovery_conflict: post-commit vendor cleanup at %q: ", journal) + detail + diagnostic.Messagef(human, "\npreserve the current files, journal and any matching recovery record. If you can verify and restore the exact committed evidence, run '%s' with a compatible CLI. Otherwise leave the state intact and escalate", cli.ProjectCommand(filepath.Clean(err.project), "acr", "realize"))
	}
	return "recovery_conflict: " + detail + diagnostic.Messagef(human, "\nuse %s as a reference and reconcile the affected targets to the journal before-state or a verifiable journal after-state, then retry", journal)
}

func (err *RecoveryConflictError) Unwrap() error { return err.cause }

// Actionable reports whether this conflict has phase-specific guidance.
func (err *RecoveryConflictError) Actionable() bool { return err.committedCleanup }

// UnsupportedJournalVersionError fails closed for in-flight formats this
// binary cannot safely interpret.
type UnsupportedJournalVersionError struct{ Version int }

func (err *UnsupportedJournalVersionError) Error() string       { return err.message(false) }
func (err *UnsupportedJournalVersionError) TextMessage() string { return err.message(true) }
func (err *UnsupportedJournalVersionError) message(human bool) string {
	return diagnostic.Messagef(human, "unsupported_journal_version: schemaVersion %d is not supported\nrun the matching ACR version", err.Version)
}

// TransactionBusyError reports a live mutating process or a persistent fence
// blocking a transaction claim.
type TransactionBusyError struct {
	Path  string
	fence bool
	cause error
}

// Actionable reports whether recovery instructions accompany the refusal.
func (err *TransactionBusyError) Actionable() bool { return err.fence }

func (err *TransactionBusyError) Unwrap() error { return err.cause }

func (err *TransactionBusyError) Error() string       { return err.message(false) }
func (err *TransactionBusyError) TextMessage() string { return err.message(true) }
func (err *TransactionBusyError) message(human bool) string {
	if err.fence {
		return diagnostic.Messagef(human, "transaction_busy: a pending recovery record blocks changes to %s", err.Path)
	}
	if err.cause != nil {
		return diagnostic.Messagef(human, "transaction_busy: another ACR mutation holds %s\nwaiting was interrupted, rerun the command to wait again", err.Path)
	}
	return diagnostic.Messagef(human, "transaction_busy: another ACR mutation holds %s", err.Path)
}

// TransactionLockUnavailableError reports a claim whose lock cannot be taken.
type TransactionLockUnavailableError struct {
	Path string
	Err  error
}

func (err *TransactionLockUnavailableError) Error() string       { return err.message(false) }
func (err *TransactionLockUnavailableError) TextMessage() string { return err.message(true) }
func (err *TransactionLockUnavailableError) message(human bool) string {
	return diagnostic.Messagef(human, "transaction_lock_unavailable: lock %s: %v\n%s", err.Path, err.Err, transactionLockRemedy)
}

func (err *TransactionLockUnavailableError) Unwrap() error { return err.Err }

type journalManifest struct {
	SchemaVersion   int                     `json:"schemaVersion"`
	ID              string                  `json:"id"`
	Entries         []journalEntry          `json:"entries"`
	Directories     []journalDirectory      `json:"directories,omitempty"`
	AppliedRollback *journalAppliedRollback `json:"appliedRollback,omitempty"`
	RetainedLock    *cleanupLockProof       `json:"retainedLock,omitempty"`
}

func (manifest journalManifest) supportsVendorCleanup() bool {
	switch manifest.SchemaVersion {
	case vendorCleanupJournalSchemaVersion, appliedRollbackJournalSchemaVersion, retainedLockJournalSchemaVersion, uninstallCleanupJournalSchemaVersion:
		return true
	default:
		return false
	}
}

type journalDirectory struct {
	Path         string `json:"path"`
	GitExclusion bool   `json:"gitExclusion,omitempty"`
	PhysicalRoot string `json:"physicalRoot,omitempty"`
	PhysicalPath string `json:"physicalPath,omitempty"`
	Device       uint64 `json:"device"`
	Inode        uint64 `json:"inode"`
}

// A Windows volume serial can be zero. The inode must still identify an object.
func (directory journalDirectory) hasFilesystemIdentity() bool { return directory.Inode != 0 }

func (directory *journalDirectory) UnmarshalJSON(data []byte) error {
	type fields journalDirectory
	var next fields
	wire := struct {
		*fields
		Device *uint64 `json:"device"`
		Inode  *uint64 `json:"inode"`
	}{fields: &next}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return err
	}
	if wire.Device == nil || wire.Inode == nil {
		return fmt.Errorf("journal created directory %q has no filesystem identity", next.Path)
	}
	next.Device, next.Inode = *wire.Device, *wire.Inode
	*directory = journalDirectory(next)
	return nil
}

// Windows removals retain the original NTFS object. A rename can change the
// generation timestamps, so only its volume, file ID and owner/group/DACL
// are recorded here in addition to the existing before-content and mode.
type journalRemovalIdentity struct {
	Device   uint64 `json:"device"`
	Inode    uint64 `json:"inode"`
	Security string `json:"security"`
}

func (id *journalRemovalIdentity) matches(current journalFileSnapshot) bool {
	return id == nil || current.exists && id.Device == current.generation.Device &&
		id.Inode == current.generation.Inode && id.Security == current.security
}

type journalEntry struct {
	Path            string                   `json:"path"`
	Operation       string                   `json:"operation,omitempty"`
	BeforeExists    bool                     `json:"beforeExists"`
	BeforeHash      string                   `json:"beforeHash,omitempty"`
	BeforeSize      int64                    `json:"beforeSize,omitempty"`
	BeforeMode      uint32                   `json:"beforeMode,omitempty"`
	SymlinkTarget   string                   `json:"symlinkTarget,omitempty"`
	BeforeImage     string                   `json:"beforeImage,omitempty"`
	RemovedImage    string                   `json:"removedImage,omitempty"`
	OriginalRemoval *journalRemovalIdentity  `json:"originalRemoval,omitempty"`
	AfterExists     bool                     `json:"afterExists"`
	AfterHash       string                   `json:"afterHash,omitempty"`
	AfterMode       uint32                   `json:"afterMode,omitempty"`
	GitExclusion    bool                     `json:"gitExclusion,omitempty"`
	PhysicalRoot    string                   `json:"physicalRoot,omitempty"`
	PhysicalPath    string                   `json:"physicalPath,omitempty"`
	ExclusionEdit   *gitExclusionJournalEdit `json:"exclusionEdit,omitempty"`
}

// transactionClaimOps is copied into each acquisition and its retirement.
// Tests coordinate filesystem boundaries without changing other callers.
type transactionClaimOps struct {
	lstat  func(*os.Root, string) (os.FileInfo, error)
	mkdir  func(*os.Root, string, os.FileMode) error
	open   func(*os.Root, string, int, os.FileMode) (*os.File, error)
	stat   func(*os.File) (os.FileInfo, error)
	lock   func(uintptr, bool) error
	close  func(*os.File) error
	remove func(*os.Root, string) error
}

func defaultTransactionClaimOps() transactionClaimOps {
	return transactionClaimOps{rootTransactionInfo, (*os.Root).Mkdir, (*os.Root).OpenFile, transactionFileInfo, setTransactionLock, (*os.File).Close, (*os.Root).Remove}
}

type transactionClaim struct {
	file             *os.File
	ops              transactionClaimOps
	project          *os.Root
	projectInfo      os.FileInfo
	directory        *os.Root
	createdParent    os.FileInfo
	createdDirectory os.FileInfo
	createdLock      bool
	exclusion        gitExclusionClaim
}

// RecoverTransactions acquires the project mutation claim and recovers a
// pending journal. Application services call it before loading dependency
// state so a half-written registry.lock never becomes planning input.
func RecoverTransactions(ctx context.Context, projectDirectory string) error {
	_, err := RecoverTransactionsWithStatus(ctx, projectDirectory)
	return err
}

// RecoverTransactionsWithStatus also reports whether a pending journal was
// rolled back, independently of subsequent cleanup errors.
func RecoverTransactionsWithStatus(ctx context.Context, projectDirectory string) (rolledBack bool, err error) {
	project, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return false, claimError("open project directory for", transactionLockPath, err)
	}
	defer project.Close()
	return RecoverRootTransactions(ctx, project)
}

// RecoverRootTransactions recovers journals belonging to the invocation's checkout.
func RecoverRootTransactions(ctx context.Context, project *os.Root) (bool, error) {
	return recoverTransactionsWithOps(ctx, project, nil)
}

func recoverTransactionsWithOps(ctx context.Context, root *os.Root, ops *transactionClaimOps) (_ bool, err error) {
	project, err := claimUnscopedProject(ctx, root)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, project.Close()) }()
	return project.recover(ctx, ops)
}

// Recover restores project journals before planning. Callers authorize any
// recovery of local dependencies under this claim first. An absent or empty
// transaction directory needs no journal claim while the project claim is held.
// The returned status records a rollback independently of cleanup errors.
func (project *ProjectClaim) Recover(ctx context.Context) (bool, error) {
	return project.recover(ctx, nil)
}

// FinishCommittedVendorCleanup finishes only the committed journal already
// inspected by the caller. It never takes the rollback path.
func (project *ProjectClaim) FinishCommittedVendorCleanup(ctx context.Context, expectedID string) (err error) {
	claim, err := project.claimJournal(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	_, err = inspectTransactionDirectory(claim.project.Name(), claim.directory)
	var pending *PendingTransactionError
	if !errors.As(err, &pending) || pending.Phase != PendingCommittedCleanup || pending.ID != expectedID {
		return err
	}
	id := strings.TrimPrefix(pending.ID, committedVendorPrefix)
	if err := finishVendorCleanup(ctx, claim, id, recoverVendorCleanup); err != nil {
		return err
	}
	return cleanStagingTransactions(claim)
}

// CleanTransactionStaging retires abandoned staging without recovering a
// canonical journal. Use it when a retry may find its prior journal already
// retired but still carrying disposable files.
func (project *ProjectClaim) CleanTransactionStaging(ctx context.Context) (err error) {
	if err := project.check(); err != nil {
		return err
	}
	notes, err := InspectRootTransactions(project.Root())
	if err != nil || len(notes) == 0 {
		return err
	}
	claim, err := project.claimJournal(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	if _, err := inspectTransactionDirectory(claim.project.Name(), claim.directory); err != nil {
		return err
	}
	return cleanStagingTransactions(claim)
}

func (project *ProjectClaim) recover(ctx context.Context, ops *transactionClaimOps) (_ bool, err error) {
	if err := project.check(); err != nil {
		return false, err
	}
	if _, idle := project.idleTransactions(); idle {
		return false, project.check()
	}
	claim, err := project.claimJournal(ctx, ops)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	rolledBack, err := recoverPendingTransaction(ctx, claim)
	if err != nil {
		return false, err
	}
	return rolledBack, cleanStagingTransactions(claim)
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
	retireErr := claim.retire(file)
	return errors.Join(exclusionErr, retireErr, claim.ops.dispose(file, true),
		claimError("close directory", transactionDirectory, claim.directory.Close()),
		claimError("close project directory", transactionLockPath, claim.project.Close()))
}

func (claim *transactionClaim) retire(file *os.File) error {
	// A borrowed lock is released by descriptor only. Its presence does not
	// give this acquisition ownership of any claim scaffolding.
	if !claim.createdLock {
		return nil
	}
	lockLeaf := path.Base(transactionLockPath)
	matched, err := claim.ops.matches(file, claim.directory, lockLeaf)
	if err != nil || !matched {
		return err
	}
	if err := claim.ops.remove(claim.directory, lockLeaf); err != nil && !errors.Is(err, os.ErrNotExist) {
		return claimError("retire", transactionLockPath, err)
	}
	return errors.Join(claim.removeEmptyDirectory(transactionDirectory, claim.createdDirectory),
		claim.removeEmptyDirectory(".agents", claim.createdParent))
}

// ClaimSetupMutation admits a setup write only when it cannot strand journal
// recovery. The caller holds the returned claim through the state write. This
// never recovers or cleans a pending transaction.
func ClaimSetupMutation(ctx context.Context, projectDirectory string, requestsTracking bool) (*os.Root, func() error, error) {
	return claimSetupMutation(ctx, projectDirectory, requestsTracking, nil)
}

// ClaimRootSetupMutation admits a lock policy write to .agents/.gitignore
// in the caller's open checkout.
func ClaimRootSetupMutation(root *os.Root) (func() error, error) {
	return ClaimRootSetupMutationContext(context.Background(), root)
}

// ClaimRootSetupMutationContext is ClaimRootSetupMutation with a cancellable lock wait.
func ClaimRootSetupMutationContext(ctx context.Context, root *os.Root) (func() error, error) {
	project, err := ClaimRootProjectContext(ctx, root)
	if err != nil {
		return nil, err
	}
	return holdSetupMutation(ctx, project, false, true, nil)
}

// WriteSetupFile atomically replaces one project file through the root that
// ClaimSetupMutation returned, provided it still matches the prepared
// before-image. Its parent directory must already exist.
func WriteSetupFile(project *os.Root, state StateFile) error {
	if len(state.Content) > maxTargetBytes {
		return &FileTooLargeError{Path: state.Path}
	}
	return replaceFileAtomic(project, state.Path, state.Content, os.FileMode(state.Mode), func() error {
		current, exists, err := ReadRootStateFile(project, state.Path)
		if err != nil {
			return err
		}
		if exists != state.BeforeExists || exists &&
			(current.Mode != state.BeforeMode || !bytes.Equal(current.Content, state.BeforeContent)) {
			return diagnostic.WithAdvice(fmt.Errorf("setup file %q changed before replacement", state.Path), "keep it stable and retry")
		}
		return nil
	}, nil)
}

// CheckSetupMutation checks the journal without acquiring or retiring a claim.
// A caller must still use ClaimSetupMutation when it is ready to write.
func CheckSetupMutation(projectDirectory string, requestsTracking bool) error {
	root, err := filepath.Abs(projectDirectory)
	if err != nil {
		return fmt.Errorf("locate the project before writing setup state: %w", err)
	}
	return checkSetupMutation(root, requestsTracking)
}

func claimSetupMutation(ctx context.Context, projectDirectory string, requestsTracking bool, ops *transactionClaimOps) (*os.Root, func() error, error) {
	project, err := claimProject(ctx, projectDirectory)
	if err != nil {
		return nil, nil, err
	}
	release, err := holdSetupMutation(ctx, project, requestsTracking, false, ops)
	if err != nil {
		return nil, nil, err
	}
	return project.Root(), release, nil
}

func holdSetupMutation(ctx context.Context, project *ProjectClaim, requestsTracking, writesIgnore bool, ops *transactionClaimOps) (func() error, error) {
	// Refuse an incompatible journal before touching its lock.
	if _, err := setupMutationPending(project.Root(), requestsTracking, writesIgnore); err != nil {
		return nil, errors.Join(err, project.Close())
	}
	claim, err := project.claimJournal(ctx, ops)
	if err != nil {
		return nil, errors.Join(err, project.Close())
	}
	release := func() error { return errors.Join(claim.Close(), project.Close()) }
	if _, err := setupMutationPending(claim.project, requestsTracking, writesIgnore); err != nil {
		return nil, errors.Join(err, release())
	}
	return release, nil
}

// ClaimRootStateMutation fences an ordinary dependency state write in the
// opened checkout. It admits disjoint journals without recovering them.
func ClaimRootStateMutation(root *os.Root) (func() error, error) {
	return ClaimRootStateMutationContext(context.Background(), root)
}

// ClaimRootStateMutationContext is ClaimRootStateMutation with a cancellable lock wait.
func ClaimRootStateMutationContext(ctx context.Context, root *os.Root) (func() error, error) {
	return ClaimRootInstallState(ctx, root, false)
}

// ClaimRootInstallState also protects tracking decisions made during first install.
func ClaimRootInstallState(ctx context.Context, root *os.Root, requestsTracking bool) (func() error, error) {
	project, err := ClaimRootProjectContext(ctx, root)
	if err != nil {
		return nil, err
	}
	claim, err := project.claimJournal(ctx, nil)
	if err != nil {
		return nil, errors.Join(err, project.Close())
	}
	release := func() error { return errors.Join(claim.Close(), project.Close()) }
	if _, err := setupMutationPending(claim.project, requestsTracking, false); err != nil {
		return nil, errors.Join(err, release())
	}
	return release, nil
}

func checkSetupMutation(projectDirectory string, requestsTracking bool) error {
	project, err := os.OpenRoot(projectDirectory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return WrapProjectAccessError("inspect transaction parent .agents", err)
	}
	defer project.Close()
	_, err = setupMutationPending(project, requestsTracking, false)
	return err
}

// setupMutationPending distinguishes a disjoint supported journal from one
// whose targets block setup even when no new journal is needed.
func setupMutationPending(project *os.Root, requestsTracking, writesIgnore bool) (*PendingTransactionError, error) {
	_, err := InspectRootTransactions(project)
	var pending *PendingTransactionError
	if !errors.As(err, &pending) {
		return nil, err
	}
	if strings.HasPrefix(pending.ID, committedVendorPrefix) {
		return nil, pending
	}
	directory, err := project.OpenRoot(transactionDirectory)
	if err != nil {
		return nil, WrapProjectAccessError("open "+transactionDirectory, err)
	}
	defer directory.Close()
	journal, err := openTransactionJournal(directory, pending.ID)
	if err != nil {
		return nil, err
	}
	defer journal.Close()
	manifest, err := loadRootJournal(journal, pending.ID, pending.ID)
	if err != nil {
		return nil, err
	}
	exclusion, receiptIgnore := manifest.exclusionRecoveryTargets()
	var target string
	// Setup serializes and writes both dependency state files, regardless of
	// which selection changed or whether tracking was requested.
	for _, entry := range manifest.Entries {
		if entry.Path == "agents.yaml" || entry.Path == ".agents/registry.lock" || writesIgnore && entry.Path == ".agents/.gitignore" {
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
		return pending, nil
	}
	var policy string
	if exclusion || receiptIgnore {
		policy = " with tracking disabled"
	}
	owner, err := filepath.Abs(project.Name())
	if err != nil {
		return nil, fmt.Errorf("locate the owning project before writing setup state: %w", err)
	}
	return nil, (RecoveryConflictError{ID: pending.ID}).withDetail("a pending transaction may restore %s and blocks this setup write\nrun '%s' without --track in the owning project %q%s before retrying setup", target, cli.ProjectCommand(owner, "acr", "realize"), owner, policy)
}

const transactionClaimAttempts = 8

var errTransactionClaimChanged = errors.New("transaction claim changed during acquisition")

func claimRootTransactions(ctx context.Context, root *os.Root, ops *transactionClaimOps) (*transactionClaim, error) {
	project, err := root.OpenRoot(".")
	if err != nil {
		return nil, claimError("open project directory for", transactionLockPath, err)
	}
	return acquireTransactions(ctx, project, ops)
}

// acquireTransactions takes ownership of project, including on failure.
func acquireTransactions(ctx context.Context, project *os.Root, injected *transactionClaimOps) (_ *transactionClaim, err error) {
	ops := defaultTransactionClaimOps()
	if injected != nil {
		ops = *injected
	}
	claim := &transactionClaim{ops: ops, project: project}
	defer func() {
		if claim.file == nil {
			err = errors.Join(err, claimError("close project directory", transactionLockPath, project.Close()))
		}
	}()
	if err := preflightTransactionRoot(project); err != nil {
		return nil, claimError("verify filesystem for", transactionLockPath, err)
	}
	claim.projectInfo, err = rootTransactionInfo(project, ".")
	if err != nil {
		return nil, claimError("inspect project directory for", transactionLockPath, err)
	}

	var retryErr error
	for attempt := 0; attempt < transactionClaimAttempts; attempt++ {
		if err := claim.verifyProject(); err != nil {
			return nil, err
		}
		retry, err := claim.acquire(ctx)
		if !retry {
			if err != nil {
				return nil, err
			}
			return claim, nil
		}
		retryErr = err
	}
	return nil, claimError(fmt.Sprintf("retry acquisition after %d attempts", transactionClaimAttempts), transactionLockPath, retryErr)
}

func (claim *transactionClaim) acquire(ctx context.Context) (retry bool, err error) {
	ops, project := claim.ops, claim.project
	// An abandoned attempt may leave residue. A retry treats it as existing
	// state rather than carrying creation evidence through turnover.
	claim.createdParent, claim.createdDirectory, claim.createdLock = nil, nil, false
	parent, created, err := ops.ensureDirectory(project, ".agents", 0o755)
	if err != nil {
		return claimTurnover(err), err
	}
	if created {
		claim.createdParent = parent
	}
	info, created, err := ops.ensureDirectory(project, transactionDirectory, 0o700)
	if err != nil {
		return claimTurnover(err), err
	}
	// Use this directory for both opening and retiring the lock, even if
	// the original project name no longer resolves after flock.
	directory, err := project.OpenRoot(transactionDirectory)
	if err != nil {
		return claimTurnover(err), claimError("bind directory", transactionDirectory, err)
	}
	claim.directory = directory
	defer func() {
		if claim.file == nil {
			if closeErr := directory.Close(); closeErr != nil {
				retry = false
				err = errors.Join(err, claimError("close directory", transactionDirectory, closeErr))
			}
		}
	}()
	pinned, err := directory.Stat(".")
	if err != nil {
		return claimTurnover(err), claimError("inspect bound directory", transactionDirectory, err)
	}
	if !sameTransactionFile(pinned, info) {
		return true, claimError("bind directory", transactionDirectory, errTransactionClaimChanged)
	}
	if created {
		claim.createdDirectory = pinned
	}

	lockLeaf := path.Base(transactionLockPath)
	current, err := ops.lstat(directory, lockLeaf)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, claimError("inspect", transactionLockPath, err)
	}
	if err == nil && !current.Mode().IsRegular() {
		return false, fmt.Errorf("transaction claim %s must be a regular file, not a symlink or special file", transactionLockPath)
	}
	// O_NOFOLLOW and O_NONBLOCK refuse a symlink or FIFO substituted after
	// lstat. Exclusive creation distinguishes our lock from a rival's.
	flags := os.O_RDWR | noFollowFlags
	create := errors.Is(err, os.ErrNotExist)
	if create {
		flags |= os.O_CREATE | os.O_EXCL
	}
	file, err := ops.open(directory, lockLeaf, flags, 0o600)
	if err != nil {
		if create && errors.Is(err, os.ErrExist) {
			return true, claimError("open", transactionLockPath, errTransactionClaimChanged)
		}
		if create {
			err = claimCreationError("open", transactionLockPath, err)
		} else {
			err = claimError("open", transactionLockPath, err)
		}
		return claimTurnover(err), err
	}
	claim.createdLock = create
	locked := false
	defer func() {
		if claim.file == nil {
			if disposeErr := ops.dispose(file, locked); disposeErr != nil {
				retry = false
				err = errors.Join(err, disposeErr)
			}
		}
	}()
	opened, err := ops.stat(file)
	if err != nil {
		return false, claimError("stat descriptor", transactionLockPath, err)
	}
	if !opened.Mode().IsRegular() {
		return false, fmt.Errorf("transaction claim %s must be a regular file, not a symlink or special file", transactionLockPath)
	}
	if err := waitTransactionLock(ctx, func() error { return ops.lock(file.Fd(), true) }); err != nil {
		// Failed flock gives no authority to retire the pathname. A later
		// acquisition can borrow any lock left here.
		return false, transactionLockError(transactionLockPath, err)
	}
	locked = true
	if err := claim.verifyProject(); err != nil {
		return false, errors.Join(err, claim.retire(file))
	}
	matched, err := ops.matches(file, directory, lockLeaf)
	if err != nil {
		return false, err
	}
	named, err := project.Lstat(transactionDirectory)
	if err != nil {
		return claimTurnover(err), claimError("inspect bound directory", transactionDirectory, err)
	}
	if !matched || !sameTransactionFile(named, info) {
		return true, claimError("bind directory", transactionDirectory, errTransactionClaimChanged)
	}
	if err := ctx.Err(); err != nil {
		return false, errors.Join(err, claim.retire(file))
	}
	claim.file = file
	return false, nil
}

const projectMoveGuidance = "preserve any transaction journal and Git recovery record. If Git metadata moved with the checkout, restore its original location. Otherwise retry in the owning project at its current location with --project"

func (claim *transactionClaim) verifyProject() error {
	guidance := projectMoveGuidance
	if claim.exclusion.hasJournal {
		guidance = movedGitRecoveryGuidance + " If Git metadata stayed at its recorded location, retry in the owning project at its current location with --project"
	}
	return verifyProjectBinding(claim.project, claim.projectInfo, "verify directory for transaction claim "+transactionLockPath, guidance)
}

func verifyProjectBinding(root *os.Root, held os.FileInfo, operation, guidance string) error {
	info, err := os.Stat(root.Name())
	if err == nil && sameTransactionFile(info, held) {
		return nil
	}
	if err == nil {
		err = errTransactionClaimChanged
	} else {
		err = fmt.Errorf("%w: %w", errTransactionClaimChanged, diagnostic.FilesystemCause(err))
	}
	return projectAccessError(operation, err, guidance)
}

func claimTurnover(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, errTransactionClaimChanged)
}

// Darwin/APFS can return EINVAL when open(O_CREAT) or mkdir races rmdir.
// These creation calls use fixed valid flags/modes. Mark only their EINVAL
// for bounded turnover retry, preserving the actual errno. A later lstat
// cannot establish the race: another claimant may already have recreated it.
// EINVAL from inspection, locking, or disposal remains a terminal error.
func claimCreationError(operation, filename string, err error) error {
	if errors.Is(err, syscall.EINVAL) {
		err = fmt.Errorf("%w: %w", errTransactionClaimChanged, diagnostic.FilesystemCause(err))
	}
	return claimError(operation, filename, err)
}

func claimError(operation, filename string, err error) error {
	if err == nil {
		return nil
	}
	guidance := "check filesystem permissions and retry after other mutations finish"
	if errors.Is(err, os.ErrNotExist) {
		guidance = "restore the project directory or verify --project, then retry after other mutations finish"
	}
	return diagnostic.WithAdvice(fmt.Errorf("%s transaction claim %s: %w", operation, filename, diagnostic.FilesystemCause(err)), guidance)
}

func (ops transactionClaimOps) ensureDirectory(root *os.Root, relative string, mode os.FileMode) (os.FileInfo, bool, error) {
	info, err := ops.lstat(root, relative)
	created := false
	if errors.Is(err, os.ErrNotExist) {
		err = ops.mkdir(root, relative, mode)
		created = err == nil
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, false, claimCreationError("create directory", relative, err)
		}
		info, err = ops.lstat(root, relative)
	}
	if err != nil {
		return nil, false, claimError("inspect directory", relative, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("transaction claim directory %s must be a directory, not a symlink or special file", relative)
	}
	return info, created, nil
}

func (ops transactionClaimOps) matches(file *os.File, root *os.Root, filename string) (bool, error) {
	opened, err := ops.stat(file)
	if err != nil {
		return false, claimError("stat locked descriptor", transactionLockPath, err)
	}
	current, err := ops.lstat(root, filename)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, claimError("inspect locked path", transactionLockPath, err)
	}
	return opened.Mode().IsRegular() && current.Mode().IsRegular() && sameTransactionFile(opened, current), nil
}

func (ops transactionClaimOps) dispose(file *os.File, locked bool) error {
	var unlockErr, closeErr error
	if locked {
		if err := ops.lock(file.Fd(), false); err != nil {
			unlockErr = claimError("unlock", transactionLockPath, err)
		}
	}
	// Always close, including when unlock failed. Never retry an acquisition
	// whose old descriptor could not be disposed of successfully.
	if err := ops.close(file); err != nil {
		closeErr = claimError("close", transactionLockPath, err)
	}
	return errors.Join(unlockErr, closeErr)
}

func (claim *transactionClaim) removeEmptyDirectory(relative string, expected os.FileInfo) error {
	if expected == nil {
		return nil
	}
	info, err := claim.ops.lstat(claim.project, relative)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return claimError("inspect directory before removal", relative, err)
	}
	if !sameTransactionFile(info, expected) {
		return nil
	}
	err = claim.ops.remove(claim.project, relative)
	if err == nil || errors.Is(err, os.ErrNotExist) || isDirectoryNotEmpty(err) {
		return nil
	}
	return claimError("remove empty directory", relative, err)
}

func inspectTransactions(projectDirectory string) ([]TransactionNote, error) {
	root, err := os.OpenRoot(projectDirectory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, WrapProjectAccessError("inspect transaction parent .agents", err)
	}
	defer root.Close()
	return InspectRootTransactions(root)
}

// InspectRootTransactions reports pending journals and inert staging without
// acquiring a claim or modifying the project.
func InspectRootTransactions(root *os.Root) ([]TransactionNote, error) {
	for _, name := range []string{".agents", transactionDirectory} {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, WrapProjectAccessError("inspect "+name, err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("transaction path %s must be a directory, not a symlink or special file", name)
		}
	}
	directory, err := root.OpenRoot(transactionDirectory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, WrapProjectAccessError("open "+transactionDirectory, err)
	}
	defer directory.Close()
	return inspectTransactionDirectory(root.Name(), directory)
}

func inspectTransactionDirectory(project string, directory *os.Root) ([]TransactionNote, error) {
	entries, err := fs.ReadDir(directory.FS(), ".")
	if err != nil {
		return nil, WrapProjectAccessError("read "+transactionDirectory, err)
	}
	var notes []TransactionNote
	var pending []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), committedVendorPrefix) {
			pending = append(pending, entry.Name())
			continue
		}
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
		conflict := &RecoveryConflictError{Detail: "multiple pending journals exist: " + strings.Join(pending, ", ")}
		for _, name := range pending {
			if strings.HasPrefix(name, committedVendorPrefix) {
				return nil, committedCleanupConflict(project, name, conflict)
			}
		}
		return nil, conflict
	}
	if len(pending) == 1 {
		id, committed := strings.CutPrefix(pending[0], committedVendorPrefix)
		journal, err := openTransactionJournal(directory, pending[0])
		if err != nil {
			return nil, guideJournalConflict(project, pending[0], err)
		}
		defer journal.Close()
		manifest, err := loadRootJournal(journal, id, pending[0])
		if err != nil {
			return nil, guideJournalConflict(project, pending[0], err)
		}
		result := &PendingTransactionError{ID: pending[0], SchemaVersion: manifest.SchemaVersion, Phase: PendingRollback, project: filepath.Clean(project)}
		if committed {
			if !manifest.supportsVendorCleanup() {
				return nil, committedCleanupConflict(project, pending[0], errors.New("committed vendor cleanup requires schemaVersion 4, 5, 7, or 8"))
			}
			result.Phase = PendingCommittedCleanup
			if fenceBasename(id) && !strings.HasPrefix(id, ".") {
				if manifest.RetainedLock != nil {
					result.committedLockHash = manifest.RetainedLock.Hash
				} else {
					for _, entry := range manifest.Entries {
						if entry.Path != ".agents/registry.lock" {
							continue
						}
						if result.committedLockHash != "" || !entry.AfterExists || !validHash(entry.AfterHash) {
							result.committedLockHash = ""
							break
						}
						result.committedLockHash = entry.AfterHash
					}
				}
			}
			result.detail = "pending_transaction: preserve the owning worktree, journal and any matching recovery record, then run '" + cli.ProjectCommand(filepath.Clean(project), "acr", "realize") + "' with a CLI that supports the recorded journal and recovery record to finish vendor cleanup"
		}
		return nil, result
	}
	sort.Slice(notes, func(i, j int) bool { return notes[i].Path < notes[j].Path })
	return notes, nil
}

func cleanStagingTransactions(claim *transactionClaim) error {
	if err := claim.verifyProject(); err != nil {
		return err
	}
	root := claim.directory
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return WrapProjectAccessError("read transaction staging "+transactionDirectory, err)
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ".staging-") {
			if strings.HasPrefix(entry.Name(), ".staging-complete-") {
				// Keep the retired journal until its rename is durable. The
				// shared exclusion fence depends on this even during cleanup.
				if err := syncRootDirectory(root, "."); err != nil {
					return WrapProjectAccessError("sync "+transactionDirectory+" before removing retired journal", err)
				}
			}
			if err := root.RemoveAll(entry.Name()); err != nil {
				return WrapProjectAccessError("remove stale transaction staging "+path.Join(transactionDirectory, entry.Name()), err)
			}
		}
	}
	return nil
}

func recoverPendingTransaction(ctx context.Context, claim *transactionClaim) (bool, error) {
	if err := claim.verifyProject(); err != nil {
		return false, err
	}
	_, err := inspectTransactionDirectory(claim.project.Name(), claim.directory)
	var pending *PendingTransactionError
	if err == nil {
		return false, nil
	}
	if !errors.As(err, &pending) {
		return false, err
	}
	if id, ok := strings.CutPrefix(pending.ID, committedVendorPrefix); ok {
		return false, finishVendorCleanup(ctx, claim, id, recoverVendorCleanup)
	}
	err = recoverJournal(ctx, claim, pending.ID)
	return err == nil, err
}

func (claim *transactionClaim) openJournal(id string) (*os.Root, error) {
	return openTransactionJournal(claim.directory, id)
}

func openTransactionJournal(directory *os.Root, id string) (*os.Root, error) {
	relative := path.Join(transactionDirectory, id)
	if !fenceBasename(id) || strings.HasPrefix(id, ".") {
		return nil, &RecoveryConflictError{Detail: "expected a canonical transaction journal ID"}
	}
	info, err := directory.Lstat(id)
	if err != nil {
		return nil, WrapProjectAccessError("inspect canonical journal "+relative, err)
	}
	if !info.IsDir() {
		return nil, (RecoveryConflictError{ID: id}).withDetail("expected a directory at %q\nrestore the original journal before retrying", relative)
	}
	root, err := directory.OpenRoot(id)
	if err != nil {
		return nil, WrapProjectAccessError("open canonical journal "+relative, err)
	}
	return root, nil
}

// acquireJournalExclusion binds recovery to the same shared fence in either
// the rollback or the committed cleanup phase.
func (owner *transactionClaim) acquireJournalExclusion(ctx context.Context, manifest journalManifest) (gitLayout, error) {
	id := manifest.ID
	projectRoot, claim := owner.project, &owner.exclusion
	layout, err := recoveryGitExclusion(ctx, projectRoot, manifest)
	if err != nil {
		return gitLayout{}, &RecoveryConflictError{ID: id, Detail: err.Error(), cause: err}
	}
	if layout.present() {
		if err := owner.verifyProject(); err != nil {
			return gitLayout{}, err
		}
		if err := claim.acquire(ctx, projectRoot, layout, id); err != nil {
			return gitLayout{}, err
		}
	}
	hasExclusionEdit := manifest.hasExclusionEdit()
	if claim.hasJournal || hasExclusionEdit {
		if !claim.hasJournal || !layout.present() {
			return gitLayout{}, (RecoveryConflictError{ID: id}).withDetail("journal and shared Git recovery record disagree\nrestore the original records before retrying")
		}
		fence, snapshot, err := readGitExclusionFence(claim.root)
		if err != nil || !snapshot.exists || fence.Journal != id || !fence.Project.matches(owner.projectInfo) ||
			hasExclusionEdit && !fence.matchesJournal(manifest) {
			return gitLayout{}, (RecoveryConflictError{ID: id}).withDetail("journal has no matching shared Git recovery record\nrestore the original records before retrying")
		}
		repo, err := claim.repository(projectRoot, layout)
		if bindingErr := owner.verifyProject(); bindingErr != nil {
			return gitLayout{}, bindingErr
		}
		if err != nil {
			return gitLayout{}, &RecoveryConflictError{ID: id, Detail: err.Error(), cause: err}
		}
		if fence.checkRepository(repo) != nil || repo.registration != fence.Registration {
			return gitLayout{}, (RecoveryConflictError{ID: id}).withDetail("cannot verify the owning project's Git exclusion metadata and worktree registration\nrestore the original metadata before retrying")
		}
	}
	return layout, nil
}

func recoverJournal(ctx context.Context, owner *transactionClaim, id string) error {
	if err := owner.verifyProject(); err != nil {
		return err
	}
	journalRoot, err := owner.openJournal(id)
	if err != nil {
		return err
	}
	defer journalRoot.Close()
	manifest, err := loadRootJournal(journalRoot, id, id)
	if err != nil {
		return err
	}
	if err := preflightRecoveryPaths(owner.project, manifest); err != nil {
		return &RecoveryConflictError{ID: id, Detail: err.Error()}
	}
	layout, err := owner.acquireJournalExclusion(ctx, manifest)
	if err != nil {
		return err
	}
	journalDir := path.Join(transactionDirectory, id)
	projectRoot, claim := owner.project, &owner.exclusion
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
	var recoveries []recovery
	for index, entry := range manifest.Entries {
		switch entry.Operation {
		case vendorCleanup:
			// Cleanup has not started, or its moves were already undone.
			continue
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
				return (RecoveryConflictError{ID: id}).withDetail("%v\nto roll it back, delete %q or move it outside %s", err, location, transactionDirectory)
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
				return (RecoveryConflictError{ID: id}).withDetail("recorded vendor tree %q is missing\nreturn it to that path", entry.Path)
			}
			recoveries = append(recoveries, recovery{entry: entry, root: projectRoot, restore: location == preserved, from: location, to: entry.Path})
			continue
		}
		if entry.Path == appliedReceiptPath && manifest.AppliedRollback.isCompensating() {
			continue // Receipt recovery is conditional on its forward generation.
		}
		root, target, err := journalLocation(projectRoot, claim.root, entry)
		if err != nil {
			return &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
		current, err := snapshotJournalFile(root, target)
		if err != nil {
			return &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
		var before []byte
		if entry.BeforeExists {
			before, err = readRootJournalFile(journalRoot, entry.BeforeImage)
			if err != nil || int64(len(before)) != entry.BeforeSize || contentHash(before) != entry.BeforeHash {
				return &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("before-image for %s is missing or corrupt", entry.Path)}
			}
		}
		matchesBefore := current.exists == entry.BeforeExists && (!current.exists || current.hash == entry.BeforeHash && uint32(current.mode.Perm()) == entry.BeforeMode && current.symlinkTarget == entry.SymlinkTarget)
		if matchesBefore && !entry.OriginalRemoval.matches(current) {
			return (RecoveryConflictError{ID: id}).withDetail("cannot verify the original Windows file and ACL for %q\npreserve the journal", entry.Path)
		}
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
					detail, advice := gitExclusionRecoveryDetail(gitExcludePath, journalDir, reason)
					return RecoveryConflictError{ID: id}.withDetail("%s\n%s", detail, advice)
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
		if err := owner.verifyProject(); err != nil {
			return err
		}
		if item.restore {
			// The manifest rename may be visible even if its directory sync was
			// interrupted. Make the recorded generation durable before using it.
			if err := syncRootDirectory(journalRoot, "."); err != nil {
				return &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("sync Git exclusion installation proof in journal %q: %v", journalDir, diagnostic.FilesystemCause(err))}
			}
		}
		if err := rollbackGitExclusion(journalRoot, id, item.root, item.entry, item.before, item.gitBefore, item.receipt, item.restore, claim.preparing != nil); err != nil {
			return &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
	}
	for _, item := range recoveries {
		if item.entry.GitExclusion || !item.restore {
			continue
		}
		if err := owner.verifyProject(); err != nil {
			return err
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
				removedState, inspectErr := snapshotJournalFile(journalRoot, item.entry.RemovedImage)
				if inspectErr == nil && removedState.exists && removedState.hash == item.entry.BeforeHash && uint32(removedState.mode.Perm()) == item.entry.BeforeMode && removedState.symlinkTarget == item.entry.SymlinkTarget && item.entry.OriginalRemoval.matches(removedState) {
					removedTarget := path.Join(transactionDirectory, id, item.entry.RemovedImage)
					inspectErr = fileTransactionRename(projectRoot, removedTarget, target)
					if inspectErr == nil {
						continue
					}
					// Keep a usable staged object for retry, even where recovery
					// could reconstruct a missing object from the before-image.
					if allowsReconstructedRemoval {
						return fmt.Errorf("restore staged removal %s: %w", diagnostic.Token(target), diagnostic.FilesystemCause(inspectErr))
					}
				}
				if !allowsReconstructedRemoval {
					if inspectErr == nil {
						inspectErr = errors.New("the moved file no longer matches the journal")
					}
					cause := diagnostic.FilesystemCause(inspectErr)
					return (RecoveryConflictError{ID: id, cause: cause}).withDetail("cannot restore the original Windows file and ACL for %s: %v\npreserve the journal and restore access to its original removed-file image", diagnostic.Token(target), cause)
				}
			}
			if item.entry.SymlinkTarget != "" {
				if err := restoreJournalSymlink(item.root, item.entry); err != nil {
					return fmt.Errorf("restore symlink %s from transaction journal: %w", diagnostic.Token(target), diagnostic.FilesystemCause(err))
				}
			} else {
				var generation *fileGeneration
				if proof := manifest.AppliedRollback; proof.isCompensating() {
					if stamp, ok := proof.Targets[target]; ok {
						generation = &stamp
					}
				}
				if err := replaceFileAtomic(item.root, target, item.before, os.FileMode(item.entry.BeforeMode), nil, generation); err != nil {
					return fmt.Errorf("restore %q from transaction journal: %w", item.entry.Path, err)
				}
				if generation != nil && *generation != (fileGeneration{}) {
					manifest.AppliedRollback.Targets[target] = *generation
					if err := writeRootJournal(journalRoot, manifest); err != nil {
						return fmt.Errorf("record restored generation for %q: %w", target, err)
					}
				}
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
		root, target, err := journalLocation(projectRoot, claim.root, entry)
		if err != nil {
			return &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
		info, err := rootTransactionInfo(root, target)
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
		if err := root.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) && !isDirectoryNotEmpty(err) {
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
	if err := verifyAndSyncOwnerRollback(projectRoot, id, manifest); err != nil {
		return fmt.Errorf("rollback was not confirmed for journal %q: verify and sync restored state: %w", journalDir, err)
	}
	if err := restoreAppliedReceipt(owner, journalRoot, manifest); err != nil {
		return fmt.Errorf("rollback was not confirmed for journal %q: restore last-applied evidence: %w", journalDir, err)
	}
	if err := removeEmptyVendorRecoveryDirectory(projectRoot, id); err != nil {
		return err
	}
	// A previous attempt may have removed the directory but failed to sync its parent.
	if err := syncRootDirectory(projectRoot, ".agents"); err != nil {
		return fmt.Errorf("rollback was not confirmed for journal %q: sync .agents after vendor recovery directory cleanup: %w", journalDir, err)
	}
	if claim.preparing != nil {
		if _, err := claim.verifyFenceBefore(*claim.preparing, true); err != nil {
			return err
		}
	}
	if layout.present() {
		if err := claim.sync(); err != nil {
			return err
		}
	}
	return retireJournal(owner, id)
}

func (engine *Engine) applyPlanJournaled(ctx context.Context, plan Plan, current Ledger, finalize Finalizer, vendors VendorTreeChanges, owner *transactionClaim) error {
	if err := owner.verifyProject(); err != nil {
		return err
	}
	projectRoot, claim := owner.project, &owner.exclusion
	var mutations []preparedOperation
	captureDirectories := false
	for _, operation := range plan.Operations {
		if operation.Kind == OperationPreserve {
			continue
		}
		if !operation.GitExclusion && !operation.stateFile {
			if err := ValidateRealizationPath(operation.Path); err != nil {
				return fmt.Errorf("planned operation path: %w", err)
			}
			if operation.OwnershipAfter == OwnershipGenerated {
				match := selectedNativeComponent.FindStringSubmatch(operation.Path)
				if match != nil && len(match[1]) > MaxNativeComponentBytes {
					return diagnostic.WithAdvice(fmt.Errorf("generated name in %q exceeds %d bytes", operation.Path, MaxNativeComponentBytes), "regenerate the target using its compact plugin name")
				}
			}
		}
		if operation.GitExclusion && claim.root != nil {
			if err := claim.layout.verifyExclusion(projectRoot, claim.root); err != nil {
				return err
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
			return diagnostic.WithAdvice(fmt.Errorf("target %q changed after planning", operation.Path), "rerun realization to produce a fresh plan")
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
			captureDirectories = captureDirectories || (operation.Path == appliedReceiptPath && operation.afterApply != nil)
		}
	}
	for _, vendor := range vendors.Retirements {
		if err := requireVendorTree(projectRoot, vendor.path, vendor.hash); err != nil {
			return err
		}
	}
	for _, vendor := range vendors.Cleanups {
		if err := requireVendorCleanupTree(projectRoot, vendor.path, vendor.hash); err != nil {
			return err
		}
		if vendors.uninstall && vendor.hash != "" {
			if err := checkVendorCleanupAccess(projectRoot, vendor.path); err != nil {
				return err
			}
		}
	}
	if !allowsReconstructedRemoval && (len(vendors.Installs)+len(vendors.Retirements)+len(vendors.Cleanups) != 0) {
		for _, prepared := range mutations {
			if prepared.operation.remove {
				return errors.New("Windows cannot combine native file removal and vendor changes in one journal")
			}
		}
	}
	if err := preflightPlanMutations(mutations); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var appliedRollback *journalAppliedRollback
	if len(vendors.Cleanups) != 0 && !vendors.uninstall {
		var err error
		appliedRollback, err = planAppliedRollback(projectRoot, current, plan, mutations)
		if err != nil {
			return err
		}
	}
	id, err := createJournal(ctx, owner, mutations, vendors, plan.retainedCleanupLock)
	if err != nil {
		return err
	}
	journalRoot, err := owner.openJournal(id)
	if err != nil {
		return recoverApplyFailure(owner, id, err)
	}
	defer journalRoot.Close()
	for index, vendor := range vendors.Installs {
		if err := owner.verifyProject(); err != nil {
			return recoverApplyFailure(owner, id, err)
		}
		prepared := preparedOperation{operation: Operation{Path: vendor.Path}, root: projectRoot, path: vendor.Path}
		created, err := transactionParents(projectRoot, vendor.Path, false)
		if err != nil {
			return recoverApplyFailure(owner, id, fmt.Errorf("create vendor parents for %q: %w", vendor.Path, err))
		}
		if err := recordCreatedDirectories(journalRoot, id, prepared, created); err != nil {
			return recoverApplyFailure(owner, id, err)
		}
		for _, directory := range created {
			if err := syncRootDirectory(projectRoot, path.Dir(directory.path)); err != nil {
				return recoverApplyFailure(owner, id, fmt.Errorf("sync vendor parent of %q: %w", directory.path, diagnostic.FilesystemCause(err)))
			}
		}
		stage := path.Join(transactionDirectory, id, vendorStageName(index))
		if err := moveVendorTree(projectRoot, stage, vendor.Path); err != nil {
			return recoverApplyFailure(owner, id, fmt.Errorf("promote vendor package %q: %w", vendor.Path, err))
		}
		transactionRenameHook(vendor.Path)
	}
	var createdDirectories []directoryBinding
	for index, prepared := range mutations {
		if err := owner.verifyProject(); err != nil {
			return recoverApplyFailure(owner, id, err)
		}
		if prepared.operation.afterApply != nil {
			content, err := prepared.operation.afterApply(projectRoot, createdDirectories)
			if err != nil {
				return recoverApplyFailure(owner, id, fmt.Errorf("capture applied evidence: %w", err))
			}
			prepared.operation.content = content
			prepared.operation.AfterHash = contentHash(content)
			// Persist the actual after-hash before writing the receipt so crash
			// recovery recognizes either its old or its fully bound new bytes.
			if err := owner.verifyProject(); err != nil {
				return recoverApplyFailure(owner, id, fmt.Errorf("persist applied evidence: %w", err))
			}
			manifest, err := loadRootJournal(journalRoot, id, id)
			if err != nil {
				return recoverApplyFailure(owner, id, err)
			}
			for i := range manifest.Entries {
				if manifest.Entries[i].Path == prepared.operation.Path {
					manifest.Entries[i].AfterHash = prepared.operation.AfterHash
				}
			}
			if err := writeRootJournal(journalRoot, manifest); err != nil {
				return recoverApplyFailure(owner, id, err)
			}
		}
		if !prepared.operation.remove {
			capture := captureDirectories && !prepared.operation.stateFile && !prepared.operation.GitExclusion && prepared.operation.OwnershipAfter == OwnershipGenerated
			created, err := transactionParents(prepared.root, prepared.path, capture)
			if err != nil {
				return recoverApplyFailure(owner, id, fmt.Errorf("create parents for %s: %w", diagnostic.Token(prepared.operation.Path), err))
			}
			if capture {
				for _, dir := range created {
					if binding, ok := createdDirectoryBinding(projectRoot, dir); ok {
						createdDirectories = append(createdDirectories, binding)
					}
				}
			}
			if err := recordCreatedDirectories(journalRoot, id, prepared, created); err != nil {
				return recoverApplyFailure(owner, id, fmt.Errorf("record parents for %q: %w", prepared.operation.Path, err))
			}
		}
		physical := prepared.operation
		physical.Path = prepared.path
		if appliedRollback != nil && physical.Path == appliedReceiptPath {
			physical.installedGeneration = &appliedRollback.Forward
		}
		if physical.GitExclusion && claim.root != nil {
			if err := claim.layout.verifyExclusion(projectRoot, claim.root); err != nil {
				return recoverApplyFailure(owner, id, err)
			}
		}
		if physical.exclusionChange != nil {
			if err := applyGitExclusion(journalRoot, id, claim, physical.Path, physical.content, os.FileMode(physical.Mode), physical.exclusionChange); err != nil {
				return recoverApplyFailure(owner, id, fmt.Errorf("apply %s: %w", gitExcludePath, err))
			}
			continue
		}
		if !allowsReconstructedRemoval && physical.remove {
			if err := stageRealizationRemoval(projectRoot, journalRoot, id, index, prepared); err != nil {
				return recoverApplyFailure(owner, id, err)
			}
			transactionRenameHook(prepared.operation.Path)
			continue
		}
		if _, err := transactionWriter(prepared.root, physical); err != nil {
			return recoverApplyFailure(owner, id, fmt.Errorf("apply %s %s: %w", prepared.operation.Kind, diagnostic.Token(prepared.operation.Path), err))
		}
		if physical.installedGeneration != nil && *physical.installedGeneration != (fileGeneration{}) {
			manifest, err := loadRootJournal(journalRoot, id, id)
			if err != nil {
				return recoverApplyFailure(owner, id, err)
			}
			if manifest.RetainedLock == nil {
				manifest.SchemaVersion = appliedRollbackJournalSchemaVersion
			}
			manifest.AppliedRollback = appliedRollback
			if err := writeRootJournal(journalRoot, manifest); err != nil {
				return recoverApplyFailure(owner, id, fmt.Errorf("record forward receipt generation: %w", err))
			}
		}
		if physical.GitExclusion {
			if err := claim.sync(); err != nil {
				return recoverApplyFailure(owner, id, err)
			}
		}
		transactionRenameHook(prepared.operation.Path)
	}
	if engine.checkInputs != nil {
		if err := engine.checkInputs(); err != nil {
			return recoverApplyFailure(owner, id, err)
		}
	}
	if finalize != nil {
		if err := owner.verifyProject(); err != nil {
			return recoverApplyFailure(owner, id, err)
		}
		if err := finalize(plan.NextLedger); err != nil {
			return recoverApplyFailure(owner, id, fmt.Errorf("persist realization ledger: %w", err))
		}
	}
	for index, vendor := range vendors.Retirements {
		if err := owner.verifyProject(); err != nil {
			return recoverApplyFailure(owner, id, err)
		}
		if err := requireVendorTree(projectRoot, vendor.path, vendor.hash); err != nil {
			return recoverApplyFailure(owner, id, err)
		}
		preserved := recoveredVendorPath(id, len(vendors.Installs)+index)
		if err := preserveVendorTree(projectRoot, vendor.path, preserved); err != nil {
			return recoverApplyFailure(owner, id, fmt.Errorf("retire vendor tree %q: %w", vendor.path, err))
		}
		transactionRenameHook(vendor.path)
		if err := requireVendorTree(projectRoot, preserved, vendor.hash); err != nil {
			return recoverApplyFailure(owner, id, err)
		}
	}
	if len(vendors.Cleanups) != 0 {
		if plan.retainedCleanupLock != nil || vendors.uninstall {
			manifest, err := loadRootJournal(journalRoot, id, id)
			if err != nil {
				return recoverApplyFailure(owner, id, err)
			}
			if err := requireCommittedCleanupOwnership(projectRoot, manifest); err != nil {
				return recoverApplyFailure(owner, id, err)
			}
		}
		if vendors.uninstall {
			for _, vendor := range vendors.Cleanups {
				if err := requireVendorCleanupTree(projectRoot, vendor.path, vendor.hash); err != nil {
					return recoverApplyFailure(owner, id, err)
				}
			}
			return commitVendorCleanup(ctx, owner, id, finishVendorUninstall)
		}
		return commitVendorCleanup(ctx, owner, id, finishVendorMigration)
	}
	return retireJournal(owner, id)
}

// stageRealizationRemoval keeps the exact original object (including its
// ACL) available for the v6 rollback path, rather than deleting it in place.
func stageRealizationRemoval(root, journal *os.Root, id string, index int, prepared preparedOperation) error {
	entry := realizationRemovalEvidence(index, prepared)
	current, err := snapshotJournalFile(root, entry.Path)
	if err != nil {
		return err
	}
	if !current.exists || current.hash != entry.BeforeHash || current.mode.Perm() != os.FileMode(entry.BeforeMode) ||
		!entry.OriginalRemoval.matches(current) {
		return &FileTransactionConflictError{Path: entry.Path}
	}
	if err := journal.MkdirAll("removed", 0o700); err != nil {
		return err
	}
	if err := syncRootDirectory(journal, "."); err != nil {
		return err
	}
	if err := verifyRealizationRemovalStreams(root, entry.Path, current); err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("cannot remove realization file %s: %w", diagnostic.Token(entry.Path), err), "preserve or move any named streams before retrying")
	}
	to := path.Join(transactionDirectory, id, entry.RemovedImage)
	if err := fileTransactionRename(root, entry.Path, to); err != nil {
		return fmt.Errorf("stage original realization file %q: %w", entry.Path, err)
	}
	staged, err := snapshotJournalFile(journal, entry.RemovedImage)
	if err != nil {
		return err
	}
	if !staged.exists || staged.hash != entry.BeforeHash || staged.mode.Perm() != os.FileMode(entry.BeforeMode) ||
		!entry.OriginalRemoval.matches(staged) {
		return &FileTransactionConflictError{Path: entry.Path}
	}
	if err := verifyRealizationRemovalStreams(journal, entry.RemovedImage, staged); err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("cannot remove realization file %s: %w", diagnostic.Token(entry.Path), err), "preserve or move any named streams before retrying")
	}
	return errors.Join(syncRootDirectory(journal, "removed"), syncRootDirectory(root, path.Dir(entry.Path)))
}

func realizationRemovalEvidence(index int, mutation preparedOperation) journalEntry {
	before := mutation.snapshot
	return journalEntry{
		Path: mutation.operation.Path, Operation: "remove", RemovedImage: fmt.Sprintf("removed/%06d", index),
		BeforeHash: before.hash, BeforeMode: uint32(before.mode.Perm()),
		OriginalRemoval: &journalRemovalIdentity{Device: before.generation.Device, Inode: before.generation.Inode, Security: before.security},
	}
}

func retireJournal(owner *transactionClaim, id string) error {
	return retireJournalFrom(owner, id, id)
}

func retireJournalFrom(owner *transactionClaim, id, name string) error {
	journal := path.Join(transactionDirectory, name)
	notConfirmed := func(err error) error {
		return diagnostic.WithAdvice(fmt.Errorf("completion of transaction journal %s was not confirmed: %w", diagnostic.Token(journal), err), "retry the mutating command in the owning project")
	}
	if err := owner.verifyProject(); err != nil {
		return notConfirmed(err)
	}
	claim, directory := &owner.exclusion, owner.directory
	retired := ".staging-complete-" + id
	if claim.preparing != nil {
		// Retain the exact rolled-back journal until the fence records proof.
		// The separate name also keeps normal staging cleanup from deleting it.
		retired = exclusionRetirementPrefix + id
	}
	if err := rootedJournalRename(directory, name, retired); err != nil {
		return notConfirmed(fmt.Errorf("rename journal to %s: %w", diagnostic.Token(path.Join(transactionDirectory, retired)), diagnostic.FilesystemCause(err)))
	}
	if claim.preparing != nil {
		transactionRenameHook(exclusionRetirementPrefix)
	}
	if err := syncRootDirectory(directory, "."); err != nil {
		return notConfirmed(fmt.Errorf("sync %s after journal rename: %w", transactionDirectory, diagnostic.FilesystemCause(err)))
	}
	if claim.preparing != nil {
		return nil
	}
	if err := directory.RemoveAll(retired); err != nil {
		return notConfirmed(fmt.Errorf("remove staged journal %s: %w", diagnostic.Token(path.Join(transactionDirectory, retired)), diagnostic.FilesystemCause(err)))
	}
	if err := syncRootDirectory(directory, "."); err != nil {
		return notConfirmed(fmt.Errorf("sync %s after staged journal removal: %w", transactionDirectory, diagnostic.FilesystemCause(err)))
	}
	if claim.hasJournal {
		if err := claim.clearJournal(); err != nil {
			return notConfirmed(err)
		}
	}
	return owner.verifyProject()
}

func recoverApplyFailure(claim *transactionClaim, id string, applyErr error) error {
	incomplete := &IncompleteRecoveryError{ApplyErr: applyErr, JournalDir: path.Join(transactionDirectory, id)}
	if errors.Is(applyErr, errTransactionClaimChanged) {
		return incomplete
	}
	// Rollback still needs to run after an interrupted apply. Git's own
	// inspection deadline bounds the lookup during recovery.
	if err := recoverJournal(context.Background(), claim, id); err != nil {
		incomplete.RecoveryErr = err
		return incomplete
	}
	return diagnostic.WithAdvice(applyErr, "the transaction's recorded changes were rolled back")
}

// IncompleteRecoveryError reports an apply failure whose automatic recovery
// could not be confirmed. JournalDir is the expected relative canonical
// location, not a claim that the journal is still there.
type IncompleteRecoveryError struct {
	ApplyErr    error
	RecoveryErr error
	JournalDir  string
}

func (err *IncompleteRecoveryError) Error() string       { return err.message(false) }
func (err *IncompleteRecoveryError) TextMessage() string { return err.message(true) }
func (err *IncompleteRecoveryError) message(human bool) string {
	detail := fmt.Sprintf("automatic rollback was not confirmed for journal %s", diagnostic.Token(err.JournalDir))
	if err.RecoveryErr != nil {
		detail = fmt.Sprintf("%s: %v", detail, err.RecoveryErr)
	}
	return diagnostic.Messagef(human, "%v\n%s\nfollow the recovery diagnostic and retry in the owning project", err.ApplyErr, detail)
}

// Unwrap exposes the original apply failure, so a caller inspecting for a
// transaction conflict still finds it.
func (err *IncompleteRecoveryError) Unwrap() error { return err.ApplyErr }

func createJournal(ctx context.Context, owner *transactionClaim, mutations []preparedOperation, vendors VendorTreeChanges, retainedLock *cleanupLockProof) (string, error) {
	return owner.publishJournal(ctx, transactionID, func(staging *os.Root, manifest *journalManifest) error {
		if len(vendors.Installs)+len(vendors.Retirements) != 0 {
			manifest.SchemaVersion = vendorJournalSchemaVersion
		}
		seenVendors := make(map[string]bool, len(vendors.Installs)+len(vendors.Retirements)+len(vendors.Cleanups))
		for index, vendor := range vendors.Installs {
			if err := validateVendorTreeRoot(vendor.Path); err != nil {
				return err
			}
			if seenVendors[vendor.Path] {
				return fmt.Errorf("duplicate vendor promotion target %q", vendor.Path)
			}
			seenVendors[vendor.Path] = true
			hash, err := stageVendorTree(staging, vendorStageName(index), vendor.Files)
			if err != nil {
				return fmt.Errorf("stage vendor package %q: %w", vendor.Path, err)
			}
			manifest.Entries = append(manifest.Entries, journalEntry{Path: vendor.Path, Operation: vendorPromotion, AfterExists: true, AfterHash: hash})
		}
		for _, vendor := range vendors.Retirements {
			validPath := isLegacyVendorPath(vendor.path) || validateVendorTreeRoot(vendor.path) == nil
			if !validPath || !validHash(vendor.hash) || seenVendors[vendor.path] {
				return fmt.Errorf("invalid or duplicate vendor retirement target %q", vendor.path)
			}
			seenVendors[vendor.path] = true
			manifest.Entries = append(manifest.Entries, journalEntry{Path: vendor.path, Operation: vendorRetirement, BeforeExists: true, BeforeHash: vendor.hash})
		}
		for _, vendor := range vendors.Cleanups {
			absent := vendors.uninstall && vendor.hash == ""
			if validateVendorTreeRoot(vendor.path) != nil || !absent && !validHash(vendor.hash) || seenVendors[vendor.path] {
				return fmt.Errorf("invalid or duplicate vendor cleanup target %q", vendor.path)
			}
			seenVendors[vendor.path] = true
			manifest.Entries = append(manifest.Entries, journalEntry{Path: vendor.path, Operation: vendorCleanup, BeforeExists: !absent, BeforeHash: vendor.hash})
		}
		writesOwnership, originalRemoval := false, false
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
			if !allowsReconstructedRemoval && mutation.operation.remove {
				evidence := realizationRemovalEvidence(index, mutation)
				entry.Operation, entry.RemovedImage, entry.OriginalRemoval = evidence.Operation, evidence.RemovedImage, evidence.OriginalRemoval
				originalRemoval = true
			}
			writesOwnership = writesOwnership || entry.Path == ".agents/registry.lock" && entry.AfterExists
			if mutation.snapshot.exists {
				entry.BeforeImage = fmt.Sprintf("before/%06d", index)
				if err := rootedJournalFileWriter(staging, entry.BeforeImage, mutation.snapshot.content, 0o600); err != nil {
					return WrapProjectAccessError("write transaction before-image "+path.Join(transactionDirectory, ".staging-"+manifest.ID, entry.BeforeImage), err)
				}
			}
			manifest.Entries = append(manifest.Entries, entry)
		}
		if originalRemoval {
			manifest.SchemaVersion = originalRemovalJournalSchemaVersion
		}
		if len(vendors.Cleanups) != 0 {
			switch {
			case vendors.uninstall && (retainedLock == nil || vendors.Cleanups[0].hash == ""):
				manifest.SchemaVersion = uninstallCleanupJournalSchemaVersion
				manifest.RetainedLock = retainedLock
				if _, _, err := manifest.uninstallCleanupState(); err != nil {
					return err
				}
			case retainedLock != nil:
				manifest.SchemaVersion = retainedLockJournalSchemaVersion
				manifest.RetainedLock = retainedLock
				if _, err := manifest.retainedCleanupDeclaration(); err != nil {
					return err
				}
			case writesOwnership:
				manifest.SchemaVersion = vendorCleanupJournalSchemaVersion
			default:
				return errors.New("vendor cleanup requires a registry lock update in the ownership transaction")
			}
			if retainedLock != nil {
				if err := retainedLock.require(owner.project, "retained"); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// publishJournal binds both writers' staging, publication and cleanup to the
// directory held by the claim. Before the fence is durable the stage is inert.
// Afterward, publish and sync the canonical name even if the checkout moved:
// the verified owner needs both records for recovery before touching targets.
func (owner *transactionClaim) publishJournal(ctx context.Context, idGenerator func() (string, error), prepare func(*os.Root, *journalManifest) error) (_ string, err error) {
	id, err := idGenerator()
	if err != nil {
		return "", err
	}
	if !fenceBasename(id) || strings.HasPrefix(id, ".") {
		return "", fmt.Errorf("invalid generated transaction ID %s", diagnostic.Token(id))
	}
	if err := owner.verifyProject(); err != nil {
		return "", err
	}
	if err := syncClaimAncestors(owner.project); err != nil {
		return "", WrapProjectAccessError("sync transaction ancestors", err)
	}
	stage := ".staging-" + id
	relative := path.Join(transactionDirectory, stage)
	if err := owner.directory.Mkdir(stage, 0o700); err != nil {
		return "", WrapProjectAccessError("create transaction staging "+relative, err)
	}
	published := false
	defer func() {
		if !published {
			// A later apply can retire staging if this cleanup fails.
			if removeErr := owner.directory.RemoveAll(stage); removeErr != nil {
				err = errors.Join(err, WrapProjectAccessError("remove transaction staging "+relative, removeErr))
			}
		}
	}()
	staging, err := owner.directory.OpenRoot(stage)
	if err != nil {
		return "", WrapProjectAccessError("open transaction staging "+relative, err)
	}
	defer staging.Close()
	if err := staging.Mkdir("before", 0o700); err != nil {
		return "", WrapProjectAccessError("create transaction before-image directory "+path.Join(relative, "before"), err)
	}
	manifest := journalManifest{SchemaVersion: journalSchemaVersion, ID: id, Entries: []journalEntry{}}
	if err := prepare(staging, &manifest); err != nil {
		return "", err
	}
	encoded, err := marshalJournal(manifest)
	if err != nil {
		return "", err
	}
	if err := rootedJournalFileWriter(staging, journalManifestFilename, encoded, 0o600); err != nil {
		return "", WrapProjectAccessError("write transaction manifest "+path.Join(relative, journalManifestFilename), err)
	}
	for _, dir := range []string{"before", "."} {
		if err := syncRootDirectory(staging, dir); err != nil {
			return "", WrapProjectAccessError("sync transaction staging "+path.Join(relative, dir), err)
		}
	}
	if err := owner.verifyProject(); err != nil {
		return "", err
	}
	if err := owner.exclusion.publishJournal(ctx, manifest, owner.project); err != nil {
		return "", err
	}
	if err := rootedJournalRename(owner.directory, stage, id); err != nil {
		return "", WrapProjectAccessError("commit transaction journal "+path.Join(transactionDirectory, id), err)
	}
	published = true
	if err := syncRootDirectory(owner.directory, "."); err != nil {
		return "", WrapProjectAccessError("sync transaction directory "+transactionDirectory, err)
	}
	if err := owner.verifyProject(); err != nil {
		return "", err
	}
	return id, nil
}

func marshalJournal(manifest journalManifest) ([]byte, error) {
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func recordCreatedDirectories(journalRoot *os.Root, id string, mutation preparedOperation, created []rootedDirectory) error {
	if len(created) == 0 {
		return nil
	}
	manifest, err := loadRootJournal(journalRoot, id, id)
	if err != nil {
		return err
	}
	for _, directory := range created {
		device, inode, ok := filesystemIdentity(directory.info)
		logical := directory.path
		if mutation.operation.GitExclusion {
			logical = mutation.operation.Path + ":parent:" + directory.path
		}
		record := journalDirectory{
			Path: logical, GitExclusion: mutation.operation.GitExclusion,
			PhysicalRoot: mutation.operation.physicalRoot, PhysicalPath: directory.path,
			Device: device, Inode: inode,
		}
		if !ok || !record.hasFilesystemIdentity() {
			return fmt.Errorf("cannot identify created directory %q", directory.path)
		}
		manifest.Directories = append(manifest.Directories, record)
	}
	sort.Slice(manifest.Directories, func(i, j int) bool { return manifest.Directories[i].Path < manifest.Directories[j].Path })
	return writeRootJournal(journalRoot, manifest)
}

func writeRootJournal(root *os.Root, manifest journalManifest) error {
	encoded, err := marshalJournal(manifest)
	if err != nil {
		return err
	}
	filename := path.Join(transactionDirectory, manifest.ID, journalManifestFilename)
	if err := rootedJournalFileWriter(root, journalManifestFilename, encoded, 0o600); err != nil {
		return WrapProjectAccessError("write "+filename, err)
	}
	if err := syncRootDirectory(root, "."); err != nil {
		return WrapProjectAccessError("sync parent of "+filename, err)
	}
	return nil
}

func loadJournal(projectDirectory, id string) (journalManifest, error) {
	filename := filepath.Join(projectDirectory, filepath.FromSlash(path.Join(transactionDirectory, id, journalManifestFilename)))
	return loadJournalAt(filename, id)
}

func loadJournalAt(filename, id string) (journalManifest, error) {
	data, err := os.ReadFile(filename)
	return decodeJournal(id, id, data, err)
}

func loadRootJournal(root *os.Root, id, name string) (journalManifest, error) {
	data, err := readRootJournalFile(root, journalManifestFilename)
	return decodeJournal(id, name, data, err)
}

func readRootJournalFile(root *os.Root, filename string) ([]byte, error) {
	info, err := rootTransactionInfo(root, filename)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o444 == 0 {
		return nil, fs.ErrPermission
	}
	return readPrivateJournalFile(root, filename)
}

func decodeJournal(id, name string, data []byte, err error) (journalManifest, error) {
	if err != nil {
		detail := "journal lacks a readable manifest at " + diagnostic.Token(path.Join(transactionDirectory, name, journalManifestFilename))
		fix := "restoration requires the exact original manifest and readable permissions"
		if name == id {
			fix = "restore the original manifest and its readable permissions before retrying"
		}
		return journalManifest{}, (RecoveryConflictError{ID: id}).withDetail("%s\n%s", detail, fix)
	}
	// Dispatch before interpreting fields that a newer format may have added.
	version, err := journalVersion(data)
	if err != nil {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("decode journal %s manifest: %v", id, err)}
	}
	switch version {
	case journalSchemaVersion, vendorJournalSchemaVersion, exclusionJournalSchemaVersion,
		vendorCleanupJournalSchemaVersion, appliedRollbackJournalSchemaVersion, originalRemovalJournalSchemaVersion,
		retainedLockJournalSchemaVersion, uninstallCleanupJournalSchemaVersion:
	default:
		return journalManifest{}, &UnsupportedJournalVersionError{Version: version}
	}
	var fields struct {
		Entries journalEntryFields `json:"entries"`
	}
	fields.Entries.version = version
	if err := json.Unmarshal(data, &fields); err != nil {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("decode journal %s entries: %v", id, err)}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var manifest journalManifest
	switch version {
	case retainedLockJournalSchemaVersion:
		err = decoder.Decode(&manifest)
	case uninstallCleanupJournalSchemaVersion:
		uninstall := struct {
			*journalManifest
			AppliedRollback json.RawMessage `json:"appliedRollback"`
		}{journalManifest: &manifest}
		err = decoder.Decode(&uninstall)
		if err == nil && uninstall.AppliedRollback != nil {
			err = errors.New("schemaVersion 8 does not support appliedRollback")
		}
	default:
		// Shadow newer fields so even explicit nulls cannot appear in an older format.
		type beforeRetainedLock struct {
			*journalManifest
			RetainedLock json.RawMessage `json:"retainedLock"`
		}
		older := beforeRetainedLock{journalManifest: &manifest}
		if version == appliedRollbackJournalSchemaVersion {
			err = decoder.Decode(&older)
		} else {
			legacy := struct {
				*beforeRetainedLock
				AppliedRollback json.RawMessage `json:"appliedRollback"`
			}{beforeRetainedLock: &older}
			err = decoder.Decode(&legacy)
			if err == nil && legacy.AppliedRollback != nil {
				err = errors.New("appliedRollback requires schemaVersion 5 or 7")
			}
		}
		if err == nil && older.RetainedLock != nil {
			err = errors.New("retainedLock requires schemaVersion 7 or 8")
		}
	}
	if err != nil {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("decode journal %s manifest: %v", id, err)}
	}
	if err := requireJSONEOF(decoder); err != nil {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("decode journal %s manifest: %v", id, err)}
	}
	if manifest.SchemaVersion != version {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "journal schemaVersion changed between dispatch and decoding"}
	}
	if manifest.ID != id {
		return journalManifest{}, (RecoveryConflictError{ID: id}).withDetail("journal directory disagrees with its manifest ID\nrestore the original journal before retrying")
	}
	removalJournal := version == originalRemovalJournalSchemaVersion
	vendorJournal := version != journalSchemaVersion && !removalJournal
	cleanupJournal := manifest.supportsVendorCleanup()
	supportsExclusionEdit := manifest.SchemaVersion == exclusionJournalSchemaVersion || cleanupJournal || removalJournal
	hasExclusionEdit := false
	hasOriginalRemoval := false
	cleanupTargets := make(map[string]bool)
	for _, entry := range manifest.Entries {
		if removalJournal && isFileTransactionRemoval(entry.Operation) {
			original := entry.OriginalRemoval
			if original == nil || !entry.BeforeExists || entry.AfterExists || entry.GitExclusion ||
				entry.SymlinkTarget != "" || entry.RemovedImage == "" || original.Inode == 0 || original.Security == "" {
				return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal contains invalid original removal identity for %q", entry.Path)}
			}
			hasOriginalRemoval = true
		}
		if entry.GitExclusion && (entry.Path != gitExcludePath || entry.PhysicalPath != "exclude" ||
			!filepath.IsAbs(entry.PhysicalRoot) || filepath.Clean(entry.PhysicalRoot) != entry.PhysicalRoot ||
			(entry.Operation != "" && entry.Operation != "splice") || entry.SymlinkTarget != "" ||
			supportsExclusionEdit && entry.ExclusionEdit == nil) {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "journal Git exclusion does not match the fixed location or supported operation"}
		}
		if edit := entry.ExclusionEdit; edit != nil {
			valid := supportsExclusionEdit && !hasExclusionEdit && entry.GitExclusion && entry.AfterExists &&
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
		if entry.Operation == vendorCleanup {
			if !cleanupJournal {
				return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "vendor cleanup requires schemaVersion 4, 5, 7, or 8"}
			}
			validBefore := entry.BeforeExists && validHash(entry.BeforeHash) ||
				version == uninstallCleanupJournalSchemaVersion && !entry.BeforeExists && entry.BeforeHash == ""
			if validateVendorTreeRoot(entry.Path) != nil || entry.GitExclusion || !validBefore || entry.AfterExists || cleanupTargets[entry.Path] {
				return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal contains invalid or duplicate vendor cleanup for %q", entry.Path)}
			}
			cleanupTargets[entry.Path] = true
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
	if manifest.SchemaVersion == exclusionJournalSchemaVersion && !hasExclusionEdit {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "schemaVersion 3 requires Git exclusion metadata"}
	}
	if cleanupJournal && len(cleanupTargets) == 0 {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("schemaVersion %d requires vendor cleanup metadata", version)}
	}
	if version == retainedLockJournalSchemaVersion {
		if _, err := manifest.retainedCleanupDeclaration(); err != nil {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
	}
	if version == uninstallCleanupJournalSchemaVersion {
		if _, _, err := manifest.uninstallCleanupState(); err != nil {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: err.Error()}
		}
	}
	if version == appliedRollbackJournalSchemaVersion || manifest.AppliedRollback != nil {
		proof := manifest.AppliedRollback
		if proof == nil || proof.Forward.Inode == 0 || proof.Forward.Ctime == 0 || len(proof.Targets) == 0 ||
			!slices.ContainsFunc(manifest.Entries, func(entry journalEntry) bool {
				return entry.Path == appliedReceiptPath && entry.Operation == "" && entry.BeforeExists && entry.AfterExists && entry.SymlinkTarget == ""
			}) {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "journal contains invalid last-applied rollback evidence"}
		}
		for target, original := range proof.ReceiptPaths {
			if _, ok := proof.Targets[target]; !ok || target == original || ValidateRealizationPath(original) != nil {
				return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "journal contains an invalid last-applied receipt path association"}
			}
		}
		seenReceiptPaths := make(map[string]bool, len(proof.Targets))
		for target, stamp := range proof.Targets {
			original := proof.receiptPath(target)
			// Paths without a mutation entry are verified by generation only.
			// They must never be added to the rollback write set.
			if ValidateRealizationPath(target) != nil || stamp.Inode == 0 || stamp.Ctime == 0 || seenReceiptPaths[original] ||
				slices.ContainsFunc(manifest.Entries, func(entry journalEntry) bool {
					return entry.Path == target && (entry.Operation != "" || entry.GitExclusion || !entry.BeforeExists || entry.SymlinkTarget != "")
				}) {
				return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "journal contains an invalid last-applied target binding"}
			}
			seenReceiptPaths[original] = true
		}
	}
	if removalJournal && !hasOriginalRemoval {
		return journalManifest{}, &RecoveryConflictError{ID: id, Detail: "schemaVersion 6 requires original removal identity"}
	}
	for _, directory := range manifest.Directories {
		if directory.Path == "" || (!directory.GitExclusion && ValidateRealizationDirectoryPath(directory.Path) != nil && !isVendorPromotionParent(directory.Path, manifest.Entries)) {
			return journalManifest{}, &RecoveryConflictError{ID: id, Detail: fmt.Sprintf("journal contains invalid created directory %q", directory.Path)}
		}
		if !directory.hasFilesystemIdentity() {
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

// Check every occurrence of entries, even one shadowed by a duplicate key.
// RawMessage distinguishes absence from explicit null.
type journalEntryFields struct {
	version int
	seen    bool
}

func (fields *journalEntryFields) UnmarshalJSON(data []byte) error {
	// A v6 entry cannot inherit identity evidence from a shadowed array.
	if fields.version == originalRemovalJournalSchemaVersion && fields.seen {
		return errors.New("schemaVersion 6 requires exactly one entries array")
	}
	fields.seen = true
	var entries []struct {
		Operation       string          `json:"operation"`
		ExclusionEdit   json.RawMessage `json:"exclusionEdit"`
		OriginalRemoval json.RawMessage `json:"originalRemoval"`
	}
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	for _, entry := range entries {
		if fields.version < exclusionJournalSchemaVersion && entry.ExclusionEdit != nil {
			return diagnostic.WithAdvice(errors.New("exclusionEdit requires schemaVersion 3"), "drain draft journals with their matching safe ACR build")
		}
		if entry.OriginalRemoval != nil {
			if fields.version != originalRemovalJournalSchemaVersion {
				return diagnostic.WithAdvice(errors.New("originalRemoval requires schemaVersion 6"), "drain draft journals with their matching ACR build")
			}
			if !isFileTransactionRemoval(entry.Operation) {
				return errors.New("originalRemoval is only valid for file removal")
			}
			// Zero is a valid device value, but it must be recorded explicitly.
			var identity *struct {
				Device *uint64 `json:"device"`
			}
			if err := json.Unmarshal(entry.OriginalRemoval, &identity); err != nil {
				return err
			}
			if identity != nil && identity.Device == nil {
				return errors.New("originalRemoval.device must be present and non-null")
			}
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

func (manifest journalManifest) hasExclusionEdit() bool {
	return slices.ContainsFunc(manifest.Entries, func(entry journalEntry) bool { return entry.ExclusionEdit != nil })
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

func recoveryGitExclusion(ctx context.Context, projectRoot *os.Root, manifest journalManifest) (gitLayout, error) {
	usesGitExclusion, usesReceiptIgnore := manifest.exclusionRecoveryTargets()
	if !usesGitExclusion && !usesReceiptIgnore {
		return gitLayout{}, nil
	}
	// Check the live opt-in even for recovery called before dependency state
	// can be loaded, or from a command other than realize. A journal from a
	// tracked realization never contains this edit.
	tracked := skipsGitExclusion(ctx)
	if !tracked {
		project, err := snapshotFile(projectRoot, "agents.yaml")
		if err != nil {
			return gitLayout{}, fmt.Errorf("inspect agents.yaml before Git exclusion recovery: %w", err)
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
		return gitLayout{}, diagnostic.WithAdvice(errors.New("a pending transaction may restore the Git exclusion file or ACR's local ignore rule"), "finish its recovery with tracked mode disabled before retrying tracked realization")
	}
	if !usesGitExclusion {
		return gitLayout{}, nil
	}
	return requireGitLayout(ctx, projectRoot)
}

func journalLocation(projectRoot, exclusionRoot *os.Root, entry journalEntry) (*os.Root, string, error) {
	if !entry.GitExclusion {
		return projectRoot, entry.Path, nil
	}
	if !filepath.IsAbs(entry.PhysicalRoot) || filepath.Clean(entry.PhysicalRoot) != entry.PhysicalRoot {
		return nil, "", fmt.Errorf("invalid Git exclusion root for %s", entry.Path)
	}
	if err := ValidateTargetPath(entry.PhysicalPath); err != nil {
		return nil, "", fmt.Errorf("invalid Git exclusion path for %s", entry.Path)
	}
	if exclusionRoot == nil || entry.PhysicalRoot != exclusionRoot.Name() || entry.PhysicalPath != gitExcludeName {
		return nil, "", fmt.Errorf("journal Git exclusion location for %s does not match this project", entry.Path)
	}
	return exclusionRoot, entry.PhysicalPath, nil
}

func syncRootDirectory(root *os.Root, name string) error {
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(diagnostic.FilesystemCause(rootedJournalDirectorySync(file)), diagnostic.FilesystemCause(file.Close()))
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
