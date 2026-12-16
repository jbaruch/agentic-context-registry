package realize

import (
	"context"
	"errors"
	"io"
	"os"
	"time"
)

const projectClaimLabel = "project directory"

var transactionLockWait = 10 * time.Second

// waitTransactionLock retries only native lock contention. Fence decisions
// and descriptor binding checks happen outside the retry loop.
func waitTransactionLock(ctx context.Context, attempt func() error) error {
	const interval = 25 * time.Millisecond
	deadline := time.Now().Add(transactionLockWait)
	for {
		err := attempt()
		if !isTransactionLockBusy(err) {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return err
		}
		timer := time.NewTimer(min(interval, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// ProjectClaim serializes ACR writers on the existing project directory,
// without creating a transaction lock file. Mutation and recovery take the
// journal claim next, then the shared Git exclusion claim when needed.
type ProjectClaim struct {
	root            *os.Root
	directory       *os.File
	platformRelease func() error
	ownsRoot        bool
}

// ClaimProject opens and exclusively locks the live project directory.
func ClaimProject(projectDirectory string) (*ProjectClaim, error) {
	return claimProject(context.Background(), projectDirectory)
}

func claimProject(ctx context.Context, projectDirectory string) (*ProjectClaim, error) {
	root, err := OpenProjectRoot(projectDirectory)
	if err != nil {
		return nil, err
	}
	claim, err := ClaimRootProjectContext(ctx, root)
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	claim.ownsRoot = true
	return claim, nil
}

// ClaimRootProject locks the exact checkout already opened by the caller,
// which must keep root open until the claim closes.
func ClaimRootProject(root *os.Root) (*ProjectClaim, error) {
	return ClaimRootProjectContext(context.Background(), root)
}

// ClaimRootProjectContext is ClaimRootProject with a cancellable lock wait.
func ClaimRootProjectContext(ctx context.Context, root *os.Root) (*ProjectClaim, error) {
	claim, err := openProjectClaim(root)
	if err != nil {
		return nil, err
	}
	release, err := lockScopedProject(ctx, claim)
	if err != nil {
		return nil, errors.Join(transactionLockError(projectClaimLabel, err), claim.directory.Close())
	}
	claim.platformRelease = release
	if err := claim.check(); err != nil {
		return nil, errors.Join(err, claim.Close())
	}
	return claim, nil
}

func openProjectClaim(root *os.Root) (*ProjectClaim, error) {
	directory, err := openRegular(root, ".", os.O_RDONLY)
	if err != nil {
		return nil, WrapProjectAccessError("open project directory for transaction claim", err)
	}
	claim := &ProjectClaim{root: root, directory: directory}
	if err := claim.check(); err != nil {
		return nil, errors.Join(err, directory.Close())
	}
	return claim, nil
}

// Close releases the root claim and can be called again after release.
func (claim *ProjectClaim) Close() error {
	if claim.directory == nil {
		return nil
	}
	directory := claim.directory
	claim.directory = nil
	// Release explicitly in case a concurrent fork still has a copy of the
	// descriptor before exec closes it.
	var err error
	if claim.platformRelease != nil {
		err = claim.platformRelease()
	}
	if err != nil {
		err = claimError("unlock directory", projectClaimLabel, err)
	}
	err = errors.Join(err, directory.Close())
	if claim.ownsRoot {
		err = errors.Join(err, claim.root.Close())
	}
	return err
}

// Root is borrowed until the claim is closed.
func (claim *ProjectClaim) Root() *os.Root { return claim.root }

func transactionLockError(filename string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if isTransactionLockBusy(err) {
		return &TransactionBusyError{Path: filename}
	}
	return &TransactionLockUnavailableError{Path: filename, Err: err}
}

// idleTransactions reports an absent or verified empty transaction directory.
// The caller holds the project claim. A nil identity means absent; any entry
// (including a borrowed lock) or uncertain inspection needs the journal claim.
func (claim *ProjectClaim) idleTransactions() (os.FileInfo, bool) {
	parent, err := claim.root.Lstat(".agents")
	if errors.Is(err, os.ErrNotExist) {
		return nil, true
	}
	if err != nil || !parent.IsDir() {
		return nil, false
	}
	info, err := claim.root.Lstat(transactionDirectory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	if info != nil {
		if !info.IsDir() {
			return nil, false
		}
		// Open only directories, even if a special file replaces the name.
		directory, err := openTransactionDirectory(claim.root)
		if err != nil {
			return nil, false
		}
		held, statErr := directory.Stat()
		_, readErr := directory.Readdirnames(1)
		named, nameErr := claim.root.Lstat(transactionDirectory)
		closeErr := directory.Close()
		if statErr != nil || readErr != io.EOF || nameErr != nil || closeErr != nil ||
			!os.SameFile(info, held) || !os.SameFile(held, named) || !held.ModTime().Equal(named.ModTime()) {
			return nil, false
		}
		info = named
	}
	namedParent, err := claim.root.Lstat(".agents")
	return info, err == nil && os.SameFile(parent, namedParent)
}

func (claim *ProjectClaim) claimJournal(ctx context.Context, ops *transactionClaimOps) (*transactionClaim, error) {
	if err := claim.check(); err != nil {
		return nil, err
	}
	return claimRootTransactions(ctx, claim.root, ops)
}

func (claim *ProjectClaim) check() error {
	if claim == nil || claim.directory == nil {
		return errors.New("project transaction claim is not held")
	}
	held, err := claim.directory.Stat()
	if err != nil {
		return claimError("stat project directory descriptor", transactionLockPath, err)
	}
	return verifyProjectBinding(claim.root, held, "verify directory for transaction claim "+transactionLockPath, projectMoveGuidance)
}
