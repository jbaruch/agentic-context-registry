package migrateapp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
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

type cacheIntegrationGitHub struct{ *integrationGitHub }

func (github cacheIntegrationGitHub) ArchiveAccessible(_ context.Context, _ dependency.Repository, commit string) bool {
	return commit == github.commit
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
			got, _, release, reused, err := service.resolveMapping(context.Background(), dependency.State{}, migrate.Mapping{
				From: "example/pkg", Source: "github:example/pkg", Requested: "1.2.3", TesslVersion: "1.2.3",
			})
			if test.code == "" {
				if err != nil || reused || got != test.want || release == nil || release.Tag != test.want {
					t.Fatalf("resolveMapping() = %q, release=%+v, reused=%t, err=%v; want %q", got, release, reused, err, test.want)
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
	t.Setenv("ACR_STATE_HOME", filepath.Join(t.TempDir(), "cache"))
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
	service := newService(cacheIntegrationGitHub{github})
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
	projectTree := hashTreeWithModes(t, project)
	second, err := newService(cacheIntegrationGitHub{github}).Migrate(context.Background(), project, Options{CLIMappings: mappings})
	if err != nil {
		t.Fatal(err)
	}
	if second.Wrote || github.latestCalls != latestCalls || github.resolveCalls != resolveCalls || github.downloadCalls != downloadCalls {
		t.Fatalf("second apply wrote=%t, calls latest=%d resolve=%d download=%d; want no writes, mutable resolution or downloads", second.Wrote, github.latestCalls-latestCalls, github.resolveCalls-resolveCalls, github.downloadCalls-downloadCalls)
	}
	if after := hashTreeWithModes(t, project); !mapsEqual(projectTree, after) {
		t.Fatal("converged apply changed the project tree")
	}
	assertFileBytes(t, filepath.Join(project, dependency.ProjectFilename), projectBytes)
	assertFileBytes(t, filepath.Join(project, dependency.LockFilename), lockBytes)

	cacheTree := hashTreeWithModes(t, os.Getenv("ACR_STATE_HOME"))
	readOnly := newService(cacheIntegrationGitHub{github})
	if _, err := readOnly.Migrate(context.Background(), project, Options{CLIMappings: mappings, DryRun: true}); err != nil {
		t.Fatal(err)
	}
	if report, err := readOnly.Migrate(context.Background(), project, Options{CLIMappings: mappings, DryRun: true, Finalize: true}); err != nil || report.Wrote {
		t.Fatalf("warm finalization preview wrote=%t, err=%v", report.Wrote, err)
	}
	for _, mode := range []realize.Mode{realize.ModeDryRun, realize.ModeCheck} {
		if _, err := readOnly.realizer.Run(context.Background(), project, nil, mode); err != nil {
			t.Fatal(err)
		}
	}
	if after := hashTreeWithModes(t, os.Getenv("ACR_STATE_HOME")); !mapsEqual(cacheTree, after) || github.downloadCalls != downloadCalls {
		t.Fatal("warm previews or check changed the cache or downloaded an archive")
	}

	t.Setenv("ACR_STATE_HOME", filepath.Join(t.TempDir(), "missing-cache"))
	for _, mode := range []realize.Mode{realize.ModeDryRun, realize.ModeCheck} {
		if _, err := readOnly.realizer.Run(context.Background(), project, nil, mode); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(os.Getenv("ACR_STATE_HOME")); !errors.Is(err, os.ErrNotExist) || github.downloadCalls != downloadCalls+2 {
		t.Fatalf("cold realization previews: cache stat=%v, downloads=%d, want no cache and two downloads", err, github.downloadCalls-downloadCalls)
	}
	if report, err := readOnly.Migrate(context.Background(), project, Options{CLIMappings: mappings, DryRun: true, Finalize: true}); err != nil || report.Wrote {
		t.Fatalf("cold finalization preview wrote=%t, err=%v", report.Wrote, err)
	}
	if _, err := os.Stat(os.Getenv("ACR_STATE_HOME")); !errors.Is(err, os.ErrNotExist) || github.downloadCalls <= downloadCalls+2 {
		t.Fatalf("cold finalization preview: cache stat=%v, downloads=%d", err, github.downloadCalls-downloadCalls)
	}
	if after := hashTreeWithModes(t, project); !mapsEqual(projectTree, after) {
		t.Fatal("previews or check changed the project tree")
	}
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
	cacheRoot := filepath.Join(t.TempDir(), "missing-cache")
	t.Setenv("ACR_STATE_HOME", cacheRoot)
	project := seedConsumer(t)
	before := hashTree(t, project)
	github := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("c", 40), archive: migrationPackageArchive(t)}
	application := &Application{service: newService(cacheIntegrationGitHub{github}), fallback: cli.UnavailableApplication{}}
	stdout, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--dry-run", "--json", "--project", project, "--map", "example/alpha=github:example/alpha@latest")
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, `"dryRun":true`) || !strings.Contains(stdout, `"wrote":false`) {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if after := hashTree(t, project); !mapsEqual(before, after) {
		t.Fatalf("dry-run changed tree\nbefore=%v\nafter=%v", before, after)
	}
	if _, err := os.Stat(cacheRoot); !errors.Is(err, os.ErrNotExist) || github.downloadCalls == 0 {
		t.Fatalf("cold migration preview cache stat=%v downloads=%d, want no cache and a download", err, github.downloadCalls)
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

func TestTesslPluginPathNativeHookIsTesslOwned(t *testing.T) {
	project := t.TempDir()
	writeFile(t, project, ".tessl/plugins/example/alpha/hooks/stop.sh", []byte("#!/bin/sh\n"), 0o755)
	inventory := migrate.Report{Packages: []migrate.PackageReport{{TesslIdentity: "example/alpha", Artifacts: []migrate.ArtifactReport{{Kind: "hook", ID: "stop", Event: "stop"}}}}}
	claudeHost := finalizationConfig{format: adapter.ConfigJSON, agent: "claude-code"}
	codexHost := finalizationConfig{format: adapter.ConfigTOML, agent: "codex"}
	owned := []byte(`{"hooks":{"Stop":[{"command":"bash","args":["${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/alpha/hooks/stop.sh"]}]}}`)
	if _, script := claudeHost.tesslHookOwnership(owned, project, inventory); !script {
		t.Fatal("live plugin path hook was not claimed")
	}
	codex := []byte("[[hooks.Stop]]\ncommand = 'bash \".tessl/plugins/example/alpha/hooks/stop.sh\"'\n")
	if _, script := codexHost.tesslHookOwnership(codex, project, inventory); !script {
		t.Fatal("Codex plugin path hook was not claimed")
	}
	withArgument := []byte(`{"hooks":{"Stop":[{"command":"bash \"${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/alpha/hooks/stop.sh\" session-end"}]}}`)
	if _, script := claudeHost.tesslHookOwnership(withArgument, project, inventory); !script {
		t.Fatal("quoted plugin path with a literal argument was not claimed")
	}
	user := []byte(`{"hooks":{"Stop":[{"command":"./scripts/notify.sh --state .tessl/state.json"}]}}`)
	if _, script := claudeHost.tesslHookOwnership(user, project, inventory); script {
		t.Fatal("unrelated user hook was claimed")
	}
	pluginArgument := []byte(`{"hooks":{"Stop":[{"command":"./scripts/notify.sh","args":["--reference",".tessl/plugins/example/alpha/hooks/stop.sh"]}]}}`)
	if _, script := claudeHost.tesslHookOwnership(pluginArgument, project, inventory); script {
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

	writeFile(t, project, ".gitignore", []byte(".agents/*\n"), 0o644)
	writeFile(t, project, ".agents/.gitignore", []byte("# BEGIN ACR LOCK POLICY\n!/registry.lock\n# END ACR LOCK POLICY\n"), 0o644)
	report = migrate.MigrationReport{}
	if err := addGitignoreNotes(project, &report); err != nil {
		t.Fatal(err)
	}
	for _, note := range report.Notes {
		if note.Code == "gitignored_state" && note.Path == dependency.LockFilename {
			t.Fatalf("re-included lock was reported as ignored: %+v", note)
		}
	}
}

func TestCoexistenceReportingReturnsUnexpectedReadErrors(t *testing.T) {
	t.Run("Tessl host", func(t *testing.T) {
		project := t.TempDir()
		if err := os.Mkdir(filepath.Join(project, "AGENTS.md"), 0o755); err != nil {
			t.Fatal(err)
		}
		err := addTesslHostOwnership(project, migrate.Report{}, &ownershipBucket{})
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
	const remedy = "complete producer stage 0: run 'acr migrate tessl-plugin' in the producer repository, publish a stable release with 'acr publish', then repeat the original acr migrate tessl command"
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

func TestReportOwnershipDeduplicatesExactRecordsAndPreservesOrder(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "AGENTS.md"), []byte("<!-- tessl-managed -->\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	first := migrate.PathRecord{Path: "a.txt", Reason: "z reason"}
	second := migrate.PathRecord{Path: "a.txt", Reason: "a reason"}
	laterPath := migrate.PathRecord{Path: "z.txt", Reason: "other path"}
	inventory := migrate.Report{
		Unmapped:  []migrate.PathRecord{laterPath, first, second, first},
		Preserved: []migrate.PathRecord{laterPath, first, first, second},
	}
	operation := realize.Operation{Kind: realize.OperationCreate, Path: "generated.txt"}
	result := realizeapp.Result{Plan: realize.Plan{
		Operations: []realize.Operation{operation, operation},
		NextLedger: realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion},
	}}
	report, err := newService(vendorPanicRemote{}).buildReport(context.Background(), project, inventory, nil, dependency.State{}, result, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, bucket := range []struct {
		name      string
		got, want []migrate.OwnershipRecord
	}{
		{"toolOwned", report.ToolOwned, []migrate.OwnershipRecord{
			{Path: dependency.LockFilename, Kind: "state"},
			{Path: dependency.ProjectFilename, Kind: "state"},
			{Path: "generated.txt", Kind: "path"},
		}},
		{"tesslOwned", report.TesslOwned, []migrate.OwnershipRecord{
			{Path: "AGENTS.md", Kind: "managed-span", ID: "tessl-managed"},
			{Path: first.Path, Kind: "path", Reason: first.Reason},
			{Path: second.Path, Kind: "path", Reason: second.Reason},
			{Path: "tessl.json", Kind: "manifest"},
			{Path: laterPath.Path, Kind: "path", Reason: laterPath.Reason},
		}},
		{"unmanaged", report.Unmanaged, []migrate.OwnershipRecord{
			{Path: first.Path, Kind: "fragment", Reason: first.Reason},
			{Path: second.Path, Kind: "fragment", Reason: second.Reason},
			{Path: laterPath.Path, Kind: "fragment", Reason: laterPath.Reason},
		}},
	} {
		if !slices.Equal(bucket.got, bucket.want) {
			t.Errorf("%s = %#v, want %#v", bucket.name, bucket.got, bucket.want)
		}
	}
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
	return migrationArchiveWithHook(t, ruleBody, manifest, "hooks/session-start.sh")
}

func migrationArchiveWithHook(t *testing.T, ruleBody, manifest, scriptPath string) []byte {
	t.Helper()
	files := map[string]struct {
		content string
		mode    int64
	}{
		"agent-plugin.yaml":             {manifest, 0o644},
		"rules/always-rule.md":          {"---\nalwaysApply: true\n---\n" + ruleBody, 0o644},
		"skills/review-change/SKILL.md": {"# Review\n", 0o644},
		scriptPath:                      {"#!/bin/sh\necho start\n", 0o755},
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

func TestFinalizeHookInvocation(t *testing.T) {
	const script = "skills/release/native-hook.sh"
	for _, tc := range []struct {
		name, endArg, extraTesslArg, extraACRArg, matcher string
		omitClaudeEnd                                     bool
		want                                              string
	}{
		{name: "equivalent", endArg: "session-end"},
		{name: "different argument", endArg: "different", want: "argument"},
		{name: "two invocations", endArg: "session-end", extraTesslArg: "format", extraACRArg: "format"},
		{name: "missing on selected agent", endArg: "session-end", omitClaudeEnd: true, want: "ambiguous-artifact"},
		{name: "restricted matcher", endArg: "session-end", matcher: "compact", want: "unsupported-artifact"},
		{name: "duplicate registration", endArg: "session-end", extraACRArg: "session-start", want: "registration-count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := seedConsumer(t)
			selectReviewedMigrationPolicy(t, project)
			base := ".tessl/plugins/example/alpha/"
			writeFile(t, project, base+script, []byte("#!/bin/sh\necho start\n"), 0755)
			command := func(arg string) map[string]any {
				return map[string]any{"type": "command", "command": "bash", "args": []string{"${TESSL_PLUGIN_DIR}/" + script, arg}}
			}
			start := []any{command("session-start")}
			if tc.extraTesslArg != "" {
				start = append(start, command(tc.extraTesslArg))
			}
			nativeGroup := func(arg string) []any {
				return []any{map[string]any{"hooks": []any{map[string]any{
					"type": "command", "command": `bash "${TESSL_PLUGIN_DIR}/` + script + `" ` + arg,
				}}}}
			}
			claude := map[string]any{"SessionStart": nativeGroup("session-start")}
			if !tc.omitClaudeEnd {
				claude["SessionEnd"] = nativeGroup("session-end")
			}
			writeJSON(t, project, base+".tessl-plugin/plugin.json", map[string]any{
				"name": "example/alpha", "version": "1.0.0",
				"rules": []string{"rules/always-rule.md"}, "skills": []string{"skills/review-change"},
				"hooks": map[string]any{"SessionStart": []any{map[string]any{"matcher": tc.matcher, "hooks": start}}},
				"nativeHooks": map[string]any{"claude-code": claude, "cursor": map[string]any{
					"sessionEnd": []any{map[string]any{"command": `bash "${TESSL_PLUGIN_DIR}/skills/release/native-hook.sh" session-end`}},
				}},
			})
			manifest := `schemaVersion: 1
name: example/alpha
version: 1.0.0
source:
  repository: https://github.com/example/alpha
artifacts:
  rules:
    - id: always-rule
      path: rules/always-rule.md
      activation: {mode: always}
  skills:
    - id: review-change
      path: skills/review-change
  hooks:
    - id: coding-session-start
      path: ` + script + `
      event: session-start
      args: [session-start]
    - id: native-hook
      path: ` + script + `
      event: session-end
      args: [` + tc.endArg + `]
`
			if tc.extraACRArg != "" {
				manifest += "    - id: second-start\n      path: " + script + "\n      event: session-start\n      args: [" + tc.extraACRArg + "]\n"
			}
			github := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("a", 40), archive: migrationArchiveWithHook(t, "# Always\n", manifest, script)}
			app := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}
			if _, stderr, code := runCLI(t, app, reviewedArgs(project)...); code != 0 {
				t.Fatal(stderr)
			}
			_, stderr, code := runCLI(t, app, reviewedArgs(project, "--finalize")...)
			if tc.want == "" {
				if code != 0 {
					t.Fatal(stderr)
				}
				return
			}
			if code != cli.ExitConflict {
				t.Fatalf("finalize exit %d, want conflict: %s", code, stderr)
			}
			report := decodeAcceptanceEnvelope(t, stderr).Result
			switch tc.want {
			case "registration-count":
				if len(report.EffectiveDiffs) != 1 || report.EffectiveDiffs[0].Reason != tc.want {
					t.Fatalf("differences: %+v", report.EffectiveDiffs)
				}
				return
			case "ambiguous-artifact", "unsupported-artifact":
				for _, blocker := range report.Blockers {
					if blocker.Code == tc.want && blocker.Kind == "hook" {
						return
					}
				}
				t.Fatalf("blockers: %+v", report.Blockers)
			}
			if len(report.EffectiveDiffs) != 2 {
				t.Fatalf("different invocation: %+v", report.EffectiveDiffs)
			}
			for _, diff := range report.EffectiveDiffs {
				want := migrate.DiffMissingInACR
				if strings.Contains(diff.ID, `"different"`) {
					want = migrate.DiffMissingInTessl
				}
				if !strings.Contains(diff.ID, script) || diff.Reason != want {
					t.Fatalf("difference: %+v", diff)
				}
			}
		})
	}
}

// The merge guard of coding-policy v0.10.121 in direct command form: Claude
// Code and Codex declare it with a Bash matcher, and the ACR package with
// tool: shell.
func TestFinalizeShellToolHook(t *testing.T) {
	const script = "skills/release/hooks/merge-guard.py"
	for _, tc := range []struct {
		name, matcher, tool string
		want                string
	}{
		{name: "Bash matcher and shell tool", matcher: "Bash", tool: "\n      tool: shell"},
		{name: "Bash matcher without tool", matcher: "Bash", want: "different"},
		{name: "other matcher", matcher: "Edit", tool: "\n      tool: shell", want: "unsupported-artifact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := seedConsumer(t)
			selectReviewedMigrationPolicy(t, project)
			base := ".tessl/plugins/example/alpha/"
			writeFile(t, project, base+script, []byte("#!/bin/sh\necho start\n"), 0755)
			guard := []any{map[string]any{"matcher": tc.matcher, "hooks": []any{map[string]any{
				"type": "command", "command": `"${TESSL_PLUGIN_DIR}/` + script + `"`,
			}}}}
			writeJSON(t, project, base+".tessl-plugin/plugin.json", map[string]any{
				"name": "example/alpha", "version": "1.0.0",
				"rules": []string{"rules/always-rule.md"}, "skills": []string{"skills/review-change"},
				"nativeHooks": map[string]any{
					"claude-code": map[string]any{"PreToolUse": guard},
					"codex":       map[string]any{"PreToolUse": guard},
				},
			})
			manifest := `schemaVersion: 3
name: example/alpha
version: 1.0.0
source:
  repository: https://github.com/example/alpha
artifacts:
  rules:
    - id: always-rule
      path: rules/always-rule.md
      activation: {mode: always}
  skills:
    - id: review-change
      path: skills/review-change
  hooks:
    - id: coding-merge-guard
      path: ` + script + `
      event: pre-tool-use` + tc.tool + `
`
			github := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("a", 40), archive: migrationArchiveWithHook(t, "# Always\n", manifest, script)}
			app := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}
			stdout, stderr, code := runCLI(t, app, reviewedArgs(project)...)
			if code != 0 {
				t.Fatal(stderr)
			}
			if tc.want == "" && strings.Contains(stdout, `"id":"hook"`) {
				t.Fatalf("report labels the guard as hook: %s", stdout)
			}
			_, stderr, code = runCLI(t, app, reviewedArgs(project, "--finalize")...)
			if tc.want == "" {
				if code != 0 {
					t.Fatal(stderr)
				}
				return
			}
			if code != cli.ExitConflict {
				t.Fatalf("finalize exit %d, want conflict: %s", code, stderr)
			}
			report := decodeAcceptanceEnvelope(t, stderr).Result
			if tc.want == "unsupported-artifact" {
				for _, blocker := range report.Blockers {
					if blocker.Code == tc.want && blocker.Kind == "hook" && strings.Contains(blocker.ID, "merge-guard") {
						return
					}
				}
				t.Fatalf("blockers: %+v", report.Blockers)
			}
			if len(report.EffectiveDiffs) != 2 {
				t.Fatalf("differences: %+v", report.EffectiveDiffs)
			}
			for _, diff := range report.EffectiveDiffs {
				want := migrate.DiffMissingInTessl
				if strings.HasSuffix(diff.ID, " tool=shell") {
					want = migrate.DiffMissingInACR
				}
				if !strings.Contains(diff.ID, script) || diff.Reason != want {
					t.Fatalf("difference: %+v", diff)
				}
			}
		})
	}
}
