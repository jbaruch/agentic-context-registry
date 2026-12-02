package migrateapp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type migrationGitHub struct {
	releases map[string]dependency.Release
	calls    []string
}

type integrationGitHub struct {
	release       dependency.Release
	commit        string
	archive       []byte
	latestCalls   int
	resolveCalls  int
	downloadCalls int
}

func (github *integrationGitHub) LatestRelease(context.Context, dependency.Repository) (dependency.Release, error) {
	github.latestCalls++
	return github.release, nil
}

func (github *integrationGitHub) ReleaseByTag(_ context.Context, _ dependency.Repository, tag string) (dependency.Release, error) {
	if tag == github.release.Tag {
		return github.release, nil
	}
	return dependency.Release{}, &dependency.RemoteError{StatusCode: 404, Err: fmt.Errorf("tag %s not found", tag)}
}

func (github *integrationGitHub) ResolveCommit(context.Context, dependency.Repository, string) (string, error) {
	github.resolveCalls++
	return github.commit, nil
}

func (github *integrationGitHub) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	github.downloadCalls++
	return append([]byte(nil), github.archive...), nil
}

func (github *integrationGitHub) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	return nil, errors.New("unexpected release asset call")
}

func (github *migrationGitHub) LatestRelease(context.Context, dependency.Repository) (dependency.Release, error) {
	return dependency.Release{}, errors.New("unexpected latest release call")
}

func (github *migrationGitHub) ReleaseByTag(_ context.Context, _ dependency.Repository, tag string) (dependency.Release, error) {
	github.calls = append(github.calls, tag)
	if release, ok := github.releases[tag]; ok {
		return release, nil
	}
	return dependency.Release{}, &dependency.RemoteError{StatusCode: 404, Err: fmt.Errorf("tag %s not found", tag)}
}

func (github *migrationGitHub) ResolveCommit(context.Context, dependency.Repository, string) (string, error) {
	return "", errors.New("unexpected resolve call")
}

func (github *migrationGitHub) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	return nil, errors.New("unexpected download call")
}

func (github *migrationGitHub) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	return nil, errors.New("unexpected asset call")
}

func TestTesslPinResolvesToTag(t *testing.T) {
	for _, test := range []struct {
		name     string
		releases map[string]dependency.Release
		want     string
		code     string
	}{
		{name: "plain", releases: map[string]dependency.Release{"1.2.3": {ID: 1, Tag: "1.2.3"}}, want: "1.2.3"},
		{name: "v-prefixed", releases: map[string]dependency.Release{"v1.2.3": {ID: 2, Tag: "v1.2.3"}}, want: "v1.2.3"},
		{name: "absent", releases: map[string]dependency.Release{}, code: "tessl_version_unavailable"},
		{name: "ambiguous", releases: map[string]dependency.Release{"1.2.3": {ID: 1, Tag: "1.2.3"}, "v1.2.3": {ID: 2, Tag: "v1.2.3"}}, code: "ambiguous_tessl_version"},
	} {
		t.Run(test.name, func(t *testing.T) {
			github := &migrationGitHub{releases: test.releases}
			service := newService(github)
			got, _, _, _, err := service.resolveMapping(context.Background(), dependency.State{}, migrate.Mapping{
				From: "example/pkg", Source: "github:example/pkg", Requested: "1.2.3", TesslVersion: "1.2.3",
			})
			if test.code == "" {
				if err != nil || got != test.want {
					t.Fatalf("resolveMapping() = %q, %v, want %q", got, err, test.want)
				}
			} else {
				var migrationErr *Error
				if !errors.As(err, &migrationErr) || migrationErr.Code != test.code {
					t.Fatalf("error = %#v, want code %s", err, test.code)
				}
			}
			if len(github.calls) != 2 || github.calls[0] != "1.2.3" || github.calls[1] != "v1.2.3" {
				t.Fatalf("tag calls = %#v", github.calls)
			}
		})
	}
}

func TestResolveStatePreservesReusedDeclarationMetadata(t *testing.T) {
	const source = "github:example/pkg"
	existing := dependency.State{
		Project: dependency.Project{Dependencies: []dependency.Declaration{{
			Source: source, Requested: "latest",
			Hold:  &dependency.Hold{Pin: "v1.0.0", Rejected: "v1.1.0", Reason: "compatibility"},
			Extra: map[string]any{"owner": "user"},
		}}},
		Lock: dependency.Lockfile{Dependencies: []dependency.LockedDependency{{Source: source, Requested: "latest"}}},
	}
	mappings := []migrate.Mapping{{From: "example/pkg", Source: source, Requested: "latest", Explicit: true}}

	desired, _, err := newService(&migrationGitHub{}).resolveState(context.Background(), existing, mappings, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(desired.Project.Dependencies) != 1 {
		t.Fatalf("dependencies = %#v, want one reused declaration", desired.Project.Dependencies)
	}
	declaration := desired.Project.Dependencies[0]
	if declaration.Hold == nil || declaration.Hold.Pin != "v1.0.0" || declaration.Hold.Rejected != "v1.1.0" || declaration.Hold.Reason != "compatibility" {
		t.Fatalf("reused declaration hold = %#v, want preserved hold", declaration.Hold)
	}
	if declaration.Extra["owner"] != "user" {
		t.Fatalf("reused declaration extras = %#v, want preserved owner", declaration.Extra)
	}
}

func TestCompatibleProjectStateRejectsDisagreement(t *testing.T) {
	existing := dependency.State{
		Project: dependency.Project{Agents: []string{"codex"}, Dependencies: []dependency.Declaration{{Source: "github:one/pkg", Requested: "latest"}}},
		Lock:    dependency.Lockfile{Dependencies: []dependency.LockedDependency{{Source: "github:one/pkg", Requested: "latest"}}},
	}
	desired := dependency.State{
		Project: dependency.Project{Agents: []string{"cursor"}, Dependencies: []dependency.Declaration{{Source: "github:two/pkg", Requested: "latest"}}},
	}
	var migrationErr *Error
	if err := compatibleProjectState(existing, desired); !errors.As(err, &migrationErr) || migrationErr.Code != "project_state_conflict" {
		t.Fatalf("error = %#v", err)
	}
}

func TestFinalizationReadyPredicate(t *testing.T) {
	base := migrate.Report{Packages: []migrate.PackageReport{{Artifacts: []migrate.ArtifactReport{{ID: "rule", Kind: "rule"}}}}}
	if !finalizationReady(base, nil, migrate.AcceptedSet{}) {
		t.Fatal("empty gate should be ready")
	}
	tests := map[string]struct {
		inventory migrate.Report
		diffs     []migrate.EffectiveDiff
	}{
		"effective-diff":     {inventory: base, diffs: []migrate.EffectiveDiff{{Reason: migrate.DiffBody}}},
		"lossy":              {inventory: migrate.Report{Packages: []migrate.PackageReport{{Artifacts: []migrate.ArtifactReport{{Lossy: []string{"description"}}}}}}},
		"ambiguous":          {inventory: migrate.Report{Ambiguous: []migrate.PathRecord{{Path: "AGENTS.md"}}}},
		"ambiguous-artifact": {inventory: migrate.Report{Packages: []migrate.PackageReport{{Artifacts: []migrate.ArtifactReport{{ID: "rule", Kind: "rule", Classification: "ambiguous"}}}}}},
		"uncovered-agent":    {inventory: migrate.Report{Agents: []migrate.AgentCoverage{{ID: "gemini", Covered: false}}}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if finalizationReady(test.inventory, test.diffs, migrate.AcceptedSet{}) {
				t.Fatalf("%s unexpectedly passed", name)
			}
		})
	}
}

func TestHandEditedTesslNativeBlocksFinalization(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*testing.T, string)
	}{
		{
			name: "cursor rule remainder",
			edit: func(t *testing.T, project string) {
				source, err := os.ReadFile(filepath.Join(project, ".tessl/plugins/example/alpha/rules/always-rule.md"))
				if err != nil {
					t.Fatal(err)
				}
				native := append([]byte("---\nalwaysApply: true\n---\n\n"), source...)
				native = append(native, []byte("hand-edited\n")...)
				writeFile(t, project, ".cursor/rules/tessl__rule__example__alpha__always-rule.mdc", native, 0o644)
			},
		},
		{
			name: "copied skill",
			edit: func(t *testing.T, project string) {
				native := filepath.Join(project, ".claude/skills/tessl__review-change")
				if err := os.Remove(native); err != nil {
					t.Fatal(err)
				}
				writeFile(t, project, ".claude/skills/tessl__review-change/SKILL.md", []byte("# Hand edited\n"), 0o644)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := seedConsumer(t)
			test.edit(t, project)
			before := hashTree(t, project)
			github := &integrationGitHub{
				release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("f", 40), archive: migrationPackageArchive(t),
			}
			mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
			if err != nil {
				t.Fatal(err)
			}
			service := newService(github)
			report, err := service.Migrate(context.Background(), project, Options{DryRun: true, CLIMappings: mappings})
			if err != nil {
				t.Fatal(err)
			}
			if report.FinalizationReady || len(report.EffectiveDiffs) != 0 || !hasNote(report.Notes, "ambiguous") {
				t.Fatalf("report = %#v, want an artifact-level ambiguity without an effective diff", report)
			}

			application := &Application{service: service, fallback: cli.UnavailableApplication{}}
			_, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--finalize", "--json", "--project", project, "--map", "example/alpha=github:example/alpha@latest")
			if exitCode != cli.ExitConflict || !strings.Contains(stderr, `"code":"finalization_blocked"`) {
				t.Fatalf("exit = %d, stderr = %q", exitCode, stderr)
			}
			if after := hashTree(t, project); !mapsEqual(before, after) {
				t.Fatalf("blocked finalization changed hand-edited Tessl bytes\nbefore=%v\nafter=%v", before, after)
			}
		})
	}
}

func hasNote(notes []migrate.CoexistenceNote, code string) bool {
	for _, note := range notes {
		if note.Code == code {
			return true
		}
	}
	return false
}

func TestFinalizationRetainsUnsupportedConfiguration(t *testing.T) {
	t.Parallel()
	if !finalizationReady(migrate.Report{Unsupported: []migrate.PathRecord{{Path: ".mcp.json"}}}, nil, migrate.AcceptedSet{}) {
		t.Fatal("unsupported MCP configuration should be retained without blocking finalization")
	}
}

func TestCoexistenceKeepsTesslBytes(t *testing.T) {
	project := seedConsumer(t)
	before := tesslSurface(t, project)
	commit := strings.Repeat("a", 40)
	github := &integrationGitHub{
		release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: commit,
		archive: migrationPackageArchive(t),
	}
	mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
	if err != nil {
		t.Fatal(err)
	}
	service := newService(github)
	report, err := service.Migrate(context.Background(), project, Options{CLIMappings: mappings})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Wrote || report.DryRun || len(report.EffectiveDiffs) != 0 {
		t.Fatalf("first report = %#v", report)
	}
	foundNative := false
	for _, operation := range report.Plan.Operations {
		if strings.Contains(operation.Path, "acr__") {
			foundNative = true
		}
	}
	if !foundNative {
		t.Fatalf("apply report has no ACR native: %#v", report.Plan.Operations)
	}
	after := tesslSurface(t, project)
	if !mapsEqual(before, after) {
		t.Fatalf("Tessl surface changed\nbefore=%v\nafter=%v", before, after)
	}
	projectBytes, err := os.ReadFile(filepath.Join(project, dependency.ProjectFilename))
	if err != nil {
		t.Fatal(err)
	}
	lockBytes, err := os.ReadFile(filepath.Join(project, dependency.LockFilename))
	if err != nil {
		t.Fatal(err)
	}
	latestCalls, resolveCalls, downloadCalls := github.latestCalls, github.resolveCalls, github.downloadCalls
	second, err := service.Migrate(context.Background(), project, Options{CLIMappings: mappings})
	if err != nil {
		t.Fatal(err)
	}
	if second.Wrote || github.latestCalls != latestCalls || github.resolveCalls != resolveCalls || github.downloadCalls != downloadCalls+3 {
		t.Fatalf("second apply = %#v, calls latest=%d resolve=%d download=%d; want no mutable resolution and three immutable materializations", second, github.latestCalls-latestCalls, github.resolveCalls-resolveCalls, github.downloadCalls-downloadCalls)
	}
	assertFileBytes(t, filepath.Join(project, dependency.ProjectFilename), projectBytes)
	assertFileBytes(t, filepath.Join(project, dependency.LockFilename), lockBytes)
}

func TestAcrCodexTableAppendsAfterTesslTrustIndices(t *testing.T) {
	project := seedConsumer(t)
	configPath := filepath.Join(project, ".codex", "config.toml")
	trustKey := filepath.ToSlash(configPath) + ":session_start:0:0"
	tessl := "[[hooks.SessionStart]]\n[[hooks.SessionStart.hooks]]\ntype = \"command\"\ncommand = \"tessl hook run --plugin-path='.tessl/plugins/example/alpha' --event='SessionStart' --agent=codex --schema-version=1\"\n"
	writeFile(t, project, ".codex/config.toml", []byte(tessl+"\n[hooks.state.\""+trustKey+"\"]\nlast_run = 123\n"), 0o644)

	github := &integrationGitHub{
		release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("a", 40), archive: migrationPackageArchive(t),
	}
	mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newService(github).Migrate(context.Background(), project, Options{CLIMappings: mappings}); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	trust := strings.Index(text, "[hooks.state.\""+trustKey+"\"]")
	acr := strings.Index(text, "acr__")
	if trust < 0 || acr <= trust || strings.Count(text, "[[hooks.SessionStart]]") < 2 {
		t.Fatalf("Codex hook order = %s", text)
	}
	if !strings.Contains(text, "[hooks.state.\""+trustKey+"\"]\nlast_run = 123") {
		t.Fatalf("Tessl trust index changed: %s", text)
	}
}

func TestTesslOwnershipIsReinventoriedPerRun(t *testing.T) {
	project := seedConsumer(t)
	github := &integrationGitHub{
		release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("a", 40), archive: migrationPackageArchive(t),
	}
	mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
	if err != nil {
		t.Fatal(err)
	}
	service := newService(github)
	first, err := service.Migrate(context.Background(), project, Options{CLIMappings: mappings})
	if err != nil {
		t.Fatal(err)
	}
	newNative := ".claude/skills/tessl__new-skill"
	if ownershipNames(first.TesslOwned, newNative) {
		t.Fatalf("first inventory already contains %s", newNative)
	}

	writeJSON(t, project, ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json", map[string]any{
		"name": "example/alpha", "version": "1.0.0",
		"rules":  []string{"rules/always-rule.md"},
		"skills": []string{"skills/review-change", "skills/new-skill"},
		"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{
			"type": "command", "command": "bash", "args": []string{"${TESSL_PLUGIN_DIR}/hooks/session-start.sh"},
		}}}}},
	})
	writeFile(t, project, ".tessl/plugins/example/alpha/skills/new-skill/SKILL.md", []byte("# New\n"), 0o644)
	target := filepath.Join(project, ".tessl/plugins/example/alpha/skills/new-skill")
	link := filepath.Join(project, filepath.FromSlash(newNative))
	relative, err := filepath.Rel(filepath.Dir(link), target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(relative, link); err != nil {
		t.Fatal(err)
	}

	second, err := service.Migrate(context.Background(), project, Options{DryRun: true, CLIMappings: mappings})
	if err != nil {
		t.Fatal(err)
	}
	if !ownershipNames(second.TesslOwned, newNative) || ownershipNames(first.TesslOwned, newNative) {
		t.Fatalf("ownership was not reinventoried: first=%#v second=%#v", first.TesslOwned, second.TesslOwned)
	}
}

func ownershipNames(records []migrate.OwnershipRecord, path string) bool {
	for _, record := range records {
		if record.Path == path {
			return true
		}
	}
	return false
}

func TestMigrateDryRunWritesNothing(t *testing.T) {
	project := seedConsumer(t)
	before := hashTree(t, project)
	github := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("c", 40), archive: migrationPackageArchive(t)}
	application := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}
	stdout, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--dry-run", "--json", "--project", project, "--map", "example/alpha=github:example/alpha@latest")
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, `"dryRun":true`) || !strings.Contains(stdout, `"wrote":false`) {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if after := hashTree(t, project); !mapsEqual(before, after) {
		t.Fatalf("dry-run changed tree\nbefore=%v\nafter=%v", before, after)
	}
}

func TestFinalizeRequiresCurrentCoexistenceState(t *testing.T) {
	project := seedConsumer(t)
	github := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("d", 40), archive: migrationPackageArchive(t)}
	application := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}
	_, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--finalize", "--json", "--project", project, "--map", "example/alpha=github:example/alpha@latest")
	if exitCode != cli.ExitConflict || !strings.Contains(stderr, `"code":"finalization_blocked"`) {
		t.Fatalf("exit = %d, stderr = %q", exitCode, stderr)
	}
	if _, err := os.Stat(filepath.Join(project, dependency.ProjectFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("finalize wrote project state: %v", err)
	}
}

func TestEffectiveConfigDiffBlocksFinalization(t *testing.T) {
	project := seedConsumer(t)
	github := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("e", 40), archive: migrationPackageArchiveWithRule(t, "# Different\n")}
	application := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}
	stdout, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--dry-run", "--json", "--project", project, "--map", "example/alpha=github:example/alpha@latest")
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, `"reason":"body"`) || !strings.Contains(stdout, `"finalizationReady":false`) {
		t.Fatalf("dry-run exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	before := hashTree(t, project)
	_, stderr, exitCode = runCLI(t, application, "migrate", "tessl", "--finalize", "--json", "--project", project, "--map", "example/alpha=github:example/alpha@latest")
	if exitCode != cli.ExitConflict || !strings.Contains(stderr, `"code":"finalization_blocked"`) {
		t.Fatalf("finalize exit = %d, stderr = %q", exitCode, stderr)
	}
	if after := hashTree(t, project); !mapsEqual(before, after) {
		t.Fatalf("blocked finalize changed tree\nbefore=%v\nafter=%v", before, after)
	}
}

func TestOneUnmappedPackageBlocksWholeMigration(t *testing.T) {
	project := seedDualManifestConsumer(t)
	before := hashTree(t, project)
	github := &integrationGitHub{}
	application := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}
	_, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--dry-run", "--json", "--project", project)
	if exitCode != cli.ExitOperational || !strings.Contains(stderr, `"code":"unmapped_package"`) || !strings.Contains(stderr, "example/alpha") {
		t.Fatalf("exit = %d, stderr = %q", exitCode, stderr)
	}
	if github.latestCalls != 0 || github.resolveCalls != 0 || github.downloadCalls != 0 {
		t.Fatalf("unmapped package reached GitHub: %#v", github)
	}
	if after := hashTree(t, project); !mapsEqual(before, after) {
		t.Fatalf("unmapped migration changed tree\nbefore=%v\nafter=%v", before, after)
	}
}

func TestMappingConflictWritesNothing(t *testing.T) {
	project := seedDualManifestConsumer(t)
	writeFile(t, project, "mapping.yaml", []byte("schemaVersion: 1\npackages:\n  - from: example/alpha\n    source: github:one/alpha\n  - from: example/alpha\n    source: github:two/alpha\n"), 0o644)
	before := hashTree(t, project)
	github := &integrationGitHub{}
	application := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}
	_, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--dry-run", "--json", "--project", project, "--mapping-file", "mapping.yaml")
	if exitCode != cli.ExitOperational || !strings.Contains(stderr, `"code":"mapping_conflict"`) {
		t.Fatalf("exit = %d, stderr = %q", exitCode, stderr)
	}
	if github.latestCalls != 0 || github.resolveCalls != 0 || github.downloadCalls != 0 {
		t.Fatalf("mapping conflict reached GitHub: %#v", github)
	}
	if after := hashTree(t, project); !mapsEqual(before, after) {
		t.Fatalf("mapping conflict changed tree\nbefore=%v\nafter=%v", before, after)
	}
}

func TestDuplicateEffectWarningNamesBothCommands(t *testing.T) {
	report := migrate.MigrationReport{DryRun: true, Notes: []migrate.CoexistenceNote{{
		Code: "duplicate-effect", Event: "session-start", Tessl: "tessl hook run --event=session-start", ACR: ".claude/hooks/acr__example__alpha__session-start/session-start.sh",
	}}}
	text := migrate.FormatCoexistenceText(report)
	want := `WARNING duplicate-effect session-start: tessl hook run --event=session-start + ".claude/hooks/acr__example__alpha__session-start/session-start.sh"`
	if !strings.Contains(text, want) {
		t.Fatalf("text = %q, want %q", text, want)
	}
}

func TestTesslPluginPathNativeHookIsTesslOwned(t *testing.T) {
	project := t.TempDir()
	writeFile(t, project, ".tessl/plugins/example/alpha/hooks/stop.sh", []byte("#!/bin/sh\n"), 0o755)
	inventory := migrate.Report{Packages: []migrate.PackageReport{{TesslIdentity: "example/alpha", Artifacts: []migrate.ArtifactReport{{Kind: "hook", ID: "stop", Event: "stop"}}}}}
	owned := []byte(`{"hooks":{"Stop":[{"command":"bash","args":["${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/alpha/hooks/stop.sh"]}]}}`)
	if !pluginPathHook(owned, project, inventory) {
		t.Fatal("live plugin path hook was not claimed")
	}
	codex := []byte("[[hooks.Stop]]\ncommand = 'bash \".tessl/plugins/example/alpha/hooks/stop.sh\"'\n")
	if !pluginPathHook(codex, project, inventory) {
		t.Fatal("Codex plugin path hook was not claimed")
	}
	user := []byte(`{"hooks":{"Stop":[{"command":"./scripts/notify.sh --state .tessl/state.json"}]}}`)
	if pluginPathHook(user, project, inventory) {
		t.Fatal("unrelated user hook was claimed")
	}
	pluginArgument := []byte(`{"hooks":{"Stop":[{"command":"./scripts/notify.sh","args":["--reference",".tessl/plugins/example/alpha/hooks/stop.sh"]}]}}`)
	if pluginPathHook(pluginArgument, project, inventory) {
		t.Fatal("user hook argument naming a plugin script was claimed as the executable")
	}
	report := migrate.MigrationReport{}
	addDuplicateEffectNotes(&report, inventory, realize.Ledger{Targets: []realize.Target{{
		Path: ".claude/settings.json", Entries: []realize.Entry{{SourcePath: "hooks/stop.sh"}},
	}}})
	if len(report.Notes) != 1 || report.Notes[0].Code != "duplicate-effect" || report.Notes[0].Event != "stop" {
		t.Fatalf("duplicate-effect notes = %#v, want stop", report.Notes)
	}
}

func TestPluginTreeWithoutManifestIsNotTesslOwned(t *testing.T) {
	project := t.TempDir()
	writeFile(t, project, ".tessl/plugins/example/alpha/hooks/stop.sh", []byte("#!/bin/sh\n"), 0o755)
	content := []byte(`{"command":"bash","args":[".tessl/plugins/example/alpha/hooks/stop.sh"]}`)
	if pluginPathHook(content, project, migrate.Report{}) {
		t.Fatal("plugin tree without live tessl.json inventory was claimed")
	}
	_, err := newService(&migrationGitHub{}).Migrate(context.Background(), project, Options{})
	var migrationErr *Error
	if !errors.As(err, &migrationErr) || migrationErr.Code != "tessl_manifest_absent" {
		t.Fatalf("error = %#v", err)
	}
}

func TestGitignoredLockfileIsReported(t *testing.T) {
	project := t.TempDir()
	command := exec.Command("git", "init", "-q")
	command.Dir = project
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	writeFile(t, project, ".gitignore", []byte(".agents/\n"), 0o644)
	report := migrate.MigrationReport{}
	if err := addGitignoreNotes(project, &report); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, note := range report.Notes {
		if note.Code == "gitignored_state" && note.Path == dependency.LockFilename && strings.HasSuffix(note.IgnoredBy, ".gitignore:1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("notes = %#v", report.Notes)
	}
}

func TestGitignoreNotesParseOnlySuccessfulStdout(t *testing.T) {
	project := t.TempDir()
	if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Run("success", func(t *testing.T) {
		report := migrate.MigrationReport{}
		err := addGitignoreNotesWith(project, &report, func(_ string, target string) ([]byte, []byte, error) {
			return []byte(".gitignore:7:*.yaml\t" + target + "\n"), []byte("warning: ignored configuration warning\n"), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Notes) != 5 {
			t.Fatalf("notes = %#v, want one per target", report.Notes)
		}
		for _, note := range report.Notes {
			if note.IgnoredBy != ".gitignore:7" {
				t.Fatalf("ignoredBy = %q, want stdout source only", note.IgnoredBy)
			}
		}
	})
	t.Run("failure", func(t *testing.T) {
		err := addGitignoreNotesWith(project, &migrate.MigrationReport{}, func(string, string) ([]byte, []byte, error) {
			return []byte("stdout must not become a diagnostic\n"), []byte("fatal: repository unavailable\n"), errors.New("exit status 128")
		})
		if err == nil || !strings.Contains(err.Error(), "fatal: repository unavailable") || strings.Contains(err.Error(), "stdout must not") {
			t.Fatalf("error = %v, want stderr-only diagnostic", err)
		}
	})
}

func TestCoexistenceReportingReturnsUnexpectedReadErrors(t *testing.T) {
	t.Run("Tessl host", func(t *testing.T) {
		project := t.TempDir()
		if err := os.Mkdir(filepath.Join(project, "AGENTS.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := addTesslHostOwnership(project, migrate.Report{}, &migrate.MigrationReport{})
		if err == nil || !strings.Contains(err.Error(), "AGENTS.md") {
			t.Fatalf("error = %v, want AGENTS.md read failure", err)
		}
	})

	t.Run("Git check-ignore", func(t *testing.T) {
		project := t.TempDir()
		if err := os.Mkdir(filepath.Join(project, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := addGitignoreNotes(project, &migrate.MigrationReport{})
		if err == nil || !strings.Contains(err.Error(), "Git ignore status") {
			t.Fatalf("error = %v, want git check-ignore failure", err)
		}
	})
}

func TestSourceNotAPackageIsNamed(t *testing.T) {
	cause := errors.New("validate downloaded github:example/pkg package: open agent-plugin.yaml: file does not exist")
	var migrationErr *Error
	err := classifyResolutionError("github:example/pkg", cause)
	const remedy = "complete producer stage 0: run 'acr migrate tessl-plugin' in the producer repository, publish a stable release with 'acr publish', then re-run 'acr migrate tessl'"
	const message = `"github:example/pkg" is not an ACR package: validate downloaded github:example/pkg package: open agent-plugin.yaml: file does not exist; ` + remedy
	if !errors.As(err, &migrationErr) || migrationErr.Code != "source_not_a_package" || migrationErr.Message != message || strings.Contains(migrationErr.Message, `\`) || migrationErr.Remedy != remedy || !errors.Is(err, cause) {
		t.Fatalf("error = %#v", err)
	}
}

func TestUnclaimedNativeSiblingsAreNeverPlannedOrWritten(t *testing.T) {
	project := seedConsumer(t)
	writeFile(t, project, ".claude/skills/operator-skill/SKILL.md", []byte("# Operator\n"), 0o640)
	writeFile(t, project, ".cursor/rules/operator.mdc", []byte("operator\n"), 0o600)
	operatorSkill := filepath.Join(project, ".claude/skills/operator-skill/SKILL.md")
	operatorRule := filepath.Join(project, ".cursor/rules/operator.mdc")
	beforeSkill, err := os.ReadFile(operatorSkill)
	if err != nil {
		t.Fatal(err)
	}
	beforeRule, err := os.ReadFile(operatorRule)
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("b", 40)
	github := &integrationGitHub{release: dependency.Release{ID: 7, Tag: "v1.0.0"}, commit: commit, archive: migrationPackageArchive(t)}
	mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
	if err != nil {
		t.Fatal(err)
	}
	report, err := newService(github).Migrate(context.Background(), project, Options{CLIMappings: mappings})
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range report.Plan.Operations {
		if operation.Path == ".claude/skills/operator-skill/SKILL.md" || operation.Path == ".cursor/rules/operator.mdc" {
			t.Fatalf("unclaimed sibling was planned: %#v", operation)
		}
	}
	assertFileBytes(t, operatorSkill, beforeSkill)
	assertFileBytes(t, operatorRule, beforeRule)
}

func TestReportOwnershipPartitionIsExhaustive(t *testing.T) {
	report := migrate.MigrationReport{
		ToolOwned:  []migrate.OwnershipRecord{{Path: "AGENTS.md", Kind: "managed-span", ID: "acr"}},
		TesslOwned: []migrate.OwnershipRecord{{Path: "AGENTS.md", Kind: "managed-span", ID: "tessl-managed"}},
		Unmanaged:  []migrate.OwnershipRecord{{Path: "AGENTS.md", Kind: "fragment", ID: "prefix"}},
	}
	if err := validateOwnershipPartition(report); err != nil {
		t.Fatal(err)
	}
	report.Unmanaged = append(report.Unmanaged, report.ToolOwned[0])
	if err := validateOwnershipPartition(report); err == nil {
		t.Fatal("duplicate surface member was accepted in two ownership buckets")
	}
}

func migrationPackageArchive(t *testing.T) []byte {
	return migrationPackageArchiveWithRule(t, "# Always\n")
}

func migrationPackageArchiveWithRule(t *testing.T, ruleBody string) []byte {
	t.Helper()
	manifest := "schemaVersion: 1\nname: example/alpha\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/alpha\nartifacts:\n  rules:\n    - id: always-rule\n      path: rules/always-rule.md\n      activation:\n        mode: always\n  skills:\n    - id: review-change\n      path: skills/review-change\n  hooks:\n    - id: session-start\n      event: session-start\n      path: hooks/session-start.sh\n"
	files := map[string]struct {
		content string
		mode    int64
	}{
		"agent-plugin.yaml":             {manifest, 0o644},
		"rules/always-rule.md":          {"---\nalwaysApply: true\n---\n" + ruleBody, 0o644},
		"skills/review-change/SKILL.md": {"# Review\n", 0o644},
		"hooks/session-start.sh":        {"#!/bin/sh\necho start\n", 0o755},
	}
	var encoded bytes.Buffer
	gzipWriter := gzip.NewWriter(&encoded)
	tarWriter := tar.NewWriter(gzipWriter)
	for name, file := range files {
		data := []byte(file.content)
		header := &tar.Header{Name: "example-alpha-commit/" + name, Mode: file.mode, Size: int64(len(data)), Typeflag: tar.TypeReg}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func tesslSurface(t *testing.T, root string) map[string]string {
	t.Helper()
	all := hashTree(t, root)
	result := make(map[string]string)
	for name, digest := range all {
		if name == "tessl.json" || strings.HasPrefix(name, ".tessl/") || strings.Contains(name, "/tessl__") {
			result[name] = digest
		}
	}
	return result
}

func assertFileBytes(t *testing.T, filename string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s changed\ngot=%q\nwant=%q", filename, got, want)
	}
}

// TestStaleAgentLedgerEntryIsRemovedByMigration proves that detected agents
// are treated as the full desired selection: a ledger entry for an agent absent
// from the detected Tessl set is removed by migration, not carried forward.
// This is the regression test for ACR #54.
func TestStaleAgentLedgerEntryIsRemovedByMigration(t *testing.T) {
	project := seedConsumer(t)
	github := &integrationGitHub{
		release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("a", 40),
		archive: migrationPackageArchive(t),
	}
	mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
	if err != nil {
		t.Fatal(err)
	}
	service := newService(github)

	// First migration run: establish coexistence state with claude-code only.
	first, err := service.Migrate(context.Background(), project, Options{CLIMappings: mappings})
	if err != nil || !first.Wrote {
		t.Fatalf("first migration: err=%v wrote=%t", err, first.Wrote)
	}

	// The claude-code skill output created by the first run must exist.
	claudeSkill := ".claude/skills/acr__example__alpha__review-change/SKILL.md"
	if _, err := os.Lstat(filepath.Join(project, filepath.FromSlash(claudeSkill))); err != nil {
		t.Fatalf("claude-code skill output not created: %v", err)
	}

	// Inject a stale codex ledger entry and its output file. This simulates a
	// previous acr realize --agent codex subset run that left codex entries in
	// the ledger even though codex is absent from the detected Tessl agent set.
	// The hook path is used rather than .codex/skills/ to avoid triggering
	// codex detection in the subsequent inventory scan.
	staleContent := []byte("#!/bin/sh\necho stale\n")
	staleSum := sha256.Sum256(staleContent)
	staleHash := "sha256:" + hex.EncodeToString(staleSum[:])
	staleFile := ".codex/hooks/acr__example__alpha__session-start/session-start.sh"
	writeFile(t, project, staleFile, staleContent, 0o755)

	state, _, err := dependency.LoadStateFiles(project)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	ledger.Targets = append(ledger.Targets, realize.Target{
		Path:       staleFile,
		Mode:       0o755,
		Ownership:  realize.OwnershipGenerated,
		OutputHash: staleHash,
		Entries: []realize.Entry{{
			Source:         "github:example/alpha",
			ArtifactID:     "session-start",
			ArtifactKind:   realize.ArtifactFile,
			SourcePath:     "hooks/session-start.sh",
			Adapter:        "codex",
			AdapterVersion: "1.1.0",
			ManagedHash:    staleHash,
		}},
	})
	encodedLedger, err := realize.EncodeLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	state.Lock.Realization = encodedLedger
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}

	// Second migration run: stale codex entry must be cleaned up because
	// detected agents (claude-code only) are the full desired selection.
	second, err := service.Migrate(context.Background(), project, Options{CLIMappings: mappings})
	if err != nil {
		t.Fatalf("second migration: %v", err)
	}

	// The stale codex skill output must be gone.
	if _, err := os.Lstat(filepath.Join(project, filepath.FromSlash(staleFile))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale codex output survived migration: %v", err)
	}

	// The claude-code skill output must still exist.
	if _, err := os.Lstat(filepath.Join(project, filepath.FromSlash(claudeSkill))); err != nil {
		t.Fatalf("claude-code output was unexpectedly removed: %v", err)
	}

	// The second run's plan must include removal of the stale codex file.
	removed := false
	for _, op := range second.Plan.Operations {
		if op.Kind == "remove" && op.Path == staleFile {
			removed = true
		}
	}
	if !removed {
		t.Fatalf("second migration plan has no removal of stale codex output: %#v", second.Plan.Operations)
	}
}
