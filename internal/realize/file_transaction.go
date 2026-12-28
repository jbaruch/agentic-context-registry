package realize

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/commandline"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// FileTransactionEdit is a fingerprint-bound whole-file mutation used when a
// service must journal files that are not adapter targets. Operation is
// "splice", "remove", or the vendor-tree-only "vendor-remove". A symlink
// removal records its target in LinkTarget; Before then remains empty.
type FileTransactionEdit struct {
	Path       string
	Operation  string
	Before     []byte
	After      []byte
	BeforeMode uint32
	AfterMode  uint32
	LinkTarget string
	// GitExclusion marks the one edit that lives outside the project root:
	// the repository's info/exclude file, whose location Git resolves. Path
	// stays the logical .git/info/exclude so the journal, its recovery and
	// every diagnostic name it the way the realization planner already does.
	GitExclusion    bool
	PhysicalRoot    string
	PhysicalPath    string
	exclusionChange *gitExclusionChange
	layout          gitLayout
	originalRemoval *journalRemovalIdentity
	// BeforeAbsent records that the target does not exist yet, so a splice
	// creates it. Recovery removes it again.
	BeforeAbsent bool
}

var fileTransactionRename = func(root *os.Root, oldname, newname string) error {
	return root.Rename(oldname, newname)
}

// FileTransactionHooks exposes deterministic boundaries to internal callers
// that need to verify precondition and interruption behavior.
type FileTransactionHooks struct {
	claimOps      *transactionClaimOps
	BeforeEdit    func(int, FileTransactionEdit) error
	AfterEdit     func(int, FileTransactionEdit) error
	TransactionID func() (string, error)
}

// ApplyFileTransaction applies precomputed edits through the shared durable
// journal. All before-images are synced before the first live path changes.
func ApplyFileTransaction(projectDirectory string, edits []FileTransactionEdit) error {
	return ApplyFileTransactionWithHooks(projectDirectory, edits, nil, FileTransactionHooks{})
}

// ApplyRootFileTransaction is ApplyFileTransaction for a checkout already
// opened by the caller that prepared the edits.
func ApplyRootFileTransaction(ctx context.Context, project *os.Root, edits []FileTransactionEdit) error {
	return applyRootFileEdits(ctx, project, edits, nil, FileTransactionHooks{})
}

func applyRootFileEdits(ctx context.Context, project *os.Root, edits []FileTransactionEdit, finalize func() error, hooks FileTransactionHooks) (err error) {
	if err := preflightFileEdits(project, edits); err != nil {
		return err
	}
	owner, err := claimUnscopedProject(ctx, project)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Close()) }()
	claim, err := owner.claimJournal(ctx, hooks.claimOps)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	return recoverAndApplyFileTransaction(ctx, claim, func(*transactionClaim) ([]FileTransactionEdit, error) {
		return edits, nil
	}, finalize, hooks)
}

// ApplyFileTransactionWithHooks applies a transaction with deterministic
// composition boundaries; returned errors use normal journal recovery.
func ApplyFileTransactionWithHooks(projectDirectory string, edits []FileTransactionEdit, finalize func() error, hooks FileTransactionHooks) (err error) {
	project, err := OpenProjectRoot(projectDirectory)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, project.Close()) }()
	return applyRootFileEdits(context.Background(), project, edits, finalize, hooks)
}

// ApplyFileTransactionWithGitExclusion plans the exclusion and matching ledger
// under the same claims held through commit or rollback. prepare builds the
// remaining file edits from that ledger.
func ApplyFileTransactionWithGitExclusion(ctx context.Context, projectDirectory string, ledger Ledger, prepare func(Ledger) ([]FileTransactionEdit, error), finalize func() error, hooks FileTransactionHooks) (err error) {
	project, err := OpenProjectRoot(projectDirectory)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, project.Close()) }()
	if err := preflightEnginePaths(project, ledger, Ledger{}, nil, nil); err != nil {
		return err
	}
	owner, err := claimUnscopedProject(ctx, project)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Close()) }()
	claim, err := owner.claimJournal(ctx, hooks.claimOps)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	return recoverAndApplyFileTransaction(ctx, claim, func(claim *transactionClaim) ([]FileTransactionEdit, error) {
		ledger, exclusion, _, err := planGitExclusionEdit(ctx, claim.project, ledger, &claim.exclusion)
		if err != nil {
			return nil, err
		}
		edits, err := prepare(ledger)
		if err != nil {
			return nil, err
		}
		if exclusion != nil {
			edits = append([]FileTransactionEdit{*exclusion}, edits...)
		}
		return edits, nil
	}, finalize, hooks)
}

// CommitSelectedInstall publishes the first selection, declaration and lock
// as one recoverable state transition without recovering another transaction.
func CommitSelectedInstall(ctx context.Context, project *os.Root, requestsTracking bool, edits []FileTransactionEdit) error {
	return commitSelectedInstall(ctx, project, requestsTracking, edits, FileTransactionHooks{})
}

func commitSelectedInstall(ctx context.Context, project *os.Root, requestsTracking bool, edits []FileTransactionEdit, hooks FileTransactionHooks) (err error) {
	if err := preflightFileEdits(project, edits); err != nil {
		return err
	}
	owner, err := claimInstallProject(ctx, project)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Close()) }()
	claim, err := owner.claimJournal(ctx, hooks.claimOps)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	pending, err := setupMutationPending(claim.project, requestsTracking, false)
	if err != nil {
		return err
	}
	if pending != nil {
		owner, err := filepath.Abs(project.Name())
		if err != nil {
			return fmt.Errorf("locate the owning project before writing setup state: %w", err)
		}
		pending.detail = fmt.Sprintf("pending_transaction: journal %s occupies the transaction slot. This install wrote no project state. Run '%s' without --track in the owning project %q, then retry the same install",
			diagnostic.Token(path.Join(transactionDirectory, pending.ID)), commandline.Project(owner, nil, "realize"), owner)
		return pending
	}
	// The canonical journal's own directory is synced by publication. Persist
	// its ancestor entries too, since first install can start without .agents.
	for _, directory := range []string{".agents", "."} {
		if err := syncRootDirectory(claim.project, directory); err != nil {
			return WrapProjectAccessError("sync transaction ancestor "+directory, err)
		}
	}
	return applyClaimedFileTransaction(ctx, claim, edits, nil, hooks)
}

func recoverAndApplyFileTransaction(ctx context.Context, claim *transactionClaim, prepare func(*transactionClaim) ([]FileTransactionEdit, error), finalize func() error, hooks FileTransactionHooks) error {
	if _, err := recoverPendingTransaction(ctx, claim); err != nil {
		return err
	}
	if err := cleanStagingTransactions(claim); err != nil {
		return err
	}
	edits, err := prepare(claim)
	if err != nil {
		return err
	}
	return applyClaimedFileTransaction(ctx, claim, edits, finalize, hooks)
}

func applyClaimedFileTransaction(ctx context.Context, claim *transactionClaim, edits []FileTransactionEdit, finalize func() error, hooks FileTransactionHooks) error {
	if err := claim.verifyProject(); err != nil {
		return err
	}
	root := claim.project
	if err := preflightFileEdits(root, edits); err != nil {
		return err
	}
	if !allowsReconstructedRemoval {
		edits = slices.Clone(edits) // The original object binding belongs to this attempt.
	}
	locate := func(edit FileTransactionEdit) (*os.Root, string) {
		if edit.GitExclusion {
			return claim.exclusion.root, edit.PhysicalPath
		}
		return root, edit.Path
	}

	for index := range edits {
		edit := &edits[index]
		if err := validateFileTransactionEdit(*edit); err != nil {
			return err
		}
		if edit.GitExclusion {
			if !edit.layout.present() || edit.PhysicalRoot != edit.layout.info.Path {
				return gitMetadata("verify the planned Git exclusion location", gitExclude, gitChanged, nil)
			}
			if err := claim.exclusion.acquire(ctx, root, edit.layout, ""); err != nil {
				return err
			}
		}
		editRoot, editPath := locate(*edit)
		current, err := snapshotJournalFile(editRoot, editPath)
		if err != nil {
			return fmt.Errorf("file transaction refused before applying edits: %w", &FileTransactionConflictError{Path: edit.Path, Err: err})
		}
		if edit.LinkTarget != "" && edit.BeforeMode == 0 {
			edit.BeforeMode = uint32(current.mode.Perm())
		}
		if !matchesFileTransactionBefore(*edit, current) {
			return fmt.Errorf("file transaction refused before applying edits: %w", &FileTransactionConflictError{Path: edit.Path})
		}
		if current.exists && current.symlinkTarget == "" && !edit.GitExclusion {
			if err := preflightRollbackFile(editRoot, editPath, current.mode, current.generation, current.security); err != nil {
				return err
			}
		}
		if !allowsReconstructedRemoval && isFileTransactionRemoval(edit.Operation) {
			if current.generation.Inode == 0 || current.security == "" {
				return fmt.Errorf("cannot identify original Windows file and ACL for %q", edit.Path)
			}
			edit.originalRemoval = &journalRemovalIdentity{Device: current.generation.Device, Inode: current.generation.Inode, Security: current.security}
		}
		if edit.exclusionChange != nil {
			if err := edit.exclusionChange.recheck(editRoot, editPath); err != nil {
				return fmt.Errorf("file transaction refused before applying edits: %w", &FileTransactionConflictError{Path: edit.Path, Err: err})
			}
		}
	}
	if len(edits) == 0 {
		return claim.verifyProject()
	}
	idGenerator := transactionID
	if hooks.TransactionID != nil {
		idGenerator = hooks.TransactionID
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	id, err := createFileTransactionJournal(ctx, claim, edits, idGenerator)
	if err != nil {
		return err
	}
	journalRoot, err := claim.openJournal(id)
	if err != nil {
		return recoverApplyFailure(claim, id, err)
	}
	defer journalRoot.Close()
	// Recheck the complete fingerprint after the staging barrier and before the
	// first rename/write.
	for _, edit := range edits {
		editRoot, editPath := locate(edit)
		current, err := snapshotJournalFile(editRoot, editPath)
		if err != nil || !matchesFileTransactionBefore(edit, current) {
			return recoverApplyFailure(claim, id, &FileTransactionConflictError{Path: edit.Path, Err: err})
		}
	}
	journalRelative := path.Join(transactionDirectory, id)
	for index, edit := range edits {
		if hooks.BeforeEdit != nil {
			if err := hooks.BeforeEdit(index, edit); err != nil {
				return recoverApplyFailure(claim, id, err)
			}
		}
		if err := claim.verifyProject(); err != nil {
			return recoverApplyFailure(claim, id, err)
		}
		if edit.GitExclusion {
			if err := edit.layout.verifyExclusion(root, claim.exclusion.root); err != nil {
				return recoverApplyFailure(claim, id, err)
			}
		}
		editRoot, editPath := locate(edit)
		current, err := snapshotJournalFile(editRoot, editPath)
		if err != nil || !matchesFileTransactionBefore(edit, current) {
			return recoverApplyFailure(claim, id, &FileTransactionConflictError{Path: edit.Path, Err: err})
		}
		if edit.exclusionChange != nil {
			if err := edit.exclusionChange.recheck(editRoot, editPath); err != nil {
				return recoverApplyFailure(claim, id, &FileTransactionConflictError{Path: edit.Path, Err: err})
			}
		}
		switch edit.Operation {
		case "remove", "vendor-remove":
			removed := path.Join(journalRelative, "removed", fmt.Sprintf("%06d", index))
			if err := root.MkdirAll(path.Dir(removed), 0o700); err != nil {
				return recoverApplyFailure(claim, id, err)
			}
			err := fileTransactionRename(editRoot, editPath, removed)
			if allowsReconstructedRemoval && errors.Is(err, syscall.EXDEV) {
				if verifyErr := verifyFileTransactionBeforeImage(journalRoot, index, edit); verifyErr != nil {
					return recoverApplyFailure(claim, id, verifyErr)
				}
				err = editRoot.Remove(editPath)
			}
			if err != nil {
				return recoverApplyFailure(claim, id, fmt.Errorf("remove %s: %w", edit.Path, err))
			}
			if edit.originalRemoval != nil {
				staged, err := snapshotJournalFile(root, removed)
				if err != nil || !matchesFileTransactionBefore(edit, staged) {
					return recoverApplyFailure(claim, id, fmt.Errorf("verify original Windows file and ACL at staging: %w", &FileTransactionConflictError{Path: edit.Path, Err: err}))
				}
			}
			if err := syncRootDirectory(journalRoot, "removed"); err != nil {
				return recoverApplyFailure(claim, id, WrapProjectAccessError("sync "+path.Dir(removed), err))
			}
		case "splice":
			var err error
			if edit.exclusionChange != nil {
				err = applyGitExclusion(journalRoot, id, &claim.exclusion, editPath, edit.After, fs.FileMode(edit.AfterMode), edit.exclusionChange)
			} else {
				err = writeFileAtomic(editRoot, editPath, edit.After, fs.FileMode(edit.AfterMode))
			}
			if err != nil {
				return recoverApplyFailure(claim, id, err)
			}
		}
		if edit.exclusionChange == nil {
			var syncErr error
			if edit.GitExclusion {
				syncErr = claim.exclusion.sync()
			} else {
				syncErr = syncRootDirectory(root, path.Dir(edit.Path))
			}
			if syncErr != nil {
				return recoverApplyFailure(claim, id, WrapProjectAccessError(fmt.Sprintf("sync parent of %q", edit.Path), syncErr))
			}
			transactionRenameHook(edit.Path)
		}
		if hooks.AfterEdit != nil {
			if err := hooks.AfterEdit(index, edit); err != nil {
				return recoverApplyFailure(claim, id, err)
			}
		}
	}
	if finalize != nil {
		if err := claim.verifyProject(); err != nil {
			return recoverApplyFailure(claim, id, err)
		}
		if err := finalize(); err != nil {
			return recoverApplyFailure(claim, id, err)
		}
	}
	return retireJournal(claim, id)
}

// FileTransactionConflictError means a target no longer matches the
// fingerprint captured by the caller.
type FileTransactionConflictError struct {
	Path string
	Err  error
}

func (err *FileTransactionConflictError) Error() string {
	if err.Err != nil {
		return fmt.Sprintf("finalization target %s changed after inventory: %v", err.Path, err.Err)
	}
	return fmt.Sprintf("finalization target %s changed after inventory", err.Path)
}

func (err *FileTransactionConflictError) Unwrap() error { return err.Err }

func validateFileTransactionEdit(edit FileTransactionEdit) error {
	switch {
	case edit.GitExclusion:
		if err := validateGitExclusionEdit(edit); err != nil {
			return err
		}
	case edit.Operation == "vendor-remove":
		if err := validateVendorRemovalPath(edit.Path); err != nil {
			return err
		}
	default:
		if err := validateFileTransactionPath(edit.Path); err != nil {
			return err
		}
	}
	if edit.Operation != "remove" && edit.Operation != "vendor-remove" && edit.Operation != "splice" {
		return fmt.Errorf("unsupported file transaction operation %q", edit.Operation)
	}
	if edit.BeforeMode == 0 && edit.LinkTarget == "" && !edit.BeforeAbsent {
		return fmt.Errorf("file transaction target %q has no before mode", edit.Path)
	}
	if edit.BeforeAbsent && (edit.Operation != "splice" || len(edit.Before) != 0 || edit.LinkTarget != "") {
		return fmt.Errorf("file transaction target %q cannot both be absent and carry before state", edit.Path)
	}
	if edit.Operation == "splice" {
		if edit.LinkTarget != "" {
			return fmt.Errorf("file transaction cannot splice symbolic link %q", edit.Path)
		}
		if edit.AfterMode == 0 {
			return fmt.Errorf("file transaction target %q has no after mode", edit.Path)
		}
	}
	return nil
}

// validateGitExclusionEdit holds the exclusion edit to exactly the shape the
// realization planner already uses: the logical .git/info/exclude path, a
// clean absolute physical root, and a physical path the ordinary target
// validator accepts. The physical location itself is never widened.
func validateGitExclusionEdit(edit FileTransactionEdit) error {
	if edit.Path != gitExcludePath {
		return fmt.Errorf("git exclusion edit must name %q, got %q", gitExcludePath, edit.Path)
	}
	if edit.Operation != "splice" {
		return fmt.Errorf("git exclusion edit must be a splice, got %q", edit.Operation)
	}
	if !filepath.IsAbs(edit.PhysicalRoot) || filepath.Clean(edit.PhysicalRoot) != edit.PhysicalRoot {
		return fmt.Errorf("git exclusion root %q is not a clean absolute path", edit.PhysicalRoot)
	}
	if err := ValidateTargetPath(edit.PhysicalPath); err != nil {
		return fmt.Errorf("git exclusion path: %w", err)
	}
	return nil
}

func validateFileTransactionPath(filename string) error {
	if err := validateRelativePath(filename); err != nil {
		return err
	}
	key := nativePathKey(filename)
	if key == nativePathKey(".git") || strings.HasPrefix(key, nativePathKey(".git/")) || key == nativePathKey(transactionDirectory) || strings.HasPrefix(key, nativePathKey(transactionDirectory+"/")) || key == nativePathKey(".agents/vendor") || strings.HasPrefix(key, nativePathKey(".agents/vendor/")) {
		return fmt.Errorf("reserved path %q cannot be changed by a file transaction", filename)
	}
	return nil
}

func matchesFileTransactionBefore(edit FileTransactionEdit, current journalFileSnapshot) bool {
	if edit.BeforeAbsent {
		return !current.exists
	}
	if !current.exists || current.hash != fileTransactionBeforeHash(edit) || uint32(current.mode.Perm()) != edit.BeforeMode {
		return false
	}
	return current.symlinkTarget == edit.LinkTarget && edit.originalRemoval.matches(current)
}

func fileTransactionBeforeHash(edit FileTransactionEdit) string {
	if edit.LinkTarget != "" {
		return contentHash([]byte(edit.LinkTarget))
	}
	return contentHash(edit.Before)
}

func createFileTransactionJournal(ctx context.Context, claim *transactionClaim, edits []FileTransactionEdit, idGenerator func() (string, error)) (string, error) {
	return claim.publishJournal(ctx, idGenerator, func(staging *os.Root, manifest *journalManifest) error {
		hasRemoval := false
		for index, edit := range edits {
			entry := journalEntry{
				Path: edit.Path, Operation: edit.Operation, BeforeExists: !edit.BeforeAbsent,
				BeforeMode: edit.BeforeMode, SymlinkTarget: edit.LinkTarget,
				AfterExists: edit.Operation == "splice", AfterMode: edit.AfterMode,
				GitExclusion: edit.GitExclusion, PhysicalRoot: edit.PhysicalRoot, PhysicalPath: edit.PhysicalPath,
				ExclusionEdit:   edit.exclusionChange.journalEdit(),
				OriginalRemoval: edit.originalRemoval,
			}
			if entry.OriginalRemoval != nil {
				manifest.SchemaVersion = originalRemovalJournalSchemaVersion
			} else if entry.ExclusionEdit != nil && manifest.SchemaVersion == journalSchemaVersion {
				manifest.SchemaVersion = exclusionJournalSchemaVersion
			}
			if entry.BeforeExists {
				before := edit.Before
				if edit.LinkTarget != "" {
					before = []byte(edit.LinkTarget)
				}
				entry.BeforeHash = contentHash(before)
				entry.BeforeSize = int64(len(before))
				entry.BeforeImage = fmt.Sprintf("before/%06d", index)
				if err := rootedJournalFileWriter(staging, entry.BeforeImage, before, 0o600); err != nil {
					return WrapProjectAccessError("write transaction before-image "+entry.BeforeImage, err)
				}
			}
			if edit.Operation == "splice" {
				entry.AfterHash = contentHash(edit.After)
			} else {
				hasRemoval = true
				entry.RemovedImage = fmt.Sprintf("removed/%06d", index)
			}
			manifest.Entries = append(manifest.Entries, entry)
		}
		if hasRemoval {
			if err := staging.Mkdir("removed", 0o700); err != nil {
				return WrapProjectAccessError("create transaction removal directory", err)
			}
			if err := syncRootDirectory(staging, "removed"); err != nil {
				return WrapProjectAccessError("sync transaction removal directory", err)
			}
		}
		return nil
	})
}

func isFileTransactionRemoval(operation string) bool {
	return operation == "remove" || operation == "vendor-remove"
}

func verifyFileTransactionBeforeImage(journalRoot *os.Root, index int, edit FileTransactionEdit) error {
	filename := path.Join("before", fmt.Sprintf("%06d", index))
	content, err := readRootJournalFile(journalRoot, filename)
	want := edit.Before
	if edit.LinkTarget != "" {
		want = []byte(edit.LinkTarget)
	}
	if err != nil || len(content) != len(want) || contentHash(content) != contentHash(want) {
		return fmt.Errorf("before-image for %s is missing or corrupt", edit.Path)
	}
	return nil
}

type journalFileSnapshot struct {
	exists        bool
	content       []byte
	mode          fs.FileMode
	hash          string
	symlinkTarget string
	generation    fileGeneration
	security      string
}

func snapshotJournalFile(root *os.Root, filename string) (journalFileSnapshot, error) {
	if err := ValidateParentDirectories(root, filename); err != nil {
		return journalFileSnapshot{}, err
	}
	info, err := root.Lstat(filename)
	if errors.Is(err, os.ErrNotExist) {
		return journalFileSnapshot{}, nil
	}
	if err != nil {
		return journalFileSnapshot{}, fmt.Errorf("inspect %s: %w", diagnostic.Token(filename), diagnostic.PathCause(err))
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := root.Readlink(filename)
		if err != nil {
			return journalFileSnapshot{}, err
		}
		return journalFileSnapshot{exists: true, content: []byte(target), mode: info.Mode().Perm(), hash: contentHash([]byte(target)), symlinkTarget: target}, nil
	}
	if !info.Mode().IsRegular() {
		return journalFileSnapshot{}, fmt.Errorf("target %q must be a regular file or symbolic link", filename)
	}
	snapshot, err := snapshotFile(root, filename)
	if err != nil {
		return journalFileSnapshot{}, err
	}
	return journalFileSnapshot{exists: snapshot.exists, content: snapshot.content, mode: snapshot.mode, hash: snapshot.hash, generation: snapshot.generation, security: snapshot.security}, nil
}
