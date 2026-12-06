package manifest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v4"
)

func TestCheckedInManifestsValidate(t *testing.T) {
	t.Parallel()

	schema := compileManifestSchema(t)

	for _, dir := range []string{".", "examples/minimal", "examples/complete"} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()

			packageRoot := filepath.Join(repositoryRoot(t), filepath.FromSlash(dir))
			if _, err := Load(packageRoot); err != nil {
				t.Fatalf("Load(%s): %v", dir, err)
			}
			document, err := os.ReadFile(filepath.Join(packageRoot, Filename))
			if err != nil {
				t.Fatal(err)
			}
			if err := validateAuthoredManifestSchema(t, schema, document); err != nil {
				t.Fatalf("validate %s against JSON Schema: %v", dir, err)
			}
		})
	}
}

func TestValidateArtifactsAllowsSynthesizedIdentity(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "rules/project-guidance.md", "# Guidance\n")
	value := Manifest{
		SchemaVersion: CurrentSchemaVersion,
		Name:          "example/orphan",
		Version:       "not-semver",
		Artifacts: Artifacts{Rules: []RuleArtifact{{
			ID: "project-guidance", Path: "rules/project-guidance.md",
			Activation: RuleActivation{Mode: ActivationAlways},
		}}},
	}
	if err := ValidateArtifacts(os.DirFS(root), value); err != nil {
		t.Fatalf("ValidateArtifacts() rejected synthesized manifest: %v", err)
	}
	if err := Validate(root, value); err == nil {
		t.Fatal("Validate() accepted non-publishable synthesized identity")
	}
}

func TestValidateArtifactsRefusesSymlinkInDirFS(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTestFile(t, root, "rules/target.md", "# Target\n")
	if err := os.Symlink("target.md", filepath.Join(root, "rules", "link.md")); err != nil {
		t.Fatal(err)
	}
	value := Manifest{
		SchemaVersion: CurrentSchemaVersion,
		Name:          "example/symlink",
		Version:       "1.0.0",
		Artifacts: Artifacts{Rules: []RuleArtifact{{
			ID: "link", Path: "rules/link.md",
			Activation: RuleActivation{Mode: ActivationAlways},
		}}},
	}

	err := ValidateArtifacts(os.DirFS(root), value)
	var problems *ValidationErrors
	if !errors.As(err, &problems) || !problems.Has(CodeInvalidArtifactType) || !strings.Contains(err.Error(), "contains a symbolic link") {
		t.Fatalf("ValidateArtifacts() symlink error = %v", err)
	}
}

func TestCompleteExampleLoadListed(t *testing.T) {
	t.Parallel()

	root := filepath.Join(repositoryRoot(t), "examples", "complete")
	_, files, err := LoadListed(root, nil)
	if err != nil {
		t.Fatalf("LoadListed(complete): %v", err)
	}

	want := []string{
		"agent-plugin.yaml",
		"hooks/session-start.sh",
		"hooks/stop.sh",
		"rules/go-guidance.md",
		"scripts/format-go.sh",
		"skills/review-change/SKILL.md",
		"skills/review-change/check.sh",
		"skills/review-change/references/review-guide.md",
	}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("LoadListed(complete) = %#v, want %#v", files, want)
	}
}

func TestLoadRejectsSemanticFailures(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		manifestYAML string
		code         ErrorCode
	}{
		{
			name:         "unsupported schema version",
			manifestYAML: strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 3", 1),
			code:         CodeUnsupportedSchema,
		},
		{
			name: "duplicate IDs across classes",
			manifestYAML: validManifest + `  scripts:
    - id: project-guidance
      path: scripts/tool.sh
`,
			code: CodeDuplicateArtifactID,
		},
		{
			name:         "missing file",
			manifestYAML: strings.Replace(validManifest, "rules/project-guidance.md", "rules/missing.md", 1),
			code:         CodePathNotFound,
		},
		{
			name:         "parent traversal",
			manifestYAML: strings.Replace(validManifest, "rules/project-guidance.md", "../outside.md", 1),
			code:         CodeInvalidPath,
		},
		{
			name: "skill path is a file",
			manifestYAML: `schemaVersion: 1
name: example/test-plugin
version: 1.0.0
source:
  repository: https://github.com/example/test-plugin
artifacts:
  skills:
    - id: review-change
      path: rules/project-guidance.md
`,
			code: CodeInvalidArtifactType,
		},
		{
			name: "unsupported hook event",
			manifestYAML: validManifest + `  hooks:
    - id: before-model
      event: before-model
      path: hooks/check.sh
`,
			code: CodeUnsupportedHookEvent,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := writeTestPackage(t, test.manifestYAML)
			_, err := Load(root)
			if err == nil {
				t.Fatal("Load() error = nil, want validation failure")
			}
			var validationErrors *ValidationErrors
			if !errors.As(err, &validationErrors) {
				t.Fatalf("Load() error = %T %v, want *ValidationErrors", err, err)
			}
			if !validationErrors.Has(test.code) {
				t.Fatalf("Load() errors = %v, want code %q", validationErrors.Issues, test.code)
			}
		})
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	t.Parallel()

	root := writeTestPackage(t, validManifest+"unexpected: true\n")
	_, err := Load(root)
	if err == nil {
		t.Fatal("Load() error = nil, want unknown-field failure")
	}
	if !strings.Contains(err.Error(), "field unexpected not found") {
		t.Fatalf("Load() error = %q, want unknown-field diagnostic", err)
	}
}

func TestLoadReportsNewerSchemaBeforeUnknownFields(t *testing.T) {
	t.Parallel()

	manifestYAML := strings.Replace(validManifest, "schemaVersion: 1", "schemaVersion: 3\nfutureField: true", 1)
	root := writeTestPackage(t, manifestYAML)
	_, err := Load(root)
	if err == nil {
		t.Fatal("Load() error = nil, want unsupported-schema failure")
	}
	var validationErrors *ValidationErrors
	if !errors.As(err, &validationErrors) || !validationErrors.Has(CodeUnsupportedSchema) {
		t.Fatalf("Load() error = %v, want %q", err, CodeUnsupportedSchema)
	}
}

func TestLoadRequiresSchemaVersion(t *testing.T) {
	t.Parallel()

	root := writeTestPackage(t, strings.Replace(validManifest, "schemaVersion: 1\n", "futureField: true\n", 1))
	_, err := Load(root)
	if err == nil {
		t.Fatal("Load() error = nil, want required-field failure")
	}
	var validationErrors *ValidationErrors
	if !errors.As(err, &validationErrors) || !validationErrors.Has(CodeRequired) {
		t.Fatalf("Load() error = %v, want %q", err, CodeRequired)
	}
}

func TestLoadListedExcludesUndeclaredFiles(t *testing.T) {
	t.Parallel()

	manifestYAML := `schemaVersion: 1
name: example/test-plugin
version: 1.0.0
source:
  repository: https://github.com/example/test-plugin
artifacts:
  skills:
    - id: review-change
      path: skills/review-change
`
	root := writeTestPackage(t, manifestYAML)
	writeTestFile(t, root, "skills/review-change/SKILL.md", "# Review Change\n")
	writeTestFile(t, root, "skills/review-change/references/guide.md", "# Guide\n")
	writeTestFile(t, root, "notes.txt", "not published\n")

	_, files, err := LoadListed(root, nil)
	if err != nil {
		t.Fatalf("LoadListed(): %v", err)
	}

	want := []string{
		"agent-plugin.yaml",
		"skills/review-change/SKILL.md",
		"skills/review-change/references/guide.md",
	}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("LoadListed() = %#v, want %#v", files, want)
	}
}

func TestLoadRejectsSymlinkedArtifact(t *testing.T) {
	t.Parallel()

	root := writeTestPackage(t, strings.Replace(validManifest, "rules/project-guidance.md", "rules/link.md", 1))
	if err := os.Symlink("project-guidance.md", filepath.Join(root, "rules", "link.md")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	_, err := Load(root)
	if err == nil {
		t.Fatal("Load() error = nil, want symlink failure")
	}
	var validationErrors *ValidationErrors
	if !errors.As(err, &validationErrors) || !validationErrors.Has(CodeInvalidArtifactType) {
		t.Fatalf("Load() error = %v, want %q", err, CodeInvalidArtifactType)
	}
}

func TestLoadRejectsSymlinkedManifestBeforeReadingTarget(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	targetRoot := t.TempDir()
	target := filepath.Join(targetRoot, "outside.yaml")
	if err := os.WriteFile(target, []byte("not: [valid YAML"), 0o644); err != nil {
		t.Fatalf("write symlink target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(root, Filename)); err != nil {
		t.Fatalf("create manifest symlink: %v", err)
	}

	_, err := Load(root)
	if err == nil {
		t.Fatal("Load() error = nil, want symlink failure")
	}
	var validationErrors *ValidationErrors
	if !errors.As(err, &validationErrors) {
		t.Fatalf("Load() error = %T %v, want *ValidationErrors", err, err)
	}
	if len(validationErrors.Issues) != 1 || validationErrors.Issues[0].Code != CodeInvalidArtifactType {
		t.Fatalf("Load() errors = %v, want one %q failure", validationErrors.Issues, CodeInvalidArtifactType)
	}
}

func TestManifestReadRejectsSymlinkSwapBeforeOpen(t *testing.T) {
	t.Parallel()

	root := writeTestPackage(t, validManifest)
	targetRoot := t.TempDir()
	target := filepath.Join(targetRoot, "outside.yaml")
	if err := os.WriteFile(target, []byte("outside package content"), 0o644); err != nil {
		t.Fatalf("write replacement target: %v", err)
	}

	packageRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatalf("open package root: %v", err)
	}
	t.Cleanup(func() {
		if err := packageRoot.Close(); err != nil {
			t.Errorf("close package root: %v", err)
		}
	})

	replacingRoot := &manifestReplacingRoot{
		Root: packageRoot,
		beforeOpen: func() error {
			manifestPath := filepath.Join(root, Filename)
			if err := os.Remove(manifestPath); err != nil {
				return fmt.Errorf("remove manifest: %w", err)
			}
			if err := os.Symlink(target, manifestPath); err != nil {
				return fmt.Errorf("replace manifest with symlink: %w", err)
			}
			return nil
		},
	}

	contents, err := readManifestFromRoot(replacingRoot, root)
	if err == nil {
		t.Fatalf("readManifestFromRoot() = %q, nil; want symlink failure", contents)
	}
	var validationErrors *ValidationErrors
	if !errors.As(err, &validationErrors) || !validationErrors.Has(CodeInvalidArtifactType) {
		t.Fatalf("readManifestFromRoot() error = %v, want %q", err, CodeInvalidArtifactType)
	}
}

func TestArtifactPathValidationMatchesJSONSchema(t *testing.T) {
	t.Parallel()

	schema := compileManifestSchema(t)
	root := writeTestPackage(t, validManifest)
	base, err := Load(root)
	if err != nil {
		t.Fatalf("Load(valid manifest): %v", err)
	}

	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "package relative", path: "rules/project-guidance.md", want: true},
		{name: "drive relative", path: "C:rules/project-guidance.md", want: false},
		{name: "drive absolute", path: "C:/rules/project-guidance.md", want: false},
		{name: "lowercase drive", path: "c:/rules/project-guidance.md", want: false},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			value := base
			rule := value.Artifacts.Rules[0]
			rule.Path = test.path
			value.Artifacts.Rules = []RuleArtifact{rule}

			assertManifestValidity(t, schema, root, value, test.path, test.want)
		})
	}
}

func TestRuleActivationValidationMatchesJSONSchema(t *testing.T) {
	t.Parallel()

	schema := compileManifestSchema(t)
	root := writeTestPackage(t, validManifest)
	base, err := Load(root)
	if err != nil {
		t.Fatalf("Load(valid manifest): %v", err)
	}

	tests := []struct {
		name    string
		pattern string
		want    bool
	}{
		{name: "recursive POSIX glob", pattern: "rules/**/*.md", want: true},
		{name: "root POSIX glob", pattern: "*.md", want: true},
		{name: "leading backslash", pattern: `\rules/*.md`, want: false},
		{name: "middle backslash", pattern: `rules\*.md`, want: false},
		{name: "nested backslash", pattern: `rules/**\*.md`, want: false},
		{name: "parent traversal", pattern: "../rules/*.md", want: false},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			value := base
			rule := value.Artifacts.Rules[0]
			rule.Activation = RuleActivation{Mode: ActivationPaths, Paths: []string{test.pattern}}
			value.Artifacts.Rules = []RuleArtifact{rule}

			assertManifestValidity(t, schema, root, value, test.pattern, test.want)
		})
	}
}

func TestSourceRepositoryValidationMatchesJSONSchema(t *testing.T) {
	t.Parallel()

	schema := compileManifestSchema(t)
	root := writeTestPackage(t, validManifest)
	base, err := Load(root)
	if err != nil {
		t.Fatalf("Load(valid manifest): %v", err)
	}

	tests := []struct {
		name       string
		repository string
		want       bool
	}{
		{name: "canonical", repository: "https://github.com/example/test-plugin", want: true},
		{name: "wrong scheme", repository: "http://github.com/example/test-plugin", want: false},
		{name: "wrong host", repository: "https://example.com/example/test-plugin", want: false},
		{name: "trailing slash", repository: "https://github.com/example/test-plugin/", want: false},
		{name: "extra path segment", repository: "https://github.com/example/test-plugin/extra", want: false},
		{name: "missing repository segment", repository: "https://github.com/example", want: false},
		{name: "uppercase owner", repository: "https://github.com/Example/test-plugin", want: false},
		{name: "uppercase repository", repository: "https://github.com/example/Test-Plugin", want: false},
		{name: "query", repository: "https://github.com/example/test-plugin?ref=main", want: false},
		{name: "fragment", repository: "https://github.com/example/test-plugin#readme", want: false},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			value := base
			value.Source.Repository = test.repository

			assertManifestValidity(t, schema, root, value, test.repository, test.want)
		})
	}
}

// TestDeclaredIdentityParity holds `manifest.Load` and the shipped JSON
// Schema to the same answer for `source.tesslIdentity`, over the document
// bytes a producer actually writes.
//
// The previous version of this test assigned an empty string to a Go struct
// and marshalled it, which `omitempty` erased — so it tested omission twice
// and never saw that a written-out `tesslIdentity: ""` or `: null` was
// accepted by the loader and rejected by the schema. These cases carry their
// presence all the way through both surfaces because neither input is ever
// round-tripped through a struct.
//
// The alias and merge cases are the same divergence read the other way: the
// walk that reads presence has to resolve what the decoder resolves, or the
// loader rejects a valid `*alias` identity the schema accepts and accepts a
// `<<`-merged null one the schema rejects.
//
// A key is resolved the same way. `*identityKey: null`, with `identityKey`
// anchored on the scalar `tesslIdentity`, is the field the strict decoder
// reads it as, so a walk comparing the raw anchor name called the field absent
// and accepted a written-out null — and let a merged value win a precedence
// contest the explicit key wins.
func TestDeclaredIdentityParity(t *testing.T) {
	t.Parallel()

	schema := compileManifestSchema(t)
	tests := []struct {
		name     string
		anchored string
		preamble string
		declared string
		want     bool
	}{
		{name: "omitted", declared: "", want: true},
		{name: "matching the package name", declared: "  tesslIdentity: example/test-plugin\n", want: true},
		{name: "a different workspace and package", declared: "  tesslIdentity: legacy-workspace/advocate-plugin\n", want: true},
		{name: "quoted valid identity", declared: "  tesslIdentity: \"legacy-workspace/advocate-plugin\"\n", want: true},
		{name: "explicit empty string", declared: "  tesslIdentity: \"\"\n", want: false},
		{name: "explicit null", declared: "  tesslIdentity: null\n", want: false},
		{name: "empty value with no scalar", declared: "  tesslIdentity:\n", want: false},
		{name: "uppercase workspace", declared: "  tesslIdentity: Legacy/advocate-plugin\n", want: false},
		{name: "no package segment", declared: "  tesslIdentity: legacy-workspace\n", want: false},
		{name: "extra segment", declared: "  tesslIdentity: legacy/workspace/plugin\n", want: false},
		{name: "leading separator", declared: "  tesslIdentity: /legacy/plugin\n", want: false},
		{name: "quoted whitespace", declared: "  tesslIdentity: \"legacy workspace/plugin\"\n", want: false},
		{name: "a sequence instead of a scalar", declared: "  tesslIdentity:\n    - legacy/plugin\n", want: false},
		{name: "unknown sibling key", declared: "  tesslWorkspace: legacy\n", want: false},
		{name: "aliased valid identity", anchored: "name: &identity example/test-plugin\n", declared: "  tesslIdentity: *identity\n", want: true},
		{name: "merged valid identity", declared: "  <<: {tesslIdentity: legacy-workspace/advocate-plugin}\n", want: true},
		{name: "merged null identity", declared: "  <<: {tesslIdentity: null}\n", want: false},
		{name: "merged empty string identity", declared: "  <<: {tesslIdentity: \"\"}\n", want: false},
		{name: "merged invalid identity", declared: "  <<: {tesslIdentity: Bad/Identity}\n", want: false},
		{name: "merged unknown key", declared: "  <<: {tesslWorkspace: legacy}\n", want: false},
		{name: "written key overrides a merged null", declared: "  <<: {tesslIdentity: null}\n  tesslIdentity: legacy-workspace/advocate-plugin\n", want: true},
		{name: "written null overrides a merged identity", declared: "  <<: {tesslIdentity: legacy-workspace/advocate-plugin}\n  tesslIdentity: null\n", want: false},
		{name: "earliest merged mapping wins", declared: "  <<: [{tesslIdentity: legacy-workspace/advocate-plugin}, {tesslIdentity: null}]\n", want: true},
		{name: "earliest merged null wins", declared: "  <<: [{tesslIdentity: null}, {tesslIdentity: legacy-workspace/advocate-plugin}]\n", want: false},
		{name: "a quoted merge key is an unknown field", declared: "  \"<<\": {tesslIdentity: legacy-workspace/advocate-plugin}\n", want: false},
		{name: "aliased key with a valid identity", preamble: identityKeyAnchor, declared: "  *identityKey: legacy-workspace/advocate-plugin\n", want: true},
		{name: "aliased key with an explicit null", preamble: identityKeyAnchor, declared: "  *identityKey: null\n", want: false},
		{name: "aliased key with an explicit empty string", preamble: identityKeyAnchor, declared: "  *identityKey: \"\"\n", want: false},
		{name: "aliased key with an invalid identity", preamble: identityKeyAnchor, declared: "  *identityKey: Bad/Identity\n", want: false},
		{name: "aliased key overrides a merged identity", preamble: identityKeyAnchor, declared: "  <<: {tesslIdentity: legacy-workspace/advocate-plugin}\n  *identityKey: null\n", want: false},
		{name: "written key overrides an aliased merged null", preamble: identityKeyAnchor, declared: "  <<: {*identityKey: null}\n  tesslIdentity: legacy-workspace/advocate-plugin\n", want: true},
		{name: "earliest merged aliased null wins", preamble: identityKeyAnchor, declared: "  <<: [{*identityKey: null}, {tesslIdentity: legacy-workspace/advocate-plugin}]\n", want: false},
		{name: "aliased key naming an unknown field", preamble: "description: &unknownKey tesslWorkspace\n", declared: "  *unknownKey: legacy\n", want: false},
		{name: "encoded key with a valid identity", declared: "  " + encodedIdentityKey + ": legacy-workspace/advocate-plugin\n", want: true},
		{name: "encoded key with an explicit null", declared: "  " + encodedIdentityKey + ": null\n", want: false},
		{name: "encoded key with an explicit empty string", declared: "  " + encodedIdentityKey + ": \"\"\n", want: false},
		{name: "encoded key with an invalid identity", declared: "  " + encodedIdentityKey + ": Bad/Identity\n", want: false},
		{name: "encoded key overrides a merged identity", declared: "  <<: {tesslIdentity: legacy-workspace/advocate-plugin}\n  " + encodedIdentityKey + ": null\n", want: false},
		{name: "encoded valid identity value", declared: "  tesslIdentity: !!binary bGVnYWN5LXdvcmtzcGFjZS9hZHZvY2F0ZS1wbHVnaW4=\n", want: true},
		{name: "encoded invalid identity value", declared: "  tesslIdentity: !!binary QmFkL0lkZW50aXR5\n", want: false},
		{name: "aliased encoded key with a valid identity", preamble: encodedIdentityKeyAnchor, declared: "  *identityKey: legacy-workspace/advocate-plugin\n", want: true},
		{name: "aliased encoded key with an explicit null", preamble: encodedIdentityKeyAnchor, declared: "  *identityKey: null\n", want: false},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			document := validManifest
			if test.anchored != "" {
				document = strings.Replace(document, "name: example/test-plugin\n", test.anchored, 1)
			}
			if test.preamble != "" {
				document = strings.Replace(document, "source:\n", test.preamble+"source:\n", 1)
			}
			document = strings.Replace(document,
				"  repository: https://github.com/example/test-plugin\n",
				"  repository: https://github.com/example/test-plugin\n"+test.declared, 1)
			assertDocumentValidity(t, schema, document, test.name, test.want)
		})
	}
}

// identityKeyAnchor anchors the scalar `tesslIdentity` on a field the manifest
// already declares, so `*identityKey` writes that field's name as a key.
const identityKeyAnchor = "description: &identityKey tesslIdentity\n"

// encodedIdentityKey and encodedSourceKey are `tesslIdentity` and `source`
// written as the base64 the YAML `!!binary` type defines. The pinned decoder
// decodes a tagged scalar before it becomes a Go string, mapping keys
// included, so each of these names the field its plain spelling names — which
// is why the presence walk has to read the decoded key rather than the
// written one.
const (
	encodedIdentityKey = "!!binary dGVzc2xJZGVudGl0eQ=="
	encodedSourceKey   = "!!binary c291cmNl"
)

// encodedIdentityKeyAnchor anchors the encoded spelling, so `*identityKey`
// reaches the field through an alias and a tag at once.
const encodedIdentityKeyAnchor = "description: &identityKey " + encodedIdentityKey + "\n"

// TestDeclaredIdentityParityThroughAnAliasedSourceKey covers the other lookup
// the walk performs. `source` reached through an aliased key is the field the
// strict decoder reads it as, so an identity written under it has to reach
// both surfaces the same way one written under a plain `source:` does.
func TestDeclaredIdentityParityThroughAnAliasedSourceKey(t *testing.T) {
	t.Parallel()

	schema := compileManifestSchema(t)
	for _, test := range []struct {
		name     string
		declared string
		want     bool
	}{
		{name: "aliased source key with a valid identity", declared: "  tesslIdentity: legacy-workspace/advocate-plugin\n", want: true},
		{name: "aliased source key with an explicit null", declared: "  tesslIdentity: null\n", want: false},
		{name: "aliased source key with no identity", declared: "", want: true},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			document := strings.Replace(validManifest, "source:\n",
				"description: &sourceKey source\n*sourceKey:\n", 1)
			document = strings.Replace(document,
				"  repository: https://github.com/example/test-plugin\n",
				"  repository: https://github.com/example/test-plugin\n"+test.declared, 1)
			assertDocumentValidity(t, schema, document, test.name, test.want)
		})
	}
}

// TestDeclaredIdentityParityThroughAnEncodedSourceKey covers the `source`
// lookup written as a tagged scalar. The strict decoder reads the decoded key
// as the field, so an identity written under it reaches both surfaces the way
// one written under a plain `source:` does — and a walk comparing the encoded
// spelling missed the mapping altogether, which accepted a written-out null
// underneath it.
func TestDeclaredIdentityParityThroughAnEncodedSourceKey(t *testing.T) {
	t.Parallel()

	schema := compileManifestSchema(t)
	for _, test := range []struct {
		name     string
		declared string
		want     bool
	}{
		{name: "encoded source key with a valid identity", declared: "  tesslIdentity: legacy-workspace/advocate-plugin\n", want: true},
		{name: "encoded source key with an explicit null", declared: "  tesslIdentity: null\n", want: false},
		{name: "encoded source key with no identity", declared: "", want: true},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			document := strings.Replace(validManifest, "source:\n", encodedSourceKey+":\n", 1)
			document = strings.Replace(document,
				"  repository: https://github.com/example/test-plugin\n",
				"  repository: https://github.com/example/test-plugin\n"+test.declared, 1)
			assertDocumentValidity(t, schema, document, test.name, test.want)
		})
	}
}

// TestStrictDecodeRejectsBeforeTheIdentityWalk pins the ordering the identity
// walk relies on. The walk resolves aliases and merge keys, so a document
// whose anchors cycle would spin in it; the strict decode runs first and
// refuses such a document, and refuses a duplicate key before any of that
// walk runs. An aliased spelling of an already-written key is a duplicate the
// typed decode reports rather than the mapping-key check, which is still a
// refusal ahead of the walk. The cycle cases require a located constructor
// error because v4 no longer names the anchor in its diagnostic.
func TestStrictDecodeRejectsBeforeTheIdentityWalk(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name      string
		document  string
		message   string
		cycleLine int
	}{
		{
			name: "duplicate identity key",
			document: strings.Replace(validManifest,
				"  repository: https://github.com/example/test-plugin\n",
				"  repository: https://github.com/example/test-plugin\n"+
					"  tesslIdentity: legacy-workspace/advocate-plugin\n"+
					"  tesslIdentity: other-workspace/other-plugin\n", 1),
			message: `mapping key "tesslIdentity" already defined`,
		},
		{
			name: "aliased key duplicating a written one",
			document: strings.Replace(strings.Replace(validManifest, "source:\n", identityKeyAnchor+"source:\n", 1),
				"  repository: https://github.com/example/test-plugin\n",
				"  repository: https://github.com/example/test-plugin\n"+
					"  tesslIdentity: legacy-workspace/advocate-plugin\n"+
					"  *identityKey: other-workspace/other-plugin\n", 1),
			message: "field tesslIdentity already set in type manifest.Source",
		},
		{
			name: "a merge key that merges itself",
			document: strings.Replace(validManifest,
				"  repository: https://github.com/example/test-plugin\n",
				"  repository: https://github.com/example/test-plugin\n  <<: &loop {<<: *loop}\n", 1),
			cycleLine: 6,
		},
		{
			name:      "a source mapping that merges itself",
			document:  strings.Replace(validManifest, "source:\n", "source: &loop\n  <<: *loop\n", 1),
			cycleLine: 5,
		},
		{
			name: "an alias with no anchor",
			document: strings.Replace(validManifest,
				"  repository: https://github.com/example/test-plugin\n",
				"  repository: https://github.com/example/test-plugin\n  tesslIdentity: *missing\n", 1),
			message: "unknown anchor 'missing' referenced",
		},
	} {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := Load(writeTestPackage(t, test.document))
			if err == nil {
				t.Fatalf("Load accepted %q", test.name)
			}
			if test.cycleLine != 0 {
				var refusal *yaml.LoadError
				if !errors.As(err, &refusal) || refusal.Stage != yaml.ConstructorStage || refusal.Mark.Line != test.cycleLine || refusal.Mark.Column < 1 {
					t.Fatalf("Load(%q) = %v, want a constructor refusal located on line %d", test.name, err, test.cycleLine)
				}
				return
			}
			if !strings.Contains(err.Error(), test.message) {
				t.Fatalf("Load(%q) = %v, want the decoder diagnostic %q", test.name, err, test.message)
			}
		})
	}
}

func TestTrailingDocumentsRejectBeforeTheIdentityWalk(t *testing.T) {
	t.Parallel()
	invalidIdentity := strings.Replace(validManifest, "source:\n", "source:\n  tesslIdentity: null\n", 1)

	_, err := decodeManifest([]byte(invalidIdentity+"---\n{}\n"), "/fixture")
	if err == nil || err.Error() != "decode /fixture/agent-plugin.yaml: multiple YAML documents are not supported" {
		t.Fatalf("second document error = %v, want multiple-document refusal", err)
	}

	_, err = decodeManifest([]byte(invalidIdentity+"---\n[\n"), "/fixture")
	var refusal *yaml.LoadError
	if !errors.As(err, &refusal) || refusal.Stage != yaml.ParserStage || !strings.HasPrefix(err.Error(), "decode trailing content in /fixture/agent-plugin.yaml: ") {
		t.Fatalf("malformed second document error = %v, want trailing parser refusal", err)
	}
}

// TestMigratedIdentityDocumentStaysAccepted holds the exact source block a
// producer conversion writes to both surfaces, so tightening the contract
// cannot reject real migration output.
func TestMigratedIdentityDocumentStaysAccepted(t *testing.T) {
	t.Parallel()

	document := strings.Replace(validManifest,
		"source:\n  repository: https://github.com/example/test-plugin\n",
		"source:\n  repository: https://github.com/example/test-plugin\n  tesslIdentity: legacy-workspace/advocate-plugin\n", 1)
	assertDocumentValidity(t, compileManifestSchema(t), document, "migrated output", true)
}

// assertDocumentValidity requires manifest.Load and the compiled schema to
// agree on one authored document, without serializing it through a Go struct
// first — that normalization is what hid the empty-identity divergence.
func assertDocumentValidity(t *testing.T, schema *jsonschema.Schema, document, subject string, want bool) Manifest {
	t.Helper()

	root := writeTestPackage(t, document)
	value, loadErr := Load(root)
	schemaValid := validateAuthoredManifestSchema(t, schema, []byte(document)) == nil

	if loaderValid := loadErr == nil; loaderValid != want {
		t.Errorf("Load() accepted %q = %t, want %t (error: %v)", subject, loaderValid, want, loadErr)
	}
	if schemaValid != want {
		t.Errorf("JSON Schema accepted %q = %t, want %t", subject, schemaValid, want)
	}
	return value
}

func validateAuthoredManifestSchema(t *testing.T, schema *jsonschema.Schema, document []byte) error {
	t.Helper()
	var instance any
	if err := yaml.Unmarshal(document, &instance); err != nil {
		t.Fatalf("decode authored YAML: %v", err)
	}
	encoded, err := json.Marshal(instance)
	if err != nil {
		t.Fatalf("encode authored YAML as JSON: %v", err)
	}
	if err := json.Unmarshal(encoded, &instance); err != nil {
		t.Fatalf("decode authored YAML projection as a JSON instance: %v", err)
	}
	return schema.Validate(instance)
}

// TestSchemaStillRejectsUnknownSourceKeys keeps the schema addition from
// widening into a relaxation: source stays closed to everything but the two
// fields it declares.
func TestSchemaStillRejectsUnknownSourceKeys(t *testing.T) {
	t.Parallel()

	schema := compileManifestSchema(t)
	var instance any
	document := `{"schemaVersion":1,"name":"example/test-plugin","version":"1.0.0",` +
		`"source":{"repository":"https://github.com/example/test-plugin","tesslWorkspace":"legacy"},` +
		`"artifacts":{"rules":[{"id":"guidance","path":"rules/guidance.md","activation":{"mode":"always"}}]}}`
	if err := json.Unmarshal([]byte(document), &instance); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(instance); err == nil {
		t.Fatal("the schema accepted an unknown source key")
	}
}

func TestInvalidPackageNameSuppressesRepositoryMismatch(t *testing.T) {
	t.Parallel()

	root := writeTestPackage(t, strings.Replace(validManifest, "name: example/test-plugin", "name: Example/Test-Plugin", 1))
	_, err := Load(root)
	if err == nil {
		t.Fatal("Load() error = nil, want invalid package name")
	}
	var validationErrors *ValidationErrors
	if !errors.As(err, &validationErrors) {
		t.Fatalf("Load() error = %T %v, want *ValidationErrors", err, err)
	}
	if len(validationErrors.Issues) != 1 || validationErrors.Issues[0].Code != CodeInvalidPackageName {
		t.Fatalf("Load() errors = %v, want one %q failure", validationErrors.Issues, CodeInvalidPackageName)
	}
}

func TestInvalidPackageNameDoesNotSuppressInvalidSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		repository string
	}{
		{name: "wrong scheme and host", repository: "http://example.com/test-plugin"},
		{name: "trailing slash", repository: "https://github.com/example/test-plugin/"},
		{name: "extra path segment", repository: "https://github.com/example/test-plugin/extra"},
		{name: "missing repository segment", repository: "https://github.com/example"},
		{name: "uppercase owner", repository: "https://github.com/Example/test-plugin"},
		{name: "uppercase repository", repository: "https://github.com/example/Test-Plugin"},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			manifestYAML := strings.Replace(validManifest, "name: example/test-plugin", "name: Example/Test-Plugin", 1)
			manifestYAML = strings.Replace(manifestYAML, "https://github.com/example/test-plugin", test.repository, 1)
			root := writeTestPackage(t, manifestYAML)
			_, err := Load(root)
			if err == nil {
				t.Fatal("Load() error = nil, want invalid package name and source")
			}
			var validationErrors *ValidationErrors
			if !errors.As(err, &validationErrors) {
				t.Fatalf("Load() error = %T %v, want *ValidationErrors", err, err)
			}
			if len(validationErrors.Issues) != 2 || !validationErrors.Has(CodeInvalidPackageName) || !validationErrors.Has(CodeInvalidSource) {
				t.Fatalf("Load() errors = %v, want %q and %q failures", validationErrors.Issues, CodeInvalidPackageName, CodeInvalidSource)
			}
		})
	}
}

func TestSemanticVersions(t *testing.T) {
	t.Parallel()

	for _, version := range []string{"0.0.0", "1.2.3", "1.2.3-rc.1", "1.2.3+build.7", "1.2.3-rc.1+build.7", "123456789012345678901234567890.2.3"} {
		if !isSemver(version) {
			t.Errorf("isSemver(%q) = false, want true", version)
		}
	}
	for _, version := range []string{"", "1", "1.2", "01.2.3", "1.2.3-01", "1.2.3+", "1.2.3+bad!"} {
		if isSemver(version) {
			t.Errorf("isSemver(%q) = true, want false", version)
		}
	}
}

const validManifest = `schemaVersion: 1
name: example/test-plugin
version: 1.0.0
source:
  repository: https://github.com/example/test-plugin
artifacts:
  rules:
    - id: project-guidance
      path: rules/project-guidance.md
      activation:
        mode: always
`

func writeTestPackage(t *testing.T, manifestYAML string) string {
	t.Helper()

	root := t.TempDir()
	writeTestFile(t, root, Filename, manifestYAML)
	writeTestFile(t, root, "rules/project-guidance.md", "# Project Guidance\n")
	writeTestFile(t, root, "scripts/tool.sh", "#!/usr/bin/env bash\n")
	writeTestFile(t, root, "hooks/check.sh", "#!/usr/bin/env bash\n")
	writeTestFile(t, root, "2", "#!/usr/bin/env bash\n")
	writeTestFile(t, root, "7", "#!/usr/bin/env bash\n")
	writeTestFile(t, root, "8/SKILL.md", "# Review\n")
	return root
}

func writeTestFile(t *testing.T, root, relative, content string) {
	t.Helper()

	filename := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatalf("create parent directory for %s: %v", relative, err)
	}
	if err := os.WriteFile(filename, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", relative, err)
	}
}

func repositoryRoot(t *testing.T) string {
	t.Helper()

	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) did not return a filename")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(filename), "..", ".."))
}

func compileManifestSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()

	schemaPath := filepath.Join(repositoryRoot(t), "schemas", "agent-plugin.schema.json")
	compiler := jsonschema.NewCompiler()
	schema, err := compiler.Compile(schemaPath)
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}
	return schema
}

func validateManifestSchema(t *testing.T, schema *jsonschema.Schema, value Manifest) error {
	t.Helper()

	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	var instance any
	if err := json.Unmarshal(encoded, &instance); err != nil {
		t.Fatalf("decode JSON instance: %v", err)
	}
	return schema.Validate(instance)
}

func assertManifestValidity(t *testing.T, schema *jsonschema.Schema, root string, value Manifest, subject string, want bool) {
	t.Helper()

	goValid := Validate(root, value) == nil
	schemaValid := validateManifestSchema(t, schema, value) == nil
	if goValid != want {
		t.Errorf("Validate() accepted %q = %t, want %t", subject, goValid, want)
	}
	if schemaValid != want {
		t.Errorf("JSON Schema accepted %q = %t, want %t", subject, schemaValid, want)
	}
}

type manifestReplacingRoot struct {
	*os.Root
	beforeOpen func() error
}

func (r *manifestReplacingRoot) Open(name string) (*os.File, error) {
	if err := r.beforeOpen(); err != nil {
		return nil, err
	}
	return r.Root.Open(name)
}

func TestCorrection14OpenedFilesystemKeepsFullValidation(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "skills/check/SKILL.md", "# Check\n")
	value := Manifest{SchemaVersion: 1, Name: "origin/demo", Version: "1.2.3", Source: Source{Repository: "https://github.com/origin/demo"}, Artifacts: Artifacts{Skills: []SkillArtifact{{ID: "check", Path: "skills/check"}}}}
	opened, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := opened.Close(); err != nil {
			t.Error(err)
		}
	}()
	held := filepath.Join(t.TempDir(), "held")
	if err := os.Rename(root, held); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, root, "other.txt", "replacement\n")
	files, err := PlannedPackageFilesFS(opened.FS(), value)
	if err != nil || !reflect.DeepEqual(files, []string{Filename, "skills/check/SKILL.md"}) {
		t.Fatalf("inventory %v %v", files, err)
	}
	for _, tc := range []struct {
		name string
		edit func(*Manifest)
	}{
		{"identity", func(v *Manifest) { v.Name = "Bad/Identity" }},
		{"version", func(v *Manifest) { v.Version = "not-semver" }},
		{"repository", func(v *Manifest) { v.Source.Repository = "https://github.com/different/repository" }},
		{"artifact", func(v *Manifest) { v.Artifacts.Skills = []SkillArtifact{{ID: "check", Path: "absent"}} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := value
			tc.edit(&invalid)
			if _, err := PlannedPackageFilesFS(opened.FS(), invalid); err == nil {
				t.Fatal("full validation bypassed")
			}
		})
	}
	if err := ValidateFS(opened.FS(), value); err == nil {
		t.Fatal("missing required manifest accepted")
	}
	if err := opened.Symlink("SKILL.md", "skills/check/link"); err != nil {
		t.Fatal(err)
	}
	if _, err := PlannedPackageFilesFS(opened.FS(), value); err == nil {
		t.Fatal("symlink inventory accepted")
	}
}
