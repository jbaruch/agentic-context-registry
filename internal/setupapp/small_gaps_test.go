package setupapp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// A bare install in a new project has no package to carry the setup. Without a
// terminal it refuses before the inner install writes anything.
func TestBareInstallInNewProjectRefusesWithoutAgents(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	inner := succeeding()
	app := installedApplication(inner, &recordingPrompter{}, []string{"codex"})
	_, stderr, code := runSetupCLI(t, app, "install", "--project", root, "--non-interactive")
	if code != cli.ExitUsage || len(inner.calls) != 0 || !strings.Contains(stderr, "No agents selected. Nothing was written.") ||
		!strings.Contains(stderr, cli.ProjectCommand(root, "acr", "init", "--agent", "NAME")) {
		t.Fatalf("refusal %d with %d inner calls: %s", code, len(inner.calls), stderr)
	}
	assertNoProjectFile(t, root)
	// A preview and a freshness-only install keep their contracts.
	for _, flag := range [][]string{{"--dry-run"}, {"--freshness", "none"}} {
		if _, stderr, code := runSetupCLI(t, app, append([]string{"install", "--project", root, "--non-interactive"}, flag...)...); code != 0 || len(inner.calls) != 1 {
			t.Fatalf("%v: %d %s", flag, code, stderr)
		}
		inner.calls = nil
	}
}

// At a terminal the same two questions as 'install SOURCE' choose the setup,
// and the install carries the answers.
func TestBareInstallInNewProjectAsksTheSetupQuestions(t *testing.T) {
	t.Parallel()
	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":    {Values: []string{"codex"}},
		"freshness": {Values: []string{"none"}},
	}}
	inner := succeeding()
	app := installedApplication(inner, prompter, []string{"codex"})
	_, stderr, code := runSetupCLI(t, app, "install", "--project", t.TempDir())
	if code != 0 || len(inner.calls) != 1 || !strings.EqualFold(string(inner.calls[0].Freshness), "none") || len(inner.calls[0].OfferedAgents) != 1 || inner.calls[0].OfferedAgents[0] != "codex" {
		t.Fatalf("exit %d, calls %+v: %s", code, inner.calls, stderr)
	}
	if _, asked := prompter.question("freshness"); !asked {
		t.Fatal("the freshness question was not asked")
	}
}

// A returning owner who names one agent sees which saved agents are gone.
func TestInitNamesTheAgentsItReplaces(t *testing.T) {
	t.Parallel()
	root := configuredProject(t, "schemaVersion: 2\nagents:\n  - codex\n  - cursor\nfreshness: none\n")
	app := installedApplication(succeeding(), &recordingPrompter{}, nil)
	stdout, stderr, code := runSetupCLI(t, app, "init", "--project", root, "--agent", "cursor", "--non-interactive")
	if code != 0 || !strings.HasPrefix(stdout, "Replaced codex, cursor with cursor. Name every agent to keep.\nSelected cursor") {
		t.Fatalf("init %d: %s %s", code, stdout, stderr)
	}
	stdout, _, _ = runSetupCLI(t, app, "init", "--project", root, "--agent", "cursor", "--non-interactive")
	if strings.Contains(stdout, "Replaced") {
		t.Fatalf("an unchanged selection reported a replacement: %s", stdout)
	}
	stdout, _, _ = runSetupCLI(t, app, "init", "--project", root, "--agent", "cursor", "--agent", "codex", "--non-interactive")
	if strings.Contains(stdout, "Replaced") {
		t.Fatalf("adding an agent reported a replacement: %s", stdout)
	}
}

// A lock that outlived agents.yaml needs the restore message, not a request
// for agents that init would then refuse.
func TestBareInstallWithOrphanLockNamesTheRestore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.Declaration{{Source: "github:owner/plugin", Requested: "latest"}}},
		Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.LockedDependency{{
			Source: "github:owner/plugin", Requested: "latest", Kind: dependency.ResolutionRelease, ReleaseID: 5, Tag: "v1.0.0",
			Commit: strings.Repeat("1", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("3", 64),
		}}},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, dependency.ProjectFilename)); err != nil {
		t.Fatal(err)
	}
	inner := succeeding()
	app := installedApplication(inner, &recordingPrompter{}, []string{"codex"})
	_, stderr, code := runSetupCLI(t, app, "install", "--project", root, "--non-interactive")
	if code == 0 || len(inner.calls) != 0 || !strings.Contains(stderr, "agents.yaml is missing beside .agents/registry.lock. Nothing was written.\nRestore agents.yaml from backup.") || strings.Contains(stderr, "No agents selected") {
		t.Fatalf("exit %d with %d inner calls: %s", code, len(inner.calls), stderr)
	}
}
