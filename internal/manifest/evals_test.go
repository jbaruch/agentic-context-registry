package manifest

import (
	"errors"
	"strings"
	"testing"
)

func TestEvalsSchemaAgreement(t *testing.T) {
	schema := compileManifestSchema(t)
	v4 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 4", 1)
	v5 := strings.Replace(v4, "schemaVersion: 4", "schemaVersion: 5", 1)
	for _, tc := range []struct {
		name, document string
		valid          bool
	}{
		{"v4 custom", v4 + "evals: checks\n", false},
		{"v5 custom", v5 + "evals: checks/examples\n", true},
		{"v5 null", v5 + "evals: null\n", false},
		{"v5 number", v5 + "evals: 7\n", false},
		{"v5 empty", v5 + "evals: ''\n", false},
		{"v5 traversal", v5 + "evals: ../checks\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) { assertDocumentValidity(t, schema, tc.document, tc.name, tc.valid) })
	}
}

func TestEvalsOverlap(t *testing.T) {
	base := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 5", 1) + "  skills:\n    - id: search\n      path: skills/search\n"
	for _, dir := range []string{"skills", "skills/search", "skills/search/local", "SKILLS/search/local", "Skills/search/local", "rules", "agent-plugin.yaml"} {
		root := writeTestPackage(t, base+"evals: "+dir+"\n")
		writeTestFile(t, root, "skills/search/SKILL.md", "# Search\n")
		_, err := Load(root)
		var problems *ValidationErrors
		if !errors.As(err, &problems) || !problems.Has(CodeInvalidEvals) {
			t.Errorf("overlap with %q: %v", dir, err)
		}
	}
}

func TestEvalsWrongShapes(t *testing.T) {
	v5 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 5", 1)
	for _, shape := range []string{"[]", "{}", "[a]", "{a: b}"} {
		_, err := Load(writeTestPackage(t, v5+"evals: "+shape+"\n"))
		var problems *ValidationErrors
		if !errors.As(err, &problems) || !problems.Has(CodeInvalidEvals) {
			t.Errorf("evals: %s: %v", shape, err)
		}
	}
}
