package dependency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/freshness"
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
	base, project string
	populate      bool
}

// WithPackageCache scopes locked archive reuse to a project operation.
// Only an apply may enable population, even when it uses a read-only planner.
func WithPackageCache(ctx context.Context, project string, populate bool) context.Context {
	store, err := freshness.DefaultStore()
	if err != nil {
		return context.WithValue(ctx, archiveCacheContextKey{}, archiveCache{})
	}
	return context.WithValue(ctx, archiveCacheContextKey{}, archiveCache{base: store.BaseDirectory, project: project, populate: populate})
}

func lockedArchiveKey(repository Repository, locked LockedDependency) archiveKey {
	return sha256.Sum256([]byte(repository.String() + "\x00" + strings.ToLower(locked.Commit) + "\x00" + locked.ContentHash))
}

// Cache unavailability is a miss. It does not change the download, verification
// or project diagnostics, and never requires creating anything on the read path.
func (cache archiveCache) open(create bool) *os.Root {
	if cache.base == "" || cache.project == "" {
		return nil
	}
	project, err := os.Stat(cache.project)
	if err != nil || !project.IsDir() {
		return nil
	}
	base, err := filepath.Abs(cache.base)
	if err != nil {
		return nil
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
		// A dangling link is not a missing directory we may create.
		if !create || !errors.Is(err, os.ErrNotExist) || base == filepath.Dir(base) {
			return nil
		}
		children = append(children, filepath.Base(base))
		base = filepath.Dir(base)
	}
	var baseInfo os.FileInfo
	for ancestor := base; ; ancestor = filepath.Dir(ancestor) {
		info, err := os.Stat(ancestor)
		if err != nil || os.SameFile(info, project) {
			return nil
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
		return nil
	}
	if info, err := root.Stat("."); err != nil || !os.SameFile(info, baseInfo) {
		root.Close()
		return nil
	}
	for i := len(children) - 1; i >= 0; i-- {
		next := cacheChild(root, children[i], project, create, i < 2)
		root.Close()
		if next == nil {
			return nil
		}
		root = next
	}
	return root
}

func cacheChild(parent *os.Root, name string, project os.FileInfo, create, private bool) *os.Root {
	info, err := parent.Lstat(name)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil
		}
		info, err = parent.Lstat(name)
	}
	if err != nil || !info.IsDir() || os.SameFile(info, project) || private && !privateCacheObject(info, os.ModeDir|0o700) {
		return nil
	}
	root, err := parent.OpenRoot(name + "/.")
	if err != nil {
		return nil
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || private && !privateCacheObject(opened, os.ModeDir|0o700) {
		root.Close()
		return nil
	}
	return root
}

func privateCacheObject(info os.FileInfo, mode os.FileMode) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	// Never use or retire a record that has another filesystem name.
	return ok && info.Mode() == mode && stat.Uid == uint32(os.Geteuid()) && (mode.IsDir() || stat.Nlink == 1)
}

func openCacheRecord(root *os.Root, name string, info os.FileInfo) *os.File {
	if !privateCacheObject(info, 0o600) {
		return nil
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	opened, err := file.Stat()
	if err != nil || !privateCacheObject(opened, 0o600) || !os.SameFile(info, opened) {
		file.Close()
		return nil
	}
	return file
}

func (cache archiveCache) read(key archiveKey) []byte {
	root := cache.open(false)
	if root == nil {
		return nil
	}
	defer root.Close()
	name := hex.EncodeToString(key[:])
	info, err := root.Lstat(name)
	if err != nil || info.Size() <= int64(archiveHeaderSize) || info.Size() > int64(maxArchiveBytes+archiveHeaderSize) {
		return nil
	}
	file := openCacheRecord(root, name, info)
	if file == nil {
		return nil
	}
	defer file.Close()
	var header [archiveHeaderSize]byte
	if _, err := io.ReadFull(file, header[:]); err != nil || string(header[:len(archiveRecordMagic)]) != archiveRecordMagic ||
		archiveKey(header[len(archiveRecordMagic):len(archiveRecordMagic)+sha256.Size]) != key {
		return nil
	}
	archive, err := io.ReadAll(io.LimitReader(file, maxArchiveBytes+1))
	if err != nil || len(archive) == 0 || len(archive) > maxArchiveBytes || sha256.Sum256(archive) != [sha256.Size]byte(header[archiveHeaderSize-sha256.Size:]) {
		return nil
	}
	return archive
}

func (cache archiveCache) publish(key archiveKey, archive []byte) {
	if len(archive) == 0 || len(archive) > maxArchiveBytes {
		return
	}
	root := cache.open(true)
	if root == nil {
		return
	}
	defer root.Close()
	directory, err := root.Open(".")
	if err != nil {
		return
	}
	// Closing this descriptor releases the advisory lock. All mutations,
	// including cleanup and staging, are serialized by the same directory.
	defer directory.Close()
	if err := syscall.Flock(int(directory.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return
	}
	name := hex.EncodeToString(key[:])
	// Look up the destination as the filesystem sees it, including any
	// case-folded alias, before reserving space for a replacement.
	info, err := root.Lstat(name)
	if !errors.Is(err, os.ErrNotExist) && (err != nil || !ownedCacheRecord(root, name, info)) {
		return
	}
	if !reserveArchiveSpace(root, directory, int64(len(archive)+archiveHeaderSize)) {
		return
	}
	file, err := root.OpenFile(archiveStage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return
	}
	published := false
	defer func() {
		if !published {
			root.Remove(archiveStage)
		}
	}()
	checksum := sha256.Sum256(archive)
	header := append(append([]byte(archiveRecordMagic), key[:]...), checksum[:]...)
	_, err = file.Write(header)
	if err == nil {
		_, err = file.Write(archive)
	}
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil && closeErr == nil {
		published = root.Rename(archiveStage, name) == nil
	}
}

type cacheRecord struct {
	name string
	info os.FileInfo
}

func reserveArchiveSpace(root *os.Root, directory *os.File, stagedBytes int64) bool {
	entries, err := directory.ReadDir(maxCacheRecords + 1)
	if err != nil && !errors.Is(err, io.EOF) || len(entries) > maxCacheRecords {
		return false // Bound even the inventory of a foreign or damaged directory.
	}
	records := make([]cacheRecord, 0, len(entries))
	count, size := len(entries)+1, stagedBytes // Include the new stage, even on replacement.
	for _, entry := range entries {
		name := entry.Name()
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Size() < 0 {
			return false // Cannot account for an unsafe object without following it.
		}
		if info.Size() > maxCacheBytes {
			return false
		}
		size += info.Size()
		if ownedCacheRecord(root, name, info) {
			if name == archiveStage {
				if !removeCacheRecord(root, cacheRecord{name, info}) {
					return false
				}
				count--
				size -= info.Size()
			} else {
				records = append(records, cacheRecord{name, info})
			}
		} else if name == archiveStage {
			return false // Never overwrite an unrecognized staging file.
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
			return false
		}
		size -= records[evict].info.Size()
		count--
		evict++
	}
	for _, record := range records[:evict] {
		if !removeCacheRecord(root, record) {
			return false
		}
	}
	return true
}

// The version marker and embedded key identify records for eviction even
// when a damaged payload no longer verifies. Filenames alone are not evidence.
func ownedCacheRecord(root *os.Root, name string, info os.FileInfo) bool {
	if name != archiveStage && len(name) != 2*sha256.Size {
		return false
	}
	file := openCacheRecord(root, name, info)
	if file == nil {
		return false
	}
	defer file.Close()
	var identity [len(archiveRecordMagic) + sha256.Size]byte
	_, err := io.ReadFull(file, identity[:])
	return err == nil && string(identity[:len(archiveRecordMagic)]) == archiveRecordMagic &&
		(name == archiveStage || hex.EncodeToString(identity[len(archiveRecordMagic):]) == name)
}

func removeCacheRecord(root *os.Root, record cacheRecord) bool {
	info, err := root.Lstat(record.name)
	return err == nil && privateCacheObject(info, 0o600) && os.SameFile(info, record.info) && root.Remove(record.name) == nil
}
