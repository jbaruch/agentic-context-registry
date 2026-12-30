package adaptertest

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// DisableCursorImports installs a temporary desktop profile with third-party imports off.
func DisableCursorImports(t *testing.T) {
	t.Helper()
	profile := t.TempDir()
	t.Setenv("CURSOR_USER_DATA_DIR", profile)
	db := filepath.Join(profile, "User/globalStorage/state.vscdb")
	if err := os.MkdirAll(filepath.Dir(db), 0755); err != nil {
		t.Fatal(err)
	}
	const sql = "PRAGMA user_version=1; CREATE TABLE ItemTable(key TEXT UNIQUE, value BLOB); INSERT INTO ItemTable VALUES ('cursor/thirdPartyExtensibilityEnabled','false')"
	if out, err := exec.Command("sqlite3", "-batch", "-init", os.DevNull, db, sql).CombinedOutput(); err != nil {
		t.Fatalf("disable Cursor imports: %v: %s", err, out)
	}
}
