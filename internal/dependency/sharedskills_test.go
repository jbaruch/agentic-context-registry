package dependency

import (
	"strings"
	"testing"
)

// TestSharedSkillsRequiresItsOwnSchemaVersion is D31: a project that declares
// the surface under an older stamp is refused loudly, so no older ACR reads it
// as a file it understands and silently drops the declaration.
func TestSharedSkillsRequiresItsOwnSchemaVersion(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeStateFixture(t, root, "schemaVersion: 3\nsharedSkills: true\n", "schemaVersion: 2\n")
	_, err := LoadState(root)
	if err == nil || !strings.Contains(err.Error(), "schemaVersion 4") {
		t.Fatalf("LoadState() error = %v, want the required schema version named", err)
	}

	writeStateFixture(t, root, "schemaVersion: 4\nsharedSkills: true\n", "schemaVersion: 2\n")
	state, err := LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Project.SharedSkills || state.Project.SchemaVersion != SharedSkillsSchemaVersion {
		t.Fatalf("state = %+v", state.Project)
	}
	projectData, _, err := MarshalState(state)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(projectData), "sharedSkills: true") {
		t.Fatalf("agents.yaml lost the declaration:\n%s", projectData)
	}
}
