package manifest

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestExcludeSchemaAgreement(t *testing.T) {
	t.Parallel()
	schema := compileManifestSchema(t)
	v3 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 3", 1)
	v4 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 4", 1)
	for _, test := range []struct {
		name, document string
		valid          bool
	}{
		{"v4 with exclude", v4 + "exclude: [\"skills/**/tests/\", \"*.pyc\"]\n", true},
		{"v3 with exclude", v3 + "exclude: [\"*.pyc\"]\n", false},
		{"v1 with null exclude", validManifest + "exclude: null\n", false},
		{"v4 with empty exclude", v4 + "exclude: []\n", false},
		{"v4 with numeric pattern", v4 + "exclude: [7]\n", false},
		{"v4 with NUL in pattern", v4 + "exclude: [\"local\\0notes\"]\n", false},
		{"v4 with negated pattern", v4 + "exclude: [\"!keep.py\"]\n", false},
		{"v4 with root-only pattern", v4 + "exclude: [\"/\"]\n", false},
		{"v4 with anchored pattern", v4 + "exclude: [\"/skills/a/\"]\n", true},
		{"v4 with leading space", v4 + "exclude: [\" *.pyc\"]\n", false},
		{"v4 with trailing space", v4 + "exclude: [\"*.pyc \"]\n", false},
		{"v4 with inner space", v4 + "exclude: [\"my file.txt\"]\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertDocumentValidity(t, schema, test.document, test.name, test.valid)
		})
	}
}

func TestExcludeRemovesOnlyMatchingSkillFiles(t *testing.T) {
	t.Parallel()
	document := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 4", 1) +
		"  skills:\n    - id: demo\n      path: skills/demo\n" +
		"exclude:\n  - \"skills/**/tests/\"\n  - \"*.test.mjs\"\n  - \"__pycache__/\"\n  - \"/skills/demo/local.txt\"\n"
	root := writeTestPackage(t, document)
	for _, name := range []string{
		"skills/demo/SKILL.md",
		"skills/demo/scripts/run.mjs",
		"skills/demo/scripts/run.test.mjs",
		"skills/demo/tests/test_run.py",
		"skills/demo/scripts/__pycache__/run.cpython-312.pyc",
		"skills/demo/notes/tests",
		"skills/demo/local.txt",
		"skills/demo/nested/local.txt",
	} {
		writeTestFile(t, root, name, "content\n")
	}
	want := []string{
		Filename,
		"rules/project-guidance.md",
		"skills/demo/SKILL.md",
		"skills/demo/nested/local.txt",
		"skills/demo/notes/tests",
		"skills/demo/scripts/run.mjs",
	}

	value, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	walked, err := ContentFiles(root, value)
	if err != nil || !reflect.DeepEqual(walked, want) {
		t.Fatalf("ContentFiles() = %q, %v; want %q", walked, err, want)
	}
	// A Git listing returns every tracked file, so selection must filter it too.
	_, listed, err := LoadListed(root, func(relative string, directory bool) ([]string, error) {
		if relative == "." {
			return nil, nil
		}
		if !directory {
			return []string{relative}, nil
		}
		files, err := collectSkillFiles(root, relative)
		return files, err
	})
	if err != nil || !reflect.DeepEqual(listed, want) {
		t.Fatalf("LoadListed() = %q, %v; want %q", listed, err, want)
	}
}

func TestExcludeRefusesDeclaredFiles(t *testing.T) {
	t.Parallel()
	v4 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 4", 1) +
		"  skills:\n    - id: review\n      path: \"8\"\n" +
		"  hooks:\n    - id: check\n      event: session-start\n      path: hooks/check.sh\n"
	for _, test := range []struct{ pattern, declared string }{
		{"*.yaml", Filename},
		{"/8/", "8/SKILL.md"},
		{"**/*.sh", "hooks/check.sh"},
		{"rules", "rules/project-guidance.md"},
	} {
		t.Run(test.pattern, func(t *testing.T) {
			root := writeTestPackage(t, v4+"exclude: [\""+test.pattern+"\"]\n")
			_, err := Load(root)
			var problems *ValidationErrors
			if !errors.As(err, &problems) || len(problems.Issues) != 1 {
				t.Fatalf("Load() = %v, want one %s refusal", err, CodeInvalidExclude)
			}
			issue := problems.Issues[0]
			cause, fix, split := strings.Cut(issue.text, "\n")
			if issue.Code != CodeInvalidExclude || issue.Field != "exclude[0]" || !split ||
				!strings.Contains(cause, test.declared) || !strings.Contains(fix, "narrow the pattern") {
				t.Fatalf("issue = %+v (text %q), want cause naming %s and a fix line", issue, issue.text, test.declared)
			}
		})
	}
}

func TestExcludeRefusesSurroundingSpaces(t *testing.T) {
	t.Parallel()
	v4 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 4", 1)
	for _, pattern := range []string{"*.pyc ", " *.pyc", "/ "} {
		t.Run(pattern, func(t *testing.T) {
			root := writeTestPackage(t, v4+"exclude: [\""+pattern+"\"]\n")
			_, err := Load(root)
			var problems *ValidationErrors
			if !errors.As(err, &problems) || len(problems.Issues) != 1 {
				t.Fatalf("Load() = %v, want one %s refusal", err, CodeInvalidExclude)
			}
			issue := problems.Issues[0]
			cause, fix, split := strings.Cut(issue.text, "\n")
			if issue.Code != CodeInvalidExclude || issue.Field != "exclude[0]" || !split ||
				!strings.Contains(cause, "leading or trailing spaces") || !strings.Contains(fix, "remove the spaces") {
				t.Fatalf("issue = %+v (text %q), want a spaces cause and a fix line", issue, issue.text)
			}
		})
	}
}
