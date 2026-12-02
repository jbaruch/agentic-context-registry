package manifest

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestCompatibilitySchemaAgreement(t *testing.T) {
	t.Parallel()
	schema := compileManifestSchema(t)
	v2 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 2", 1)
	hook := "  hooks:\n    - id: check\n      event: session-start\n      path: hooks/check.sh\n"
	for _, test := range []struct {
		name, document string
		valid          bool
	}{
		{"v1 direct hook", validManifest + hook, true},
		{"v1 with os", validManifest + "os: [linux]\n", false},
		{"v1 with null os", validManifest + "os: null\n", false},
		{"v1 with runtime", validManifest + hook + "      runtime: direct\n", false},
		{"v1 with null runtime", validManifest + hook + "      runtime: null\n", false},
		{"v1 with merged runtime", validManifest + hook + "      <<: {runtime: null}\n", false},
		{"v2 without OS allowlist or hooks", v2, true},
		{"fractional schema version", strings.Replace(v2, "schemaVersion: 2", "schemaVersion: 2.5", 1), false},
		{"unknown schema version", strings.Replace(v2, "schemaVersion: 2", "schemaVersion: 3", 1), false},
		{"v2 with OS allowlist", v2 + "os: [windows, linux, darwin]\n", true},
		{"v2 with empty OS allowlist", v2 + "os: []\n", false},
		{"v2 with null OS allowlist", v2 + "os: null\n", false},
		{"v2 with null OS list item", v2 + "os: [linux, null]\n", false},
		{"v2 with OS scalar", v2 + "os: linux\n", false},
		{"v2 with numeric OS", v2 + "os: [1]\n", false},
		{"v2 with duplicate OS", v2 + "os: [linux, linux]\n", false},
		{"v2 with unknown OS", v2 + "os: [wsl]\n", false},
		{"v2 with noncanonical OS", v2 + "os: [Windows]\n", false},
		{"v2 direct hook", v2 + hook, true},
		{"v2 with Windows allowlist and direct hook", v2 + hook + "os: [windows]\n", true},
		{"v2 with runtime", v2 + hook + "      runtime: direct\n", false},
		{"v2 with null runtime", v2 + hook + "      runtime: null\n", false},
		{"v2 with merged runtime", v2 + hook + "      <<: {runtime: null}\n", false},
		{"v2 with unknown runtime", v2 + hook + "      runtime: powershell\n", false},
		{"v2 with unknown hook field", v2 + hook + "      shell: bash\n", false},
		{"v2 with unknown package field", v2 + "futureField: true\n", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertDocumentValidity(t, schema, test.document, test.name, test.valid)
		})
	}
}

func TestV2HookShapeSchemaAgreement(t *testing.T) {
	t.Parallel()
	schema := compileManifestSchema(t)
	v2 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 2", 1)
	const hook = "  hooks:\n    - id: check\n      event: session-start\n      path: hooks/check.sh\n"
	const dates = `      args: [2024-02-29, 2024-02-29T12:34:56+01:00, "2024-02-29"]` + "\n"
	for _, test := range []struct {
		name, artifacts string
		valid           bool
	}{
		{"null hooks", "  hooks: null\n", false},
		{"mapping instead of hooks list", "  hooks: {}\n", false},
		{"null after valid hook", hook + "    - null\n", false},
		{"scalar hook", hook + "    - invalid\n", false},
		{"boolean id", strings.Replace(hook, "id: check", "id: false", 1), false},
		{"quoted boolean id", strings.Replace(hook, "id: check", `id: "false"`, 1), true},
		{"boolean event", strings.Replace(hook, "event: session-start", "event: false", 1), false},
		{"quoted event", strings.Replace(hook, "event: session-start", `event: "session-start"`, 1), true},
		{"numeric path", strings.Replace(hook, "path: hooks/check.sh", "path: 7", 1), false},
		{"quoted numeric path", strings.Replace(hook, "path: hooks/check.sh", `path: "7"`, 1), true},
		{"null args", hook + "      args: null\n", false},
		{"scalar args", hook + "      args: quiet\n", false},
		{"null arg", hook + "      args: [first, null, last]\n", false},
		{"boolean arg", hook + "      args: [false]\n", false},
		{"numeric arg", hook + "      args: [7]\n", false},
		{"mapping arg", hook + "      args: [{flag: on}]\n", false},
		{"merged boolean arg", hook + "      <<: {args: [false]}\n", false},
		{"empty hooks", "  hooks: []\n", true},
		{"empty args", hook + "      args: []\n", true},
		{"string args", hook + `      args: [first, "null", "false", "7", "", last]` + "\n", true},
		{"aliased string args", hook + "      <<: {args: &commandArgs [quiet]}\n      args: *commandArgs\n", true},
		{"explicit args override merge", hook + "      <<: {args: null}\n      args: [quiet]\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertDocumentValidity(t, schema, v2+test.artifacts, test.name, test.valid)
		})
	}
	t.Run("date and timestamp arguments keep their authored text", func(t *testing.T) {
		value := assertDocumentValidity(t, schema, v2+hook+dates, "date and timestamp arguments", true)
		want := []string{"2024-02-29", "2024-02-29T12:34:56+01:00", "2024-02-29"}
		hooks := value.Artifacts.Hooks
		if len(hooks) != 1 {
			t.Fatalf("decoded %d hooks, want one", len(hooks))
		}
		if !slices.Equal(hooks[0].Args, want) {
			t.Errorf("decoded args %q, want %q", hooks[0].Args, want)
		}
	})
}

func TestV1KeepsLegacyHookDecoding(t *testing.T) {
	t.Parallel()
	const hook = "  hooks:\n    - id: false\n      event: session-start\n      path: 7\n"
	for _, test := range []struct {
		name, artifacts string
		wantHooks       int
		wantArgs        []string
	}{
		{"null hooks", "  hooks: null\n", 0, nil},
		{"null hook and null args", hook + "      args: null\n    - null\n", 1, nil},
		{"normalized args", hook + "      args: [first, null, false, 7, last]\n", 1, []string{"first", "false", "7", "last"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			value, err := Load(writeTestPackage(t, validManifest+test.artifacts))
			if err != nil {
				t.Fatal(err)
			}
			hooks := value.Artifacts.Hooks
			if len(hooks) != test.wantHooks {
				t.Fatalf("decoded %d hooks, want %d", len(hooks), test.wantHooks)
			}
			if len(hooks) > 0 {
				if hooks[0].ID != "false" || hooks[0].Path != "7" {
					t.Errorf("decoded id and path = %q, %q, want false, 7", hooks[0].ID, hooks[0].Path)
				}
				if !slices.Equal(hooks[0].Args, test.wantArgs) {
					t.Errorf("decoded args %q, want %q", hooks[0].Args, test.wantArgs)
				}
			}
		})
	}
}

func TestCheckCompatibility(t *testing.T) {
	t.Parallel()
	const source = "github:example/test-plugin"
	for _, test := range []struct {
		name, target string
		version      int
		os           []string
		hook         HookArtifact
		field        string
		reason       string
	}{
		{name: "portable rule package without opt-in", target: "windows", version: 1},
		{name: "declared Windows rule package", target: "windows", version: 2, os: []string{"windows"}},
		{name: "Windows package on Linux", target: "linux", version: 2, os: []string{"windows"}, field: "os", reason: "does not allow"},
		{name: "legacy hook on macOS", target: "darwin", version: 1, hook: HookArtifact{ID: "check", Path: "hooks/check.sh"}},
		{name: "legacy hook on Windows", target: "windows", version: 1, hook: HookArtifact{ID: "check", Path: "hooks/check.sh"}, field: "artifacts.hooks[0]", reason: "Unix-only"},
		{name: "direct hook on Linux including WSL", target: "linux", version: 2, os: []string{"linux", "windows"}, hook: HookArtifact{ID: "check", Path: "hooks/check.sh"}},
		{name: "PS1 filename despite Windows opt-in", target: "windows", version: 2, os: []string{"windows"}, hook: HookArtifact{ID: "check", Path: "hooks/check.ps1"}, field: "artifacts.hooks[0]", reason: "Unix-only"},
		{name: "unrecognized target", target: "wsl", version: 2, field: "os", reason: "unrecognized target OS"},
	} {
		t.Run(test.name, func(t *testing.T) {
			value := Manifest{SchemaVersion: test.version, OS: test.os}
			if test.hook.ID != "" {
				value.Artifacts.Hooks = []HookArtifact{test.hook}
			}
			err := CheckCompatibility(value, source, test.target)
			if test.field == "" {
				if err != nil {
					t.Fatalf("CheckCompatibility() = %v, want nil", err)
				}
				return
			}
			var incompatible *CompatibilityError
			if !errors.As(err, &incompatible) || incompatible.Source != source ||
				incompatible.TargetOS != test.target || incompatible.Field != test.field ||
				incompatible.HookID != test.hook.ID || incompatible.Remedy == "" ||
				!strings.Contains(incompatible.Reason, test.reason) {
				t.Fatalf("CheckCompatibility() = %#v (%v), want refusal at %s for %q", incompatible, err, test.field, test.reason)
			}
		})
	}
}
