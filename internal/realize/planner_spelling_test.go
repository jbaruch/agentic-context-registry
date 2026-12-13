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
		link                  bool
		want                  bool
	}{
		{"normalization alias of an ancestor", nfd + "/file.md", nfc + "/file.md", false, false},
		{"separately named hardlink", "settings.json", "settings.backup.json", true, true},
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
			if tc.link {
				if err := os.Link(target, filepath.Join(dir, tc.indexed)); err != nil {
					t.Fatal(err)
				}
			} else if _, err := os.Lstat(filepath.Join(dir, tc.indexed)); err != nil {
				t.Skip("filesystem does not normalize Unicode names")
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			got, err := exactTargetSpelling(root, tc.target, map[string]bool{tc.indexed: true})
			if err != nil || got != tc.want {
				t.Fatalf("exact = %t, %v; want %t", got, err, tc.want)
			}
		})
	}
}
