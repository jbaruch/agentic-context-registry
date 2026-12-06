package manifest

import (
	"errors"
	"runtime"
	"testing"
	"testing/fstest"
)

func TestArtifactPathUsesNativeComponentPolicy(t *testing.T) {
	for _, name := range []string{"rules/notes.md", "rules/NUL.md", "rules/draft./notes.md", "rules/draft /notes.md", "rules/notes:old.md"} {
		t.Run(name, func(t *testing.T) {
			value := Manifest{SchemaVersion: SchemaVersionV1}
			value.Artifacts.Rules = []RuleArtifact{{ID: "notes", Path: name, Activation: RuleActivation{Mode: "always"}}}
			err := ValidateArtifacts(fstest.MapFS{name: {Data: []byte("notes")}}, value)
			if runtime.GOOS != "windows" || name == "rules/notes.md" {
				if err != nil {
					t.Fatalf("valid artifact path %q: %v", name, err)
				}
				return
			}
			var invalid *ValidationErrors
			if !errors.As(err, &invalid) || len(invalid.Issues) != 1 ||
				invalid.Issues[0].Code != CodeInvalidPath || invalid.Issues[0].Field != "artifacts.rules[0].path" {
				t.Fatalf("expected invalid artifact path, got %v", err)
			}
		})
	}
}
