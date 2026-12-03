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

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// The canonical name still means rollback. The committed name must not
// start with a dot: older readers must see it and reject the newer manifest.
const committedVendorPrefix = "vendor-cleanup-"

// A retained lock is evidence, not a rollback target. The corresponding
// agents.yaml entry supplies the ownership change and its normal before-image.
type cleanupLockProof struct {
	Hash string `json:"hash"`
	Mode uint32 `json:"mode"`
}

func (manifest journalManifest) retainedCleanupDeclaration() (journalEntry, error) {
	if lock := manifest.RetainedLock; lock == nil || !validHash(lock.Hash) || lock.Mode == 0 || lock.Mode > 0o777 {
		return journalEntry{}, errors.New("vendor cleanup journal has invalid retained registry lock evidence")
	}
	var declaration journalEntry
	for _, entry := range manifest.Entries {
		switch entry.Path {
		case ".agents/registry.lock":
			return journalEntry{}, errors.New("vendor cleanup journal cannot retain and mutate the registry lock")
		case "agents.yaml":
			if declaration.Path != "" || entry.Operation != "" || entry.GitExclusion || entry.SymlinkTarget != "" ||
				!entry.BeforeExists || !entry.AfterExists || !validHash(entry.BeforeHash) || !validHash(entry.AfterHash) ||
				entry.BeforeHash == entry.AfterHash || entry.BeforeMode == 0 || entry.BeforeMode > 0o777 ||
				entry.AfterMode == 0 || entry.AfterMode > 0o777 {
				return journalEntry{}, errors.New("vendor cleanup journal has invalid declaration change evidence")
			}
			declaration = entry
		}
	}
	if declaration.Path == "" {
		return journalEntry{}, errors.New("vendor cleanup with a retained registry lock requires a journaled agents.yaml change")
	}
	return declaration, nil
}

func (lock cleanupLockProof) require(root *os.Root) error {
	current, err := snapshotFile(root, ".agents/registry.lock")
	if err != nil {
		return err
	}
	if !current.exists || current.hash != lock.Hash {
		return errors.New(committedLockMismatch(lock.Hash))
	}
	if uint32(current.mode.Perm()) != lock.Mode {
		return fmt.Errorf(".agents/registry.lock differs from the retained lock's recorded mode %04o. Verify the lock and restore its recorded permissions before retrying", lock.Mode)
	}
	return nil
}

func requireRetainedCleanupOwnership(root *os.Root, manifest journalManifest) error {
	declaration, err := manifest.retainedCleanupDeclaration()
	if err != nil {
		return err
	}
	if err := manifest.RetainedLock.require(root); err != nil {
		return err
	}
	current, err := snapshotFile(root, declaration.Path)
	if err != nil {
		return err
	}
	if !current.exists || current.hash != declaration.AfterHash || uint32(current.mode.Perm()) != declaration.AfterMode {
		return fmt.Errorf("agents.yaml differs from the committed declaration change. Restore only independently verified committed bytes matching the recorded after-hash %s and mode %04o, not the journal's before-image", declaration.AfterHash, declaration.AfterMode)
	}
	return nil
}

// A lower-level journal conflict does not know whether ownership committed.
// Keep its observation and cause, not its rollback guidance.
func guideJournalConflict(name string, err error) error {
	var conflict *RecoveryConflictError
	if strings.HasPrefix(name, committedVendorPrefix) && errors.As(err, &conflict) {
		return committedCleanupConflict(name, err)
	}
	return err
}

func committedCleanupConflict(name string, err error) *RecoveryConflictError {
	detail := err.Error()
	var lower *RecoveryConflictError
	if errors.As(err, &lower) {
		detail = lower.Detail
	}
	return &RecoveryConflictError{ID: name, Detail: detail, cause: err, committedCleanup: true}
}

func commitVendorCleanup(ctx context.Context, owner *transactionClaim, id string) error {
	if err := owner.verifyProject(); err != nil {
		return err
	}
	name := committedVendorPrefix + id
	if err := rootedJournalRename(owner.directory, id, name); err != nil {
		return WrapProjectAccessError("commit ownership journal "+path.Join(transactionDirectory, id), err)
	}
	return finishVendorCleanup(ctx, owner, id, true)
}

func finishVendorCleanup(ctx context.Context, owner *transactionClaim, id string, compensate bool) error {
	name := committedVendorPrefix + id
	journalPath := path.Join(transactionDirectory, name)
	conflict := func(err error) error { return committedCleanupConflict(name, err) }
	if !fenceBasename(id) || strings.HasPrefix(id, ".") {
		return conflict(errors.New("invalid committed journal ID"))
	}
	if err := owner.verifyProject(); err != nil {
		return err
	}
	info, err := owner.directory.Lstat(name)
	if err != nil {
		return conflict(err)
	}
	if !isPrivateVendorDirectory(info.Mode()) {
		return conflict(errors.New("expected a private committed journal directory"))
	}
	journal, err := owner.directory.OpenRoot(name)
	if err != nil {
		return conflict(err)
	}
	defer journal.Close()
	manifest, err := loadRootJournal(journal, id, name)
	if err != nil {
		return conflict(err)
	}
	if !compensate {
		// The original writer already holds any shared claim. Recovery must
		// reacquire it before it can finish cleanup or retire the fence.
		if _, err := owner.acquireJournalExclusion(ctx, manifest); err != nil {
			return guideJournalConflict(name, err)
		}
	}
	// Recovery may be the first process to sync the ownership commit rename.
	if err := syncRootDirectory(owner.directory, "."); err != nil {
		return conflict(err)
	}
	var packages []string
	var lock journalEntry
	for _, entry := range manifest.Entries {
		if entry.Operation == vendorCleanup {
			packages = append(packages, entry.Path)
		}
		if entry.Path == ".agents/registry.lock" {
			lock = entry
		}
	}
	if len(packages) == 0 {
		return conflict(errors.New("committed journal contains no vendor cleanup intent"))
	}
	requireOwnership := func() error {
		if manifest.RetainedLock != nil {
			return requireRetainedCleanupOwnership(owner.project, manifest)
		}
		return requireCleanupOwnership(owner.project, lock)
	}
	if err := requireOwnership(); err != nil {
		return conflict(err)
	}
	var cleanupErr error
	if compensate {
		// Catch ordinary permission failures while the whole live tree is
		// still available for compensation. Recovery instead goes forward:
		// a chmod to unblock deletion would change the recorded fingerprint.
		for _, filename := range packages {
			if cleanupErr = checkVendorCleanupAccess(owner.project, filename); cleanupErr != nil {
				break
			}
		}
	}
	if cleanupErr == nil {
		cleanupErr = relocateVendorCleanup(owner, journalPath, manifest.Entries, false)
	}
	if err := cleanupErr; err != nil {
		if !compensate {
			return conflict(err)
		}
		if restoreErr := relocateVendorCleanup(owner, journalPath, manifest.Entries, true); restoreErr != nil {
			return conflict(errors.Join(err, fmt.Errorf("restore vendor trees before ownership compensation: %w", restoreErr)))
		}
		// The ignore rule is independent of product rollback. The receipt only
		// participates when the forward run displaced needed comparison proof.
		manifest.Entries = slices.DeleteFunc(manifest.Entries, func(entry journalEntry) bool {
			return entry.Path == ".agents/.gitignore" || entry.Path == appliedReceiptPath && manifest.AppliedRollback == nil
		})
		if manifest.AppliedRollback != nil {
			manifest.AppliedRollback.Compensating = true
		}
		if writeErr := writeRootJournal(journal, manifest); writeErr != nil {
			return conflict(errors.Join(err, writeErr))
		}
		if bindingErr := owner.verifyProject(); bindingErr != nil {
			return conflict(errors.Join(err, bindingErr))
		}
		// Switch to the canonical rollback phase only after the old trees
		// are back. A crash before this rename still has the cleanup intent.
		if renameErr := rootedJournalRename(owner.directory, name, id); renameErr != nil {
			return conflict(errors.Join(err, renameErr))
		}
		if syncErr := syncRootDirectory(owner.directory, "."); syncErr != nil {
			return errors.Join(err, fmt.Errorf("sync ownership rollback journal %q and retry the mutating command: %w", id, syncErr))
		}
		return recoverApplyFailure(owner, id, fmt.Errorf("remove superseded vendor trees: %w", err))
	}
	if err := pruneVendorParents(owner.project, packages); err != nil {
		return conflict(err)
	}
	if err := requireOwnership(); err != nil {
		return conflict(err)
	}
	// The stash is disposable only after every tree in it has been verified.
	return retireJournalFrom(owner, id, name)
}

func checkVendorCleanupAccess(root *os.Root, directory string) error {
	children, err := fs.ReadDir(root.FS(), directory)
	if err != nil {
		return fmt.Errorf("inspect vendor cleanup directory %q: %w", directory, diagnostic.FilesystemCause(err))
	}
	if len(children) == 0 {
		return nil // Removing an empty directory only needs access to its parent.
	}
	const writeAndSearch = 0o3
	// Access is advisory, not proof that a later unlink will succeed. Only
	// the rooted fingerprint checks below authorize moving and removing a tree.
	if err := syscall.Access(filepath.Join(root.Name(), filepath.FromSlash(directory)), writeAndSearch); err != nil {
		return fmt.Errorf("check removal access to vendor directory %q: %w; restore write and search access before retrying", directory, diagnostic.FilesystemCause(err))
	}
	for _, child := range children {
		if child.IsDir() {
			if err := checkVendorCleanupAccess(root, path.Join(directory, child.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func requireCleanupOwnership(root *os.Root, lock journalEntry) error {
	if !lock.AfterExists || !validHash(lock.AfterHash) {
		return errors.New("cleanup has no recorded committed registry lock")
	}
	current, err := snapshotFile(root, lock.Path)
	if err != nil {
		return err
	}
	if !current.exists || current.hash != lock.AfterHash {
		return errors.New(committedLockMismatch(lock.AfterHash))
	}
	return nil
}

func committedLockMismatch(afterHash string) string {
	return fmt.Sprintf(".agents/registry.lock differs from the committed registry lock. Restore only independently verified committed bytes matching the recorded after-hash %s, not the journal's before-image or a regenerated lock", afterHash)
}

func relocateVendorCleanup(owner *transactionClaim, journal string, entries []journalEntry, restore bool) error {
	root := owner.project
	treeConflict := func(location string, err error) error {
		return fmt.Errorf("%w. Restore the original directory at %q with its recorded contents and modes. The fingerprint includes directory identity, so a byte-identical replacement is insufficient", err, location)
	}
	for index, entry := range entries {
		if entry.Operation != vendorCleanup {
			continue
		}
		if err := owner.verifyProject(); err != nil {
			return err
		}
		staged := path.Join(journal, vendorStageName(index))
		from, to := entry.Path, staged
		if restore {
			from, to = to, from
		}
		location, err := vendorTreeLocation(root, to)
		if err != nil {
			return err
		}
		if location == "" {
			if err := requireVendorTree(root, from, entry.BeforeHash); err != nil {
				return treeConflict(from, err)
			}
			if err := moveVendorTree(root, from, to); err != nil {
				return err
			}
			transactionRenameHook(entry.Path)
		} else {
			other, err := vendorTreeLocation(root, from)
			if err != nil {
				return err
			}
			if other != "" {
				return fmt.Errorf("both %q and %q exist; preserve both vendor trees", from, to)
			}
			// An interrupted move may not have synced both parents yet.
			for _, directory := range []string{path.Dir(to), path.Dir(from)} {
				if err := syncRootDirectory(root, directory); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("sync vendor cleanup directory %q: %w", directory, err)
				}
			}
		}
	}
	// Check after the whole batch moves so changes to already staged files
	// are not made disposable by a later successful move.
	for index, entry := range entries {
		if entry.Operation != vendorCleanup {
			continue
		}
		location := entry.Path
		if !restore {
			location = path.Join(journal, vendorStageName(index))
		}
		if err := requireVendorTree(root, location, entry.BeforeHash); err != nil {
			return treeConflict(location, err)
		}
	}
	return nil
}
