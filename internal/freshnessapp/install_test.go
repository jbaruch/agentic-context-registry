package freshnessapp

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adaptertest"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
)

type heldGitHub struct {
	candidate     string
	downloadCalls int
}

func (github *heldGitHub) LatestRelease(context.Context, dependency.Repository) (dependency.Release, error) {
	return dependency.Release{ID: 2, Tag: "v2.0.0"}, nil
}

func (github *heldGitHub) ReleaseByTag(context.Context, dependency.Repository, string) (dependency.Release, error) {
	return dependency.Release{}, errors.New("unexpected exact release lookup")
}

func (github *heldGitHub) ResolveCommit(context.Context, dependency.Repository, string) (string, error) {
	return github.candidate, nil
}

func (github *heldGitHub) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	github.downloadCalls++
	return nil, errors.New("held release must not download")
}

func (github *heldGitHub) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	return nil, errors.New("held release must not download metadata")
}

type fakeReconciler struct {
	calls    int
	versions []dependency.VersionChange
	err      error
}

func (reconciler *fakeReconciler) ReconcileForFreshness(_ context.Context, project string, apply func(*os.Root, dependency.State, []realize.StateFile) error) (dependency.ChangeResult, error) {
	reconciler.calls++
	if reconciler.err != nil {
		return dependency.ChangeResult{}, reconciler.err
	}

	root, err := os.OpenRoot(project)
	if err != nil {
		return dependency.ChangeResult{}, err
	}
	defer root.Close()
	state, before, err := dependency.LoadRootStateForEdit(root)
	if err != nil {
		return dependency.ChangeResult{}, err
	}
	return dependency.ChangeResult{Changed: true, Versions: reconciler.versions}, apply(root, state, before)
}

type fakeRealizer struct {
	calls  int
	result realizeapp.Result
	err    error
}

func (realizer *fakeRealizer) ApplyReconciled(context.Context, *os.Root, dependency.State, []realize.StateFile) (realizeapp.Result, error) {
	realizer.calls++
	return realizer.result, realizer.err
}

func TestInstallModeRestartRequiredFromPlan(t *testing.T) {
	t.Parallel()

	previous := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{{
		Path: "AGENTS.md", Entries: []realize.Entry{{Adapter: "codex"}},
	}}}
	tests := []struct {
		name string
		plan realize.Plan
		want []string
	}{
		{name: "hook config", plan: realize.Plan{Operations: []realize.Operation{{Kind: realize.OperationMerge, Path: ".claude/settings.json"}}}, want: []string{"claude-code"}},
		{name: "package content", plan: realize.Plan{Operations: []realize.Operation{{Kind: realize.OperationUpdate, Path: ".cursor/skills/example/SKILL.md"}}}, want: []string{"cursor"}},
		{name: "shared removal", plan: realize.Plan{Operations: []realize.Operation{{Kind: realize.OperationRemove, Path: "AGENTS.md"}}}, want: []string{"codex"}},
		{name: "ledger only", plan: realize.Plan{LedgerChanged: true}, want: nil},
		{name: "preserve only", plan: realize.Plan{Operations: []realize.Operation{{Kind: realize.OperationPreserve, Path: ".codex/config.toml"}}}, want: nil},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := affectedAgents(realizeapp.Result{Plan: test.plan}, previous)
			if strings.Join(got, ",") != strings.Join(test.want, ",") {
				t.Fatalf("affectedAgents() = %#v, want %#v", got, test.want)
			}
		})
	}

	// One positive row through the runner proves the plan's restart reaches the
	// result and its notice.
	project := t.TempDir()
	writeFreshnessProjectState(t, project)
	realizer := &fakeRealizer{result: realizeapp.Result{
		Agents: []string{"claude-code", "cursor"},
		Plan:   realize.Plan{Operations: []realize.Operation{{Kind: realize.OperationMerge, Path: ".claude/settings.json"}}},
	}}
	result, err := NewRunner(freshness.Store{BaseDirectory: t.TempDir()}, func() time.Time { return runnerNow }, &fakeOutdatedChecker{}).
		WithInstall(&fakeReconciler{}, realizer).
		Run(context.Background(), project, freshness.PolicyInstall)
	if err != nil {
		t.Fatal(err)
	}
	if !result.RestartRequired || len(result.Agents) != 2 || len(result.RestartAgents) != 1 || result.RestartAgents[0] != "claude-code" ||
		len(result.Notices) == 0 || result.Notices[0].Code != CodeRestartRequired {
		t.Fatalf("result = %#v, want a restart notice for claude-code only", result)
	}
	// Files changed without a version change, so the notice names only agents.
	if want := "Restart affected agents to load freshness changes: claude-code."; result.Notices[0].Message != want || len(result.Versions) != 0 {
		t.Fatalf("notice = %q, versions = %v, want %q and no versions", result.Notices[0].Message, result.Versions, want)
	}
}

func TestRestartIncludesCursorBorrowingClaudeSkillsAndRootRules(t *testing.T) {
	t.Setenv("CURSOR_USER_DATA_DIR", t.TempDir())
	agents := []string{"claude-code", "cursor"}
	result := realizeapp.Result{Agents: agents, SkillLayout: (adapter.Selection{Agents: agents}).SkillLayout(t.Context())}
	for _, file := range []string{".claude/skills/demo/run.sh", "AGENTS.md"} {
		result.Plan = realize.Plan{Operations: []realize.Operation{{Kind: realize.OperationUpdate, Path: file}}}
		previous := realize.Ledger{Targets: []realize.Target{{Path: file, Entries: []realize.Entry{{Adapter: "claude-code"}}}}}
		previous.Targets = append(previous.Targets, realize.Target{Path: ".claude/skills/demo/SKILL.md"})
		if got := strings.Join(affectedAgents(result, previous), ","); got != "claude-code,cursor" {
			t.Fatalf("agents affected by %s: %s", file, got)
		}
	}
}

func TestRestartUsesWinningSkillAndUnchangedRuleImport(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	agents := []string{"claude-code", "codex", "cursor"}
	result := realizeapp.Result{Agents: agents, SkillLayout: (adapter.Selection{Agents: agents}).SkillLayout(t.Context())}
	previous := realize.Ledger{Targets: []realize.Target{
		{Path: ".claude/skills/demo/SKILL.md"}, {Path: ".codex/skills/demo/SKILL.md"}, {Path: ".cursor/skills/demo/SKILL.md"},
		{Path: "AGENTS.md", Entries: []realize.Entry{{Adapter: "codex"}}},
		{Path: "CLAUDE.md", Entries: []realize.Entry{{Source: adapter.ProjectBlockSource, Adapter: "claude-code", ArtifactID: "shared-rule-import"}}},
	}}
	for path, want := range map[string]string{".claude/skills/demo/run.sh": "claude-code", "AGENTS.md": "claude-code,codex,cursor"} {
		result.Plan = realize.Plan{NextLedger: previous, Operations: []realize.Operation{{Kind: realize.OperationUpdate, Path: path}}}
		if got := strings.Join(affectedAgents(result, previous), ","); got != want {
			t.Fatalf("agents affected by %s: %s, want %s", path, got, want)
		}
	}
	result.SkillAliases = map[string]map[string]string{"demo": {".grok/skills": ".claude/skills"}}
	result.Plan = realize.Plan{NextLedger: previous, Operations: []realize.Operation{{Kind: realize.OperationUpdate, Path: ".claude/skills/demo/run.sh"}}}
	if got := strings.Join(affectedAgents(result, previous), ","); got != "claude-code,cursor" {
		t.Fatalf("winning linked skill reader omitted: %s", got)
	}
}

func TestInstallModeReportsMovedVersions(t *testing.T) {
	t.Parallel()

	moved := dependency.VersionChange{Source: "github:example/alpha", From: "v1.0.0", To: "v1.1.0", Changed: true}
	unchanged := dependency.VersionChange{Source: "github:example/beta", From: "v1.0.0", To: "v1.0.0"}
	native := realize.Plan{Operations: []realize.Operation{{Kind: realize.OperationMerge, Path: ".claude/settings.json"}}}
	tests := []struct {
		name     string
		versions []dependency.VersionChange
		plan     realize.Plan
		code     string
		text     string
	}{
		{name: "native files changed", versions: []dependency.VersionChange{moved, unchanged}, plan: native, code: "restart_required",
			text: "Restart affected agents to load freshness changes: claude-code\ngithub:example/alpha v1.0.0 -> v1.1.0"},
		{name: "lock only", versions: []dependency.VersionChange{moved, unchanged}, plan: realize.Plan{LedgerChanged: true}, code: "freshness_updated",
			text: "github:example/alpha v1.0.0 -> v1.1.0"},
		{
			name: "edited local files",
			versions: []dependency.VersionChange{{
				Source: moved.Source, From: "local ../alpha", To: "local ../alpha", Changed: true,
				New: &dependency.LockedDependency{Kind: dependency.ResolutionLocal, Path: "../alpha"},
			}},
			plan: native, code: "restart_required",
			text: "Restart affected agents to load freshness changes: claude-code\nUpdated github:example/alpha from ../alpha and refreshed .agents/registry.lock.",
		},
		{name: "nothing changed", versions: []dependency.VersionChange{unchanged}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			project := t.TempDir()
			writeFreshnessProjectState(t, project)
			executor := installExecutor{
				reconciler: &fakeReconciler{versions: test.versions},
				realizer:   &fakeRealizer{result: realizeapp.Result{Plan: test.plan}},
			}
			result, err := executor.execute(context.Background(), project)
			if err != nil {
				t.Fatal(err)
			}
			if test.code == "" {
				if len(result.Notices) != 0 || len(result.Versions) != 0 {
					t.Fatalf("notices = %v, versions = %v, want none", result.Notices, result.Versions)
				}
				return
			}
			if len(result.Notices) != 1 || result.Notices[0].Code != test.code || result.Notices[0].TextMessage != test.text {
				t.Fatalf("notices = %#v, want %s: %s", result.Notices, test.code, test.text)
			}
			if restart := test.code == "restart_required"; result.RestartRequired != restart {
				t.Fatalf("restart required = %t, want %t", result.RestartRequired, restart)
			}
			if len(result.Versions) != 1 || result.Versions[0].Source != moved.Source {
				t.Fatalf("versions = %v, want only the moved dependency", result.Versions)
			}
		})
	}
}

type pinnedSkillGitHub struct{ offlineGitHub }

func (pinnedSkillGitHub) PublicDefaultCommit(context.Context, dependency.Repository) (string, error) {
	return "", errors.New("unexpected lookup for pinned skill")
}

func (pinnedSkillGitHub) MaterializePublicSkill(context.Context, dependency.LockedDependency) (dependency.MaterializedPackage, string, func() error, error) {
	pkg := dependency.MaterializedPackage{
		Root:     "../preserve/testdata/markdown-existing/package",
		Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{Skills: []manifest.SkillArtifact{{ID: "review-change", Path: "skills/review-change"}}}},
	}
	return pkg, "sha256:" + strings.Repeat("b", 64), func() error { return nil }, nil
}

func TestAutomaticLocalUpdateReportsNewSkippedHookOnce(t *testing.T) {
	for _, tc := range []struct {
		name            string
		withPinnedSkill bool
	}{
		{"local package", false},
		{"local package and pinned skill", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			project, source := t.TempDir(), t.TempDir()
			state := dependency.State{
				Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"antigravity"}, Freshness: "install", SharedSkills: true},
				Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
			}
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			if err := os.CopyFS(source, os.DirFS("../preserve/testdata/json-existing/package")); err != nil {
				t.Fatal(err)
			}
			now := runnerNow
			app := NewApplication(pinnedSkillGitHub{}, WithClock(func() time.Time { return now }))
			var stdout, stderr bytes.Buffer
			if code := cli.New(&stdout, &stderr, app, cli.Build{}).Run(t.Context(), []string{"install", source, "--project", project}); code != 0 {
				t.Fatalf("install exited %d: %s", code, &stderr)
			}
			if tc.withPinnedSkill {
				args := []string{"install", "skills-sh:example/skills#review-change@" + strings.Repeat("a", 40), "--project", project}
				if code := cli.New(&stdout, &stderr, app, cli.Build{}).Run(t.Context(), args); code != 0 {
					t.Fatalf("install pinned skill exited %d: %s", code, &stderr)
				}
			}
			path := filepath.Join(source, "agent-plugin.yaml")
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			content = append(content, []byte("    - id: end\n      path: hooks/session-start.sh\n      event: session-end\n")...)
			if err := os.WriteFile(path, content, 0644); err != nil {
				t.Fatal(err)
			}
			for _, want := range []int{1, 0} {
				_, notices, code := runFreshnessCLI(t, app, project, "install", false)
				if code != 0 || strings.Count(notices, CodeUpdated+":") != want || strings.Contains(notices, CodeRestartRequired+":") ||
					strings.Count(notices, adapter.CodeHookSkipped+":") != want || strings.Count(notices, `hook "end" (session-end)`) != want {
					t.Fatalf("freshness exited %d, want %d skipped end hook notices: %s", code, want, notices)
				}
				now = now.Add(48 * time.Hour)
			}
		})
	}
}

func TestInstallModeSurfacesRealizationNotices(t *testing.T) {
	t.Parallel()

	executor := installExecutor{
		reconciler: &fakeReconciler{},
		realizer: &fakeRealizer{result: realizeapp.Result{Notices: []adapter.Notice{{
			Code: adapter.CodeHookSkipped, Message: `Grok skipped github:jbaruch/agentic-context-registry hook "freshness-session-start" (session-start): no native hook.`,
		}, {Code: "shared_file_requires_commit", Message: "Commit AGENTS.md."}}}},
	}
	project := t.TempDir()
	writeFreshnessProjectState(t, project)
	result, err := executor.execute(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Notices) != 1 || result.Notices[0].Code != "shared_file_requires_commit" {
		t.Fatalf("notices = %#v", result.Notices)
	}
}

// writeHeldFreshnessProject declares one latest dependency held at v1.3.2 after
// rejecting v1.4.0, locked at the held release.
func writeHeldFreshnessProject(t *testing.T, root, policy, heldCommit string) {
	t.Helper()
	state := dependency.State{
		Project: dependency.Project{
			SchemaVersion: dependency.CurrentSchemaVersion, Freshness: policy,
			Dependencies: []dependency.Declaration{{
				Source: "github:owner/plugin", Requested: "latest",
				Hold: &dependency.Hold{Pin: "v1.3.2", Rejected: "v1.4.0"},
			}},
		},
		Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.LockedDependency{{
			Source: "github:owner/plugin", Requested: "latest", Kind: dependency.ResolutionRelease,
			ReleaseID: 987, Tag: "v1.3.2", Commit: heldCommit, PackageVersion: "1.3.2",
			ContentHash: "sha256:" + strings.Repeat("a", 64),
			Hold:        &dependency.LockHold{RejectedTag: "v1.4.0", RejectedReleaseID: 1024},
		}}},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
}

// TestSessionStartInstallModeRespectsHolds proves the shipped hold policy, which
// the production wiring uses, keeps session-start install from reinstalling
// past a hold while realization still runs on the unchanged lock.
func TestSessionStartInstallModeRespectsHolds(t *testing.T) {
	t.Parallel()

	project := t.TempDir()
	held := strings.Repeat("c", 40)
	writeHeldFreshnessProject(t, project, "install", held)
	before, err := os.ReadFile(filepath.Join(project, filepath.FromSlash(dependency.LockFilename)))
	if err != nil {
		t.Fatal(err)
	}
	remote := &heldGitHub{candidate: strings.Repeat("b", 40)}
	service := dependency.NewService(dependency.NewResolver(remote))
	realizer := &fakeRealizer{}
	runner := NewRunner(freshness.Store{BaseDirectory: t.TempDir()}, func() time.Time { return runnerNow }, &fakeOutdatedChecker{}).WithInstall(service, realizer)

	result, err := runner.Run(context.Background(), project, freshness.PolicyInstall)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(project, filepath.FromSlash(dependency.LockFilename)))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) || remote.downloadCalls != 0 {
		t.Fatalf("session-start install reinstalled past the barrier: downloads = %d", remote.downloadCalls)
	}
	if realizer.calls != 1 {
		t.Fatalf("realizer calls = %d, want the install mode to still run realization on the unchanged lock", realizer.calls)
	}
	if len(result.Notices) != 1 || result.Notices[0].Code != cli.CodeDependencyHoldResumable {
		t.Fatalf("notices = %#v, want one resume suggestion", result.Notices)
	}
	if !strings.Contains(result.Notices[0].Message, "acr resume github:owner/plugin") {
		t.Fatalf("notice = %q, want the resume command", result.Notices[0].Message)
	}
	if text := result.Notices[0].TextMessage; !strings.HasSuffix(text, "\nReview it, then run `acr resume github:owner/plugin --project '"+project+"'` to resume latest.") || strings.Contains(text, "; ") {
		t.Fatalf("notice text = %q, want the cause and resume advice on separate lines", text)
	}
}

func TestSessionStartOutdatedSuppressesHeldSteadyState(t *testing.T) {
	t.Parallel()

	project := t.TempDir()
	writeHeldFreshnessProject(t, project, "outdated", strings.Repeat("c", 40))
	// The newest stable release is the barrier itself: the steady state.
	remote := &barrierGitHub{}
	service := dependency.NewService(dependency.NewResolver(remote))
	runner := NewRunner(freshness.Store{BaseDirectory: t.TempDir()}, func() time.Time { return runnerNow }, service)

	result, err := runner.Run(context.Background(), project, freshness.PolicyOutdated)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Outdated) != 0 || len(result.Notices) != 0 {
		t.Fatalf("session-start outdated reported a held steady state: %#v", result)
	}
}

// barrierGitHub reports the rejected release as the newest stable one.
type barrierGitHub struct{}

func (barrierGitHub) LatestRelease(context.Context, dependency.Repository) (dependency.Release, error) {
	return dependency.Release{ID: 1024, Tag: "v1.4.0"}, nil
}

func (barrierGitHub) ReleaseByTag(context.Context, dependency.Repository, string) (dependency.Release, error) {
	return dependency.Release{}, errors.New("unexpected exact release lookup")
}

func (barrierGitHub) ResolveCommit(context.Context, dependency.Repository, string) (string, error) {
	return strings.Repeat("d", 40), nil
}

func (barrierGitHub) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	return nil, errors.New("outdated must not download")
}

func (barrierGitHub) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	return nil, errors.New("unexpected DownloadReleaseAsset")
}

func writeFreshnessProjectState(t *testing.T, root string) {
	t.Helper()
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Freshness: "install"},
		Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
}
