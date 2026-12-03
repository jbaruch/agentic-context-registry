package dependency

import (
	"crypto/sha256"
	"os"
	"strings"
	"sync"
)

type archiveCacheContextKey struct{}
type archiveKey [sha256.Size]byte

type archiveCache struct {
	base     string
	project  *os.Root
	populate bool
	setupErr error
	warnOnce sync.Once
}

func lockedArchiveKey(locked LockedDependency) archiveKey {
	return sha256.Sum256([]byte(locked.Source + "\x00" + strings.ToLower(locked.Commit) + "\x00" + locked.ContentHash))
}
