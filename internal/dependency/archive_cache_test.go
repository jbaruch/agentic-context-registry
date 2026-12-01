package dependency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type cacheRemote struct {
	GitHub
	archive    []byte
	downloads  int
	authorized bool
	failure    error
}

func (remote *cacheRemote) ArchiveAccessible(context.Context, Repository, string) bool {
	return remote.authorized
}

func (remote *cacheRemote) DownloadArchive(context.Context, Repository, string) ([]byte, error) {
	remote.downloads++
	return remote.archive, remote.failure
}

func TestLockedArchiveCacheRevalidatesAndRecovers(t *testing.T) {
	repository := Repository{Owner: "owner", Name: "plugin"}
	archive := packageArchive(t, "1.0.0", "# Expected guidance\n")
	verified, err := verifyPackageArchive(archive, repository)
	if err != nil {
		t.Fatal(err)
	}
	locked := LockedDependency{Source: repository.String(), Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: verified.ContentHash}
	project := t.TempDir()
	base := filepath.Join(t.TempDir(), "state")
	t.Setenv("ACR_STATE_HOME", base)
	ctx := WithPackageCache(context.Background(), project, true)
	remote := &cacheRemote{archive: archive, authorized: true}
	materialize := func() {
		t.Helper()
		result, cleanup, err := NewResolver(remote).MaterializeLocked(ctx, locked)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := cleanup(); err != nil {
				t.Error(err)
			}
		}()
		got, err := os.ReadFile(filepath.Join(result.Root, "guidance.md"))
		if err != nil || string(got) != "# Expected guidance\n" {
			t.Fatalf("materialized guidance = %q, %v", got, err)
		}
	}

	materialize()
	materialize()
	if remote.downloads != 1 {
		t.Fatalf("cold and warm materializations downloaded %d times, want 1", remote.downloads)
	}
	key := lockedArchiveKey(repository, locked)
	entry := filepath.Join(base, archiveCacheDirectory, archiveCacheVersion, hex.EncodeToString(key[:]))
	for _, fixture := range []struct {
		name string
		edit func()
	}{
		{"truncated", func() {
			if err := os.Truncate(entry, int64(archiveHeaderSize+3)); err != nil {
				t.Fatal(err)
			}
		}},
		{"digest", func() { writeCacheFixture(t, entry, key, packageArchive(t, "1.0.0", "# Different guidance\n"), 0) }},
		{"version", func() { writeCacheFixture(t, entry, key, packageArchive(t, "2.0.0", "# Expected guidance\n"), 0) }},
		{"identity", func() {
			writeCacheFixture(t, entry, key, packageArchiveFor(t, "owner/other", "1.0.0", "# Expected guidance\n"), 0)
		}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			fixture.edit()
			before := remote.downloads
			materialize()
			materialize()
			if remote.downloads != before+1 {
				t.Fatalf("corruption and repaired hit downloaded %d times, want 1", remote.downloads-before)
			}
		})
	}

	denied := &RemoteError{StatusCode: 404, Err: errors.New("archive unavailable")}
	remote.authorized, remote.failure = false, denied
	if _, _, err := NewResolver(remote).MaterializeLocked(ctx, locked); err != denied {
		t.Fatalf("access denied returned %v, want original remote error", err)
	}
	remote.authorized, remote.failure = true, nil
	remote.archive = packageArchive(t, "1.0.0", "# Different guidance\n")
	locked.ContentHash = "sha256:" + strings.Repeat("0", 64)
	if _, _, err := NewResolver(remote).MaterializeLocked(ctx, locked); err == nil || !strings.Contains(err.Error(), "content hash mismatch") {
		t.Fatalf("download contradicting the lock returned %v", err)
	}
	if got, err := os.ReadDir(filepath.Dir(entry)); err != nil || len(got) != 1 {
		t.Fatalf("failed download created an entry: %v, %v", got, err)
	}
}

func TestPackageCacheRefusesUnknownVersionsAndProjectLocations(t *testing.T) {
	project := t.TempDir()
	base := t.TempDir()
	cache := archiveCache{base: base, project: project}
	key := sha256.Sum256([]byte("immutable archive fixture"))
	name := hex.EncodeToString(key[:])
	parent := filepath.Join(base, archiveCacheDirectory)
	other := filepath.Join(parent, "v2")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(other, name)
	writeCacheFixture(t, otherFile, key, []byte("other version"), 0)
	if data := cache.read(key); data != nil {
		t.Fatalf("read from an unsupported version directory: %q", data)
	}
	cache.publish(key, []byte("current version"))
	if data := cache.read(key); string(data) != "current version" {
		t.Fatalf("read from current version: %q", data)
	}
	if _, err := os.Stat(otherFile); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(parent, archiveCacheVersion, name)
	const unsupported = "ACR package archive schema_version=2\nunsupported"
	if err := os.WriteFile(entry, []byte(unsupported), 0o600); err != nil {
		t.Fatal(err)
	}
	cache.publish(key, []byte("must not replace unknown record"))
	if got, err := os.ReadFile(entry); err != nil || string(got) != unsupported || cache.read(key) != nil {
		t.Fatalf("unknown record was consumed or changed: %q, %v", got, err)
	}
	aliasKey := sha256.Sum256([]byte("case variant cache entry"))
	caseVariant := filepath.Join(filepath.Dir(entry), strings.ToUpper(hex.EncodeToString(aliasKey[:])))
	if err := os.WriteFile(caseVariant, []byte("foreign bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache.publish(aliasKey, []byte("verified publication"))
	if got, err := os.ReadFile(caseVariant); err != nil || string(got) != "foreign bytes" {
		t.Fatalf("case variant was overwritten: %q, %v", got, err)
	}

	alias := filepath.Join(base, "project-alias")
	if err := os.Symlink(project, alias); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{project, alias} {
		contained := archiveCache{base: filepath.Join(root, "new", "state"), project: project}
		contained.publish(key, []byte("must remain outside project"))
	}
	if entries, err := os.ReadDir(project); err != nil || len(entries) != 0 {
		t.Fatalf("cache touched project: %v, %v", entries, err)
	}
}

func TestPackageCachePrunesByCountAndBytes(t *testing.T) {
	for _, test := range []struct {
		name     string
		count    int
		fileSize int64
	}{
		{"count", maxCacheRecords - 2, 0},       // one foreign record and one abandoned stage also exist
		{"bytes", 6, (maxCacheBytes - 400) / 6}, // fits until a new 1 KiB stage is reserved
	} {
		t.Run(test.name, func(t *testing.T) {
			cache := archiveCache{base: t.TempDir(), project: t.TempDir()}
			dir := filepath.Join(cache.base, archiveCacheDirectory, archiveCacheVersion)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			// An older filename-shaped foreign file is not eviction evidence.
			foreign := filepath.Join(dir, strings.Repeat("0", 64))
			if err := os.WriteFile(foreign, []byte("unrelated"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(foreign, time.Unix(10, 0), time.Unix(10, 0)); err != nil {
				t.Fatal(err)
			}
			for i := range test.count {
				key := sha256.Sum256([]byte(fmt.Sprintf("old fixture %d", i)))
				path := filepath.Join(dir, hex.EncodeToString(key[:]))
				writeCacheFixture(t, path, key, []byte("old publication"), test.fileSize)
				stamp := time.Unix(100+int64(i), 0)
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			first := sha256.Sum256([]byte("old fixture 0"))
			staged := filepath.Join(dir, archiveStage)
			if test.fileSize == 0 {
				writeCacheFixture(t, staged, first, []byte("abandoned stage"), 0)
				// Reclaim the stage first, then publish again at record capacity.
				extra := sha256.Sum256([]byte("newer than other records"))
				cache.publish(extra, []byte("newer publication"))
				path := filepath.Join(dir, hex.EncodeToString(extra[:]))
				stamp := time.Unix(1000, 0)
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
			}
			// First permit eviction. Then show that an unsupported filesystem
			// object prevents a subsequent publication without being followed.
			key := sha256.Sum256([]byte("new fixture"))
			payload := bytes.Repeat([]byte("c"), 1024)
			cache.publish(key, payload)
			if got := cache.read(key); !bytes.Equal(got, payload) {
				t.Fatal("new publication does not fit after eviction")
			}
			if _, err := os.Lstat(filepath.Join(dir, hex.EncodeToString(first[:]))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("oldest publication was not evicted: %v", err)
			}
			if _, err := os.Lstat(staged); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stage was not cleared: %v", err)
			}
			link := filepath.Join(dir, "unowned")
			if err := os.Symlink(foreign, link); err != nil {
				t.Fatal(err)
			}
			next := sha256.Sum256([]byte("another fixture"))
			cache.publish(next, payload)
			if got, err := os.ReadFile(link); err != nil || string(got) != "unrelated" || cache.read(next) != nil {
				t.Fatalf("unsafe inventory was not left alone: %q, %v", got, err)
			}
		})
	}
}

func TestPackageCacheConcurrentPublicationNeverExposesPartialRecord(t *testing.T) {
	cache := archiveCache{base: t.TempDir(), project: t.TempDir()}
	key := sha256.Sum256([]byte("concurrent fixture"))
	first, second := bytes.Repeat([]byte("a"), 16<<10), bytes.Repeat([]byte("b"), 16<<10)
	cache.publish(key, first)
	var group sync.WaitGroup
	start := make(chan struct{})
	for i := range 8 {
		group.Go(func() {
			<-start
			for range 8 {
				if i%2 == 0 {
					cache.publish(key, first)
				} else {
					cache.publish(key, second)
				}
				got := cache.read(key)
				if got != nil && !bytes.Equal(got, first) && !bytes.Equal(got, second) {
					t.Errorf("observed an incomplete publication")
				}
			}
		})
	}
	close(start)
	group.Wait()
	if got := cache.read(key); !bytes.Equal(got, first) && !bytes.Equal(got, second) {
		t.Fatal("no complete record after concurrent publication")
	}
	dir := filepath.Join(cache.base, archiveCacheDirectory, archiveCacheVersion)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("concurrent publication left %v, %v, want one record and no stage", entries, err)
	}
}

func writeCacheFixture(t *testing.T, path string, key archiveKey, payload []byte, size int64) {
	t.Helper()
	digest := sha256.Sum256(payload)
	record := append(append(append([]byte(archiveRecordMagic), key[:]...), digest[:]...), payload...)
	if err := os.WriteFile(path, record, 0o600); err != nil {
		t.Fatal(err)
	}
	if size != 0 {
		if err := os.Truncate(path, size); err != nil {
			t.Fatal(err)
		}
	}
}
