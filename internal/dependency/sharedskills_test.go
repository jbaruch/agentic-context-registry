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

func TestSharingEditPreservesOriginalYAML(t *testing.T) {
	for _, tc := range []struct{ name, original, expected string }{
		{"flow", "{schemaVersion: 6, agents: [codex, antigravity]} # footer\r\n", "{sharedSkills: true, schemaVersion: 6, agents: [codex, antigravity]} # footer\r\n"},
		{"remove quoted host", "schemaVersion: 6\nagents: [antigravity, 'cursor', codex] # keep host order\n", "sharedSkills: true\nschemaVersion: 6\nagents: [antigravity,  codex] # keep host order\n"},
		{"comments and order", "# team\r\nagents: [codex, antigravity] # hosts\r\nschemaVersion: 6\r\nsharedSkills: FALSE  # disabled\r\n", "# team\r\nagents: [codex, antigravity] # hosts\r\nschemaVersion: 6\r\nsharedSkills: true  # disabled\r\n"},
		{"host and schema", "# project\nschemaVersion: 2 # old\nagents:\n  - 'codex' # selected\nsharedSkills: false # setting\n", "# project\nschemaVersion: 6 # old\nagents:\n  - antigravity\n  - 'codex' # selected\nsharedSkills: true # setting\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.expected

			candidate := []byte("schemaVersion: 6\nagents: [antigravity, codex]\nsharedSkills: true\n")
			got, err := PreserveSelectionEdit([]byte(tc.original), candidate)
			if err != nil || string(got) != want {
				t.Fatalf("project edit = %q, %v; want %q", got, err, want)
			}
		})
	}
}

func TestDeclarationRemovalKeepsUnrelatedYAML(t *testing.T) {
	const header = "# project\nschemaVersion: 5\nsharedSkills: false # private\ndependencies:\n"
	const kept = "  - {source: github:team/sibling, requested: latest} # owner\n"
	const local = "  - source: github:team/plugin\n    requested: local # policy\n    path: '../copy'\n"
	const wrapped = "  - source: github:team/plugin\n    requested: latest\n    hold:\n      pin: v1.0.0\n      rejected: v2.0.0\n      reason: broke our build\n        see  issue 12\n\n        and issue 13\n  # next\n"
	const canonical = "schemaVersion: 5\ndependencies:\n"
	const sibling = "  - {source: github:team/sibling, requested: latest}\n"
	for _, tc := range []struct{ name, row, encoded, remaining string }{
		{"pin local dependency", local, canonical + "  - {source: github:team/plugin, requested: v1.0.0}\n" + sibling, "  - source: github:team/plugin\n    requested: v1.0.0 # policy\n"},
		{"resume", "  - source: github:team/plugin\n    requested: latest\n    hold:\n      pin: v1.0.0\n      rejected: v2.0.0\n      reason: |-\n        Keep the API stable.\n        Reviewed by the team.\n", canonical + "  - {source: github:team/plugin, requested: latest}\n" + sibling, "  - source: github:team/plugin\n    requested: latest\n"},
		{"uninstall", local, canonical + sibling, ""},
		{"uninstall with a hyphen in the entry comment", "  - # team-owned\n    source: github:team/plugin\n    requested: latest\n", canonical + sibling, ""},
		{"resume after a wrapped reason", wrapped, canonical + "  - {source: github:team/plugin, requested: latest}\n" + sibling, "  - source: github:team/plugin\n    requested: latest\n  # next\n"},
		{"uninstall after a wrapped reason", wrapped, canonical + sibling, "  # next\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PreserveSelectionEdit([]byte(header+kept+tc.row), []byte(tc.encoded))
			if err != nil || string(got) != header+kept+tc.remaining {
				t.Fatalf("edited YAML = %q, %v", got, err)
			}
		})
	}
}

func TestFreshnessEditProtectsBlockComments(t *testing.T) {
	before := "schemaVersion: 6\nfreshness: |- # offline policy\n  none\n # consult team before changing agents\nagents: [codex]\n"
	got, err := PreserveSelectionEdit([]byte(before), []byte("schemaVersion: 6\nfreshness: install\nagents: [codex]\n"))
	if err == nil && (!strings.Contains(string(got), "# offline policy") || !strings.Contains(string(got), "# consult team")) {
		t.Fatalf("edit lost comments: %q", got)
	}
}
