package versioncheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)

func TestStoreRoundTripsBothRecordsWithExactBytes(t *testing.T) {
	t.Parallel()

	store := Store{BaseDirectory: t.TempDir()}
	if err := store.WriteCache(fixedNow, "v0.2.1"); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteAttempt(fixedNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{store.CachePath(), store.AttemptPath()} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("%s mode = %o, want 600", path, mode)
		}
	}
	info, err := os.Stat(filepath.Dir(store.CachePath()))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Errorf("record directory mode = %o, want 700", mode)
	}
	if entries, err := os.ReadDir(filepath.Dir(store.CachePath())); err != nil || len(entries) != 2 {
		t.Fatalf("record directory holds %d entries (%v), want the two records and no temporary file", len(entries), err)
	}
}

// TestHostileRecordsAreNoUsablePriorState feeds the reader everything a file
// at the record path might hold that is not a record it wrote: each is
// unusable and silent, never an error and never a notice.
func TestHostileRecordsAreNoUsablePriorState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		// attempt is the same defect in an attempt record, which carries
		// attemptedAt instead of checkedAt and latestVersion. Empty skips it.
		attempt string
	}{
		{name: "invalid json", content: `{not json}`, attempt: `{not json}`},
		{name: "newer schema", content: `{"schemaVersion":99,"checkedAt":"2026-09-01T12:00:00Z","latestVersion":"v0.2.1"}` + "\n", attempt: `{"schemaVersion":99,"attemptedAt":"2026-09-01T12:00:00Z"}` + "\n"},
		{name: "zero time", content: `{"schemaVersion":1,"checkedAt":"0001-01-01T00:00:00Z","latestVersion":"v0.2.1"}` + "\n", attempt: `{"schemaVersion":1,"attemptedAt":"0001-01-01T00:00:00Z"}` + "\n"},
		{name: "prerelease version", content: `{"schemaVersion":1,"checkedAt":"2026-09-01T12:00:00Z","latestVersion":"v0.3.0-rc1"}` + "\n"},
		{name: "oversized", content: `{"schemaVersion":1,"checkedAt":"2026-09-01T12:00:00Z","latestVersion":"v0.2.1","padding":"` + strings.Repeat("x", maxRecordBytes) + `"}` + "\n", attempt: `{"schemaVersion":1,"attemptedAt":"2026-09-01T12:00:00Z","padding":"` + strings.Repeat("x", maxRecordBytes) + `"}` + "\n"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := Store{BaseDirectory: t.TempDir()}
			if err := os.MkdirAll(filepath.Dir(store.CachePath()), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(store.CachePath(), []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, usable, err := store.ReadCache(); err != nil || usable {
				t.Fatalf("ReadCache() usable = %t, error = %v; a hostile record must be no prior state", usable, err)
			}
			if test.attempt == "" {
				return
			}
			if err := os.WriteFile(store.AttemptPath(), []byte(test.attempt), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, usable, err := store.ReadAttempt(); err != nil || usable {
				t.Fatalf("ReadAttempt() usable = %t, error = %v; a hostile record must be no prior state", usable, err)
			}
		})
	}
}

// TestWriteReplacesAPlantedSymlinkInsteadOfWritingThroughIt is the symlink
// half of the store's safety: a link at the record path pointing outside the
// directory is replaced by the rename, and the file it pointed at keeps its
// bytes.
func TestWriteReplacesAPlantedSymlinkInsteadOfWritingThroughIt(t *testing.T) {
	t.Parallel()

	store := Store{BaseDirectory: t.TempDir()}
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("do not touch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(store.CachePath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, store.CachePath()); err != nil {
		t.Fatal(err)
	}

	if err := store.WriteCache(fixedNow, "v0.2.1"); err != nil {
		t.Fatal(err)
	}
	victim, err := os.ReadFile(outside)
	if err != nil {
		t.Fatal(err)
	}
	if string(victim) != "do not touch\n" {
		t.Fatalf("the write followed the planted symlink: victim = %q", victim)
	}
	info, err := os.Lstat(store.CachePath())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		t.Fatal("the record path is still a symlink after the write")
	}
	if cache, usable, err := store.ReadCache(); err != nil || !usable || cache.LatestVersion != "v0.2.1" {
		t.Fatalf("ReadCache() after replacing the symlink = %#v, %t, %v", cache, usable, err)
	}
}
