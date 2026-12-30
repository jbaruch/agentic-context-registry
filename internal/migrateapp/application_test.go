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
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestMissingLockPrecedesMigrationAndFreshnessWrites(t *testing.T) {
	state := t.TempDir()
	t.Setenv("ACR_STATE_HOME", state)
	project := t.TempDir()
	writeProjectFile(t, project, dependency.ProjectFilename, "schemaVersion: 13\nagents: [codex]\nfreshness: install\n")
	writeProjectFile(t, project, ".agents/.acr-applied.json", "{")
	app := NewApplication(nil, "test")
	app.service = newService(vendorPanicRemote{})
	for _, args := range [][]string{{"migrate", "tessl"}, {"freshness", "run", "--policy", "install"}} {
		before, local := hashTree(t, project), hashTree(t, state)
		_, diag, exit := runCLI(t, app, append(args, "--project", project)...)
		if exit != cli.ExitConflict || !strings.Contains(diag, ".acr-applied.json") {
			t.Fatalf("%v: %d %s", args, exit, diag)
		}
		if !mapsEqual(before, hashTree(t, project)) || !mapsEqual(local, hashTree(t, state)) {
			t.Fatalf("%v wrote project or local state", args)
		}
	}
}

func TestFinalizeWithoutTesslInstallation(t *testing.T) {
	for _, tc := range []struct {
		name, cause string
		manifest    bool
	}{
		{name: "absent", cause: "no Tessl manifest or installation found"},
		// tessl.json without .tessl is unfinished migration state, not a no-op.
		{name: "manifest only", cause: "the .tessl installation is missing", manifest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			runGitFixture(t, root, "init", "-q")
			writeProjectFile(t, root, dependency.ProjectFilename, "schemaVersion: 2\nagents: [codex]\nfreshness: install\n")
			writeProjectFile(t, root, dependency.LockFilename, "schemaVersion: 2\n")
			service := newService(vendorPanicRemote{})
			if _, err := service.realizer.Run(context.Background(), root, nil, realize.ModeApply); err != nil {
				t.Fatalf("realize ACR state: %v", err)
			}
			readProjectFile(t, root, dependency.LockFilename)
			if tc.manifest {
				writeProjectFile(t, root, "tessl.json", "{}\n")
			}
			before := hashTreeWithModes(t, root)
			app := &Application{service: service, fallback: cli.UnavailableApplication{}}
			args := []string{"migrate", "tessl", "--finalize", "--dry-run", "--non-interactive", "--project", root}

			t.Run("text", func(t *testing.T) {
				stdout, stderr, exit := runCLI(t, app, args...)
				if tc.manifest {
					if exit != cli.ExitConflict || stdout != "" || !strings.Contains(stderr, tc.cause) ||
						!strings.Contains(stderr, "restore the Tessl installation") || strings.Contains(stderr, "nothing to finalize") {
						t.Fatalf("expected a blocked refusal naming cause and remedy, got exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
					}
					return
				}
				if exit != cli.ExitSuccess || stderr != "" || strings.HasSuffix(stdout, "\n\n") {
					t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
				}
				lines := strings.Split(strings.TrimSpace(stdout), "\n")
				if len(lines) != 3 || !strings.Contains(lines[0], "nothing to finalize") ||
					!strings.Contains(lines[0], "tessl_not_installed") || lines[1] != tc.cause || lines[2] == "" {
					t.Errorf("expected a no-op diagnostic followed by cause and remedy lines, got %q", stdout)
				}
			})
			t.Run("json", func(t *testing.T) {
				stdout, stderr, exit := runCLI(t, app, append(args, "--json")...)
				wantExit, output := cli.ExitSuccess, stdout
				if tc.manifest {
					wantExit, output = cli.ExitConflict, stderr
				}
				if exit != wantExit || stdout+stderr != output {
					t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
				}
				var envelope struct {
					OK    bool `json:"ok"`
					Error struct {
						Code   string `json:"code"`
						Remedy string `json:"remedy"`
					} `json:"error"`
					Result struct {
						migrate.MigrationReport
						Project json.RawMessage `json:"project"`
						Lock    json.RawMessage `json:"lock"`
					} `json:"result"`
				}
				if err := json.Unmarshal([]byte(output), &envelope); err != nil {
					t.Fatalf("decode JSON: %v", err)
				}
				report := envelope.Result
				if tc.manifest {
					if envelope.OK || envelope.Error.Code != "finalization_blocked" || !strings.HasPrefix(envelope.Error.Remedy, "restore the Tessl installation") {
						t.Errorf("expected a finalization_blocked refusal with the blocker's remedy, got %s", output)
					}
				} else if !envelope.OK {
					t.Errorf("expected a successful finalization no-op, got %s", output)
				}
				if report.Wrote || !report.DryRun || report.Mode != "finalize" || len(report.Removed) != 0 {
					t.Errorf("expected an unwritten finalization dry run, got %s", output)
				}
				if report.FinalizationReady || len(report.Blockers) != 1 {
					t.Errorf("expected a not-ready report with one blocker, got %s", output)
				} else if blocker := report.Blockers[0]; blocker.Code != "tessl_not_installed" || blocker.Detail != tc.cause || blocker.Remedy == "" {
					t.Errorf("expected a stable code, cause, and remedy, got %+v", blocker)
				}
				if report.Project != nil || report.Lock != nil {
					t.Errorf("unread ACR state should be omitted, got project=%s lock=%s", report.Project, report.Lock)
				}
			})
			if !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Error("finalization dry run changed the project")
			}
		})
	}
}

func TestDistributionRefusalJSONAcrossCommands(t *testing.T) {
	for _, kind := range []string{"unsafe-selected", "symlink", "fifo", "missing indexed notice"} {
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
			case "missing indexed notice":
				code = "path_not_found"
				writeFile(t, root, field, []byte("notice\n"), 0o644)
				runGitFixture(t, root, "init", "-q")
				runGitFixture(t, root, "add", field)
				if err := os.Remove(filepath.Join(root, field)); err != nil {
					t.Fatal(err)
				}
			}
			commands := [][]string{
				{"validate", root, "--json"}, {"publish", root, "--dry-run", "--json"},
				{"migrate", "tessl-plugin", root, "--dry-run", "--json"},
				{"migrate", "tessl-plugin", root, "--acr-only", "--repository", "https://github.com/destination/nebula", "--dry-run", "--json"},
			}
			if kind == "missing indexed notice" {
				commands = commands[:2]
			}
			for _, args := range commands {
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
				if exit != cli.ExitOperational || stdout != "" || envelope.Error.Code != wantCode || envelope.Error.Field != field {
					t.Fatalf("%v: exit=%d stdout=%s stderr=%s", args, exit, stdout, stderr)
				}
			}
			if _, err := os.Stat(filepath.Join(root, ".acr-producer-migration.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refusal wrote receipt: %v", err)
			}
		})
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
					original.TextMessage = original.Message + "\n" + original.Remedy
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
					want := "acr migrate: " + strings.ReplaceAll(original.Message, "; ", "\n") + "\n"
					if !actionable {
						if wantExit == cli.ExitConflict {
							want += "resolve the conflicting managed content, then retry the command\n"
						} else {
							want += "retry the command.\nReport persistent failures at https://github.com/jbaruch/agentic-context-registry/issues\n"
						}
					}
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
			if !errors.As(migrateCLIError(classifyVendorError(".", original)), &converted) || !converted.Actionable || converted.Code != string(code) {
				t.Fatalf("vendor validation lost recovery contract: %+v", converted)
			}
		})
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
				guidance := tc.guidance
				if !jsonOutput && tc.code == "migrate_failed" {
					guidance = "retry the command.\nReport persistent failures"
				}
				if !strings.Contains(message, wantPath) || !strings.Contains(message, tc.detail) || !strings.Contains(message, guidance) {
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

func runCLI(t *testing.T, application cli.Application, args ...string) (string, string, int) {
	t.Helper()
	return runCLIContext(t, t.Context(), application, args...)
}

func runCLIContext(t *testing.T, ctx context.Context, application cli.Application, args ...string) (string, string, int) {
	t.Helper()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).Run(ctx, args)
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

func requireCommandLine(t *testing.T, output string, args ...string) {
	t.Helper()
	want := string(diagnostic.ShellCommand(append([]string{"acr"}, args...)...))
	if !strings.Contains(output, "\n"+want+"\n") {
		t.Errorf("missing standalone command %q in %q", want, output)
	}
}

func TestRepositoryRetryKeepsVersion(t *testing.T) {
	root := seedPlugin(t)
	app := NewApplication(nil, "test")
	const repo = "https://github.com/destination/nebula"
	args := []string{"migrate", "tessl-plugin", ".", "--project", root, "--acr-only", "--repository", repo, "--package-version", "2.1.0"}
	if _, stderr, exit := runCLI(t, app, args...); exit != 0 {
		t.Fatal(stderr)
	}
	_, stderr, exit := runCLI(t, app, "migrate", "tessl-plugin", "--project", root, "--acr-only", "--repository", "https://github.com/example/changed", "--dry-run")
	requireCommandLine(t, stderr, append(args, "--dry-run")...)
	if exit == 0 {
		t.Fatalf("retry: %d %s", exit, stderr)
	}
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
					want := "acr migrate: " + test.diagnostic + "\n" + test.remedy +
						"\nretry the command.\nReport persistent failures at https://github.com/jbaruch/agentic-context-registry/issues\n"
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

// migrationDiagnostic gives the expected human layout for the diagnostic
// fixtures shared with the JSON assertions.
func migrationDiagnostic(message string) string {
	const legacy = "retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists"
	const report = "retry the command.\nReport persistent failures at https://github.com/jbaruch/agentic-context-registry/issues"
	message = strings.ReplaceAll(strings.ReplaceAll(message, legacy, report), "; ", "\n")
	return "acr migrate: " + message + "\n"
}

func opaqueDiagnostic(message, remedy string) string {
	const legacy = "; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists"
	message = strings.ReplaceAll(message, legacy, "\nretry the command.\nReport persistent failures at https://github.com/jbaruch/agentic-context-registry/issues")
	message = strings.ReplaceAll(message, "; resolve the conflicting managed content, then retry the command", "\nresolve the conflicting managed content, then retry the command")
	if remedy != "" {
		message = strings.TrimSuffix(message, "; "+remedy) + "\n" + strings.ReplaceAll(remedy, "; ", "\n")
	}
	return "acr migrate: " + message + "\n"
}
