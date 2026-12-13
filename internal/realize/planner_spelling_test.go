package realize

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExactTargetSpellingTrackedNames(t *testing.T) {
	const nfc, nfd = "café", "café"
	for _, tc := range []struct {
		name, target, indexed string
		link                  string
	}{
		{"normalization alias of an ancestor", nfd + "/file.md", nfc + "/file.md", ""},
		{"separately named hardlink", "settings.json", "settings.backup.json", "hardlink"},
		{"symlink ancestor", "config/settings.json", "alias/settings.json", "symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, tc.target)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("x\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			switch tc.link {
			case "hardlink":
				if err := os.Link(target, filepath.Join(dir, tc.indexed)); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink("config", filepath.Join(dir, "alias")); err != nil {
					t.Fatal(err)
				}
			default:
				if _, err := os.Lstat(filepath.Join(dir, tc.indexed)); os.IsNotExist(err) {
					t.Skip("filesystem does not normalize Unicode names")
				} else if err != nil {
					t.Fatal(err)
				}
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			got, err := exactTargetSpelling(root, tc.target, map[string]bool{tc.indexed: true})
			if err != nil || got {
				t.Fatalf("exact = %t, %v; want false, nil", got, err)
			}
		})
	}
}
