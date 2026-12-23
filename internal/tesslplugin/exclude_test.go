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

	root := hostileAlphaTree(t)
	writeFile(t, root, "skills/review-change/tests/test_review.py", []byte("def test(): pass\n"), 0o644)
	writeFile(t, root, "skills/review-change/scripts/review.test.mjs", []byte("export {}\n"), 0o644)
	writeFile(t, root, "README.md", []byte("# Alpha\n"), 0o644)
	writeFile(t, root, ".tesslignore", []byte("**/tests/\n*.test.mjs\nREADME.md\n!README.md\n"), 0o644)

	report, err := Convert(Options{PackageRoot: root})
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	value, err := manifest.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"**/tests/", "*.test.mjs"}; value.SchemaVersion != manifest.SchemaVersionExclude || !slices.Equal(value.Exclude, want) {
		t.Fatalf("schemaVersion %d exclude %q, want %d %q", value.SchemaVersion, value.Exclude, manifest.SchemaVersionExclude, want)
	}
	for _, name := range []string{"skills/review-change/tests/test_review.py", "skills/review-change/scripts/review.test.mjs"} {
		if slices.Contains(report.PublishedFiles, name) {
			t.Errorf("published files include excluded %s: %q", name, report.PublishedFiles)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".tesslignore")); err != nil {
		t.Fatalf("default conversion consumed .tesslignore: %v", err)
	}
}

func TestNegatedIgnoreEntryInsideSkillIsRefused(t *testing.T) {
	t.Parallel()

	root := hostileAlphaTree(t)
	writeFile(t, root, "skills/review-change/scripts/keep.test.mjs", []byte("export {}\n"), 0o644)
	writeFile(t, root, ".tesslignore", []byte("*.test.mjs\n!keep.test.mjs\n"), 0o644)

	_, err := Convert(Options{PackageRoot: root})
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != CodeUnmappedField || refusal.Field != ".tesslignore" {
		t.Fatalf("convert = %v, want %s at .tesslignore", err, CodeUnmappedField)
	}
	if _, err := os.Stat(filepath.Join(root, manifest.Filename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused conversion wrote %s: %v", manifest.Filename, err)
	}
}
