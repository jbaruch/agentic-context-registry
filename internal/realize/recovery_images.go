package realize

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
)

// RecoveryBeforeImages reads selected project-file before-images without
// claiming, cleaning, or recovering a journal. A present nil value means the
// file was absent. Callers can check trust requirements in the state recovery
// would restore before allowing any project mutation.
func RecoveryBeforeImages(projectDirectory string, filenames ...string) (images map[string][]byte, err error) {
	root, err := os.OpenRoot(projectDirectory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, WrapProjectAccessError("inspect project transactions before recovery", err)
	}
	defer root.Close()
	images, _, err = RootRecoveryBeforeImages(root, filenames...)
	return images, err
}

// RootRecoveryBeforeImages reads recovery evidence from the already selected
// project. Committed cleanup returns its pending record, not before-images.
func RootRecoveryBeforeImages(projectRoot *os.Root, filenames ...string) (images map[string][]byte, committed *PendingTransactionError, err error) {
	_, err = InspectRootTransactions(projectRoot)
	var pending *PendingTransactionError
	if err == nil {
		return nil, nil, nil
	}
	if !errors.As(err, &pending) {
		var conflict *RecoveryConflictError
		if errors.As(err, &conflict) && conflict.Actionable() {
			return nil, nil, err
		}
		return nil, nil, WrapProjectAccessError("inspect project transactions before recovery", err)
	}
	if strings.HasPrefix(pending.ID, committedVendorPrefix) {
		return nil, pending, nil // Committed cleanup never restores dependency state.
	}
	journalPath := path.Join(transactionDirectory, pending.ID)
	if err := ValidateParentDirectories(projectRoot, path.Join(journalPath, journalManifestFilename)); err != nil {
		return nil, nil, WrapProjectAccessError(fmt.Sprintf("inspect recovery journal %q", journalPath), err)
	}
	journalRoot, err := projectRoot.OpenRoot(journalPath)
	if err != nil {
		return nil, nil, WrapProjectAccessError(fmt.Sprintf("open recovery journal directory %q", journalPath), err)
	}
	defer func() { err = errors.Join(err, journalRoot.Close()) }()
	manifest, err := loadRootJournal(journalRoot, pending.ID, pending.ID)
	if err != nil {
		return nil, nil, err
	}
	wanted := make(map[string]bool, len(filenames))
	for _, name := range filenames {
		wanted[name] = true
	}
	images = make(map[string][]byte)
	for _, entry := range manifest.Entries {
		if !wanted[entry.Path] || entry.GitExclusion {
			continue
		}
		if _, duplicate := images[entry.Path]; duplicate {
			return nil, nil, &RecoveryConflictError{ID: pending.ID, Detail: "duplicate state-file entry"}
		}
		current, err := snapshotJournalFile(projectRoot, entry.Path)
		if err != nil {
			return nil, nil, WrapProjectAccessError(fmt.Sprintf("inspect recovery target %q", entry.Path), err)
		}
		matchesBefore := current.exists == entry.BeforeExists && (!current.exists || current.hash == entry.BeforeHash && uint32(current.mode.Perm()) == entry.BeforeMode && current.symlinkTarget == entry.SymlinkTarget)
		matchesAfter := current.exists == entry.AfterExists && (!current.exists || current.hash == entry.AfterHash && uint32(current.mode.Perm()) == entry.AfterMode && current.symlinkTarget == "")
		if !matchesBefore && !matchesAfter {
			return nil, nil, &RecoveryConflictError{ID: pending.ID, Detail: fmt.Sprintf("%s matches neither journal before-state nor after-state", entry.Path)}
		}
		if !entry.BeforeExists {
			images[entry.Path] = nil
			continue
		}
		before, err := snapshotFile(journalRoot, entry.BeforeImage)
		if err != nil {
			return nil, nil, WrapProjectAccessError(fmt.Sprintf("read recovery before-image %q", path.Join(journalPath, entry.BeforeImage)), err)
		}
		if !before.exists || int64(len(before.content)) != entry.BeforeSize || before.hash != entry.BeforeHash {
			return nil, nil, &RecoveryConflictError{ID: pending.ID, Detail: fmt.Sprintf("before-image for %s is missing or corrupt", entry.Path)}
		}
		images[entry.Path] = before.content
	}
	return images, nil, nil
}

// CommittedLockDecodeConflict classifies a rejected live registry lock only
// when the inspected committed journal proves its expected bytes differ.
func (pending *PendingTransactionError) CommittedLockDecodeConflict(contents []byte, decodeErr error) error {
	if pending == nil || pending.committedLockHash == "" || contentHash(contents) == pending.committedLockHash {
		return nil
	}
	return &RecoveryConflictError{
		ID: pending.ID, project: pending.project, Detail: committedLockMismatch(pending.committedLockHash), cause: decodeErr, committedCleanup: true,
	}
}
