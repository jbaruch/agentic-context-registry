package tesslplugin

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// Tessl left .tesslignore matches out of the package, so conversion carries
// the entries that reach a declared skill into exclude.
func TestIgnoreEntriesInsideSkillsBecomeExclude(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, ignore string
		exclude      []string
		refused      bool
	}{
		{"skill entries only", "**/tests/\n*.test.mjs\nREADME.md\n!README.md\n", []string{"**/tests/", "*.test.mjs"}, false},
		{"negation before its pattern", "!keep.test.mjs\n*.test.mjs\n", []string{"*.test.mjs"}, false},
		{"leading space is part of the pattern", " private.txt\n", []string{" private.txt"}, false},
		{"negation cancels its entry", "tests/\n!tests/\n", nil, false},
		{"negation below an ignored directory", "tests/\n!tests/test_review.py\n", []string{"tests/"}, false},
		{"wildcard with re-included parents", "*\n!skills/\n!skills/review-change/\n!skills/review-change/**\n", nil, false},
		{"negation re-includes part of an entry", "*.test.mjs\n!keep.test.mjs\n", nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := hostileAlphaTree(t)
			for _, name := range []string{"tests/test_review.py", "scripts/review.test.mjs", "scripts/keep.test.mjs", " private.txt"} {
				writeFile(t, root, filepath.Join("skills/review-change", name), []byte("content\n"), 0o644)
			}
			writeFile(t, root, "README.md", []byte("# Alpha\n"), 0o644)
			writeFile(t, root, ".tesslignore", []byte(test.ignore), 0o644)

			report, err := Convert(Options{PackageRoot: root})
			if test.refused {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != CodeUnmappedField || refusal.Field != ".tesslignore" {
					t.Fatalf("convert = %v, want %s at .tesslignore", err, CodeUnmappedField)
				}
				if _, err := os.Stat(filepath.Join(root, manifest.Filename)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refused conversion wrote %s: %v", manifest.Filename, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			value, err := manifest.Load(root)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(value.Exclude, test.exclude) || (value.SchemaVersion == manifest.SchemaVersionExclude) != (test.exclude != nil) {
				t.Fatalf("schemaVersion %d exclude %q, want exclude %q", value.SchemaVersion, value.Exclude, test.exclude)
			}
			for _, name := range report.PublishedFiles {
				if value.Excluded(name) {
					t.Errorf("published files include excluded %s", name)
				}
			}
		})
	}
}
