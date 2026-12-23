package tesslplugin

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// Git keeps an entry's leading spaces, but exclude refuses them, so such an
// entry stops conversion instead of carrying a pattern that matches by accident.
func TestIgnoreEntryWithLeadingSpaceIsRefused(t *testing.T) {
	t.Parallel()
	root := hostileAlphaTree(t)
	writeFile(t, root, "skills/review-change/ private.txt", []byte("content\n"), 0o644)
	writeFile(t, root, ".tesslignore", []byte(" private.txt\n"), 0o644)

	_, err := Convert(Options{PackageRoot: root})
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != string(manifest.CodeInvalidExclude) || refusal.Field != "exclude[0]" {
		t.Fatalf("convert = %v, want %s at exclude[0]", err, manifest.CodeInvalidExclude)
	}
	if _, err := os.Stat(filepath.Join(root, manifest.Filename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused conversion wrote %s: %v", manifest.Filename, err)
	}
}

// Tessl left .tesslignore matches out of the package, so conversion carries
// the entries that reach a declared skill into exclude.
func TestIgnoreEntriesInsideSkillsBecomeExclude(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, ignore string
		exclude      []string
		refusal      string
	}{
		{"skill entries only", "**/tests/\n*.test.mjs\nREADME.md\n!README.md\n", []string{"**/tests/", "*.test.mjs"}, ""},
		{"negation before its pattern", "!keep.test.mjs\n*.test.mjs\n", []string{"*.test.mjs"}, ""},
		{"negation cancels its entry", "tests/\n!tests/\n", nil, ""},
		{"negation below an ignored directory", "tests/\n!tests/test_review.py\n", []string{"tests/"}, ""},
		{"wildcard with re-included parents", "*\n!skills/\n!skills/review-change/\n!skills/review-change/**\n", nil, ""},
		{"negation re-includes part of an entry", "*.test.mjs\n!keep.test.mjs\n", nil, `"*.test.mjs"`},
		{"entry also matches a kept SKILL.md", "*.md\n!SKILL.md\n", nil, `skill file skills/review-change/notes.md is ignored by "*.md"`},
		{"narrow entry after a broad one", "*.md\n!SKILL.md\n!guide.md\nnotes.md\n", []string{"notes.md"}, ""},
		{"carried entry matches a declared hook", "*.sh\n", nil, `"*.sh" leaves out skill files but also matches declared file hooks/`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := hostileAlphaTree(t)
			for _, name := range []string{"tests/test_review.py", "scripts/review.test.mjs", "scripts/keep.test.mjs", "scripts/helper.sh", "notes.md"} {
				writeFile(t, root, filepath.Join("skills/review-change", name), []byte("content\n"), 0o644)
			}
			writeFile(t, root, "README.md", []byte("# Alpha\n"), 0o644)
			writeFile(t, root, ".tesslignore", []byte(test.ignore), 0o644)

			report, err := Convert(Options{PackageRoot: root})
			if test.refusal != "" {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != CodeUnmappedField || refusal.Field != ".tesslignore" {
					t.Fatalf("convert = %v, want %s at .tesslignore", err, CodeUnmappedField)
				}
				if !strings.Contains(refusal.Error(), test.refusal) {
					t.Errorf("refusal %q does not contain %s", refusal.Error(), test.refusal)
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
