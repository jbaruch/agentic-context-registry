package dependency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const (
	archiveCacheDirectory = "package-archives"
	archiveCacheSchema    = "1"
	archiveCacheVersion   = "v" + archiveCacheSchema
	archiveRecordMagic    = "ACR package archive schema_version=" + archiveCacheSchema + "\n"
	archiveHeaderSize     = len(archiveRecordMagic) + 2*sha256.Size
	archiveStage          = ".stage"
	maxCacheRecords       = 128
	maxCacheBytes         = 512 << 20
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

// WithPackageCache scopes locked archive reuse to a project operation.
// Only an apply may enable population, even when it uses a read-only planner.
func WithPackageCache(ctx context.Context, project *os.Root, populate bool) context.Context {
	store, err := freshness.DefaultStore()
	return context.WithValue(ctx, archiveCacheContextKey{}, &archiveCache{
		base: store.BaseDirectory, project: project, populate: populate, setupErr: err,
	})
}

func lockedArchiveKey(locked LockedDependency) archiveKey {
	return sha256.Sum256([]byte(locked.Source + "\x00" + strings.ToLower(locked.Commit) + "\x00" + locked.ContentHash))
}

// A missing or unsafe cache is unused. The read path never creates anything.
func (cache *archiveCache) open(create bool) (opened *os.Root, err error) {
	if cache.project == nil {
		return nil, nil
	}
	if cache.setupErr != nil {
		return nil, cache.setupErr
	}
	if cache.base == "" {
		return nil, nil
	}
	if err := realize.VerifyProjectRoot(cache.project); err != nil {
		return nil, err
	}
	project, err := cache.project.Stat(".")
	if err != nil {
		return nil, archiveCacheError("inspect the project directory", err)
	}
	base, err := filepath.Abs(cache.base)
	if err != nil {
		return nil, archiveCacheError("resolve the cache path", err)
	}
	children := []string{archiveCacheVersion, archiveCacheDirectory}
	for {
		// Resolve platform aliases (for example /var on macOS) before
		// walking the cache's own directories without following links.
		canonical, err := filepath.EvalSymlinks(base)
		if err == nil {
			base = canonical
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, archiveCacheError("resolve the cache path", err)
		}
		// Failed resolution can mean an existing link, not an absent
		// directory. Inspect the link itself before treating it as a miss.
		info, err := os.Lstat(base)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("the cache path is a dangling symlink")
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, archiveCacheError("inspect the cache path", err)
		}
		if !create || base == filepath.Dir(base) {
			return nil, nil
		}
		children = append(children, filepath.Base(base))
		base = filepath.Dir(base)
	}
	var baseInfo os.FileInfo
	for ancestor := base; ; ancestor = filepath.Dir(ancestor) {
		info, err := os.Stat(ancestor)
		if err != nil {
			return nil, archiveCacheError("inspect the cache path", err)
		}
		if !info.IsDir() {
			return nil, errors.New("the cache path is not a directory")
		}
		if os.SameFile(info, project) {
			return nil, nil
		}
		if ancestor == base {
			baseInfo = info
		}
		if ancestor == filepath.Dir(ancestor) {
			break
		}
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, archiveCacheError("open the cache root", err)
	}
	defer func() {
		if opened == nil && root != nil {
			closeArchiveCache("close the cache directory", root, &err)
		}
	}()
	info, err := root.Stat(".")
	if err != nil {
		return nil, archiveCacheError("inspect the open cache root", err)
	}
	if !os.SameFile(info, baseInfo) {
		return nil, nil
	}
	for i := len(children) - 1; i >= 0; i-- {
		next, err := cache.child(root, children[i], project, create, i < 2)
		closeArchiveCache("close the cache directory", root, &err)
		root = next
		if err != nil || root == nil {
			return nil, err
		}
	}
	return root, nil
}

func (cache *archiveCache) child(parent *os.Root, name string, project os.FileInfo, create, private bool) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := realize.VerifyProjectRoot(cache.project); err != nil {
			return nil, err
		}
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, archiveCacheError("create a cache directory", err)
		}
		info, err = parent.Lstat(name)
	}
	// Lstat above also refuses a dangling symlink in place of a directory.
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, archiveCacheError("inspect a cache directory", err)
	}
	if !info.IsDir() || os.SameFile(info, project) || private && !privateCacheObject(info, os.ModeDir|0o700) {
		return nil, nil
	}
	root, err := parent.OpenRoot(name + "/.")
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		return nil, nil
	}
	if err != nil {
		return nil, archiveCacheError("open a cache directory", err)
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || private && !privateCacheObject(opened, os.ModeDir|0o700) {
		err = archiveCacheError("inspect an open cache directory", err)
		closeArchiveCache("close the cache directory", root, &err)
		return nil, err
	}
	if private {
		dir, err := root.Open(".")
		allowed := err == nil && cacheAccessIsPrivate(dir)
		if dir != nil {
			closeArchiveCache("close the cache directory descriptor", dir, &err)
		}
		if err != nil || !allowed {
			err = archiveCacheError("inspect cache directory permissions", err)
			closeArchiveCache("close the cache directory", root, &err)
			return nil, err
		}
	}
	return root, nil
}

func privateCacheObject(info os.FileInfo, mode os.FileMode) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	// Never use or retire a record that has another filesystem name.
	return ok && info.Mode() == mode && stat.Uid == uint32(os.Geteuid()) && (mode.IsDir() || stat.Nlink == 1)
}

func openCacheRecord(root *os.Root, name string, info os.FileInfo) (*os.File, error) {
	if !privateCacheObject(info, 0o600) {
		return nil, nil
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
		return nil, nil
	}
	if err != nil {
		return nil, archiveCacheError("open a cache record", err)
	}
	opened, err := file.Stat()
	if err != nil || !privateCacheObject(opened, 0o600) || !os.SameFile(info, opened) || !cacheAccessIsPrivate(file) {
		err = archiveCacheError("inspect an open cache record", err)
		closeArchiveCache("close a cache record", file, &err)
		return nil, err
	}
	return file, nil
}

func (cache *archiveCache) read(key archiveKey) (_ []byte, err error) {
	root, err := cache.open(false)
	if err != nil || root == nil {
		return nil, err
	}
	defer closeArchiveCache("close the cache directory", root, &err)
	name := hex.EncodeToString(key[:])
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, archiveCacheError("inspect a cache record", err)
	}
	if info.Size() <= int64(archiveHeaderSize) || info.Size() > int64(maxArchiveBytes+archiveHeaderSize) {
		return nil, nil
	}
	file, err := openCacheRecord(root, name, info)
	if err != nil || file == nil {
		return nil, err
	}
	defer closeArchiveCache("close a cache record", file, &err)
	var header [archiveHeaderSize]byte
	if complete, err := readArchiveCacheHeader(file, header[:]); err != nil || !complete {
		return nil, err
	}
	if string(header[:len(archiveRecordMagic)]) != archiveRecordMagic ||
		archiveKey(header[len(archiveRecordMagic):len(archiveRecordMagic)+sha256.Size]) != key {
		return nil, nil
	}
	archive, err := io.ReadAll(io.LimitReader(file, maxArchiveBytes+1))
	if err != nil {
		return nil, archiveCacheError("read the cached archive", err)
	}
	if len(archive) == 0 || len(archive) > maxArchiveBytes || sha256.Sum256(archive) != [sha256.Size]byte(header[archiveHeaderSize-sha256.Size:]) {
		return nil, nil
	}
	return archive, nil
}

func (cache *archiveCache) publish(key archiveKey, archive []byte) (err error) {
	if !cache.populate || len(archive) == 0 || len(archive) > maxArchiveBytes {
		return nil
	}
	root, err := cache.open(true)
	if err != nil || root == nil {
		return err
	}
	defer closeArchiveCache("close the cache directory", root, &err)
	directory, err := root.Open(".")
	if err != nil {
		return archiveCacheError("open the cache directory for publication", err)
	}
	// Closing this descriptor releases the advisory lock. All mutations,
	// including cleanup and staging, are serialized by the same directory.
	defer closeArchiveCache("close the cache publication lock", directory, &err)
	if err := syscall.Flock(int(directory.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil // Another writer is already managing the directory.
		}
		return archiveCacheError("lock the cache directory", err)
	}
	name := hex.EncodeToString(key[:])
	// Look up the destination as the filesystem sees it, including any
	// case-folded alias, before reserving space for a replacement.
	info, err := root.Lstat(name)
	if !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return archiveCacheError("inspect the cache publication destination", err)
		}
		if owned, err := ownedCacheRecord(root, name, info); err != nil || !owned {
			return err
		}
	}
	if reserved, err := cache.reserveArchiveSpace(root, directory, int64(len(archive)+archiveHeaderSize)); err != nil || !reserved {
		return err
	}
	if err := realize.VerifyProjectRoot(cache.project); err != nil {
		return err
	}
	file, err := root.OpenFile(archiveStage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil // Do not replace an intervening staging entry.
	}
	if err != nil {
		return archiveCacheError("create the cache staging file", err)
	}
	stage, err := file.Stat()
	if err != nil {
		err = archiveCacheError("inspect the new cache staging file", err)
		closeArchiveCache("close the cache staging file", file, &err)
		return err
	}
	defer func() {
		if err != nil {
			_, cleanupErr := cache.removeCacheRecord(root, cacheRecord{archiveStage, stage})
			err = errors.Join(err, cleanupErr)
		}
	}()
	checksum := sha256.Sum256(archive)
	if !privateCacheObject(stage, 0o600) || !cacheAccessIsPrivate(file) {
		err = errors.New("cannot establish private permissions on the cache staging file")
	} else {
		err = realize.VerifyProjectRoot(cache.project)
	}
	if err != nil {
		closeArchiveCache("close the cache staging file", file, &err)
		return err
	}
	header := append(append([]byte(archiveRecordMagic), key[:]...), checksum[:]...)
	_, err = file.Write(header)
	if err == nil {
		_, err = file.Write(archive)
	}
	if err != nil {
		err = archiveCacheError("write the cache staging file", err)
	} else {
		err = archiveCacheError("sync the cache staging file", file.Sync())
	}
	closeArchiveCache("close the cache staging file", file, &err)
	if err != nil {
		return err
	}
	if err := realize.VerifyProjectRoot(cache.project); err != nil {
		return err
	}
	return archiveCacheError("publish the cache staging file", root.Rename(archiveStage, name))
}

type cacheRecord struct {
	name string
	info os.FileInfo
}

func (cache *archiveCache) reserveArchiveSpace(root *os.Root, directory *os.File, stagedBytes int64) (bool, error) {
	entries, err := directory.ReadDir(maxCacheRecords + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, archiveCacheError("list cache records", err)
	}
	if len(entries) > maxCacheRecords {
		return false, nil // Bound even the inventory of a foreign or damaged directory.
	}
	records := make([]cacheRecord, 0, len(entries))
	count, size := len(entries)+1, stagedBytes // Include the new stage, even on replacement.
	for _, entry := range entries {
		name := entry.Name()
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil // The inventory changed.
		}
		if err != nil {
			return false, archiveCacheError("inspect a cache inventory entry", err)
		}
		if !info.Mode().IsRegular() || info.Size() < 0 {
			return false, nil // Cannot account for an unsafe object without following it.
		}
		if info.Size() > maxCacheBytes {
			return false, nil
		}
		size += info.Size()
		owned, err := ownedCacheRecord(root, name, info)
		if err != nil {
			return false, err
		}
		if owned {
			if name == archiveStage {
				if removed, err := cache.removeCacheRecord(root, cacheRecord{name, info}); err != nil || !removed {
					return false, err
				}
				count--
				size -= info.Size()
			} else {
				records = append(records, cacheRecord{name, info})
			}
		} else if name == archiveStage {
			return false, nil // Never overwrite an unrecognized staging file.
		}
	}
	slices.SortFunc(records, func(a, b cacheRecord) int {
		if order := a.info.ModTime().Compare(b.info.ModTime()); order != 0 {
			return order
		}
		return strings.Compare(a.name, b.name)
	})
	evict := 0
	for count > maxCacheRecords || size > maxCacheBytes {
		if evict == len(records) {
			return false, nil
		}
		size -= records[evict].info.Size()
		count--
		evict++
	}
	for _, record := range records[:evict] {
		if removed, err := cache.removeCacheRecord(root, record); err != nil || !removed {
			return false, err
		}
	}
	return true, nil
}

// The version marker and embedded key identify records for eviction even
// when a damaged payload no longer verifies. Filenames alone are not evidence.
func ownedCacheRecord(root *os.Root, name string, info os.FileInfo) (_ bool, err error) {
	if name != archiveStage && len(name) != 2*sha256.Size {
		return false, nil
	}
	file, err := openCacheRecord(root, name, info)
	if err != nil || file == nil {
		return false, err
	}
	defer closeArchiveCache("close a cache record", file, &err)
	var identity [len(archiveRecordMagic) + sha256.Size]byte
	complete, err := readArchiveCacheHeader(file, identity[:])
	return complete && string(identity[:len(archiveRecordMagic)]) == archiveRecordMagic &&
		(name == archiveStage || hex.EncodeToString(identity[len(archiveRecordMagic):]) == name), err
}

func (cache *archiveCache) removeCacheRecord(root *os.Root, record cacheRecord) (bool, error) {
	info, err := root.Lstat(record.name)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, archiveCacheError("inspect a cache record before removal", err)
	}
	// Inventory records were verified at 0600. An exclusively created
	// staging file may have a narrower mode under the caller's umask.
	if !privateCacheObject(info, record.info.Mode()) || !os.SameFile(info, record.info) {
		return false, nil
	}
	if err := realize.VerifyProjectRoot(cache.project); err != nil {
		return false, err
	}
	if err := root.Remove(record.name); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, archiveCacheError("remove a cache record", err)
	}
	return true, nil
}

func readArchiveCacheHeader(file *os.File, header []byte) (bool, error) {
	_, err := io.ReadFull(file, header)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return false, nil // An incomplete record is not a valid cache entry.
	}
	return err == nil, archiveCacheError("read the cache record header", err)
}

func archiveCacheError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, diagnostic.FilesystemCause(err))
}

func closeArchiveCache(operation string, resource io.Closer, err *error) {
	if closeErr := resource.Close(); closeErr != nil {
		*err = errors.Join(*err, archiveCacheError(operation, closeErr))
	}
}
