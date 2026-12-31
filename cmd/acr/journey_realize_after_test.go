package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// realizeAfterJourneys covers the realization that closes install, update and
// uninstall, and the --lock-only flag that stops before it. `acr check` is the
// observer throughout: it exits 0 when the native files match the lock and 3
// when realization is still owed.
func realizeAfterJourneys() []journeyCase {
	return []journeyCase{
		{leaf: "install", name: "realizes-unless-lock-only", kind: journeySuccess, run: journeyInstallRealizes},
		{leaf: "install", name: "occupied-file-blocks-resolution", kind: journeyRefusal, run: journeyInstallRefusesOccupiedFile},
		{leaf: "install", name: "dry-run-previews-the-real-selection", kind: journeySuccess, run: journeyInstallPreviewsSelection},
		{leaf: "install", name: "dry-run-keeps-other-local-refusals", kind: journeyRefusal, run: journeyInstallPreviewLocalRefusal},
		{leaf: "update", name: "realizes-unless-lock-only", kind: journeySuccess, run: journeyUpdateRealizes},
		{leaf: "uninstall", name: "lock-only-leaves-outputs", kind: journeySuccess, run: journeyUninstallLockOnly},
	}
}

func realizeFollowUp(project *journeyProject) string {
	return "Run `" + cli.ProjectCommand(project.root, "acr", "realize") + "` to materialize locked artifacts"
}

func journeyInstallRealizes(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	guide := nativeSkillDirectory(".codex", alpha.fullName, "advocate") + "/references/guide.md"

	// The default install leaves nothing for a second command.
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	installed := project.run(0, "install", alpha.source, "--non-interactive", "--json")
	result := journeyResult(t, installed.stdout)
	realization, ok := result["realization"].(map[string]any)
	if result["changed"] != true || !ok || len(realization["agents"].([]any)) != 1 {
		t.Fatalf("install result = %#v, want the change and its codex realization", result)
	}
	assertProjectFile(t, project, guide, alpha.body(t, "skills/advocate/references/guide.md"), 0o644)
	project.run(0, "check")

	// A first install selects its agents and realizes them in one command.
	first := newJourneyProject(t, github)
	text := first.run(0, "install", alpha.source, "--agent", "codex", "--freshness", "none", "--non-interactive")
	if strings.Contains(text.stdout, realizeFollowUp(first)) {
		t.Fatalf("first install = %q, want no realize follow-up", text.stdout)
	}
	assertProjectFile(t, first, guide, alpha.body(t, "skills/advocate/references/guide.md"), 0o644)
	first.run(0, "check")

	// --lock-only stops after the state files and names the follow-up.
	lockOnly := newJourneyProject(t, github)
	lockOnly.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	stopped := lockOnly.run(0, "install", alpha.source, "--non-interactive", "--lock-only")
	if !strings.Contains(stopped.stdout, realizeFollowUp(lockOnly)) {
		t.Fatalf("install --lock-only = %q, want the realize follow-up", stopped.stdout)
	}
	if len(loadJourneyState(t, lockOnly).Lock.Dependencies) != 1 {
		t.Fatal("install --lock-only did not write the lock row")
	}
	assertProjectAbsent(t, lockOnly, guide)
	lockOnly.run(3, "check")
	// A repeat changes nothing, and realization is still owed.
	repeated := lockOnly.run(0, "install", alpha.source, "--non-interactive", "--lock-only")
	if !strings.Contains(repeated.stdout, "already current") || !strings.Contains(repeated.stdout, realizeFollowUp(lockOnly)) {
		t.Fatalf("unchanged install --lock-only = %q, want the realize follow-up", repeated.stdout)
	}
	lockOnly.run(0, "install", alpha.source, "--if-missing", "--lock-only")
	assertProjectAbsent(t, lockOnly, guide)
	lockOnly.run(0, "install", alpha.source, "--if-missing")
	assertProjectFile(t, lockOnly, guide, alpha.body(t, "skills/advocate/references/guide.md"), 0o644)
	lockOnly.run(0, "check")

	// A dry run previews both steps and writes neither.
	dry := newJourneyProject(t, github)
	dry.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	before := dry.snapshot()
	preview := dry.run(0, "install", alpha.source, "--non-interactive", "--dry-run")
	if !strings.Contains(preview.stdout, "install would update dependency state") || !strings.Contains(preview.stdout, "Realization would apply") {
		t.Fatalf("install --dry-run = %q, want both previews", preview.stdout)
	}
	dry.assertUnchanged(before, "acr install --dry-run")

	// Without configured agents there is nothing to realize, and install says so.
	unselected := newJourneyProject(t, github)
	reverify2Put(t, unselected.root, "agents.yaml", "schemaVersion: 1\nfreshness: none\n", 0o644)
	bare := unselected.run(0, "install", alpha.source, "--non-interactive")
	if !strings.Contains(bare.stdout, "nothing was realized") || strings.Contains(bare.stdout, realizeFollowUp(unselected)) {
		t.Fatalf("install without agents = %q, want the no-agents explanation", bare.stdout)
	}
	return 6
}

// journeyInstallPreviewsSelection proves a dry run realizes, on paper, what
// the same install then realizes: the agents a first install detects and the
// freshness policy an install changes.
func journeyInstallPreviewsSelection(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	realization := func(run journeyRun) map[string]any {
		t.Helper()
		realized, ok := journeyResult(t, run.stdout)["realization"].(map[string]any)
		if !ok {
			t.Fatalf("acr %s = %q, want a realization", strings.Join(run.args, " "), run.stdout)
		}
		return realized
	}

	// No agents.yaml and no --agent: the project tree selects the agents.
	first := newJourneyProject(t, github)
	reverify2Put(t, first.root, "CLAUDE.md", "# User guidance\n", 0o644)
	before := first.snapshot()
	text := first.run(0, "install", alpha.source, "--non-interactive", "--dry-run")
	if !strings.Contains(text.stdout, "Realization would apply") || strings.Contains(text.stdout, "acr init") {
		t.Fatalf("first install --dry-run = %q, want the realization preview", text.stdout)
	}
	preview := realization(first.run(0, "install", alpha.source, "--non-interactive", "--dry-run", "--json"))
	first.assertUnchanged(before, "a first install preview")
	applied := realization(first.run(0, "install", alpha.source, "--non-interactive", "--json"))
	agents, _ := applied["agents"].([]any)
	if !slicesContain(agents, "claude-code") || !reflect.DeepEqual(preview["agents"], applied["agents"]) {
		t.Fatalf("previewed agents = %v, installed agents = %v, want the same detected selection", preview["agents"], applied["agents"])
	}
	if previewed, written := operationPaths(t, preview), operationPaths(t, applied); !reflect.DeepEqual(previewed, written) {
		t.Fatalf("previewed targets = %v, installed targets = %v", previewed, written)
	}

	// Preview the policy selected by the explicit setup step.
	policy := newJourneyProject(t, github)
	policy.run(0, "init", "--agent", "claude-code", "--freshness", "outdated", "--non-interactive")
	before = policy.snapshot()
	preview = realization(policy.run(0, "install", alpha.source, "--freshness", "outdated", "--non-interactive", "--dry-run", "--json"))
	policy.assertUnchanged(before, "an install preview with confirmed freshness")
	applied = realization(policy.run(0, "install", alpha.source, "--freshness", "outdated", "--non-interactive", "--json"))
	if loadJourneyState(t, policy).Project.Freshness != "outdated" {
		t.Fatal("install --freshness outdated did not persist the policy")
	}
	if previewed, written := operationPaths(t, preview), operationPaths(t, applied); !reflect.DeepEqual(previewed, written) {
		t.Fatalf("previewed targets = %v, installed targets = %v, want the new policy's hook previewed", previewed, written)
	}

	// With nothing selected a preview says so in the tense of a preview.
	unselected := newJourneyProject(t, github)
	reverify2Put(t, unselected.root, "agents.yaml", "schemaVersion: 1\nfreshness: none\n", 0o644)
	none := unselected.run(0, "install", alpha.source, "--non-interactive", "--dry-run")
	if !strings.Contains(none.stdout, "nothing would be realized") {
		t.Fatalf("install --dry-run without agents = %q, want the preview wording", none.stdout)
	}
	return 3
}

func slicesContain(values []any, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// operationPaths lists the kind and target of every planned native operation.
// The state files are left out: a preview plans them and an install has
// already written them.
func operationPaths(t *testing.T, realization map[string]any) []string {
	t.Helper()
	plan, _ := realization["plan"].(map[string]any)
	operations, _ := plan["operations"].([]any)
	if len(operations) == 0 {
		t.Fatalf("realization = %v, want planned operations", realization)
	}
	paths := make([]string, 0, len(operations))
	for _, entry := range operations {
		operation, _ := entry.(map[string]any)
		if path := operation["path"]; path == dependency.ProjectFilename || path == dependency.LockFilename {
			continue
		}
		paths = append(paths, operation["kind"].(string)+" "+operation["path"].(string))
	}
	return paths
}

func journeyInstallPreviewLocalRefusal(t *testing.T) int {
	localPackage := func(project *journeyProject, fullName string) string {
		t.Helper()
		source := filepath.Join(t.TempDir(), "plugin")
		if err := os.Mkdir(source, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := dependency.ExtractPackageArchive(newJourneySmallPackage(t, fullName, "1.0.0").archive, source); err != nil {
			t.Fatal(err)
		}
		relative, err := filepath.Rel(project.root, source)
		if err != nil {
			t.Fatal(err)
		}
		return "file:" + filepath.ToSlash(relative)
	}
	project := newJourneyProject(t, nil)
	retained := localPackage(project, "local/beta")
	first := project.snapshot()
	if got := project.run(0, "install", retained, "--agent", "codex", "--freshness", "none", "--non-interactive", "--dry-run").stdout; !strings.Contains(got, "Realization would apply") {
		t.Fatalf("first local install preview omitted Codex realization: %s", got)
	}
	project.assertUnchanged(first, "first local install preview")
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")

	// The directory being installed is not authorized until the install runs.
	before := project.snapshot()
	storeBefore := snapshotProjectTree(t, project.stateHome)
	preview := project.run(0, "install", retained, "--non-interactive", "--dry-run")
	if !strings.Contains(preview.stdout, "Realization would apply") {
		t.Errorf("local install --dry-run = %q, want a realization plan", preview.stdout)
	}
	project.assertUnchanged(before, "a local install preview")
	assertTreeUnchanged(t, storeBefore, project.stateHome, "local preview authorization store")
	installed := project.run(0, "install", retained, "--non-interactive", "--json")
	result := journeyResult(t, installed.stdout)
	if _, nested := result["realization"].(map[string]any)["notices"]; nested || strings.Count(installed.stdout, `"local_dependency"`) != 1 {
		t.Fatalf("want one top-level local notice, got %s", installed.stdout)
	}

	// A second machine holds the same project without the first authorization.
	project.stateHome = t.TempDir()
	t.Setenv("ACR_STATE_HOME", project.stateHome)
	for _, name := range []string{"local/zeta", "local/alpha"} {
		added := localPackage(project, name)
		before = project.snapshot()
		refused := project.run(1, "install", added, "--non-interactive", "--dry-run", "--json")
		failure := journeyError(t, refused.stderr)
		if message, _ := failure["message"].(string); failure["code"] != "local_source_unauthorized" || !strings.Contains(message, "local/beta") {
			t.Fatalf("preview beside an unauthorized dependency = %q, want its refusal", refused.stderr)
		}
		project.assertUnchanged(before, "a refused local install preview")
	}
	return 2
}

// An occupied whole-file destination blocks realization until moved.
func journeyInstallRefusesOccupiedFile(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	occupied := ".cursor/hooks/acr-hook.py"
	reverify2Put(t, project.root, occupied, "# Written by the operator\n", 0o755)

	pin := alpha.source + "@" + alpha.commit
	before := project.snapshot()
	preview := project.run(4, "install", pin, "--non-interactive", "--dry-run", "--json")
	previewFailure := journeyError(t, preview.stderr)
	previewMessage := previewFailure["message"].(string)
	if previewFailure["code"] != "realization_conflict" || !strings.Contains(previewMessage, occupied) || !strings.Contains(previewMessage, pin) || strings.Contains(previewMessage, "--dry-run") {
		t.Fatalf("install preview lost the unsaved package: %s", preview.stderr)
	}
	project.assertUnchanged(before, "a refused install preview")

	refused := project.run(4, "install", pin, "--non-interactive", "--json")
	failure := journeyError(t, refused.stderr)
	message, _ := failure["message"].(string)
	if failure["code"] != "realization_conflict" || !strings.Contains(message, occupied+": differs from what ACR would write") || !strings.Contains(message, "agents.yaml and .agents/registry.lock were written.") {
		t.Fatalf("install over an occupied target = %q", refused.stderr)
	}
	if journeyEnvelope(t, refused.stderr)["result"].(map[string]any)["changed"] != true {
		t.Fatalf("failed install result = %q, want the committed dependency change", refused.stderr)
	}
	if len(loadJourneyState(t, project).Lock.Dependencies) != 1 {
		t.Fatal("the resolved lock row was not kept after realization failed")
	}
	assertProjectFile(t, project, occupied, "# Written by the operator\n", 0755)

	// A missing policy defaults to install. Spelling out that same policy
	// persists the default without changing a saved choice.
	settings := readProjectFile(t, project, "agents.yaml")
	if !strings.Contains(settings, "freshness: none\n") {
		t.Fatal(settings)
	}
	reverify2Put(t, project.root, "agents.yaml", strings.Replace(settings, "freshness: none\n", "", 1), 0644)
	before = project.snapshot()
	dry := project.run(4, "install", pin, "--freshness", "install", "--dry-run", "--json")
	if journeyEnvelope(t, dry.stderr)["result"].(map[string]any)["changed"] != true {
		t.Errorf("missing prospective freshness change: %s", dry.stderr)
	}
	project.assertUnchanged(before, "freshness-only preview")
	changed := project.run(4, "install", pin, "--freshness", "install", "--json")
	if journeyEnvelope(t, changed.stderr)["result"].(map[string]any)["changed"] != true ||
		!strings.Contains(changed.stderr, "agents.yaml and .agents/registry.lock were written") ||
		loadJourneyState(t, project).Project.Freshness != "install" {
		t.Fatalf("missing committed freshness change: %s", changed.stderr)
	}
	repeated := project.run(4, "install", pin, "--freshness", "install", "--json")
	if journeyEnvelope(t, repeated.stderr)["result"].(map[string]any)["changed"] != false || !strings.Contains(repeated.stderr, "Nothing was written.") {
		t.Fatalf("unchanged freshness reported a write: %s", repeated.stderr)
	}

	backup := filepath.Join(t.TempDir(), "operator.py")
	if err := os.Rename(project.path(occupied), backup); err != nil {
		t.Fatal(err)
	}
	project.run(0, "install", pin, "--freshness", "install", "--json")
	if data, err := os.ReadFile(backup); err != nil || string(data) != "# Written by the operator\n" {
		t.Fatalf("moved file: %q, %v", data, err)
	}
	project.run(0, "check")
	for _, kind := range []string{"directory", "symlink", "invalid JSON"} {
		t.Run(kind, func(t *testing.T) {
			project := newJourneyProject(t, github)
			const config = ".cursor/hooks.json"
			if err := os.MkdirAll(project.path(".cursor"), 0755); err != nil {
				t.Fatal(err)
			}
			reason := "is a directory"
			if kind == "directory" {
				if err := os.Mkdir(project.path(config), 0755); err != nil {
					t.Fatal(err)
				}
			} else if kind == "symlink" {
				reason = "symlink or special file"
				if err := os.Symlink("../personal.json", project.path(config)); err != nil {
					t.Fatal(err)
				}
			} else {
				reason = "invalid JSON"
				reverify2Put(t, project.root, config, "personal notes", 0644)
			}
			out := project.run(4, "install", pin, "--agent", "cursor", "--freshness", "install", "--non-interactive")
			if !strings.Contains(out.stderr, config+": "+reason) {
				t.Fatal(out.stderr)
			}
			if kind == "invalid JSON" {
				if err := os.Remove(project.path(dependency.LockFilename)); err != nil {
					t.Fatal(err)
				}
			}
			out = project.run(4, "freshness", "run", "--policy", "install")
			if !strings.Contains(out.stderr, "acr install --project '"+project.root+"'") || strings.Count(out.stderr, "acr install") != 1 || strings.Contains(out.stderr, "acr realize") {
				t.Fatal(out.stderr)
			}
			if !strings.Contains(out.stderr, config+": "+reason) {
				t.Fatal(out.stderr)
			}
			if err := os.Rename(project.path(config), project.path("backup")); err != nil {
				t.Fatal(err)
			}
			project.run(0, "install")
			project.run(0, "check")
		})
	}
	return 2
}

func journeyUpdateRealizes(t *testing.T) int {
	github := newJourneyGitHub(t)
	v1 := newJourneyPackage(t, "example/alpha", "1.0.0")
	v2 := newJourneyPackage(t, "example/alpha", "2.0.0")
	v3 := newJourneyPackage(t, "example/alpha", "3.0.0")
	github.SeedRelease(v1.fullName, v1.tag, v1.commit, v1.archive)
	project := journeyConsumer(t, github, v1, "codex")
	guide := nativeSkillDirectory(".codex", v1.fullName, "advocate") + "/references/guide.md"

	github.SeedRelease(v2.fullName, v2.tag, v2.commit, v2.archive)
	stopped := project.run(0, "update", "--lock-only")
	if !strings.Contains(stopped.stdout, realizeFollowUp(project)) {
		t.Fatalf("update --lock-only = %q, want the realize follow-up", stopped.stdout)
	}
	if lockedCommits(t, project)[v2.source] != v2.commit {
		t.Fatal("update --lock-only did not advance the lock")
	}
	assertProjectFile(t, project, guide, v1.body(t, "skills/advocate/references/guide.md"), 0o644)
	project.run(3, "check")

	github.SeedRelease(v3.fullName, v3.tag, v3.commit, v3.archive)
	settled := project.snapshot()
	preview := project.run(0, "update", "--dry-run", "--json")
	previewResult := journeyResult(t, preview.stdout)
	if _, ok := previewResult["realization"].(map[string]any); !ok {
		t.Fatalf("update --dry-run result = %q, want the realization preview", preview.stdout)
	}
	project.assertUnchanged(settled, "acr update --dry-run")

	updated := project.run(0, "update", "--json")
	result := journeyResult(t, updated.stdout)
	if _, ok := result["realization"].(map[string]any); !ok {
		t.Fatalf("update result = %q, want its realization", updated.stdout)
	}
	if result["changed"] != true || result["versions"] == nil || !reflect.DeepEqual(previewResult["versions"], result["versions"]) {
		t.Fatalf("preview versions = %#v, applied versions = %#v", previewResult["versions"], result["versions"])
	}
	assertProjectFile(t, project, guide, v3.body(t, "skills/advocate/references/guide.md"), 0o644)
	project.run(0, "check")
	return 3
}

func TestFreshnessPreservesLockOnUnownedGitHubSkill(t *testing.T) {
	github := newInProcessJourneyGitHub(t)
	project := newJourneyProject(t, github)
	installed := newJourneySmallPackage(t, "example/beta", "1.0.0")
	github.SeedRelease(installed.fullName, installed.tag, installed.commit, installed.archive)
	project.run(0, "install", installed.source, "--agent", "codex", "--freshness", "install", "--non-interactive")
	first := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(first.fullName, first.tag, first.commit, first.archive)
	project.run(0, "install", first.source, "--agent", "codex", "--freshness", "install", "--non-interactive", "--lock-only")
	skill := nativeSkillDirectory(".codex", first.fullName, "advocate") + "/SKILL.md"
	reverify2Put(t, project.root, skill, "User skill\n", 0644)
	next := newJourneyPackage(t, first.fullName, "2.0.0")
	github.SeedRelease(next.fullName, next.tag, next.commit, next.archive)
	before := project.snapshot()
	out := project.run(4, "freshness", "run", "--policy", "install")
	if !strings.Contains(out.stderr, skill+": differs from what ACR would write") {
		t.Fatal(out.stderr)
	}
	project.assertUnchanged(before, "freshness refused before publishing the new lock")
	retry := "acr install --project '" + project.root + "'"
	if !strings.Contains(out.stderr, retry) || strings.Count(out.stderr, "acr install") != 1 || strings.Contains(out.stderr, "acr realize") {
		t.Fatal(out.stderr)
	}
	if repeated := project.run(4, "freshness", "run", "--policy", "install"); !strings.Contains(repeated.stderr, retry) {
		t.Fatal(repeated.stderr)
	}
	if err := os.Rename(project.path(skill), project.path("saved.md")); err != nil {
		t.Fatal(err)
	}
	project.runExact(0, "install", "--project", project.root)
	assertProjectFile(t, project, skill, next.body(t, "skills/advocate/SKILL.md"), 0644)

	// A new session on a fresh machine must also recover with only a receipt.
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	if err := os.Remove(project.path(dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	reverify2Put(t, project.root, skill, "Personal edits\n", 0644)
	out = project.run(4, "freshness", "run", "--policy", "install")
	if !strings.Contains(out.stderr, skill+": differs from its recorded output") || !strings.Contains(out.stderr, retry) {
		t.Fatal(out.stderr)
	}
	if err := os.Rename(project.path(skill), project.path("edited.md")); err != nil {
		t.Fatal(err)
	}
	project.runExact(0, "install", "--project", project.root)
	project.run(0, "check")
}

func TestMissingLockAfterSkillUpdate(t *testing.T) {
	for _, tc := range []struct{ agent, tree string }{
		{"claude-code", ".claude"}, {"codex", ".codex"}, {"cursor", ".cursor"},
		{"antigravity", ".agents"}, {"grok", ".grok"}, {"copilot", ".github"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			github := newInProcessJourneyGitHub(t)
			project := newJourneyProject(t, github)
			const name = "example/guide"
			seed := func(version string) string {
				body := "---\nname: guide\ndescription: Fixture.\n---\n" + version + "\n"
				pkg := newJourneyPackageFrom(t, name, version, []journeyFile{
					{path: "agent-plugin.yaml", body: "schemaVersion: 1\nname: " + name + "\nversion: " + version + "\nsource: {repository: https://github.com/example/guide}\nartifacts: {skills: [{id: guide, path: skills/guide}]}\n"},
					{path: "skills/guide/SKILL.md", body: body},
				})
				github.SeedRelease(name, pkg.tag, pkg.commit, pkg.archive)
				return body
			}
			skill := nativeSkillDirectory(tc.tree, name, "guide") + "/SKILL.md"
			first := seed("1.0.0")
			args := []string{"install", "github:" + name, "--agent", tc.agent, "--freshness", "none", "--non-interactive"}
			if tc.agent == "antigravity" {
				args = append(args, "--agent", "codex")
			}
			project.run(0, args...)
			assertProjectFile(t, project, skill, first, 0644)
			second := seed("2.0.0")
			project.run(0, "update")
			assertProjectFile(t, project, skill, second, 0644)
			if err := os.Remove(project.path(dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			third := seed("3.0.0")
			// The local receipt records ACR's last output, so an edit stops the rebuild.
			if err := os.WriteFile(project.path(skill), []byte(second+"Owner edit\n"), 0644); err != nil {
				t.Fatal(err)
			}
			r := project.run(4, "install")
			if !strings.Contains(r.stderr, "- "+skill+": ") {
				t.Fatal(r.stderr)
			}
			assertProjectFile(t, project, skill, second+"Owner edit\n", 0644)
			// ACR's own older output is updated in place.
			if err := os.WriteFile(project.path(skill), []byte(second), 0644); err != nil {
				t.Fatal(err)
			}
			if tc.agent == "antigravity" {
				// The shared skill tree trusts only the lock, so its older file is moved aside.
				if r := project.run(4, "install"); !strings.Contains(r.stderr, "- "+skill+": differs from what ACR would write\n") {
					t.Fatal(r.stderr)
				}
				if err := os.Remove(project.path(skill)); err != nil {
					t.Fatal(err)
				}
			}
			project.run(0, "install")
			assertProjectFile(t, project, skill, third, 0644)
		})
	}
}

func journeyUninstallLockOnly(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	project := journeyConsumer(t, github, alpha, "codex")
	guide := nativeSkillDirectory(".codex", alpha.fullName, "advocate") + "/references/guide.md"

	settled := project.snapshot()
	project.run(0, "uninstall", alpha.source, "--lock-only", "--dry-run")
	project.assertUnchanged(settled, "acr uninstall --lock-only --dry-run")

	stopped := project.run(0, "uninstall", alpha.source, "--lock-only")
	if !strings.Contains(stopped.stdout, "acr realize --project '"+project.root+"'") || !strings.Contains(stopped.stdout, "still on disk") {
		t.Fatalf("uninstall --lock-only = %q, want the realize follow-up", stopped.stdout)
	}
	state := loadJourneyState(t, project)
	if len(state.Project.Dependencies) != 0 || len(state.Lock.Dependencies) != 0 {
		t.Fatalf("uninstall --lock-only state = %#v, want the dependency pruned", state)
	}
	assertProjectFile(t, project, guide, alpha.body(t, "skills/advocate/references/guide.md"), 0o644)

	project.run(0, "realize")
	assertProjectAbsent(t, project, guide)
	project.run(0, "check")

	// With agents: emptied, only the ledger still names the agent whose
	// outputs remain, so the follow-up has to name it too.
	emptied := journeyConsumer(t, github, alpha, "codex")
	selection, err := os.ReadFile(emptied.path("agents.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cleared := strings.Replace(string(selection), "agents:\n    - codex\n", "agents: []\n", 1)
	if cleared == string(selection) {
		t.Fatalf("agents.yaml = %q, want a codex selection to clear", selection)
	}
	reverify2Put(t, emptied.root, "agents.yaml", cleared, 0o644)
	t.Chdir(t.TempDir())
	stranded := emptied.run(0, "uninstall", alpha.source, "--lock-only")
	followUp := cli.ProjectCommand(emptied.root, "acr", "realize", "--agent", "codex")
	if refused := emptied.run(1, "realize"); !strings.Contains(refused.stderr, followUp) {
		t.Fatal(refused.stderr)
	}
	if !strings.Contains(stranded.stdout, followUp) {
		t.Fatalf("uninstall --lock-only without selected agents = %q, want %q", stranded.stdout, followUp)
	}
	assertProjectFile(t, emptied, guide, alpha.body(t, "skills/advocate/references/guide.md"), 0o644)
	executeReportedStep(t, emptied, stranded.stdout, followUp)
	emptied.run(0, "check", "--agent", "codex")
	assertProjectAbsent(t, emptied, guide)
	if agents := loadJourneyState(t, emptied).Project.Agents; len(agents) != 0 {
		t.Fatalf("agents after the follow-up = %v, want the empty selection kept", agents)
	}
	return 3
}

func TestInstallCapabilityRefusalPreservesProject(t *testing.T) {
	github := newJourneyGitHub(t)
	files := newJourneyPackage(t, "example/alpha", "1.0.0").files
	files[0].body += "  scripts: [{id: helper, path: helper.sh}]\n"
	files = append(files, journeyFile{path: "helper.sh", body: "#!/bin/sh\nexit 0\n", executable: true})
	alpha := newJourneyPackageFrom(t, "example/alpha", "1.0.0", files)
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	project := newJourneyProject(t, github)
	empty := project.snapshot()
	project.run(4, "install", alpha.source, "--agent", "antigravity", "--freshness", "none", "--non-interactive")
	project.assertUnchanged(empty, "a capability refusal on first install")
	source := t.TempDir()
	if err := dependency.ExtractPackageArchive(alpha.archive, source); err != nil {
		t.Fatal(err)
	}
	auth := snapshotProjectTree(t, project.stateHome)
	project.run(4, "install", source, "--agent", "antigravity", "--freshness", "none", "--non-interactive")
	project.assertUnchanged(empty, "a refused first local install")
	assertTreeUnchanged(t, auth, project.stateHome, "refused local authorization")
	reverify2Put(t, project.root, "agents.yaml", "schemaVersion: 6\nagents: [antigravity]\nfreshness: none\n", 0o644)
	reverify2Put(t, project.root, ".agents/registry.lock", "schemaVersion: 2\n", 0o644)
	before := project.snapshot()
	refused := project.run(4, "install", alpha.source, "--non-interactive")
	project.assertUnchanged(before, "unsupported package")
	if !strings.Contains(refused.stderr, "Nothing was written.") || strings.Contains(refused.stderr, "acr init --agent") || !strings.Contains(refused.stderr, "companion agent") {
		t.Fatalf("install: %s", refused.stderr)
	}
	failed := project.run(4, "install", alpha.source, "--json")
	details := journeyError(t, failed.stderr)
	combos, ok := details["combinations"].([]any)
	if !ok || details["code"] != "unsupported_adapter_capability" || len(combos) != 1 || combos[0].(map[string]any)["source"] != alpha.source || combos[0].(map[string]any)["kind"] != "script" {
		t.Fatalf("capability JSON: %s", failed.stderr)
	}
	project.run(0, "init", "--agent", "codex", "--agent", "antigravity", "--non-interactive")
	installed := project.run(0, "install", alpha.source, "--non-interactive")
	if !loadJourneyState(t, project).Project.SharedSkills || strings.Count(installed.stderr, "Enabled shared skills") != 1 {
		t.Fatalf("auto-fix: %s", installed.stderr)
	}
}

func TestInitWithFullCapabilityAgentsWorksOffline(t *testing.T) {
	github := newJourneyGitHub(t)
	plugin := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	project := newJourneyProject(t, github)
	project.run(0, "install", plugin.source, "--agent", "codex", "--lock-only", "--non-interactive")
	project.github = nil
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	out := project.run(0, "init", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	if !strings.Contains(out.stdout, cli.ProjectCommand(project.root, "acr", "realize", "--non-interactive")) {
		t.Fatal(out.stdout)
	}
	if got := loadJourneyState(t, project).Project.Agents; !reflect.DeepEqual(got, []string{"cursor"}) {
		t.Fatalf("offline selection: %v", got)
	}
}

func TestInstallPreservesOccupiedSharedSkill(t *testing.T) {
	github := newJourneyGitHub(t)
	plugin := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	for _, layout := range []string{"new project", "sharing already enabled"} {
		t.Run(layout, func(t *testing.T) {
			project := newJourneyProject(t, github)
			if layout == "sharing already enabled" {
				reverify2Put(t, project.root, "agents.yaml", "schemaVersion: 6\nagents: [antigravity, codex]\nsharedSkills: true\nfreshness: none\n", 0644)
			}
			const skill = ".agents/skills/acr__example__alpha__advocate/SKILL.md"
			reverify2Put(t, project.root, skill, "User-owned copy\n", 0644)
			result := project.run(4, "install", plugin.source, "--agent", "antigravity", "--agent", "codex", "--freshness", "none", "--non-interactive")
			assertProjectFile(t, project, skill, "User-owned copy\n", 0644)
			if !strings.Contains(result.stderr, skill+": differs from what ACR would write") {
				t.Fatal(result.stderr)
			}
		})
	}
}

func TestSharedSkillPreflightChecksOnlyPackageFiles(t *testing.T) {
	github := newJourneyGitHub(t)
	plugin := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	project := newJourneyProject(t, github)
	const dir = ".agents/skills/acr__example__alpha__advocate/"
	const note = dir + "notes.md"
	const guide = dir + "references/guide.md"
	reverify2Put(t, project.root, note, "My notes\n", 0644)
	reverify2Put(t, project.root, guide, "My guide\n", 0644)
	args := []string{"install", plugin.source, "--agent", "antigravity", "--agent", "codex", "--freshness", "none", "--non-interactive"}
	out := project.run(4, args...)
	assertProjectFile(t, project, guide, "My guide\n", 0644)
	if !strings.Contains(out.stderr, guide+": differs from what ACR would write") {
		t.Fatal(out.stderr)
	}
	if err := os.Remove(project.path(guide)); err != nil {
		t.Fatal(err)
	}
	project.run(0, args...)
	assertProjectFile(t, project, note, "My notes\n", 0644)
}

func pasteRecovery(t *testing.T, dir, line string) string {
	t.Helper()
	command := exec.Command("sh", "-c", line)
	command.Dir = dir
	command.Env = environmentWith("PATH", filepath.Dir(journeyBuiltBinary(t))+string(os.PathListSeparator)+os.Getenv("PATH"))
	var stdout, stderr strings.Builder
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("%s: %v\n%s%s", line, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

func TestInitFollowupLoadsLockedPlugins(t *testing.T) {
	github := newJourneyGitHub(t)
	plugin := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	project := newJourneyProject(t, github)
	project.run(0, "install", plugin.source, "--lock-only", "--agent", "codex", "--freshness", "none", "--non-interactive")
	out := project.run(0, "init", "--agent", "antigravity", "--agent", "cursor", "--agent", "claude-code", "--non-interactive")
	_, next, ok := strings.Cut(out.stdout, "To load the locked plugins, run ")
	if !ok {
		t.Fatal(out.stdout)
	}
	t.Setenv(journeySubprocessEndpoint, github.Endpoint())
	t.Setenv("ACR_TEST_BINARY", os.Args[0])
	pasteRecovery(t, t.TempDir(), `acr() { "$ACR_TEST_BINARY" -- "$@"; }; `+strings.TrimSpace(next))
	project.run(0, "check")
}

// Automatic sharing for Antigravity keeps the comments, line endings and other
// bytes of agents.yaml.
func TestSharingOptInPreservesProjectYAML(t *testing.T) {
	for _, command := range []string{"install", "init", "realize", "update"} {
		t.Run(command, func(t *testing.T) {
			github := newJourneyGitHub(t)
			plugin := newJourneyPackage(t, "example/alpha", "1.0.0")
			github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
			project := newJourneyProject(t, github)
			project.run(0, "install", plugin.source, "--lock-only", "--agent", "antigravity", "--agent", "codex", "--freshness", "none", "--non-interactive")
			const settings = "# Team routing\r\nschemaVersion: 6\r\nfreshness: none\r\nagents: [codex, antigravity]\r\nsharedSkills: false # Keep private\r\ndependencies:\r\n  - source: github:example/alpha\r\n    requested: latest\r\n"
			reverify2Put(t, project.root, "agents.yaml", settings, 0644)
			changed := project.run(0, command, "--non-interactive")
			if strings.Count(changed.stderr, "Changed sharedSkills from false to true in agents.yaml so Antigravity can load plugin skills.") != 1 {
				t.Fatal(changed.stderr)
			}
			assertProjectFile(t, project, "agents.yaml", strings.Replace(settings, "sharedSkills: false", "sharedSkills: true", 1), 0644)
			missing := strings.Replace(settings, "sharedSkills: false # Keep private\r\n", "", 1)
			reverify2Put(t, project.root, "agents.yaml", missing, 0644)
			enabled := project.run(0, command, "--non-interactive")
			if strings.Count(enabled.stderr, "Enabled shared skills") != 1 {
				t.Fatal(enabled.stderr)
			}
			after, err := os.ReadFile(project.path("agents.yaml"))
			if err != nil || strings.Count(string(after), "sharedSkills: true\r\n") != 1 || strings.Replace(string(after), "sharedSkills: true\r\n", "", 1) != missing {
				t.Fatalf("automatic sharing changed unrelated bytes: %q, %v", after, err)
			}
		})
	}
}

func TestPulledGrokSelectionUsesLocalHookReceipt(t *testing.T) {
	github := newJourneyGitHub(t)
	plugin := newJourneySmallPackage(t, "example/hooks", "1.0.0")
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	install := func(t *testing.T, grok bool) *journeyProject {
		project := newJourneyProject(t, github)
		if out, err := exec.Command("git", "-C", project.root, "init", "-q").CombinedOutput(); err != nil {
			t.Fatalf("git init: %s: %v", out, err)
		}
		reverify2Put(t, project.root, "AGENTS.source.md", "Project instructions.\n", 0644)
		args := []string{"install", plugin.source, "--agent", "claude-code", "--agent", "antigravity", "--freshness", "none", "--non-interactive"}
		if grok {
			args = append(args, "--agent", "grok")
		}
		project.run(0, args...)
		return project
	}
	upstream := install(t, true)
	for _, command := range []string{"install", "realize"} {
		t.Run(command, func(t *testing.T) {
			project := install(t, false)
			for _, file := range []string{"agents.yaml", dependency.LockFilename} {
				reverify2Put(t, project.root, file, readProjectFile(t, upstream, file), 0644)
			}
			project.run(0, command, "--non-interactive")
			assertProjectFile(t, project, ".claude/settings.json", readProjectFile(t, upstream, ".claude/settings.json"), 0644)
		})
	}
}

func TestInstallDuplicateHookRefusalReportsWriteStatus(t *testing.T) {
	github := newJourneyGitHub(t)
	plugin := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	t.Run("rebuild guarded hooks", func(t *testing.T) {
		project := newJourneyProject(t, github)
		project.run(0, "install", plugin.source, "--agent", "claude-code", "--agent", "cursor", "--freshness", "install", "--non-interactive")
		settings := readProjectFile(t, project, ".claude/settings.json")
		for _, file := range []string{dependency.LockFilename, ".agents/.acr-applied.json"} {
			if err := os.Remove(project.path(file)); err != nil {
				t.Fatal(err)
			}
		}
		project.run(0, "install")
		assertProjectFile(t, project, ".claude/settings.json", settings, 0644)
		project.run(0, "check")
	})
	// Without a receipt too, the marker alone identifies an older block, as in a fresh clone.
	t.Run("edited managed block without lock", func(t *testing.T) {
		project := newJourneyProject(t, github)
		project.run(0, "install", plugin.source, "--agent", "codex", "--freshness", "none", "--non-interactive")
		if err := os.Remove(project.path(dependency.LockFilename)); err != nil {
			t.Fatal(err)
		}
		body := readProjectFile(t, project, "AGENTS.md")
		reverify2Put(t, project.root, "AGENTS.md", strings.Replace(body, "Verified facts only", "Personal edits", 1), 0644)
		edited := readProjectFile(t, project, "AGENTS.md")
		out := project.run(4, "install")
		assertProjectFile(t, project, "AGENTS.md", edited, 0644)
		if !strings.Contains(out.stderr, "AGENTS.md: differs from its recorded output") {
			t.Fatal(out.stderr)
		}
	})
	project := newJourneyProject(t, github)
	project.run(0, "install", plugin.source, "--lock-only", "--agent", "antigravity", "--agent", "codex", "--freshness", "none", "--non-interactive")
	for _, tc := range []struct{ config, detail string }{
		{`{"hooks":{},"hooks":{}}`, `key "hooks"`},
		{`{"other":{"enabled":true,"Enabled":false}}`, `"Enabled" and "enabled"`},
	} {
		reverify2Put(t, project.root, ".agent/hooks.json", tc.config, 0644)
		before := project.snapshot()
		for _, command := range []string{"install", "realize"} {
			out := project.run(4, command, "--non-interactive")
			project.assertUnchanged(before, command)
			if !strings.Contains(out.stderr, tc.detail) || !strings.Contains(out.stderr, "1 file is in the way. Nothing was written.\n- .agent/hooks.json: ") ||
				strings.Count(out.stderr, "\n"+cli.ProjectCommand(project.root, "acr", "install")) != 1 {
				t.Errorf("%s with %s: %s", command, tc.config, out.stderr)
			}
		}
	}

	claude := newJourneyProject(t, github)
	claude.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
	const duplicate = `{"hooks":{},"hooks":{}}`
	reverify2Put(t, claude.root, ".claude/settings.json", duplicate, 0644)
	partial := claude.run(4, "install", plugin.source, "--non-interactive")
	if !strings.Contains(partial.stderr, "agents.yaml and .agents/registry.lock were written.") ||
		strings.Contains(partial.stderr, "Nothing was written") || strings.Count(partial.stderr, "\n"+cli.ProjectCommand(claude.root, "acr", "install")) != 1 {
		t.Fatal(partial.stderr)
	}
	if len(loadJourneyState(t, claude).Lock.Dependencies) != 1 {
		t.Fatal("install did not retain the published lock")
	}
	assertProjectFile(t, claude, ".claude/settings.json", duplicate, 0644)

	const interrupted = "interrupted\n"
	reverify2Put(t, claude.root, "rollback-me.md", interrupted, 0644)
	journal := fmt.Sprintf(`{"schemaVersion":1,"id":"interrupted","entries":[{"path":"rollback-me.md","afterExists":true,"afterHash":"sha256:%x","afterMode":420}]}`, sha256.Sum256([]byte(interrupted)))
	reverify2Put(t, claude.root, ".agents/.acr-transactions/interrupted/manifest.json", journal, 0600)
	recovered := claude.run(4, "realize")
	if !strings.Contains(recovered.stderr, "Rolled back the interrupted transaction.") || strings.Contains(recovered.stderr, "Nothing was written") {
		t.Fatal(recovered.stderr)
	}
	assertProjectAbsent(t, claude, "rollback-me.md")
	assertProjectFile(t, claude, ".claude/settings.json", duplicate, 0644)
}

func TestUninstallRebuildsIgnoredLockWithoutBackup(t *testing.T) {
	github := newInProcessJourneyGitHub(t)
	pkg := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	project := newJourneyProject(t, github)
	reverify2Put(t, project.root, dependency.ProjectFilename, "schemaVersion: 2\nagents: [cursor]\nfreshness: install\ndependencies:\n  - source: github:example/alpha\n    requested: latest\n", 0o644)
	before := project.snapshot()
	refusal := project.run(cli.ExitConflict, "uninstall", pkg.source)
	if !strings.Contains(refusal.output(), "acr install --project '"+project.root+"'\nacr uninstall --project '"+project.root+"' -- "+pkg.source) {
		t.Fatal(refusal.output())
	}
	project.assertUnchanged(before, "fresh clone missing ignored lock")
	project.run(0, "install")
	project.run(0, "uninstall", pkg.source)
	if state := loadJourneyState(t, project); len(state.Project.Dependencies) != 0 {
		t.Fatalf("declaration survived: %+v", state.Project)
	}
}

func TestMissingLockGrantCommands(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex", "cursor", "grok", "copilot", "antigravity"} {
		for _, other := range []string{"authorized local", "missing local", "release"} {
			t.Run(agent+"/"+other, func(t *testing.T) {
				remote := newJourneyGitHub(t)
				project := newJourneyProject(t, remote)
				agents := agent
				if agent == "antigravity" {
					agents += ", codex"
				}
				settings := "schemaVersion: 13\nagents: [" + agents + "]\nfreshness: none\n"
				reverify2Put(t, project.root, "agents.yaml", settings, 0644)
				settings += "dependencies:\n"
				for _, name := range []string{"first", "second"} {
					full := "example/" + name
					files := []journeyFile{
						{path: "agent-plugin.yaml", body: "schemaVersion: 1\nname: " + full + "\nversion: 1.0.0\nsource: {repository: https://github.com/" + full + "}\nartifacts: {rules: [{id: rule, path: rule.md, activation: {mode: always}}]}\n"},
						{path: "rule.md", body: "# " + name + "\n"},
					}
					if name == "second" && other == "release" {
						pkg := newJourneyPackageFrom(t, full, "1.0.0", files)
						remote.SeedRelease(full, pkg.tag, pkg.commit, pkg.archive)
						settings += "  - {source: github:" + full + ", requested: latest}\n"
						continue
					}
					dir := name + "'s package"
					for _, file := range files {
						reverify2Put(t, project.root, filepath.Join(dir, file.path), file.body, 0644)
					}
					settings += "  - {source: github:" + full + ", requested: local, path: " + dir + "}\n"
					if name == "second" && other == "authorized local" {
						project.run(0, "install", "file:"+dir, "--lock-only")
						if err := os.Remove(project.path(dependency.LockFilename)); err != nil {
							t.Fatal(err)
						}
					}
				}
				reverify2Put(t, project.root, "agents.yaml", settings, 0644)
				reverify2Put(t, project.root, "personal.txt", "owner bytes\n", 0644)
				before := project.snapshot()
				t.Chdir(project.root)
				diag := project.runExact(1, "install").stderr
				if !strings.Contains(diag, "To authorize and refresh this directory, run acr install ") || strings.Contains(diag, "Report persistent failures") {
					t.Fatal(diag)
				}
				commands := func(text string) []string {
					var lines []string
					for line := range strings.SplitSeq(text, "\n") {
						if strings.HasPrefix(line, "acr install ") {
							lines = append(lines, line)
						}
					}
					return lines
				}
				var sequence []string
				for _, command := range []string{"check", "realize", "verify"} {
					exit := cli.ExitOperational
					if command == "verify" {
						exit = cli.ExitChanges
					}
					got := project.runExact(exit, command).stderr
					if sequence == nil {
						sequence = commands(got)
					}
					if !reflect.DeepEqual(commands(got), sequence) {
						t.Fatalf("%s recovery differs: %s", command, got)
					}
				}
				if len(sequence) < 2 || !strings.Contains(diag, "run "+sequence[0]+"\n") {
					t.Fatal(diag, sequence)
				}
				project.assertUnchanged(before, "missing-grant diagnostics")
				replay := func(line string) string {
					t.Helper()
					t.Chdir(t.TempDir())
					argv, err := exec.Command("sh", "-c", `acr() { printf '%s\0' "$@"; }`+"\n"+line).Output()
					if err != nil {
						t.Fatal(err)
					}
					return project.runExact(0, strings.Split(strings.TrimSuffix(string(argv), "\x00"), "\x00")...).stdout
				}
				for i, line := range sequence {
					out := replay(line)
					if i == len(sequence)-1 {
						break
					}
					if other == "missing local" && i == len(sequence)-2 {
						if !strings.Contains(out, realizeFollowUp(project)) {
							t.Fatal(out)
						}
						_, command, _ := strings.Cut(out, "Run `")
						follow, _, _ := strings.Cut(command, "` to materialize")
						replay(follow)
					} else if !strings.Contains(out, "run "+sequence[i+1]+"\n") || strings.Contains(out, "acr realize") {
						t.Fatal(out)
					}
				}
				want := 2
				if other == "missing local" {
					want++
				}
				if len(sequence) != want || len(loadJourneyState(t, project).Lock.Dependencies) != 2 {
					t.Fatal(diag)
				}
				assertProjectFile(t, project, "personal.txt", "owner bytes\n", 0644)
				project.run(0, "check")
			})
		}
	}
}
