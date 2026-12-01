package realize

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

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

// ApplyFileTransactionWithHooks applies a transaction with deterministic
// composition boundaries; returned errors use normal journal recovery.
func ApplyFileTransactionWithHooks(projectDirectory string, edits []FileTransactionEdit, finalize func() error, hooks FileTransactionHooks) error {
	return applyFileTransaction(context.Background(), projectDirectory, func(*gitExclusionClaim) ([]FileTransactionEdit, error) {
		return edits, nil
	}, finalize, hooks)
}

// ApplyFileTransactionWithGitExclusion plans the exclusion and matching ledger
// under the same claims held through commit or rollback. prepare builds the
// remaining file edits from that ledger.
func ApplyFileTransactionWithGitExclusion(ctx context.Context, projectDirectory string, ledger Ledger, prepare func(Ledger) ([]FileTransactionEdit, error), finalize func() error, hooks FileTransactionHooks) error {
	return applyFileTransaction(ctx, projectDirectory, func(claim *gitExclusionClaim) ([]FileTransactionEdit, error) {
		ledger, exclusion, _, err := planGitExclusionEdit(ctx, projectDirectory, ledger, claim)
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

func applyFileTransaction(ctx context.Context, projectDirectory string, prepare func(*gitExclusionClaim) ([]FileTransactionEdit, error), finalize func() error, hooks FileTransactionHooks) (err error) {
	claim, err := claimTransactionsWithOps(projectDirectory, hooks.claimOps)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	if _, err := recoverPendingTransaction(ctx, projectDirectory, &claim.exclusion); err != nil {
		return err
	}
	if err := cleanStagingTransactions(projectDirectory); err != nil {
		return err
	}
	edits, err := prepare(&claim.exclusion)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return WrapProjectAccessError(projectDirectory, "open project directory for file transaction", err)
	}
	defer root.Close()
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
			if err := claim.exclusion.acquire(ctx, edit.PhysicalRoot, projectDirectory, ""); err != nil {
				return err
			}
		}
		editRoot, editPath := locate(*edit)
		current, err := snapshotJournalFile(editRoot, editPath)
		if err != nil {
			return &FileTransactionConflictError{Path: edit.Path, Err: err}
		}
		if edit.LinkTarget != "" && edit.BeforeMode == 0 {
			edit.BeforeMode = uint32(current.mode.Perm())
		}
		if !matchesFileTransactionBefore(*edit, current) {
			return &FileTransactionConflictError{Path: edit.Path}
		}
		if edit.exclusionChange != nil {
			if err := edit.exclusionChange.recheck(editRoot, editPath); err != nil {
				return &FileTransactionConflictError{Path: edit.Path, Err: err}
			}
		}
	}
	if len(edits) == 0 {
		return nil
	}
	idGenerator := transactionID
	if hooks.TransactionID != nil {
		idGenerator = hooks.TransactionID
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, journalDir, err := createFileTransactionJournal(ctx, projectDirectory, edits, idGenerator, &claim.exclusion)
	if err != nil {
		return err
	}
	// Recheck the complete fingerprint after the staging barrier and before the
	// first rename/write.
	for _, edit := range edits {
		editRoot, editPath := locate(edit)
		current, err := snapshotJournalFile(editRoot, editPath)
		if err != nil || !matchesFileTransactionBefore(edit, current) {
			return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, &FileTransactionConflictError{Path: edit.Path, Err: err})
		}
	}
	journalRelative, err := filepath.Rel(projectDirectory, journalDir)
	if err != nil {
		return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, err)
	}
	journalRelative = filepath.ToSlash(journalRelative)
	for index, edit := range edits {
		if hooks.BeforeEdit != nil {
			if err := hooks.BeforeEdit(index, edit); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, err)
			}
		}
		editRoot, editPath := locate(edit)
		current, err := snapshotJournalFile(editRoot, editPath)
		if err != nil || !matchesFileTransactionBefore(edit, current) {
			return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, &FileTransactionConflictError{Path: edit.Path, Err: err})
		}
		if edit.exclusionChange != nil {
			if err := edit.exclusionChange.recheck(editRoot, editPath); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, &FileTransactionConflictError{Path: edit.Path, Err: err})
			}
		}
		switch edit.Operation {
		case "remove", "vendor-remove":
			removed := path.Join(journalRelative, "removed", fmt.Sprintf("%06d", index))
			if err := root.MkdirAll(path.Dir(removed), 0o700); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, err)
			}
			err := fileTransactionRename(editRoot, editPath, removed)
			if errors.Is(err, syscall.EXDEV) {
				if verifyErr := verifyFileTransactionBeforeImage(journalDir, index, edit); verifyErr != nil {
					return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, verifyErr)
				}
				err = editRoot.Remove(editPath)
			}
			if err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, fmt.Errorf("remove %s: %w", edit.Path, err))
			}
			if err := syncDirectory(filepath.Join(journalDir, "removed")); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, err)
			}
		case "splice":
			var err error
			if edit.exclusionChange != nil {
				err = applyGitExclusion(journalDir, &claim.exclusion, editPath, edit.After, fs.FileMode(edit.AfterMode), edit.exclusionChange)
			} else {
				err = writeFileAtomic(editRoot, editPath, edit.After, fs.FileMode(edit.AfterMode))
			}
			if err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, err)
			}
		}
		if edit.exclusionChange == nil {
			var syncErr error
			if edit.GitExclusion {
				syncErr = claim.exclusion.sync()
			} else {
				syncErr = syncDirectory(filepath.Join(projectDirectory, filepath.FromSlash(path.Dir(edit.Path))))
			}
			if syncErr != nil {
				return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, syncErr)
			}
			transactionRenameHook(edit.Path)
		}
		if hooks.AfterEdit != nil {
			if err := hooks.AfterEdit(index, edit); err != nil {
				return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, err)
			}
		}
	}
	if finalize != nil {
		if err := finalize(); err != nil {
			return recoverApplyFailure(projectDirectory, journalDir, &claim.exclusion, err)
		}
	}
	if err := retireJournal(journalDir, &claim.exclusion); err != nil {
		return fmt.Errorf("remove completed transaction journal: %w", err)
	}
	return nil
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
	if filename == ".git" || strings.HasPrefix(filename, ".git/") || filename == transactionDirectory || strings.HasPrefix(filename, transactionDirectory+"/") || filename == ".agents/vendor" || strings.HasPrefix(filename, ".agents/vendor/") {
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
	return current.symlinkTarget == edit.LinkTarget
}

func fileTransactionBeforeHash(edit FileTransactionEdit) string {
	if edit.LinkTarget != "" {
		return contentHash([]byte(edit.LinkTarget))
	}
	return contentHash(edit.Before)
}

func createFileTransactionJournal(ctx context.Context, projectDirectory string, edits []FileTransactionEdit, idGenerator func() (string, error), claim *gitExclusionClaim) (string, string, error) {
	id, err := idGenerator()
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
			_ = os.RemoveAll(staging)
		}
	}()
	if err := os.Mkdir(filepath.Join(staging, "before"), 0o700); err != nil {
		return "", "", err
	}
	hasRemoval := false
	for _, edit := range edits {
		if isFileTransactionRemoval(edit.Operation) {
			hasRemoval = true
			break
		}
	}
	if hasRemoval {
		if err := os.Mkdir(filepath.Join(staging, "removed"), 0o700); err != nil {
			return "", "", err
		}
	}
	manifest := journalManifest{SchemaVersion: journalSchemaVersion, ID: id, Entries: make([]journalEntry, 0, len(edits))}
	for index, edit := range edits {
		before := append([]byte(nil), edit.Before...)
		if edit.LinkTarget != "" {
			before = []byte(edit.LinkTarget)
		}
		beforeImage := fmt.Sprintf("before/%06d", index)
		if err := journalFileWriter(filepath.Join(staging, filepath.FromSlash(beforeImage)), before, 0o600); err != nil {
			return "", "", err
		}
		entry := journalEntry{
			Path: edit.Path, Operation: edit.Operation, BeforeExists: !edit.BeforeAbsent,
			BeforeHash: contentHash(before), BeforeSize: int64(len(before)), BeforeMode: edit.BeforeMode,
			SymlinkTarget: edit.LinkTarget, BeforeImage: beforeImage,
			AfterExists: edit.Operation == "splice", AfterMode: edit.AfterMode,
			GitExclusion: edit.GitExclusion, PhysicalRoot: edit.PhysicalRoot, PhysicalPath: edit.PhysicalPath,
			ExclusionEdit: edit.exclusionChange.journalEdit(),
		}
		if entry.ExclusionEdit != nil {
			manifest.SchemaVersion = exclusionJournalSchemaVersion
		}
		if edit.BeforeAbsent {
			entry.BeforeHash = ""
			entry.BeforeSize = 0
			entry.BeforeImage = ""
		}
		if edit.Operation == "splice" {
			entry.AfterHash = contentHash(edit.After)
		} else {
			entry.RemovedImage = fmt.Sprintf("removed/%06d", index)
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
	if hasRemoval {
		if err := journalDirectorySync(filepath.Join(staging, "removed")); err != nil {
			return "", "", err
		}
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

func isFileTransactionRemoval(operation string) bool {
	return operation == "remove" || operation == "vendor-remove"
}

func verifyFileTransactionBeforeImage(journalDir string, index int, edit FileTransactionEdit) error {
	filename := filepath.Join(journalDir, "before", fmt.Sprintf("%06d", index))
	content, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	want := edit.Before
	if edit.LinkTarget != "" {
		want = []byte(edit.LinkTarget)
	}
	if len(content) != len(want) || contentHash(content) != contentHash(want) {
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
	return journalFileSnapshot{exists: snapshot.exists, content: snapshot.content, mode: snapshot.mode, hash: snapshot.hash, generation: snapshot.generation}, nil
}
