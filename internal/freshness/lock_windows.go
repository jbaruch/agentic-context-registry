package freshness

import (
	"errors"
	"fmt"
	"os"
)

// ProjectLock has no state because Windows cannot acquire a freshness lock.
type ProjectLock struct{}

var errWindowsLock = fmt.Errorf("acquiring freshness locks on Windows: %w", errors.ErrUnsupported)

func TryLockFile(_ string) (*ProjectLock, error) {
	return nil, errWindowsLock
}

func TryLockDescriptor(file *os.File) (*ProjectLock, error) {
	return nil, errors.Join(errWindowsLock, file.Close())
}

func (*ProjectLock) Close() error { return nil }
