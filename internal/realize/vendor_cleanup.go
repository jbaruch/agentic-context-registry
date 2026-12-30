package realize

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// The canonical name still means rollback. The committed name must not
// start with a dot: older readers must see it and reject the newer manifest.
const committedVendorPrefix = "vendor-cleanup-"

type vendorCleanupMode uint8

const (
	recoverVendorCleanup vendorCleanupMode = iota
	finishVendorUninstall
	finishVendorMigration
)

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

func (lock cleanupLockProof) require(root *os.Root, evidence string) error {
	current, err := snapshotFile(root, ".agents/registry.lock")
	if err != nil {
		return err
	}
	if !current.exists || current.hash != lock.Hash {
		return errors.New(committedLockMismatch(lock.Hash))
	}
	if uint32(current.mode.Perm()) != lock.Mode {
		return fmt.Errorf(".agents/registry.lock differs from the %s lock's recorded mode %04o. Verify the lock and restore its recorded permissions before retrying", evidence, lock.Mode)
	}
	return nil
}

func requireRetainedCleanupOwnership(root *os.Root, manifest journalManifest) error {
	declaration, err := manifest.retainedCleanupDeclaration()
	if err != nil {
		return err
	}
	if err := manifest.RetainedLock.require(root, "retained"); err != nil {
		return err
	}
	return requireCleanupDeclaration(root, declaration)
}

func requireCleanupDeclaration(root *os.Root, declaration journalEntry) error {
	current, err := snapshotFile(root, declaration.Path)
	if err != nil {
		return err
	}
	if !current.exists || current.hash != declaration.AfterHash || uint32(current.mode.Perm()) != declaration.AfterMode {
		return fmt.Errorf("agents.yaml differs from the committed declaration change. Restore only independently verified committed bytes matching the recorded after-hash %s and mode %04o, not the journal's before-image", declaration.AfterHash, declaration.AfterMode)
	}
	return nil
}

// A v8 journal must publish both halves of the dependency prune. Unlike
// earlier lock-writing cleanup journals, a matching lock alone is insufficient.
func (manifest journalManifest) uninstallCleanupState() (declaration, lock journalEntry, err error) {
	cleanups := 0
	for _, entry := range manifest.Entries {
		var target *journalEntry
		switch entry.Path {
		case "agents.yaml":
			target = &declaration
		case ".agents/registry.lock":
			target = &lock
		default:
			switch entry.Operation {
			case vendorCleanup:
				cleanups++
			case vendorPromotion, vendorRetirement, "vendor-remove":
				return declaration, lock, errors.New("uninstall cleanup cannot contain other vendor operations")
			}
			continue
		}
		if target.Path != "" || entry.Operation != "" || entry.GitExclusion || entry.SymlinkTarget != "" ||
			!entry.AfterExists || !validHash(entry.AfterHash) || entry.AfterMode == 0 || entry.AfterMode > 0o777 {
			return declaration, lock, fmt.Errorf("uninstall cleanup has invalid committed state evidence for %s", entry.Path)
		}
		*target = entry
	}
	if cleanups != 1 || !declaration.BeforeExists || !validHash(declaration.BeforeHash) ||
		declaration.BeforeMode == 0 || declaration.BeforeMode > 0o777 ||
		declaration.BeforeHash == declaration.AfterHash || (lock.Path != "") == (manifest.RetainedLock != nil) {
		return declaration, lock, errors.New("uninstall cleanup requires one package, a declaration change, and exactly one registry lock proof")
	}
	if manifest.RetainedLock != nil {
		_, err = manifest.retainedCleanupDeclaration()
	}
	return declaration, lock, err
}

func requireCommittedCleanupOwnership(root *os.Root, manifest journalManifest) error {
	if manifest.RetainedLock != nil {
		return requireRetainedCleanupOwnership(root, manifest)
	}
	if manifest.SchemaVersion == uninstallCleanupJournalSchemaVersion {
		declaration, lock, err := manifest.uninstallCleanupState()
		if err != nil {
			return err
		}
		if err := requireCleanupDeclaration(root, declaration); err != nil {
			return err
		}
		return (cleanupLockProof{Hash: lock.AfterHash, Mode: lock.AfterMode}).require(root, "committed")
	}
	for _, entry := range manifest.Entries {
		if entry.Path == ".agents/registry.lock" {
			return requireCleanupOwnership(root, entry)
		}
	}
	return errors.New("cleanup has no recorded committed registry lock")
}

// A lower-level journal conflict does not know whether ownership committed.
// Keep its observation and cause, not its rollback guidance.
func guideJournalConflict(project, name string, err error) error {
	var conflict *RecoveryConflictError
	if strings.HasPrefix(name, committedVendorPrefix) && errors.As(err, &conflict) {
		return committedCleanupConflict(project, name, err)
	}
	return err
}

func committedCleanupConflict(project, name string, err error) *RecoveryConflictError {
	detail := err.Error()
	var lower *RecoveryConflictError
	if errors.As(err, &lower) {
		detail = lower.Detail
	}
	return &RecoveryConflictError{ID: name, Detail: detail, cause: err, committedCleanup: true, project: project}
}

func commitVendorCleanup(ctx context.Context, owner *transactionClaim, id string, mode vendorCleanupMode) error {
	if err := owner.verifyProject(); err != nil {
		return err
	}
	name := committedVendorPrefix + id
	if err := rootedJournalRename(owner.directory, id, name); err != nil {
		return WrapProjectAccessError("commit ownership journal "+path.Join(transactionDirectory, id), err)
	}
	return finishVendorCleanup(ctx, owner, id, mode)
}

func finishVendorCleanup(ctx context.Context, owner *transactionClaim, id string, mode vendorCleanupMode) error {
	name := committedVendorPrefix + id
	journalPath := path.Join(transactionDirectory, name)
	conflict := func(err error) error { return committedCleanupConflict(owner.project.Name(), name, err) }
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
	if mode == recoverVendorCleanup {
		// The original writer already holds any shared claim. Recovery must
		// reacquire it before it can finish cleanup or retire the fence.
		if _, err := owner.acquireJournalExclusion(context.WithoutCancel(ctx), manifest); err != nil {
			return guideJournalConflict(owner.project.Name(), name, err)
		}
	}
	compensate := mode == finishVendorMigration
	// Recovery may be the first process to sync the ownership commit rename.
	if err := syncRootDirectory(owner.directory, "."); err != nil {
		return conflict(err)
	}
	var packages []string
	for _, entry := range manifest.Entries {
		if entry.Operation == vendorCleanup {
			packages = append(packages, entry.Path)
		}
	}
	if len(packages) == 0 {
		return conflict(errors.New("committed journal contains no vendor cleanup intent"))
	}
	requireOwnership := func() error { return requireCommittedCleanupOwnership(owner.project, manifest) }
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
	// A previous attempt may have removed the parents without syncing
	// their containing directories. Confirm durability even on that retry.
	const vendor = ".agents/vendor"
	if info, err := owner.project.Lstat(vendor); err == nil {
		if info.IsDir() {
			if err := syncRootDirectory(owner.project, vendor); err != nil {
				return conflict(WrapProjectAccessError("sync "+vendor+" after pruning vendor parents", err))
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return conflict(WrapProjectAccessError("inspect "+vendor+" after pruning vendor parents", err))
	}
	if err := syncRootDirectory(owner.project, ".agents"); err != nil {
		return conflict(WrapProjectAccessError("sync .agents after pruning vendor parents", err))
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
	// Access is advisory, not proof that a later unlink will succeed. Only
	// the rooted fingerprint checks below authorize moving and removing a tree.
	if err := checkDirectoryRemovalAccess(root, directory); err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("check removal access to vendor directory %q: %w", directory, diagnostic.FilesystemCause(err)), "restore write and search access before retrying")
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

func requireVendorCleanupTree(root *os.Root, filename, hash string) error {
	if hash != "" {
		return requireVendorTree(root, filename, hash)
	}
	location, err := vendorTreeLocation(root, filename)
	if err != nil {
		return err
	}
	if location != "" {
		return diagnostic.WithAdvice(fmt.Errorf("vendor tree %q appeared after uninstall planning", filename), "preserve it and inspect the transaction before retrying")
	}
	return nil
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
		if !entry.BeforeExists {
			for _, location := range []string{entry.Path, staged} {
				if err := requireVendorCleanupTree(root, location, ""); err != nil {
					return err
				}
			}
			continue
		}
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
				return diagnostic.WithAdvice(fmt.Errorf("both %q and %q exist", from, to), "preserve both vendor trees")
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
		if entry.Operation != vendorCleanup || !entry.BeforeExists {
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
