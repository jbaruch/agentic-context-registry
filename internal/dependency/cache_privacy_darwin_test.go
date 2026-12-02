package dependency

import (
	"crypto/sha256"
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCacheVolumeOwnership(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags uint32
		err   error
		want  bool
	}{
		{name: "enforced", flags: 0x1, want: true},
		{name: "ignored", flags: 0x00200001},
		{name: "query failed", err: syscall.EIO},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := volumeEnforcesOwnership(tc.flags, tc.err); got != tc.want {
				t.Errorf("volumeEnforcesOwnership(%#x, %v) = %t, want %t", tc.flags, tc.err, got, tc.want)
			}
		})
	}
}

func TestArchiveCacheBypassesExtendedACL(t *testing.T) {
	cache := archiveCache{base: t.TempDir(), project: openCacheTestProject(t, t.TempDir()), populate: true}
	key := sha256.Sum256([]byte("ACL fixture"))
	publishTestCache(t, &cache, key, []byte("original"))
	store := filepath.Join(cache.base, archiveCacheDirectory)
	version := filepath.Join(store, archiveCacheVersion)
	record := filepath.Join(version, hex.EncodeToString(key[:]))
	for _, name := range []string{store, version, record} {
		// A deny-only ACL exercises the conservative bypass without granting access.
		if out, err := exec.Command("/bin/chmod", "+a", "everyone deny delete", name).CombinedOutput(); err != nil {
			t.Fatalf("set deny-only ACL: %v: %s", err, out)
		}
		if data := readTestCache(t, &cache, key); data != nil {
			t.Errorf("read %q with ACL on %s", data, name)
		}
		publishTestCache(t, &cache, key, []byte("replacement"))
		if out, err := exec.Command("/bin/chmod", "-N", name).CombinedOutput(); err != nil {
			t.Fatalf("remove fixture ACL: %v: %s", err, out)
		}
		if got := string(readTestCache(t, &cache, key)); got != "original" {
			t.Fatalf("private record after removing the ACL = %q, want original", got)
		}
	}
}
