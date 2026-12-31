//go:build !windows

package dependency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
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
	verified, err := verifyPackageArchive(t.Context(), archive, repository, "", LockedDependency{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	locked := LockedDependency{Source: repository.String(), Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: verified.ContentHash}
	project := t.TempDir()
	base := filepath.Join(t.TempDir(), "state")
	t.Setenv("ACR_STATE_HOME", base)
	ctx := WithPackageCache(context.Background(), openCacheTestProject(t, project), true)
	remote := &cacheRemote{archive: archive, authorized: true}
	var warnings bytes.Buffer
	resolver := newResolver(remote, &warnings)
	materialize := func() {
		t.Helper()
		result, cleanup, err := resolver.MaterializeLocked(ctx, locked)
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
	key := lockedArchiveKey(locked)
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
		{"payload checksum", func() {
			record, err := os.ReadFile(entry)
			if err != nil {
				t.Fatal(err)
			}
			record[len(record)-1] ^= 1
			if err := os.WriteFile(entry, record, 0o600); err != nil {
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
	if _, _, err := resolver.MaterializeLocked(ctx, locked); err != denied {
		t.Fatalf("access denied returned %v, want original remote error", err)
	}
	remote.authorized, remote.failure = true, nil
	remote.archive = packageArchive(t, "1.0.0", "# Different guidance\n")
	locked.ContentHash = "sha256:" + strings.Repeat("0", 64)
	if _, _, err := resolver.MaterializeLocked(ctx, locked); err == nil || !strings.Contains(err.Error(), "content hash mismatch") {
		t.Fatalf("download contradicting the lock returned %v", err)
	}
	if got, err := os.ReadDir(filepath.Dir(entry)); err != nil || len(got) != 1 {
		t.Fatalf("failed download created an entry: %v, %v", got, err)
	}
	if warnings.Len() != 0 {
		t.Fatalf("misses and invalid entries must be quiet, got %q", warnings.String())
	}
}

func TestArchiveCacheSeparatesSelectedPlugins(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	repo := Repository{Owner: "owner", Name: "plugin"}
	const manifest = "schemaVersion: 1\nname: owner/plugin\nversion: 1.0.0\nsource:\n  repository: https://github.com/owner/plugin\nartifacts:\n  rules:\n    - id: guidance\n      path: guidance.md\n      activation:\n        mode: always\n"
	files := map[string]string{"agent-plugin.yaml": manifest, "guidance.md": "root guidance"}
	for _, selector := range []string{"alpha", "beta"} {
		files["plugins/"+selector+"/agent-plugin.yaml"] = manifest
		files["plugins/"+selector+"/guidance.md"] = "selected guidance"
	}
	archive := testArchive(t, "owner-plugin", files)
	verified, err := verifyPackageArchive(t.Context(), archive, repo, "alpha", LockedDependency{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	remote := &cacheRemote{archive: archive, authorized: true}
	resolver := NewResolver(remote)
	ctx := WithPackageCache(context.Background(), openCacheTestProject(t, t.TempDir()), true)
	for i, selector := range []string{"alpha", "beta", "alpha", "beta"} {
		lock := LockedDependency{Source: repo.String() + "#" + selector, Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: verified.ContentHash}
		pkg, cleanup, err := resolver.MaterializeLocked(ctx, lock)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(pkg.Root, "guidance.md"))
		if cleanErr := cleanup(); cleanErr != nil {
			t.Fatal(cleanErr)
		}
		if err != nil || string(got) != "selected guidance" || remote.downloads != min(i+1, 2) {
			t.Fatalf("selector %s: guidance %q, err %v, downloads %d", selector, got, err, remote.downloads)
		}
	}
}

func TestLockedArchiveCacheWarnsAndFallsBack(t *testing.T) {
	repository := Repository{Owner: "owner", Name: "plugin"}
	archive := packageArchive(t, "1.0.0", "# Expected guidance\n")
	verified, err := verifyPackageArchive(t.Context(), archive, repository, "", LockedDependency{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	locked := LockedDependency{Source: repository.String(), Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: verified.ContentHash}
	for _, test := range []struct {
		name, wantWarning string
		populate          bool
	}{
		{"default-store", "resolve user cache directory", true},
		{"unsafe-configured-path", "not a directory", false},
		{"dangling-state-root", "dangling symlink", true},
		{"failed-publication", "file name too long", true},
		{"dry-run-miss", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			project, parent := t.TempDir(), t.TempDir()
			base := filepath.Join(parent, "state")
			target := filepath.Join(parent, "missing-target")
			switch test.name {
			case "default-store":
				t.Setenv("ACR_STATE_HOME", "")
				t.Setenv("XDG_CACHE_HOME", "")
				t.Setenv("HOME", "")
			case "unsafe-configured-path":
				base = filepath.Join(parent, "private-path\n\x1b[31m")
				if err := os.WriteFile(base, []byte("not a directory"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("ACR_STATE_HOME", base)
			case "dangling-state-root":
				base = filepath.Join(parent, "private-path\n\x1b[31m")
				if err := os.Symlink(target, base); err != nil {
					t.Fatal(err)
				}
				t.Setenv("ACR_STATE_HOME", base)
			case "failed-publication":
				// The read stops at the missing base. Only publication tries
				// to open the overlong name after creating that base.
				t.Setenv("ACR_STATE_HOME", filepath.Join(base, "private-path\n\x1b[31m"+strings.Repeat("a", 256)))
			default:
				t.Setenv("ACR_STATE_HOME", base)
			}
			ctx := WithPackageCache(context.Background(), openCacheTestProject(t, project), test.populate)
			remote := &cacheRemote{archive: archive, authorized: true}
			var warnings bytes.Buffer
			resolver := newResolver(remote, &warnings)
			for range 2 {
				result, cleanup, err := resolver.MaterializeLocked(ctx, locked)
				if err != nil {
					t.Fatal(err)
				}
				got, readErr := os.ReadFile(filepath.Join(result.Root, "guidance.md"))
				if err := errors.Join(readErr, cleanup()); err != nil || string(got) != "# Expected guidance\n" {
					t.Fatalf("downloaded guidance = %q, %v", got, err)
				}
			}
			if remote.downloads != 2 {
				t.Fatalf("fallback downloaded %d times, want 2", remote.downloads)
			}
			if output := warnings.String(); test.wantWarning == "" {
				if output != "" {
					t.Fatalf("dry-run miss warned: %q", output)
				}
			} else if strings.Count(output, "\n") != 1 || !strings.HasPrefix(output, "warning: package archive cache: ") ||
				!strings.Contains(output, test.wantWarning) || !strings.Contains(output, "set ACR_STATE_HOME") ||
				strings.Contains(output, parent) || strings.Contains(output, "private-path") || strings.ContainsRune(output, '\x1b') {
				t.Fatalf("wanted one actionable warning without host path or controls, got %q", output)
			}
			if !test.populate {
				names, err := os.ReadDir(parent)
				wantNames := 0
				if test.name == "unsafe-configured-path" {
					wantNames = 1
					if got, err := os.ReadFile(base); err != nil || string(got) != "not a directory" {
						t.Fatalf("dry-run modified configured cache file: %q, %v", got, err)
					}
				}
				if err != nil || len(names) != wantNames {
					t.Fatalf("dry-run modified cache state: %v, %v", names, err)
				}
			}
			if test.name == "dangling-state-root" {
				if got, err := os.Readlink(base); err != nil || got != target {
					t.Fatalf("configured cache link changed: %q, %v", got, err)
				}
				if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("cache touched the symlink target: %v", err)
				}
			}
			if names, err := os.ReadDir(project); err != nil || len(names) != 0 {
				t.Fatalf("materialization modified project state: %v, %v", names, err)
			}
			denied := &RemoteError{StatusCode: 404, Err: errors.New("archive unavailable")}
			remote.failure = denied
			warnings.Reset()
			if _, _, err := resolver.MaterializeLocked(WithPackageCache(context.Background(), openCacheTestProject(t, project), test.populate), locked); err != denied {
				t.Fatalf("fallback download failed with %v, want original remote error", err)
			}
			if (test.name == "default-store" || test.name == "unsafe-configured-path" || test.name == "dangling-state-root") &&
				strings.Count(warnings.String(), "\n") != 1 {
				t.Fatalf("cache failure was not surfaced alongside download failure: %q", warnings.String())
			}
		})
	}
}

func TestPackageCacheRefusesUnknownVersionsAndProjectLocations(t *testing.T) {
	project := t.TempDir()
	base := t.TempDir()
	cache := archiveCache{base: base, project: openCacheTestProject(t, project), populate: true}
	key := sha256.Sum256([]byte("immutable archive fixture"))
	name := hex.EncodeToString(key[:])
	parent := filepath.Join(base, archiveCacheDirectory)
	other := filepath.Join(parent, "v2")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(other, name)
	writeCacheFixture(t, otherFile, key, []byte("other version"), 0)
	if data := readTestCache(t, &cache, key); data != nil {
		t.Fatalf("read from an unsupported version directory: %q", data)
	}
	publishTestCache(t, &cache, key, []byte("current version"))
	if data := readTestCache(t, &cache, key); string(data) != "current version" {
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
	publishTestCache(t, &cache, key, []byte("must not replace unknown record"))
	if got, err := os.ReadFile(entry); err != nil || string(got) != unsupported || readTestCache(t, &cache, key) != nil {
		t.Fatalf("unknown record was consumed or changed: %q, %v", got, err)
	}
	aliasKey := sha256.Sum256([]byte("case variant cache entry"))
	caseVariant := filepath.Join(filepath.Dir(entry), strings.ToUpper(hex.EncodeToString(aliasKey[:])))
	if err := os.WriteFile(caseVariant, []byte("foreign bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	publishTestCache(t, &cache, aliasKey, []byte("verified publication"))
	if got, err := os.ReadFile(caseVariant); err != nil || string(got) != "foreign bytes" {
		t.Fatalf("case variant was overwritten: %q, %v", got, err)
	}

	alias := filepath.Join(base, "project-alias")
	if err := os.Symlink(project, alias); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{project, alias} {
		contained := archiveCache{base: filepath.Join(root, "new", "state"), project: openCacheTestProject(t, project), populate: true}
		publishTestCache(t, &contained, key, []byte("must remain outside project"))
	}
	if entries, err := os.ReadDir(project); err != nil || len(entries) != 0 {
		t.Fatalf("cache touched project: %v, %v", entries, err)
	}
}

func TestArchiveCacheRequiresBoundProject(t *testing.T) {
	project := t.TempDir()
	cache := archiveCache{base: t.TempDir(), project: openCacheTestProject(t, project), populate: true}
	// The empty project's name is already unavailable before cache access.
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	binding := realize.VerifyProjectRoot(cache.project)
	if binding == nil {
		t.Fatal("expected a project binding error")
	}
	if err := cache.publish(archiveKey{}, []byte("fixture")); err == nil || err.Error() != binding.Error() {
		t.Fatalf("publication error = %v, want %v", err, binding)
	}
	if entries, err := os.ReadDir(cache.base); err != nil || len(entries) != 0 {
		t.Fatalf("cache entries = %v, error = %v", entries, err)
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
			cache := archiveCache{base: t.TempDir(), project: openCacheTestProject(t, t.TempDir()), populate: true}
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
				publishTestCache(t, &cache, extra, []byte("newer publication"))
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
			publishTestCache(t, &cache, key, payload)
			if got := readTestCache(t, &cache, key); !bytes.Equal(got, payload) {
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
			publishTestCache(t, &cache, next, payload)
			if got, err := os.ReadFile(link); err != nil || string(got) != "unrelated" || readTestCache(t, &cache, next) != nil {
				t.Fatalf("unsafe inventory was not left alone: %q, %v", got, err)
			}
		})
	}
}

func TestPackageCacheConcurrentPublicationNeverExposesPartialRecord(t *testing.T) {
	cache := archiveCache{base: t.TempDir(), project: openCacheTestProject(t, t.TempDir()), populate: true}
	key := sha256.Sum256([]byte("concurrent fixture"))
	first, second := bytes.Repeat([]byte("a"), 16<<10), bytes.Repeat([]byte("b"), 16<<10)
	var group sync.WaitGroup
	start := make(chan struct{})
	for i := range 8 {
		group.Go(func() {
			<-start
			for range 8 {
				if err := cache.publish(key, [][]byte{first, second}[i%2]); err != nil {
					t.Errorf("concurrent publication: %v", err)
					return
				}
				got, err := cache.read(key)
				if err != nil {
					t.Errorf("concurrent read: %v", err)
					return
				}
				if got != nil && !bytes.Equal(got, first) && !bytes.Equal(got, second) {
					t.Errorf("observed an incomplete publication")
				}
			}
		})
	}
	close(start)
	group.Wait()
	if got := readTestCache(t, &cache, key); !bytes.Equal(got, first) && !bytes.Equal(got, second) {
		t.Fatal("no complete record after concurrent publication")
	}
	dir := filepath.Join(cache.base, archiveCacheDirectory, archiveCacheVersion)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("concurrent publication left %v, %v, want one record and no stage", entries, err)
	}
}

func openCacheTestProject(t *testing.T, path string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return root
}

func readTestCache(t *testing.T, cache *archiveCache, key archiveKey) []byte {
	t.Helper()
	data, err := cache.read(key)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func publishTestCache(t *testing.T, cache *archiveCache, key archiveKey, archive []byte) {
	t.Helper()
	if err := cache.publish(key, archive); err != nil {
		t.Fatal(err)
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

// Check mode leaves the archive cache cold, so each capability check would
// download every locked package again without the shared load.
func TestCapabilityChecksShareOneLoad(t *testing.T) {
	repository := Repository{Owner: "owner", Name: "plugin"}
	archive := packageArchive(t, "1.0.0", "# Expected guidance\n")
	verified, err := verifyPackageArchive(t.Context(), archive, repository, "", LockedDependency{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	remote := &cacheRemote{archive: archive, authorized: true}
	resolver := newResolver(remote, &bytes.Buffer{})
	state := &State{Lock: Lockfile{Dependencies: []LockedDependency{{Source: repository.String(), Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: verified.ContentHash}}}}
	root := openCacheTestProject(t, t.TempDir())
	ctx, release := WithCapabilityPackages(t.Context())
	var roots []string
	check := func(_ context.Context, _ *os.Root, _ *Project, packages []adapter.Package, _ cli.Command) error {
		roots = append(roots, fmt.Sprint(packages[0].Root))
		_, err := fs.Stat(packages[0].Root, "guidance.md")
		return err
	}
	for range 2 {
		if err := resolver.CheckCapabilityPackages(ctx, root, state, cli.CommandCheck, check); err != nil {
			t.Fatal(err)
		}
	}
	if remote.downloads != 1 || roots[0] != roots[1] {
		t.Fatalf("two checks downloaded %d times from %v, want one shared load", remote.downloads, roots)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(roots[0]); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("release left %s: %v", roots[0], err)
	}
}
