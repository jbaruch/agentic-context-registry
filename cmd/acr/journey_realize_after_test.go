package main

import (
	"os"
	"strings"
	"testing"
)

// realizeAfterJourneys covers the realization that closes install, update and
// uninstall, and the --lock-only flag that stops before it. `acr check` is the
// observer throughout: it exits 0 when the native files match the lock and 3
// when realization is still owed.
func realizeAfterJourneys() []journeyCase {
	return []journeyCase{
		{leaf: "install", name: "realizes-unless-lock-only", kind: journeySuccess, run: journeyInstallRealizes},
		{leaf: "install", name: "realization-fails-after-resolve", kind: journeyRefusal, run: journeyInstallRealizationFailure},
		{leaf: "update", name: "realizes-unless-lock-only", kind: journeySuccess, run: journeyUpdateRealizes},
		{leaf: "uninstall", name: "lock-only-leaves-outputs", kind: journeySuccess, run: journeyUninstallLockOnly},
	}
}

const realizeFollowUp = "run 'acr realize' to materialize locked artifacts"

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
	if strings.Contains(text.stdout, realizeFollowUp) || !strings.Contains(text.stdout, "realization change(s) for codex") {
		t.Fatalf("first install = %q, want the applied realization and no follow-up", text.stdout)
	}
	first.run(0, "check")

	// --lock-only stops after the state files and names the follow-up.
	lockOnly := newJourneyProject(t, github)
	lockOnly.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	stopped := lockOnly.run(0, "install", alpha.source, "--non-interactive", "--lock-only")
	if !strings.Contains(stopped.stdout, realizeFollowUp) {
		t.Fatalf("install --lock-only = %q, want the realize follow-up", stopped.stdout)
	}
	if len(loadJourneyState(t, lockOnly).Lock.Dependencies) != 1 {
		t.Fatal("install --lock-only did not write the lock row")
	}
	assertProjectAbsent(t, lockOnly, guide)
	lockOnly.run(3, "check")
	// A repeat changes nothing, and realization is still owed.
	repeated := lockOnly.run(0, "install", alpha.source, "--non-interactive", "--lock-only")
	if !strings.Contains(repeated.stdout, "already current") || !strings.Contains(repeated.stdout, realizeFollowUp) {
		t.Fatalf("unchanged install --lock-only = %q, want the realize follow-up", repeated.stdout)
	}
	lockOnly.run(0, "realize")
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
	if !strings.Contains(bare.stdout, "No agents are configured") || strings.Contains(bare.stdout, realizeFollowUp) {
		t.Fatalf("install without agents = %q, want the no-agents explanation", bare.stdout)
	}
	return 5
}

// journeyInstallRealizationFailure proves a realization refusal after a
// successful resolve keeps the realization exit and code, says the state files
// were written, and is finished by plain realize once the cause is gone.
func journeyInstallRealizationFailure(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
	occupied := nativeSkillDirectory(".claude", alpha.fullName, "advocate") + "/SKILL.md"
	reverify2Put(t, project.root, occupied, "# Written by the operator\n", 0o644)

	before := project.snapshot()
	preview := project.run(4, "install", alpha.source, "--non-interactive", "--dry-run", "--json")
	if failure := journeyError(t, preview.stderr); failure["code"] != "realization_conflict" || !strings.Contains(failure["message"].(string), "nothing was written") {
		t.Fatalf("install --dry-run over an occupied target = %q", preview.stderr)
	}
	project.assertUnchanged(before, "a refused install preview")

	refused := project.run(4, "install", alpha.source, "--non-interactive", "--json")
	failure := journeyError(t, refused.stderr)
	message, _ := failure["message"].(string)
	if failure["code"] != "realization_conflict" || !strings.Contains(message, "agents.yaml and .agents/registry.lock were written") || !strings.Contains(message, "run 'acr realize'") {
		t.Fatalf("install over an occupied target = %q, want the realization conflict naming the written state and plain realize", refused.stderr)
	}
	if journeyEnvelope(t, refused.stderr)["result"].(map[string]any)["changed"] != true {
		t.Fatalf("failed install result = %q, want the committed dependency change", refused.stderr)
	}
	if len(loadJourneyState(t, project).Lock.Dependencies) != 1 {
		t.Fatal("the resolved lock row was not kept after realization failed")
	}
	assertProjectFile(t, project, occupied, "# Written by the operator\n", 0o644)

	if err := os.Remove(project.path(occupied)); err != nil {
		t.Fatal(err)
	}
	project.run(0, "realize")
	project.run(0, "check")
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
	if !strings.Contains(stopped.stdout, realizeFollowUp) {
		t.Fatalf("update --lock-only = %q, want the realize follow-up", stopped.stdout)
	}
	if lockedCommits(t, project)[v2.source] != v2.commit {
		t.Fatal("update --lock-only did not advance the lock")
	}
	assertProjectFile(t, project, guide, v1.body(t, "skills/advocate/references/guide.md"), 0o644)
	project.run(3, "check")

	github.SeedRelease(v3.fullName, v3.tag, v3.commit, v3.archive)
	settled := project.snapshot()
	preview := project.run(0, "update", "--dry-run")
	if !strings.Contains(preview.stdout, "Realization would apply") {
		t.Fatalf("update --dry-run = %q, want the realization preview", preview.stdout)
	}
	project.assertUnchanged(settled, "acr update --dry-run")

	updated := project.run(0, "update", "--json")
	if _, ok := journeyResult(t, updated.stdout)["realization"].(map[string]any); !ok {
		t.Fatalf("update result = %q, want its realization", updated.stdout)
	}
	assertProjectFile(t, project, guide, v3.body(t, "skills/advocate/references/guide.md"), 0o644)
	project.run(0, "check")
	return 3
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
	if !strings.Contains(stopped.stdout, realizeFollowUp) {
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
	stranded := emptied.run(0, "uninstall", alpha.source, "--lock-only")
	const followUp = "run 'acr realize --agent codex'"
	if !strings.Contains(stranded.stdout, followUp) {
		t.Fatalf("uninstall --lock-only without selected agents = %q, want %q", stranded.stdout, followUp)
	}
	assertProjectFile(t, emptied, guide, alpha.body(t, "skills/advocate/references/guide.md"), 0o644)
	emptied.run(0, "realize", "--agent", "codex")
	assertProjectAbsent(t, emptied, guide)
	if agents := loadJourneyState(t, emptied).Project.Agents; len(agents) != 0 {
		t.Fatalf("agents after the follow-up = %v, want the empty selection kept", agents)
	}
	return 3
}
