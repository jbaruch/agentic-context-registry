package migrateapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

func TestDistributionRefusalJSONAcrossCommands(t *testing.T) {
	for _, kind := range []string{"unsafe-selected", "symlink", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			writeJSON(t, root, ".tessl-plugin/plugin.json", map[string]any{"name": "upstream/orbit", "version": "2.3.4", "description": "Orbit", "repository": "https://github.com/upstream/orbit", "skills": []string{"skills/check"}})
			writeFile(t, root, "skills/check/SKILL.md", []byte("# Check\n"), 0o644)
			writeFile(t, root, "agent-plugin.yaml", []byte("schemaVersion: 1\nname: upstream/orbit\nversion: 2.3.4\nsource:\n  repository: https://github.com/upstream/orbit\nartifacts:\n  skills:\n    - id: check\n      path: skills/check\n"), 0o644)
			code, field := "invalid_artifact_type", "LICENSE"
			switch kind {
			case "unsafe-selected":
				code, field = "invalid_path", "skills/check/LICENSE\\MIT"
				writeFile(t, root, field, []byte("notice"), 0o644)
			case "symlink":
				if err := os.Symlink("missing", filepath.Join(root, field)); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if out, err := exec.Command("mkfifo", filepath.Join(root, field)).CombinedOutput(); err != nil {
					t.Fatalf("mkfifo: %v: %s", err, out)
				}
			}
			for _, args := range [][]string{
				{"validate", root, "--json"}, {"publish", root, "--dry-run", "--json"},
				{"migrate", "tessl-plugin", root, "--dry-run", "--json"},
				{"migrate", "tessl-plugin", root, "--acr-only", "--repository", "https://github.com/destination/nebula", "--dry-run", "--json"},
			} {
				stdout, stderr, exit := runCLI(t, NewApplication(nil, "test"), args...)
				var envelope struct {
					Error struct{ Code, Field string } `json:"error"`
				}
				if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
					t.Fatalf("%v: invalid JSON %q: %v", args, stderr, err)
				}
				wantCode := code
				// Clean conversion's source snapshot refuses before distribution validation.
				if kind == "unsafe-selected" && strings.Contains(strings.Join(args, " "), "--acr-only") {
					wantCode = "unsafe_path"
					if !strings.Contains(stderr, "use a confined relative path") {
						t.Fatalf("clean conversion lost confined-path guidance: %s", stderr)
					}
				}
				if exit != cli.ExitOperational || envelope.Error.Code != wantCode || envelope.Error.Field != field {
					t.Fatalf("%v: exit=%d stdout=%s stderr=%s", args, exit, stdout, stderr)
				}
			}
			if _, err := os.Stat(filepath.Join(root, ".acr-producer-migration.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refusal wrote receipt: %v", err)
			}
		})
	}
}

func TestMigratePreservesAllManifestDistributionDiagnostics(t *testing.T) {
	for _, code := range []manifest.ErrorCode{manifest.CodeInvalidPath, manifest.CodePathNotFound, manifest.CodeInvalidArtifactType} {
		original := &manifest.ValidationErrors{Issues: []manifest.ValidationError{{Code: code, Field: "LICENSE", Message: "restore or replace the notice"}}}
		converted := migrateError(fmt.Errorf("inventory: %w", original))
		var failure *cli.Error
		if !errors.As(converted, &failure) || failure.Code != string(code) || failure.Field != "LICENSE" || failure.Message != original.Error() {
			t.Fatalf("mapping: %#v", converted)
		}
	}
}

func TestMissingImplicitNoticeJSONValidateAndPublish(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "agent-plugin.yaml", []byte("schemaVersion: 1\nname: upstream/orbit\nversion: 2.3.4\nsource:\n  repository: https://github.com/upstream/orbit\nartifacts:\n  skills:\n    - id: check\n      path: skills/check\n"), 0o644)
	writeFile(t, root, "skills/check/SKILL.md", []byte("# Check\n"), 0o644)
	writeFile(t, root, "LICENSE", []byte("notice\n"), 0o644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "LICENSE"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %v: %s", err, out)
		}
	}
	if err := os.Remove(filepath.Join(root, "LICENSE")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"validate", root, "--json"}, {"publish", root, "--dry-run", "--json"}} {
		_, stderr, exit := runCLI(t, NewApplication(nil, "test"), args...)
		var envelope struct {
			Error struct{ Code, Field string } `json:"error"`
		}
		if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
			t.Fatal(err)
		}
		if exit != cli.ExitOperational || envelope.Error.Code != "path_not_found" || envelope.Error.Field != "LICENSE" {
			t.Fatalf("%v: exit=%d stderr=%s", args, exit, stderr)
		}
	}
}

func TestMigrateTesslDryRunWritesNothing(t *testing.T) {
	t.Parallel()

	root := seedDualManifestConsumer(t)
	chmodTree(t, root, 0o555, 0o555)
	t.Cleanup(func() { chmodTree(t, root, 0o755, 0o644) })
	before := hashTree(t, root)

	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl", "--dry-run", "--project", root)
	if exitCode != cli.ExitSuccess {
		t.Fatalf("dry-run exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if stderr != "" {
		t.Fatalf("dry-run stderr = %q", stderr)
	}
	if !strings.Contains(stdout, "Tessl inventory") {
		t.Fatalf("dry-run stdout = %q", stdout)
	}
	after := hashTree(t, root)
	if !mapsEqual(before, after) {
		t.Fatalf("dry-run mutated the project tree\nbefore=%v\nafter=%v", before, after)
	}
}

func TestApplyWithoutDryRunDoesNotWrite(t *testing.T) {
	t.Parallel()

	root := seedDualManifestConsumer(t)
	before := hashTree(t, root)
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl", "--project", root, "--json")
	if exitCode != cli.ExitOperational {
		t.Fatalf("apply exit = %d, want %d; stdout = %q stderr = %q", exitCode, cli.ExitOperational, stdout, stderr)
	}
	if stdout != "" {
		t.Fatalf("apply stdout = %q, want empty", stdout)
	}
	if !strings.Contains(stderr, `"code":"not_implemented"`) {
		t.Fatalf("apply stderr = %q", stderr)
	}
	after := hashTree(t, root)
	if !mapsEqual(before, after) {
		t.Fatalf("apply without --dry-run mutated the project\nbefore=%v\nafter=%v", before, after)
	}
}

// TestApplyWithoutDryRunDiagnosticNamesIssue2Once pins the recovery sentence the
// nil-client apply returns: exactly one recovery action (rerun with --dry-run),
// issue #2 named once, and no generic retry-then-report guidance for a command
// that cannot succeed.
func TestApplyWithoutDryRunDiagnosticNamesIssue2Once(t *testing.T) {
	t.Parallel()

	root := seedDualManifestConsumer(t)
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl", "--project", root, "--json")
	if exitCode != cli.ExitOperational {
		t.Fatalf("exit = %d, want %d; stdout = %q stderr = %q", exitCode, cli.ExitOperational, stdout, stderr)
	}
	if stdout != "" {
		t.Fatalf("apply stdout = %q, want empty", stdout)
	}
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatalf("stderr is not valid JSON: %v: %q", err, stderr)
	}
	if envelope.Error.Code != "not_implemented" {
		t.Fatalf("code = %q, want not_implemented", envelope.Error.Code)
	}
	msg := envelope.Error.Message
	if strings.Count(msg, "issues/2") != 1 {
		t.Fatalf("message names issues/2 %d time(s), want exactly 1: %q", strings.Count(msg, "issues/2"), msg)
	}
	if strings.Contains(msg, "retry the command") {
		t.Fatalf("message advises retrying a command that cannot succeed: %q", msg)
	}
	if strings.Count(msg, "issues") != 1 {
		t.Fatalf("message contains %d issue URL(s), want exactly 1: %q", strings.Count(msg, "issues"), msg)
	}
}

func TestMigrateTesslInventoryErrorSurfaces(t *testing.T) {
	t.Parallel()

	root := seedDualManifestConsumer(t)
	writeFile(t, root, ".claude/settings.json", []byte("{not json"), 0o644)

	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl", "--dry-run", "--json", "--project", root)
	if exitCode != cli.ExitOperational {
		t.Fatalf("exit = %d, want %d; stdout = %q stderr = %q", exitCode, cli.ExitOperational, stdout, stderr)
	}
	if stdout != "" {
		t.Fatalf("failing inventory must not print a partial report, stdout = %q", stdout)
	}
	if !strings.Contains(stderr, `"ok":false`) || !strings.Contains(stderr, `"code":"migrate_failed"`) {
		t.Fatalf("stderr = %q, want migrate_failed on stderr", stderr)
	}
	if !strings.Contains(stderr, ".claude/settings.json") {
		t.Fatalf("stderr = %q, want the failing snapshot path", stderr)
	}
	if count := strings.Count(stderr, "retry the command, then report the failure"); count != 1 {
		t.Fatalf("recovery guidance count = %d, want 1; stderr = %q", count, stderr)
	}
}

func TestMigrateCLIErrorPreservesConverterField(t *testing.T) {
	converted := migrateCLIError(&tesslplugin.Error{Code: "unmapped_field", Message: "private needs a decision", Field: "private"})
	var commandErr *cli.Error
	if !errors.As(converted, &commandErr) || commandErr.Code != "unmapped_field" || commandErr.Field != "private" {
		t.Fatalf("migrateCLIError() = %#v, want converter code and field", converted)
	}
}

func TestMigrateCLIErrorMapsTesslOwnedTargetToConflict(t *testing.T) {
	t.Parallel()
	converted := migrateCLIError(&realize.TesslOwnedTargetError{Path: ".tessl/plugins/example/alpha/rules/always.md"})
	var cliErr *cli.Error
	if !errors.As(converted, &cliErr) || cliErr.ExitCode != cli.ExitConflict || cliErr.Code != "tessl_owned_target" {
		t.Fatalf("migrateCLIError() = %#v, want tessl_owned_target conflict", converted)
	}
}

func TestMigrateCLIErrorRequiresProducerGuidance(t *testing.T) {
	t.Parallel()
	for _, code := range []string{
		"unmapped_package", "source_not_published", "root_skill_requires_manual_migration",
		"source_not_a_package", "ambiguous_tessl_version",
		"mapping_conflict", "mapping_file_invalid", "tessl_manifest_absent",
		"finalization_blocked", "finalization_conflict", "effective_mismatch",
		"vendor_escape", "vendor_collision", "project_state_conflict", "path_not_found",
		"migrate_failed", "finalization_failed",
	} {
		t.Run(code, func(t *testing.T) {
			for _, actionable := range []bool{false, true} {
				original := &Error{Code: code, Message: "specific diagnostic", Remedy: "specific remedy", Actionable: actionable}
				if actionable {
					original.Message += "; " + original.Remedy
				}
				// A typed validation cause must not make a message actionable.
				original.Cause = &manifest.ValidationErrors{Issues: []manifest.ValidationError{{Code: manifest.ErrorCode(code)}}}
				app := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
					return cli.Result{}, migrateCLIError(fmt.Errorf("migration: %w", original))
				})
				message := original.Message
				wantExit := cli.ExitOperational
				if code == "finalization_blocked" || code == "finalization_conflict" || code == "effective_mismatch" || code == "vendor_collision" {
					wantExit = cli.ExitConflict
				}
				if !actionable {
					guidance := "retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists"
					if wantExit == cli.ExitConflict {
						guidance = "resolve the conflicting managed content, then retry the command"
					}
					message += "; " + guidance
				}
				for _, format := range []string{"text", "json"} {
					args := []string{"migrate", "tessl", "--dry-run"}
					want := "acr migrate: " + message + "\n"
					if format == "json" {
						args = append(args, "--json")
						want = fmt.Sprintf("{\"ok\":false,\"command\":\"migrate\",\"error\":{\"code\":%q,\"message\":%q,\"remedy\":%q}}\n", code, message, original.Remedy)
					}
					stdout, stderr, exit := runCLI(t, app, args...)
					if stdout != "" || exit != wantExit || stderr != want {
						t.Fatalf("%s: exit=%d stdout=%q stderr=%q, want exit=%d stderr=%q", format, exit, stdout, stderr, wantExit, want)
					}
				}
			}
		})
	}
	for _, code := range []manifest.ErrorCode{
		manifest.CodeRequired, manifest.CodeUnsupportedSchema, manifest.CodeInvalidPackageName,
		manifest.CodeInvalidVersion, manifest.CodeInvalidSource, manifest.CodeNoArtifacts,
		manifest.CodeInvalidArtifactID, manifest.CodeDuplicateArtifactID, manifest.CodeInvalidPath,
		manifest.CodePathNotFound, manifest.CodeInvalidArtifactType, manifest.CodeInvalidSkillTree,
		manifest.CodeInvalidRuleActivation, manifest.CodeUnsupportedHookEvent, manifest.CodeDuplicateActivationPath,
	} {
		t.Run("vendor/"+string(code), func(t *testing.T) {
			original := &manifest.ValidationErrors{Issues: []manifest.ValidationError{{Code: code, Field: "artifacts", Message: "repair declaration"}}}
			var converted *cli.Error
			if !errors.As(migrateCLIError(classifyVendorError(original)), &converted) || !converted.Actionable || converted.Code != string(code) {
				t.Fatalf("vendor validation lost recovery contract: %+v", converted)
			}
		})
	}
}

func TestMigrateTesslJSONEnvelope(t *testing.T) {
	t.Parallel()

	root := seedDualManifestConsumer(t)
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl", "--dry-run", "--json", "--project", root)
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("json exit = %d stderr = %q stdout = %q", exitCode, stderr, stdout)
	}
	if strings.Count(stdout, "\n") != 1 || !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("json stdout must be one envelope line, got %q", stdout)
	}
	var envelope struct {
		OK      bool            `json:"ok"`
		Command string          `json:"command"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatal(err)
	}
	if !envelope.OK || envelope.Command != "migrate" {
		t.Fatalf("envelope = %+v", envelope)
	}
	var result struct {
		SchemaVersion int  `json:"schemaVersion"`
		DryRun        bool `json:"dryRun"`
		Wrote         bool `json:"wrote"`
	}
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result.SchemaVersion != 2 || !result.DryRun || result.Wrote {
		t.Fatalf("result = %+v", result)
	}
}

func TestMigrateTesslPendingJournalWritesNothing(t *testing.T) {
	root := seedConsumer(t)
	seedApplicationJournal(t, root, 1, "pending")
	chmodTree(t, root, 0o555, 0o444)
	t.Cleanup(func() { chmodTree(t, root, 0o755, 0o644) })
	before := hashTree(t, root)
	github := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("a", 40), archive: migrationPackageArchive(t)}
	application := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}

	stdout, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--dry-run", "--json", "--project", root, "--map", "example/alpha=github:example/alpha@latest")
	if exitCode != cli.ExitOperational || stdout != "" || !strings.Contains(stderr, `"code":"pending_transaction"`) || !strings.Contains(stderr, "pending") || !strings.Contains(stderr, "schemaVersion 1") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("read-only migration changed tree\nbefore=%v\nafter=%v", before, after)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents", ".acr-transactions", ".lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only migration created transaction lock: %v", err)
	}
}

func TestMigrateTesslUnsupportedJournalVersionFailsClosed(t *testing.T) {
	for _, version := range []int{0, 999} {
		t.Run(fmt.Sprintf("schema-%d", version), func(t *testing.T) {
			root := seedConsumer(t)
			seedApplicationJournal(t, root, version, "old")
			before := hashTree(t, root)
			github := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("a", 40), archive: migrationPackageArchive(t)}
			application := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}

			stdout, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--dry-run", "--json", "--project", root, "--map", "example/alpha=github:example/alpha@latest")
			if exitCode != cli.ExitOperational || stdout != "" || !strings.Contains(stderr, `"code":"unsupported_journal_version"`) {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			if after := hashTree(t, root); !mapsEqual(before, after) {
				t.Fatalf("unsupported journal migration changed tree\nbefore=%v\nafter=%v", before, after)
			}
		})
	}
}

func seedApplicationJournal(t *testing.T, root string, version int, id string) {
	t.Helper()
	directory := filepath.Join(root, ".agents", ".acr-transactions", id)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf("{\"schemaVersion\":%d,\"id\":%q,\"entries\":[]}\n", version, id)
	if err := os.WriteFile(filepath.Join(directory, "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestJSONEnvelopeShape(t *testing.T) {
	t.Parallel()

	root := seedPlugin(t)
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl-plugin", root, "--json")
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("json exit = %d stderr = %q stdout = %q", exitCode, stderr, stdout)
	}
	if strings.Count(stdout, "\n") != 1 || !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("json stdout must be one envelope line, got %q", stdout)
	}
	var envelope struct {
		OK      bool            `json:"ok"`
		Command string          `json:"command"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatal(err)
	}
	if !envelope.OK || envelope.Command != "migrate" {
		t.Fatalf("envelope = %+v", envelope)
	}
	var result tesslpluginReport
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result.ReportVersion != 1 || !result.Wrote || result.Manifest != manifest.Filename {
		t.Fatalf("result = %+v", result)
	}
	if result.Ignored == nil || len(result.Ignored) != 0 {
		t.Fatalf("result.ignored = %#v, want []", result.Ignored)
	}
}

func TestMigrateTesslPluginDryRunWritesNothing(t *testing.T) {
	t.Parallel()

	root := seedPlugin(t)
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl-plugin", root, "--dry-run", "--json")
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("dry-run exit = %d stderr = %q stdout = %q", exitCode, stderr, stdout)
	}
	if _, err := os.Stat(filepath.Join(root, manifest.Filename)); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote %s: %v", manifest.Filename, err)
	}
	if !strings.Contains(stdout, `"wrote":false`) {
		t.Fatalf("stdout = %q", stdout)
	}
}

func TestMigrateTesslPluginInputDiagnostics(t *testing.T) {
	t.Parallel()

	const plugin = ".tessl-plugin/plugin.json"
	const malformed = `{"name":`
	for _, tc := range []struct {
		name, code, detail, guidance string
	}{
		{"missing-directory", "package_directory_not_found", "open package root", "pass the path to an existing Tessl package directory"},
		{"malformed-manifest", "invalid_plugin_manifest", "unexpected EOF", "correct the JSON in " + plugin},
		{"not-a-directory", "migrate_failed", "open package root", "retry the command, then report the failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "package")
			wantField, wantPath := "", root
			var fixturePath, fixture string
			wantEntries := 1 // The temporary parent itself.
			switch tc.name {
			case "missing-directory":
				wantField = root
			case "malformed-manifest":
				writeFile(t, root, plugin, []byte(malformed), 0o644)
				wantField, wantPath = plugin, plugin
				fixturePath, fixture = filepath.Join(root, plugin), malformed
				wantEntries = 4
			case "not-a-directory":
				fixturePath, fixture = root, "not a directory"
				writeFile(t, parent, "package", []byte(fixture), 0o644)
				wantEntries = 2
			}
			for _, jsonOutput := range []bool{false, true} {
				args := []string{"migrate", "tessl-plugin", root}
				if jsonOutput {
					args = append(args, "--json")
				}
				stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), args...)
				if exitCode != cli.ExitOperational || stdout != "" {
					t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, exitCode, stdout, stderr)
				}
				message := stderr
				if jsonOutput {
					var envelope struct {
						OK      *bool
						Command string
						Result  json.RawMessage
						Error   struct{ Code, Field, Message string }
					}
					if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
						t.Fatalf("invalid JSON %q: %v", stderr, err)
					}
					if envelope.OK == nil || *envelope.OK || envelope.Command != "migrate" || envelope.Result != nil || envelope.Error.Code != tc.code || envelope.Error.Field != wantField {
						t.Fatalf("unexpected refusal: %s", stderr)
					}
					message = envelope.Error.Message
				}
				if !strings.Contains(message, wantPath) || !strings.Contains(message, tc.detail) || !strings.Contains(message, tc.guidance) {
					t.Fatalf("incomplete diagnostic: %q", message)
				}
				if tc.code != "migrate_failed" && strings.Contains(message, "report the failure") {
					t.Fatalf("unexpected generic guidance: %q", message)
				}
			}
			entries := 0
			if err := filepath.WalkDir(parent, func(_ string, _ fs.DirEntry, err error) error {
				entries++
				return err
			}); err != nil || entries != wantEntries {
				t.Fatalf("fixture tree changed: %d entries, want %d, walk error %v", entries, wantEntries, err)
			}
			if fixturePath != "" {
				if data, err := os.ReadFile(fixturePath); err != nil || string(data) != fixture {
					t.Fatalf("input changed: %q, read error %v", data, err)
				}
			}
		})
	}
}

func TestMigrateUnmappedFieldSurvivesJSON(t *testing.T) {
	t.Parallel()

	root := seedPlugin(t)
	plugin := filepath.Join(root, ".tessl-plugin", "plugin.json")
	if err := os.WriteFile(plugin, []byte(`{"name":"example/alpha","version":"1.0.0","private":true,"repository":"https://github.com/example/alpha","rules":["rules/always.md"]}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl-plugin", root, "--dry-run", "--json")
	if exitCode != cli.ExitOperational || stdout != "" {
		t.Fatalf("exit = %d stdout = %q stderr = %q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, `"code":"unmapped_field"`) {
		t.Fatalf("stderr = %q", stderr)
	}
	if !strings.Contains(stderr, `"field":"private"`) {
		t.Fatalf("stderr missing field: %q", stderr)
	}
	var envelope struct {
		Result struct {
			DryRun   bool `json:"dryRun"`
			Unmapped []struct {
				Field  string `json:"field"`
				Reason string `json:"reason"`
			} `json:"unmapped"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Result.Unmapped) != 1 || envelope.Result.Unmapped[0].Field != "private" || envelope.Result.Unmapped[0].Reason == "" {
		t.Fatalf("unmapped report = %+v", envelope.Result.Unmapped)
	}
	if !envelope.Result.DryRun {
		t.Fatal("unmapped report lost the invocation's dry-run flag")
	}
}

func TestMigrateUnmappedFieldSurvivesText(t *testing.T) {
	t.Parallel()

	root := seedPlugin(t)
	plugin := filepath.Join(root, ".tessl-plugin", "plugin.json")
	if err := os.WriteFile(plugin, []byte(`{"name":"example/alpha","version":"1.0.0","private":true,"repository":"https://github.com/example/alpha","rules":["rules/always.md"]}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl-plugin", root)
	if exitCode != cli.ExitOperational || stdout != "" {
		t.Fatalf("exit = %d stdout = %q stderr = %q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, "unmapped:\n  - private:") {
		t.Fatalf("stderr missing text report: %q", stderr)
	}
}

func TestMigrateUnknownFieldUsesNamedExitCode(t *testing.T) {
	t.Parallel()

	root := seedPlugin(t)
	plugin := filepath.Join(root, ".tessl-plugin", "plugin.json")
	if err := os.WriteFile(plugin, []byte(`{"name":"example/alpha","version":"1.0.0","mystery":true}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl-plugin", root, "--json")
	if exitCode != cli.ExitOperational || stdout != "" {
		t.Fatalf("exit = %d stdout = %q stderr = %q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, `"code":"unknown_field"`) {
		t.Fatalf("stderr = %q", stderr)
	}
	var envelope struct {
		Result struct {
			Unmapped []struct {
				Field string `json:"field"`
			} `json:"unmapped"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Result.Unmapped) != 1 || envelope.Result.Unmapped[0].Field != "mystery" {
		t.Fatalf("unmapped report = %+v", envelope.Result.Unmapped)
	}
}

func TestMigrateFallsBackForOtherCommands(t *testing.T) {
	t.Parallel()

	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "list", "--project", t.TempDir(), "--json")
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("list fallback exit = %d stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, `"dependencies"`) {
		t.Fatalf("list fallback stdout = %q", stdout)
	}
}

type tesslpluginReport struct {
	ReportVersion int        `json:"reportVersion"`
	Wrote         bool       `json:"wrote"`
	Manifest      string     `json:"manifest"`
	Ignored       []struct{} `json:"ignored"`
}

func TestExplicitMappingFileAndCLI(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "mappings.yaml", []byte("schemaVersion: 1\npackages:\n  - from: example/alpha\n    source: github:file/alpha\n"), 0o644)
	fileMappings, err := readMappingFile(root, "mappings.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cliMappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:cli/alpha@v1"})
	if err != nil {
		t.Fatal(err)
	}
	packages := []migrate.PackageReport{{TesslIdentity: "example/alpha", Version: "1.0.0"}}
	resolved, err := migrate.ResolveMappings(packages, fileMappings, cliMappings)
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved) != 1 || resolved[0].Source != "github:cli/alpha" || resolved[0].Requested != "v1" || resolved[0].Origin != migrate.MappingOriginCLI {
		t.Fatalf("resolved mappings = %#v", resolved)
	}
}

func runCLI(t *testing.T, application cli.Application, args ...string) (string, string, int) {
	t.Helper()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).Run(context.Background(), args)
	return stdout.String(), stderr.String(), exitCode
}

func seedPlugin(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeJSON(t, root, ".tessl-plugin/plugin.json", map[string]any{
		"name":        "example/alpha",
		"version":     "1.0.0",
		"description": "alpha plugin",
		"private":     false,
		"repository":  "https://github.com/example/alpha",
		"rules":       []string{"rules/always.md"},
		"skills":      []string{"skills/review-change"},
	})
	writeFile(t, root, "rules/always.md", []byte("---\nalwaysApply: true\n---\n# Always\n"), 0o644)
	writeFile(t, root, "skills/review-change/SKILL.md", []byte("# Review\n"), 0o644)
	return root
}

func seedConsumer(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeJSON(t, root, "tessl.json", map[string]any{
		"name": "consumer",
		"mode": "vendored",
		"dependencies": map[string]any{
			"example/alpha": map[string]string{"version": "1.0.0"},
		},
	})
	plugin := map[string]any{
		"name":    "example/alpha",
		"version": "1.0.0",
		"rules":   []string{"rules/always-rule.md"},
		"skills":  []string{"skills/review-change"},
		"hooks": map[string]any{
			"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "command", "command": "bash", "args": []string{"${TESSL_PLUGIN_DIR}/hooks/session-start.sh"},
			}}}},
		},
	}
	writeJSON(t, root, ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json", plugin)
	writeFile(t, root, ".tessl/plugins/example/alpha/rules/always-rule.md", []byte("---\nalwaysApply: true\n---\n# Always\n"), 0o644)
	writeFile(t, root, ".tessl/plugins/example/alpha/skills/review-change/SKILL.md", []byte("# Review\n"), 0o644)
	writeFile(t, root, ".tessl/plugins/example/alpha/hooks/session-start.sh", []byte("#!/bin/sh\necho start\n"), 0o755)
	writeFile(t, root, ".tessl/RULES.md", []byte("# Agent Rules\n\n@plugins/example/alpha/rules/always-rule.md\n"), 0o644)
	pluginSkill := filepath.Join(root, ".tessl/plugins/example/alpha/skills/review-change")
	nativeDir := filepath.Join(root, ".claude/skills")
	if err := os.MkdirAll(nativeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(nativeDir, pluginSkill)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rel, filepath.Join(nativeDir, "tessl__review-change")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "AGENTS.md", []byte("# User\n\n## Agent Rules <!-- tessl-managed -->\n\n@.tessl/RULES.md\n"), 0o644)
	return root
}

func selectReviewedMigrationPolicy(t *testing.T, root string) {
	t.Helper()
	writeFile(t, root, dependency.ProjectFilename, []byte("schemaVersion: 2\nfreshness: outdated\n"), 0o644)
}

func writeJSON(t *testing.T, root, relative string, value any) {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, relative, append(payload, '\n'), 0o644)
}

func writeFile(t *testing.T, root, relative string, content []byte, mode os.FileMode) {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filename, mode); err != nil {
		t.Fatal(err)
	}
}

func TestHashTreeIgnoresGitInternals(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "product.txt", []byte("before\n"), 0o644)
	objects := filepath.Join(root, ".git", "objects")
	if err := os.MkdirAll(objects, 0o755); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)

	lock := filepath.Join(objects, "maintenance.lock")
	if err := os.WriteFile(lock, []byte("transient\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if withGitFile := hashTree(t, root); !mapsEqual(before, withGitFile) {
		t.Fatalf("Git-internal file changed fixture hash: before=%v after=%v", before, withGitFile)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if afterGitFile := hashTree(t, root); !mapsEqual(before, afterGitFile) {
		t.Fatalf("removing Git-internal file changed fixture hash: before=%v after=%v", before, afterGitFile)
	}

	writeFile(t, root, "product.txt", []byte("after\n"), 0o644)
	if afterProductChange := hashTree(t, root); mapsEqual(before, afterProductChange) {
		t.Fatalf("product file change left fixture hash unchanged: before=%v after=%v", before, afterProductChange)
	}
}

func hashTree(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(filename)
			if err != nil {
				return err
			}
			result[rel] = "link→" + filepath.ToSlash(target)
			return nil
		}
		if entry.IsDir() {
			result[rel] = "dir"
			return nil
		}
		content, err := os.ReadFile(filename)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(content)
		result[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func chmodTree(t *testing.T, root string, dirMode, fileMode os.FileMode) {
	t.Helper()
	var dirs, files []string
	err := filepath.WalkDir(root, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if entry.IsDir() {
			dirs = append(dirs, filename)
			return nil
		}
		files = append(files, filename)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, filename := range files {
		if err := os.Chmod(filename, fileMode); err != nil {
			t.Fatal(err)
		}
	}
	for index := len(dirs) - 1; index >= 0; index-- {
		if err := os.Chmod(dirs[index], dirMode); err != nil {
			t.Fatal(err)
		}
	}
}

func mapsEqual(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

// Exercise parsing and the real writer with distinct packages in each checkout.
func TestProducerMigrationProjectSelection(t *testing.T) {
	cases := []struct {
		name, packagePath, project, layout, selected string
	}{
		{"cwd-default", "", "", ".", "cwd"},
		{"cwd-dot", ".", "", ".", "cwd"},
		{"cwd-nested", "plugins/orbit", "", "plugins/orbit", "cwd"},
		{"project-default", "", "absolute", ".", "project"},
		{"project-dot", ".", "absolute", ".", "project"},
		{"relative-project-default", "", "relative", ".", "project"},
		{"relative-project-dot", ".", "relative", ".", "project"},
		{"project-nested", "plugins/orbit", "absolute", "plugins/orbit", "project"},
		{"relative-project-nested", "plugins/orbit", "relative", "plugins/orbit", "project"},
		{"absolute-package", "absolute", "", "plugins/orbit", "other"},
		{"absolute-precedence", "absolute", "absolute", "plugins/orbit", "other"},
		{"absolute-relative-project", "absolute", "relative", "plugins/orbit", "other"},
		{"absolute-unused-missing-project", "absolute", "missing", "plugins/orbit", "other"},
	}
	for _, tc := range cases {
		for _, clean := range []bool{false, true} {
			for _, dry := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/clean=%v/dry=%v", tc.name, clean, dry), func(t *testing.T) {
					base := t.TempDir()
					roots := map[string]string{}
					for _, identity := range []string{"cwd", "project", "other"} {
						root := filepath.Join(base, identity+" with spaces")
						seedProjectProducer(t, root, tc.layout, identity)
						roots[identity] = root
					}
					t.Chdir(roots["cwd"])
					args := []string{"migrate", "tessl-plugin"}
					if tc.packagePath != "" {
						p := tc.packagePath
						if p == "absolute" {
							p = filepath.Join(roots["other"], tc.layout)
						}
						args = append(args, p)
					}
					switch tc.project {
					case "absolute":
						args = append(args, "--project", roots["project"])
					case "relative":
						args = append(args, "--project", "../project with spaces")
					case "missing":
						args = append(args, "--project", filepath.Join(base, "missing"))
					}
					args = append(args, "--json")
					if clean {
						args = append(args, "--acr-only", "--repository", "https://github.com/destination/nebula")
					}
					if dry {
						args = append(args, "--dry-run")
					}
					before := producerProjectInventory(t, base)
					stdout, stderr, code := runCLI(t, NewApplication(nil, "test"), args...)
					if tc.project == "missing" {
						var envelope struct{ Error struct{ Code string } }
						if err := json.Unmarshal([]byte(stderr), &envelope); err != nil || code != cli.ExitOperational || stdout != "" || envelope.Error.Code != "project_access_failed" {
							t.Fatalf("project refusal: exit=%d stdout=%q stderr=%q err=%v", code, stdout, stderr, err)
						}
						if !mapsEqual(before, producerProjectInventory(t, base)) {
							t.Fatal("project refusal changed inventory")
						}
						return
					}
					if code != 0 || stderr != "" {
						t.Fatalf("exit=%d stderr=%s stdout=%s", code, stderr, stdout)
					}
					var envelope struct {
						Result struct {
							Package, SourcePackage, RepositoryRoot, Manifest string
							Wrote, Current                                   bool
						}
					}
					if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
						t.Fatal(err)
					}
					r := envelope.Result
					identity := "upstream/" + tc.selected
					if clean {
						if r.SourcePackage != identity || r.Package != "destination/nebula" || r.RepositoryRoot != roots[tc.selected] {
							t.Fatalf("wrong clean target: %+v", r)
						}
					} else if r.Package != identity {
						t.Fatalf("wrong dual target: %+v", r)
					}
					if r.Manifest != "agent-plugin.yaml" || r.Wrote == dry {
						t.Fatalf("wrong write outcome: %+v", r)
					}
					after := producerProjectInventory(t, base)
					if dry {
						if !mapsEqual(before, after) {
							t.Fatal("planning changed complete inventory")
						}
						return
					}
					manifestRoot := filepath.Join(roots[tc.selected], tc.layout)
					if clean {
						manifestRoot = roots[tc.selected]
					}
					value, err := manifest.Load(manifestRoot)
					if err != nil {
						t.Fatal(err)
					}
					wantName := identity
					if clean {
						wantName = "destination/nebula"
					}
					if value.Name != wantName || value.Description != tc.selected {
						t.Fatalf("wrong written manifest: %+v", value)
					}
					// Only the selected manifest, retired source and receipt may differ.
					allowed := map[string]bool{}
					for _, p := range []string{filepath.Join(manifestRoot, manifest.Filename)} {
						rel, err := filepath.Rel(base, p)
						if err != nil {
							t.Fatal(err)
						}
						allowed[rel] = true
					}
					if clean {
						for _, p := range []string{filepath.Join(roots[tc.selected], tc.layout, ".tessl-plugin/plugin.json"), filepath.Join(roots[tc.selected], ".acr-producer-migration.json")} {
							rel, err := filepath.Rel(base, p)
							if err != nil {
								t.Fatal(err)
							}
							allowed[rel] = true
						}
					}
					for p, v := range before {
						if !allowed[p] && after[p] != v {
							t.Fatalf("unexpected changed path %s", p)
						}
					}
					for p := range after {
						if _, ok := before[p]; !ok && !allowed[p] {
							t.Fatalf("unexpected new path %s", p)
						}
					}
					if clean {
						info, err := os.Stat(filepath.Join(roots[tc.selected], ".acr-producer-migration.json"))
						if err != nil || info.Mode().Perm() != 0o600 {
							t.Fatalf("receipt mode: %v %v", info, err)
						}
					}
					stdout, stderr, code = runCLI(t, NewApplication(nil, "test"), args...)
					if code != 0 || stderr != "" {
						t.Fatalf("rerun: %d %s", code, stderr)
					}
					if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
						t.Fatal(err)
					}
					if envelope.Result.Wrote || clean && !envelope.Result.Current || !mapsEqual(after, producerProjectInventory(t, base)) {
						t.Fatal("rerun was not inert")
					}
				})
			}
		}
	}
}

func seedProjectProducer(t *testing.T, root, layout, identity string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, root, filepath.Join(layout, ".tessl-plugin/plugin.json"), map[string]any{"name": "upstream/" + identity, "version": "2.3.4", "description": identity, "repository": "https://github.com/upstream/" + identity, "skills": []string{"skills/check"}})
	writeFile(t, root, filepath.Join(layout, "skills/check/SKILL.md"), []byte("# Check "+identity+"\n"), 0o644)
	writeFile(t, root, filepath.Join(layout, "skills/check/check.sh"), []byte("#!/bin/sh\nprintf '"+identity+"\\n'\n"), 0o751)
	writeFile(t, root, "foreign/state.txt", []byte("foreign "+identity+"\n"), 0o640)
	writeFile(t, root, ".git/preserved", []byte("git state\n"), 0o644)
}

func producerProjectInventory(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		value := fmt.Sprintf("%v:", info.Mode())
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			value += target
		case info.Mode().IsRegular():
			body, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			value += fmt.Sprintf("%x", sha256.Sum256(body))
		}
		result[rel] = value
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestProducerMigrationSelectedTargetRefusesWithoutFallback(t *testing.T) {
	for _, clean := range []bool{false, true} {
		for _, dry := range []bool{false, true} {
			for _, kind := range []string{"missing-project", "missing-package", "invalid-package", "escaping-skill", "positional-traversal", "selected-symlink", "parent-symlink"} {
				if !clean && (kind == "positional-traversal" || kind == "selected-symlink" || kind == "parent-symlink") {
					continue
				} // Clean mode's existing lexical/parent policy.
				t.Run(fmt.Sprintf("%s/clean=%v/dry=%v", kind, clean, dry), func(t *testing.T) {
					base := t.TempDir()
					cwd := filepath.Join(base, "cwd")
					project := filepath.Join(base, "project")
					seedProjectProducer(t, cwd, "plugins/orbit", "cwd")
					seedProjectProducer(t, project, "plugins/orbit", "project")
					t.Chdir(cwd)
					selected := "plugins/orbit"
					switch kind {
					case "missing-project":
						project = filepath.Join(base, "missing")
					case "missing-package":
						if err := os.RemoveAll(filepath.Join(project, selected)); err != nil {
							t.Fatal(err)
						}
					case "invalid-package":
						writeFile(t, project, filepath.Join(selected, ".tessl-plugin/plugin.json"), []byte("invalid json"), 0o644)
					case "escaping-skill":
						p := filepath.Join(project, selected, "skills/check/SKILL.md")
						if err := os.Remove(p); err != nil {
							t.Fatal(err)
						}
						if err := os.Symlink(filepath.Join(cwd, selected, "skills/check/SKILL.md"), p); err != nil {
							t.Fatal(err)
						}
					case "positional-traversal":
						selected = "plugins/../plugins/orbit"
					case "selected-symlink":
						if err := os.Symlink(filepath.Join(project, selected), filepath.Join(project, "alias")); err != nil {
							t.Fatal(err)
						}
						selected = "alias"
					case "parent-symlink":
						if err := os.Symlink(filepath.Join(project, "plugins"), filepath.Join(project, "alias")); err != nil {
							t.Fatal(err)
						}
						selected = "alias/orbit"
					}
					before := producerProjectInventory(t, base)
					args := []string{"migrate", "tessl-plugin", selected, "--project", project, "--json"}
					if clean {
						args = append(args, "--acr-only", "--repository", "https://github.com/destination/nebula")
					}
					if dry {
						args = append(args, "--dry-run")
					}
					stdout, stderr, code := runCLI(t, NewApplication(nil, "test"), args...)
					if code != cli.ExitOperational {
						t.Fatalf("refusal exit=%d stdout=%s stderr=%s", code, stdout, stderr)
					}
					if !mapsEqual(before, producerProjectInventory(t, base)) {
						t.Fatal("refusal changed bytes/modes/paths or foreign state")
					}
				})
			}
		}
	}
}

func TestInventoryProducerRecoveryOutput(t *testing.T) {
	const sourceRepair = "fix the reported problem in the source package, ask its publisher if needed, reinstall or update through Tessl, then rerun migration"
	const retry = "; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists"
	for _, test := range []struct{ name, path, content, diagnostic, remedy string }{
		{name: "plugin JSON", path: ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json", content: "{",
			diagnostic: `decode ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json" for "example/alpha": unexpected end of JSON input`, remedy: sourceRepair},
		{name: "tile JSON", path: ".tessl/plugins/example/alpha/tile.json", content: "{",
			diagnostic: `decode ".tessl/plugins/example/alpha/tile.json" for "example/alpha": unexpected end of JSON input`, remedy: sourceRepair},
		{name: "consumer JSON", path: "tessl.json", content: "{", diagnostic: "decode tessl.json: unexpected end of JSON input",
			remedy: "repair or restore tessl.json as valid JSON, then rerun migration"},
		{name: "consumer identity", path: "tessl.json", content: `{"dependencies":{"wrong":{"version":"1.0.0"}}}`,
			diagnostic: `tessl.json dependency "wrong" is not a workspace/package identity`,
			remedy:     "correct the dependency identity in tessl.json to workspace/package, then rerun migration"},
		{name: "generated include", path: ".tessl/RULES.md", content: "@plugins/example/alpha/rules/../../outside.md\n",
			diagnostic: `RULES.md include "@plugins/example/alpha/rules/../../outside.md" is not a package-relative rules path`,
			remedy:     "correct the source rule declarations if needed, regenerate the rule index through Tessl, then rerun migration"},
	} {
		for _, dryRun := range []bool{true, false} {
			for _, jsonOutput := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s dry=%t json=%t", test.name, dryRun, jsonOutput), func(t *testing.T) {
					root := seedMappedConsumer(t, "1.0.0")
					writeFile(t, root, test.path, []byte(test.content), 0o644)
					before := hashTreeWithModes(t, root)
					message := test.diagnostic + "; " + test.remedy + retry
					args := []string{"migrate", "tessl", "--vendor-unmapped", "--project", root}
					if dryRun {
						args = append(args, "--dry-run")
					}
					want := "acr migrate: " + message + "\n"
					if jsonOutput {
						args = append(args, "--json")
						want = fmt.Sprintf("{\"ok\":false,\"command\":\"migrate\",\"error\":{\"code\":\"migrate_failed\",\"message\":%q}}\n", message)
					}
					stdout, stderr, exit := runCLI(t, &Application{service: newService(vendorPanicRemote{})}, args...)
					if exit != cli.ExitOperational || stdout != "" || stderr != want {
						t.Fatalf("exit=%d stdout=%q\nstderr=%q\nwant=%q", exit, stdout, stderr, want)
					}
					if strings.Contains(test.remedy, ".tessl/") {
						t.Fatal("recovery targets the installation")
					}
					if !mapsEqual(before, hashTreeWithModes(t, root)) {
						t.Fatal("inventory refusal changed project paths, bytes or modes")
					}
				})
			}
		}
	}
}
