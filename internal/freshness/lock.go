package freshness

import "errors"

// ErrLockBusy reports that another process owns the project's advisory lock.
var ErrLockBusy = errors.New("freshness project lock is busy")

// TryLock takes the canonical project's non-blocking advisory lock.
func (store Store) TryLock(root string) (*ProjectLock, error) {
	_, lockPath, err := store.Paths(root)
	if err != nil {
		return nil, err
	}
	return TryLockFile(lockPath)
}
