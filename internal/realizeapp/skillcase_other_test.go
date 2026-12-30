//go:build !darwin

package realizeapp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmptySkillDirectoryDoesNotInheritCaseProbe(t *testing.T) {
	parent := t.TempDir()
	empty := filepath.Join(parent, "local-policy")
	if err := os.Mkdir(empty, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := skillDirectoryFoldsCase(parent); err != nil {
		t.Fatal(err)
	}
	if _, err := skillDirectoryFoldsCase(empty); err == nil || !strings.Contains(err.Error(), "exact spelling") {
		t.Fatalf("unknown case behavior in the empty directory: %v", err)
	}
}
