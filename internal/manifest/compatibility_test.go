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

func TestV2NonHookArtifactTypeSchemaAgreement(t *testing.T) {
	t.Parallel()
	schema := compileManifestSchema(t)
	v2 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 2", 1)
	const rule = "{id: guidance, path: rules/project-guidance.md, activation: {mode: always}}"
	for _, test := range []struct {
		name, artifacts, invalidField string
	}{
		{"null artifacts", "artifacts: null", "artifacts"},
		{"null rules", "artifacts: {rules: null, scripts: [{id: tool, path:  '7'}]}", "artifacts.rules"},
		{"null rule item", "artifacts: {rules: [" + rule + ", null]}", "artifacts.rules[1]"},
		{"non-string rule id", "artifacts: {rules: [" + strings.Replace(rule, "id: guidance", "id: false", 1) + "]}", "artifacts.rules[0].id"},
		{"non-string rule path", "artifacts: {rules: [" + strings.Replace(rule, "path: rules/project-guidance.md", "path: 7", 1) + "]}", "artifacts.rules[0].path"},
		{"quoted rule id and path", "artifacts: {rules: [{id: 'false', path: '7', activation: {mode: always}}]}", ""},
		{"null activation", "artifacts: {rules: [" + strings.Replace(rule, "{mode: always}", "null", 1) + "]}", "artifacts.rules[0].activation"},
		{"null activation mode", "artifacts: {rules: [" + strings.Replace(rule, "mode: always", "mode: null", 1) + "]}", "artifacts.rules[0].activation.mode"},
		{"null activation paths", "artifacts: {rules: [" + strings.Replace(rule, "mode: always", "mode: always, paths: null", 1) + "]}", "artifacts.rules[0].activation.paths"},
		{"non-string activation path", "artifacts: {rules: [" + strings.Replace(rule, "mode: always", "mode: paths, paths: ['*.go', false]", 1) + "]}", "artifacts.rules[0].activation.paths[1]"},
		{"null activation path", "artifacts: {rules: [" + strings.Replace(rule, "mode: always", "mode: paths, paths: ['*.go', null]", 1) + "]}", "artifacts.rules[0].activation.paths[1]"},
		{"quoted activation path", "artifacts: {rules: [" + strings.Replace(rule, "mode: always", "mode: paths, paths: ['false']", 1) + "]}", ""},
		{"null script list", "  scripts: null", "artifacts.scripts"},
		{"script list is mapping", "  scripts: {id: tool, path: '7'}", "artifacts.scripts"},
		{"null script item", "  scripts: [{id: tool, path: '7'}, null]", "artifacts.scripts[1]"},
		{"non-string script id", "  scripts: [{id: false, path: '7'}]", "artifacts.scripts[0].id"},
		{"non-string script path", "  scripts: [{id: 'false', path: 7}]", "artifacts.scripts[0].path"},
		{"quoted script id and path", "  scripts: [{id: 'false', path: '7'}]", ""},
		{"null skills list", "  skills: null", "artifacts.skills"},
		{"null skill item", "  skills: [{id: review, path: '8'}, null]", "artifacts.skills[1]"},
		{"non-string skill id", "  skills: [{id: false, path: '8'}]", "artifacts.skills[0].id"},
		{"non-string skill path", "  skills: [{id: review, path: 8}]", "artifacts.skills[0].path"},
		{"quoted skill id and path", "  skills: [{id: 'false', path: '8'}]", ""},
		{"merged non-string path", "  scripts: [{id: tool, <<: [{path: 7}, {path: '7'}]}]", "artifacts.scripts[0].path"},
		{"explicit override of merged path", "  scripts: [{id: tool, <<: {path: 7}, path: '7'}]", ""},
		{"aliased non-string path", "  scripts: [{id: tool, path: *version}]", "artifacts.scripts[0].path"},
		{"aliased skill list", "  <<: {skills: &list [{id: review, path: '8'}]}\n  skills: *list", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := v2 + test.artifacts + "\n"
			if test.name == "aliased non-string path" {
				document = strings.Replace(document, "schemaVersion: 2", "schemaVersion: &version 2", 1)
			}
			if strings.HasPrefix(test.artifacts, "artifacts:") {
				document = strings.SplitN(v2, "artifacts:", 2)[0] + test.artifacts + "\n"
			}
			wantValid := test.invalidField == ""
			assertDocumentValidity(t, schema, document, test.name, wantValid)
			if !wantValid {
				_, err := Load(writeTestPackage(t, document))
				var invalid *ValidationErrors
				if !errors.As(err, &invalid) || len(invalid.Issues) != 1 ||
					invalid.Issues[0].Field != test.invalidField || invalid.Issues[0].Code != CodeInvalidArtifactType {
					t.Fatalf("Load() = %v, want invalid_artifact_type at %s", err, test.invalidField)
				}
			}
		})
	}
}

func TestV2ActivationPathsUseSchemaStrings(t *testing.T) {
	t.Parallel()
	schema := compileManifestSchema(t)
	v2 := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 2", 1)
	base := strings.Replace(v2, "mode: always", "mode: paths", 1)
	const duplicate = `paths: [2024-02-29, "2024-02-29T00:00:00Z"]`
	for _, document := range []string{
		base + "        " + duplicate + "\n",
		base + "        <<: {" + duplicate + "}\n",
	} {
		assertDocumentValidity(t, schema, document, "equivalent timestamp activation patterns", false)
		_, err := Load(writeTestPackage(t, document))
		var invalid *ValidationErrors
		if !errors.As(err, &invalid) || len(invalid.Issues) != 1 || invalid.Issues[0].Code != CodeDuplicateActivationPath ||
			invalid.Issues[0].Field != "artifacts.rules[0].activation.paths[1]" {
			t.Fatalf("Load() = %v, want duplicate_activation_path at the second path", err)
		}
	}
	distinct := base + `        paths: [2024-02-29, "2024-02-29", '**/*.go']` + "\n"
	value := assertDocumentValidity(t, schema, distinct, "distinct projected patterns", true)
	want := []string{"2024-02-29T00:00:00Z", "2024-02-29", "**/*.go"}
	if len(value.Artifacts.Rules) != 1 || !slices.Equal(value.Artifacts.Rules[0].Activation.Paths, want) {
		t.Fatalf("decoded rules = %+v, want paths %q", value.Artifacts.Rules, want)
	}
}

func TestV1KeepsLegacyActivationPaths(t *testing.T) {
	t.Parallel()
	document := strings.Replace(validManifest, "mode: always", "mode: paths", 1) +
		`        paths: [2024-02-29, "2024-02-29T00:00:00Z"]` + "\n"
	value, err := Load(writeTestPackage(t, document))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2024-02-29", "2024-02-29T00:00:00Z"}
	if got := value.Artifacts.Rules[0].Activation.Paths; !slices.Equal(got, want) {
		t.Fatalf("decoded paths = %q, want %q", got, want)
	}
}

func TestV1KeepsLegacyPathArtifactDecoding(t *testing.T) {
	t.Parallel()
	value, err := Load(writeTestPackage(t, validManifest+"  scripts: [{id: false, path: 7}, null]\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []ScriptArtifact{{ID: "false", Path: "7"}}
	if !slices.Equal(value.Artifacts.Scripts, want) {
		t.Fatalf("scripts = %+v, want %+v", value.Artifacts.Scripts, want)
	}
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
		{name: "PowerShell pre-tool-use with Windows opt-in", target: "windows", version: 2, os: []string{"windows"}, hook: HookArtifact{ID: "check", Event: HookPreToolUse, Path: "hooks/check.PS1"}},
		{name: "PowerShell pre-tool-use without opt-in", target: "windows", version: 2, hook: HookArtifact{ID: "check", Event: HookPreToolUse, Path: "hooks/check.ps1"}, field: "artifacts.hooks[0]", reason: "Unix-only"},
		{name: "PowerShell session-start despite Windows opt-in", target: "windows", version: 2, os: []string{"windows"}, hook: HookArtifact{ID: "check", Event: HookSessionStart, Path: "hooks/check.ps1"}, field: "artifacts.hooks[0]", reason: "Unix-only"},
		{name: "shell pre-tool-use despite Windows opt-in", target: "windows", version: 2, os: []string{"windows"}, hook: HookArtifact{ID: "check", Event: HookPreToolUse, Path: "hooks/check.sh"}, field: "artifacts.hooks[0]", reason: "Unix-only"},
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

func TestCheckCompatibilityRejectsMixedWindowsHooks(t *testing.T) {
	value := Manifest{SchemaVersion: 2, OS: []string{"windows"}}
	value.Artifacts.Hooks = []HookArtifact{
		{ID: "supported", Event: HookPreToolUse, Path: "hooks/check.ps1"},
		{ID: "unix", Event: HookPreToolUse, Path: "hooks/check.sh"},
	}
	var incompatible *CompatibilityError
	err := CheckCompatibility(value, "github:example/mixed", "windows")
	if !errors.As(err, &incompatible) || incompatible.Field != "artifacts.hooks[1]" || incompatible.HookID != "unix" {
		t.Fatalf("expected refusal identifying the unsupported hook, got %v", err)
	}
}
