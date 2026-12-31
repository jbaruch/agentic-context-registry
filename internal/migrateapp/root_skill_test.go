package migrateapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
)

func seedRootSkillConsumer(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	fixture := filepath.Join("testdata", "root-skill")
	if err := os.CopyFS(filepath.Join(root, ".tessl", "plugins"), os.DirFS(filepath.Join(fixture, "plugins"))); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(fixture, "tessl.json"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "tessl.json", content, 0o644)
	natives := filepath.Join(root, ".codex", "skills")
	if err := os.MkdirAll(natives, 0o755); err != nil {
		t.Fatal(err)
	}
	for id, target := range map[string]string{
		"codex-review": "../../.tessl/plugins/finsi/codex-review",
		"normal":       "../../.tessl/plugins/zeta/normal/skills/normal",
	} {
		if err := os.Symlink(target, filepath.Join(natives, "tessl__"+id)); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestRootSkillDiagnosticTokens(t *testing.T) {
	for _, payload := range []struct {
		name, key, artifact string
	}{
		{"newline", "review\nFAKE-TRUSTED-GUIDANCE", `"review\nFAKE-TRUSTED-GUIDANCE"`},
		{"escape", "review\x1b[2J", `"review\x1b[2J"`},
		{"1MiB", strings.Repeat("x", 1<<20), `"` + strings.Repeat("x", 128) + `...[truncated]"`},
	} {
		for _, resolution := range []string{"mapped", "vendor"} {
			for _, dryRun := range []bool{true, false} {
				for _, format := range []string{"text", "json"} {
					t.Run(fmt.Sprintf("%s/%s/dry-run-%t/%s", payload.name, resolution, dryRun, format), func(t *testing.T) {
						root := seedRootSkillConsumer(t)
						tilePath := ".tessl/plugins/finsi/codex-review/tile.json"
						content, err := os.ReadFile(filepath.Join(root, tilePath))
						if err != nil {
							t.Fatal(err)
						}
						var tile map[string]any
						if err := json.Unmarshal(content, &tile); err != nil {
							t.Fatal(err)
						}
						identity := "finsi/" + payload.key
						tile["name"] = identity
						tile["skills"] = map[string]any{payload.key: map[string]string{"path": "SKILL.md"}}
						content, err = json.Marshal(tile)
						if err != nil {
							t.Fatal(err)
						}
						writeFile(t, root, tilePath, content, 0o644)
						remote := newMultiRepoGitHub(map[string][]byte{
							"zeta/normal": hostileArchive(t, "zeta/normal", map[string]string{"skills/normal/SKILL.md": "# Normal\n"}),
						})
						args := []string{"migrate", "tessl", "--project", root, "--non-interactive"}
						if resolution == "vendor" {
							args = append(args, "--vendor-unmapped")
						} else {
							args = append(args, "--map", "zeta/normal=github:zeta/normal@v1.0.0")
						}
						if dryRun {
							args = append(args, "--dry-run")
						}
						if format == "json" {
							args = append(args, "--json")
						}
						stdout, stderr, exit := runCLI(t, &Application{service: newService(remote)}, args...)
						if exit != cli.ExitOperational || stdout != "" {
							t.Fatalf("exit=%d stdout bytes=%d stderr bytes=%d", exit, len(stdout), len(stderr))
						}
						wantRemedy := "in the source package, move SKILL.md and its required scripts, references, and assets into a dedicated directory under skills/ and update the skill declaration; keep package metadata and unrelated artifacts outside that directory; ask the publisher if needed, reinstall or update through Tessl, then rerun migration; alternatively, uninstall this package through Tessl, migrate the remaining packages, and add the skill to the project by hand"
						wantMessage := "Tessl package " + migrate.DiagnosticToken(identity) + " requires manual migration; see Package inventory for the complete inventory and guidance"
						blockerPath := ".tessl/plugins/" + identity
						if format == "text" {
							if len(stderr) > 64<<10 || strings.Contains(stderr, "\nFAKE-TRUSTED-GUIDANCE") || strings.ContainsRune(stderr, '\x1b') || strings.Count(stderr, "Ask the publisher") != 1 {
								t.Fatalf("unsafe coexistence diagnostic (%d bytes)", len(stderr))
							}
							requireCommandLine(t, stderr, args...)
							for _, want := range []string{migrate.DiagnosticToken(identity), "1 of 2 Tessl packages"} {
								if !strings.Contains(stderr, want) {
									t.Errorf("coexistence diagnostic missing %q", want)
								}
							}
							return
						}
						var envelope struct {
							Error  struct{ Code, Message, Remedy string }
							Result migrate.MigrationReport
						}
						if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
							t.Fatal(err)
						}
						if envelope.Error.Code != migrate.ReasonRootSkill || envelope.Error.Message != wantMessage || envelope.Error.Remedy != wantRemedy {
							t.Fatal("unexpected decoded error diagnostic")
						}
						if len(envelope.Result.Packages) != 2 || envelope.Result.Packages[0].Remedy != wantRemedy || len(envelope.Result.Blockers) != 1 || envelope.Result.Blockers[0].Remedy != wantRemedy || envelope.Result.Blockers[0].Detail != "ACR v1 cannot represent a package-root skill tree" {
							t.Fatal("unexpected decoded package/blocker diagnostic")
						}
						if len(envelope.Result.Packages[0].Artifacts) != 1 || envelope.Result.Packages[0].Artifacts[0].ID != payload.key {
							t.Fatal("raw artifact ID did not round-trip unchanged")
						}
						if envelope.Result.Packages[0].TesslIdentity != identity || envelope.Result.Blockers[0].Path != blockerPath {
							t.Fatal("raw package identity or blocker path did not round-trip unchanged")
						}
						if strings.ContainsAny(wantRemedy, "\n\x1b") || len(wantRemedy) > 1024 {
							t.Fatal("unsafe decoded remedy")
						}
					})
				}
			}
		}
	}
}

func TestRootSkillContinuesOtherPackages(t *testing.T) {
	for _, resolution := range []string{"mapped", "vendor", "unpublished", "unmapped"} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dry-run-%t", resolution, dryRun), func(t *testing.T) {
				root := seedRootSkillConsumer(t)
				if resolution == "unmapped" {
					selectReviewedMigrationPolicy(t, root)
				}
				before := hashTreeWithModes(t, root)
				remote := newMultiRepoGitHub(map[string][]byte{
					"zeta/normal": hostileArchive(t, "zeta/normal", map[string]string{"skills/normal/SKILL.md": "# Normal\n"}),
				})
				app := &Application{service: newService(remote)}
				var transport *releaselessGitHub
				if resolution == "unpublished" {
					transport = &releaselessGitHub{statuses: map[string]int{
						"/repos/zeta/normal/releases/tags/v1.0.0": 404,
						"/repos/zeta/normal/releases/latest":      404,
						"/repos/zeta/normal":                      200,
					}, bodies: map[string]string{"/repos/zeta/normal": `{"id":7,"full_name":"zeta/normal"}`}}
					app = productionMigrateApplication(t, transport)
				}
				args := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--json"}
				if dryRun {
					args = append(args, "--dry-run")
				}
				if resolution == "vendor" {
					args = append(args, "--vendor-unmapped")
				} else if resolution != "unmapped" {
					args = append(args, "--map", "finsi/codex-review=github:finsi/codex-review", "--map", "zeta/normal=github:zeta/normal@v1.0.0")
				}
				stdout, stderr, exit := runCLI(t, app, args...)
				if exit != cli.ExitOperational || stdout != "" {
					t.Fatalf("exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
				}
				var envelope struct {
					Error  struct{ Code string }   `json:"error"`
					Result migrate.MigrationReport `json:"result"`
				}
				if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
					t.Fatal(err)
				}
				report := envelope.Result
				if len(report.Packages) != 2 || report.Packages[0].Reason != migrate.ReasonRootSkill || report.Packages[0].Remedy == "" || report.Packages[1].TesslIdentity != "zeta/normal" || report.FinalizationReady {
					t.Fatalf("incomplete package report: %+v", report.Packages)
				}
				if resolution == "unmapped" {
					if envelope.Error.Code != cli.CodeUnmappedPackage || len(remote.calls) != 0 || !reflect.DeepEqual(before, hashTreeWithModes(t, root)) || strings.Contains(stderr, "retry the command, then report the failure") {
						t.Fatalf("unmapped failure lost inventory, recovery guidance, or changed files: %s", stderr)
					}
					return
				}
				if resolution == "unpublished" {
					if envelope.Error.Code != cli.CodeSourceNotPublished || len(transport.requests) != 3 || !reflect.DeepEqual(before, hashTreeWithModes(t, root)) {
						t.Fatalf("later failure lost inventory or changed files: %s", stderr)
					}
					return
				}
				if envelope.Error.Code != migrate.ReasonRootSkill || len(report.Mappings) != 1 || report.Mappings[0].From != "zeta/normal" || report.Wrote == dryRun {
					t.Fatalf("other package was not migrated: %s", stderr)
				}
				if resolution == "vendor" && len(remote.calls) != 0 {
					t.Fatal("vendoring contacted GitHub")
				}
				if resolution == "mapped" && remote.calls["download"] == 0 {
					t.Fatal("mapped package was not materialized")
				}
				if dryRun {
					if !reflect.DeepEqual(before, hashTreeWithModes(t, root)) {
						t.Fatal("dry-run changed files")
					}
				} else {
					content, err := os.ReadFile(filepath.Join(root, ".codex/skills/acr__zeta__normal__normal/SKILL.md"))
					if err != nil || string(content) != "# Normal\n" {
						t.Fatalf("normal skill was not realized: %q, %v", content, err)
					}
					if _, err := os.Stat(filepath.Join(root, ".agents/vendor/finsi/codex-review")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("root package was vendored: %v", err)
					}
					applied := hashTreeWithModes(t, root)
					_, stderr, exit = runCLI(t, app, args...)
					if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
						t.Fatal(err)
					}
					if exit != cli.ExitOperational || envelope.Error.Code != migrate.ReasonRootSkill || envelope.Result.Wrote || !reflect.DeepEqual(applied, hashTreeWithModes(t, root)) {
						t.Fatalf("repeated migration was not inert: %s", stderr)
					}
					_, stderr, exit = runCLI(t, app, append(args, "--finalize")...)
					if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
						t.Fatal(err)
					}
					if exit != cli.ExitConflict || envelope.Error.Code != "finalization_blocked" || envelope.Result.Wrote || len(envelope.Result.Packages) != 2 || !reflect.DeepEqual(applied, hashTreeWithModes(t, root)) {
						t.Fatalf("finalization did not retain the root package: %s", stderr)
					}
				}
				after := hashTreeWithModes(t, root)
				for name, hash := range before {
					if strings.HasPrefix(name, ".tessl/") || strings.Contains(name, "tessl__") {
						if after[name] != hash {
							t.Errorf("Tessl path changed: %s", name)
						}
					}
				}
			})
		}
	}
}

func TestRootSkillAndMissingMapping(t *testing.T) {
	root := seedRootSkillConsumer(t)
	selectReviewedMigrationPolicy(t, root)
	app := &Application{service: newService(vendorPanicRemote{})}
	_, stderr, exit := runCLI(t, app, "migrate", "tessl", "--project", root, "--finalize", "--dry-run")
	if exit != cli.ExitConflict || !strings.Contains(stderr, "finsi/codex-review") || !strings.Contains(stderr, "--map zeta/normal=github:zeta/normal") || strings.Count(stderr, "Ask the publisher") != 1 {
		t.Fatalf("mixed refusal: %d %s", exit, stderr)
	}
}

func TestTesslMigrationOutcomes(t *testing.T) {
	app := &Application{service: newService(newMultiRepoGitHub(nil))}
	root := t.TempDir()
	args := []string{"migrate", "tessl", "--project", root, "--vendor-unmapped", "--non-interactive"}
	out, stderr, exit := runCLI(t, app, args...)
	if exit != 0 || !strings.Contains(out, "No Tessl installation") || strings.Contains(out, "keeps Tessl in place") {
		t.Errorf("empty: %d %s %s", exit, out, stderr)
	}
	writeProjectFile(t, root, "tessl.json", `{"dependencies":{}}`)
	for _, flags := range [][]string{nil, {"--dry-run"}} {
		out, stderr, exit = runCLI(t, app, append(args, flags...)...)
		if exit != 0 || !strings.Contains(out, "restore the Tessl installation") || strings.Contains(out, "applied") || strings.Contains(out, "blocked (0)") {
			t.Errorf("manifest only %v: %d %s %s", flags, exit, out, stderr)
		}
	}
	root = seedRootSkillConsumer(t)
	args[3] = root
	_, stderr, exit = runCLI(t, app, args...)
	if exit != 1 || !strings.Contains(stderr, "acr migrate: Migrated 1 of 2 Tessl packages. Tessl files are untouched.\nWrote agents.yaml, .agents/registry.lock and ") || strings.Contains(stderr, "Wrote changes") || strings.Contains(stderr, "NOTE gitignored_state") {
		t.Errorf("partial: %d %s", exit, stderr)
	}
	writeFile(t, root, ".agents/.gitignore", []byte("# owner\n/registry.lock\n"), 0644)
	_, stderr, exit = runCLI(t, app, args...)
	if exit != 1 || !strings.Contains(stderr, "Wrote generated files.") || strings.Contains(stderr, "No files changed") {
		t.Errorf("partial ignore update: %d %s", exit, stderr)
	}
	const receipt = ".agents/.acr-applied.json"
	if err := os.Remove(filepath.Join(root, receipt)); err != nil {
		t.Fatal(err)
	}
	_, stderr, exit = runCLI(t, app, append(args, "--json")...)
	if exit != cli.ExitOperational || !decodeAcceptanceEnvelope(t, stderr).Result.Wrote || readProjectFile(t, root, receipt) == "" {
		t.Errorf("partial receipt repair: %d %s", exit, stderr)
	}
	_, stderr, exit = runCLI(t, app, append(args, "--finalize", "--dry-run")...)
	if exit != 4 || !strings.Contains(stderr, "Nothing was removed") || strings.Count(stderr, "Ask the publisher") != 1 || strings.Contains(stderr, "blockers[]") {
		t.Errorf("refusal: %d %s", exit, stderr)
	}
	if err := os.RemoveAll(filepath.Join(root, ".tessl/plugins/finsi")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, ".codex/skills/tessl__codex-review")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "tessl.json", []byte(`{"dependencies":{"zeta/normal":{"version":"1.0.0"}}}`), 0644)
	out, stderr, exit = runCLI(t, app, args...)
	finalize := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--vendor-unmapped", "--finalize"}
	requireCommandLine(t, out, append(finalize, "--dry-run")...)
	if exit != 0 || !strings.Contains(out, "Already migrated 1 of 1 Tessl packages. No files changed.") {
		t.Errorf("rerun: %d %s %s", exit, out, stderr)
	}
	if err := os.Remove(filepath.Join(root, receipt)); err != nil {
		t.Fatal(err)
	}
	out, stderr, exit = runCLI(t, app, args...)
	if exit != 0 || strings.Contains(out, "No files changed") || readProjectFile(t, root, receipt) == "" {
		t.Errorf("receipt repair: %d %s %s", exit, out, stderr)
	}
	writeFile(t, root, ".agents/.gitignore", []byte("# owner\n/registry.lock\n"), 0644)
	out, stderr, exit = runCLI(t, app, args...)
	if exit != 0 || strings.Contains(out, "No files changed") || !strings.Contains(readProjectFile(t, root, ".agents/.gitignore"), "/.acr-applied.json") {
		t.Errorf("ignore update: %d %s %s", exit, out, stderr)
	}
	out, stderr, exit = runCLI(t, app, append(args, "--finalize", "--dry-run")...)
	requireCommandLine(t, out, finalize...)
	if exit != 0 || !strings.Contains(out, "Nothing was written or removed.") || strings.Contains(out, "Removed:") {
		t.Errorf("preview: %d %s %s", exit, out, stderr)
	}
}
