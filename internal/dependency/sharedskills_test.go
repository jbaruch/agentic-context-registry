package dependency

import (
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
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

func TestDependencyEditsPreserveOwnerYAML(t *testing.T) {
	const header = "# owner\r\nx-owner: {ticket: 42, stage: review}  # custom\r\nschemaVersion:   2 # stamp\r\n"
	const footer = "# selected hosts\r\nagents: [codex] # keep\r\n"
	const declaration = "dependencies:\r\n    - requested: local\r\n      path: package\r\n      source: github:example/pkg\r\n"
	const retained = "dependencies:\r\n    - source: github:example/pkg # identity\r\n      requested: "
	for _, tc := range []struct{ name, original, edit string }{
		{"uninstall final local", declaration, ""},
		{"update pin", retained + "'v1' # selection\r\n", retained + "'v2' # selection\r\n"},
		{"resume", retained + "latest\r\n      hold: {pin: v1, rejected: v2, reason: rollback}\r\n", retained + "latest\r\n"},
		{"flow deletion", "dependencies: [{source: github:example/a, requested: v1}, {source: github:example/z, requested: latest}] # keep\r\n", "dependencies: [ {source: github:example/z, requested: latest}] # keep\r\n"},
		{"flow pin", "dependencies: [{source: github:example/pkg, requested: v1}]\r\n", "dependencies: [{source: github:example/pkg, requested: 'v2,tag'}]\r\n"},
		{"freshness", "freshness:   none # policy\r\n", "freshness:   install # policy\r\n"},
		{"install beside authored declaration", retained + "latest\r\n", "dependencies:\r\n    - {source: 'github:example/added', requested: latest}\r\n    - source: github:example/pkg # identity\r\n      requested: latest\r\n"},
		{"resume nested hold", retained + "latest\r\n      hold:\r\n        pin: v1\r\n        reason: rollback\r\n", retained + "latest\r\n"},
		{"inherited policy", "x-default: &defaults {freshness: none}\r\n<<: *defaults\r\n" + declaration, "x-default: &defaults {freshness: none}\r\n<<: *defaults\r\n"},
		{"explicit defaults", "sharedSkills: false # owner\r\n" + declaration, "sharedSkills: false # owner\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original, want := header+tc.original+footer, header+tc.edit+footer
			var next Project
			if err := yaml.Unmarshal([]byte(want), &next); err != nil {
				t.Fatal(err)
			}
			encoded, err := yaml.Marshal(next)
			if err != nil {
				t.Fatal(err)
			}
			got, err := PreserveSelectionEdit([]byte(original), encoded)
			if err != nil || string(got) != want {
				t.Fatalf("got %q, %v; want %q", got, err, want)
			}
		})
	}
}
