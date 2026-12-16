package realizeapp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
)

func TestProjectSourceHosts(t *testing.T) {
	project, pkg, state, value := realizationFixture(t)
	// This package block sorts before the project block by canonical ID.
	state.Project.Dependencies[0].Source = "github:example/sample"
	state.Lock.Dependencies[0].Source = "github:example/sample"
	state.Project.Agents = []string{"claude-code", "codex", "cursor"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	app := &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
	git := func(args ...string) string { return gitFixtureCommand(t, project, args...) }
	git("init", "-q")
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte(committedProjectText), 0644)
	writeFixture(t, filepath.Join(project, ".gitignore"), []byte(".agents/*\n!.agents/.gitignore\n"), 0644)
	git("add", "agents.yaml", "AGENTS.source.md", ".gitignore")
	index := git("ls-files", "--stage")
	run := func() {
		t.Helper()
		if _, err, code := runCLI(t, app, "realize", "--project", project); code != 0 {
			t.Fatal(err)
		}
	}
	run()
	if got := git("ls-files", "--stage"); got != index {
		t.Fatalf("index changed: %s", got)
	}
	for _, host := range []string{"AGENTS.md", "CLAUDE.md"} {
		git("check-ignore", host)
	}
	agents := filepath.Join(project, "AGENTS.md")
	body := string(readFile(t, agents))
	if !strings.Contains(body, committedProjectText) || strings.Index(body, "# Guidance") < strings.Index(body, committedProjectText) || !strings.Contains(string(readFile(t, filepath.Join(project, "CLAUDE.md"))), "\n@AGENTS.md\n") {
		t.Fatal(body)
	}
	graph, err := preserve.DiscoverIncludeGraph(project)
	if err != nil {
		t.Fatal(err)
	}
	if !graph.Reachable("CLAUDE.md", "AGENTS.md") {
		t.Fatal("generated Claude import is missing from the include graph")
	}
	git("add", ".agents/.gitignore")
	git("-c", "user.name=Example", "-c", "user.email=test@example.org", "commit", "-qm", "Record source")
	writeFixture(t, filepath.Join(pkg, "rules/guidance.md"), []byte("# Updated\n"), 0644)
	run()
	if !strings.Contains(string(readFile(t, agents)), "# Updated") || git("status", "--porcelain") != "" {
		t.Fatal("upgrade did not cleanly update the host")
	}
	edited := append(readFile(t, agents), []byte("outside edit\n")...)
	writeFixture(t, agents, edited, 0644)
	if _, msg, code := runCLI(t, app, "realize", "--project", project); code == 0 || !strings.Contains(msg, "AGENTS.source.md") || string(readFile(t, agents)) != string(edited) {
		t.Fatal(msg)
	}
}

func TestProjectSourceMigratesSharedHost(t *testing.T) {
	project, _, app := freshCheckout(t, []byte(committedProjectText))
	gitFixtureCommand(t, project, "init", "-q")
	run := func() {
		t.Helper()
		if _, msg, code := runCLI(t, app, "realize", "--project", project); code != 0 {
			t.Fatal(msg)
		}
	}
	run()
	requireSharedAgentsLedger(t, project)
	host := filepath.Join(project, "AGENTS.md")
	old := string(readFile(t, host))
	gitFixtureCommand(t, project, "add", "AGENTS.md")
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte(committedProjectText), 0644)
	if _, msg, code := runCLI(t, app, "realize", "--project", project); code == 0 || !strings.Contains(msg, "git rm --cached -- AGENTS.md") || string(readFile(t, host)) != old {
		t.Fatal(msg)
	}
	gitFixtureCommand(t, project, "rm", "--cached", "--", "AGENTS.md")
	if err := os.Remove(host); err != nil {
		t.Fatal(err)
	}
	run()
	gitFixtureCommand(t, project, "check-ignore", "AGENTS.md")
}

func TestProjectSourceWithoutPackages(t *testing.T) {
	project, _, state, _ := realizationFixture(t)
	state.Project.Dependencies = nil
	state.Lock.Dependencies = nil
	state.Project.Agents = []string{"cursor"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	gitFixtureCommand(t, project, "init", "-q")
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte(committedProjectText), 0644)
	if _, msg, code := runCLI(t, NewApplication(nil), "realize", "--project", project); code != 0 {
		t.Fatal(msg)
	}
	if !strings.Contains(string(readFile(t, filepath.Join(project, "AGENTS.md"))), committedProjectText) {
		t.Fatal("missing project text")
	}
	// Import discovery must inspect project text inside its managed block.
	host := filepath.Join(project, "AGENTS.md")
	before := string(readFile(t, host))
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte("@missing.md\n"), 0644)
	if _, msg, code := runCLI(t, NewApplication(nil), "realize", "--project", project); code == 0 || !strings.Contains(msg, "missing.md") || string(readFile(t, host)) != before {
		t.Fatal(msg)
	}

}

func TestProjectSourceChecksVisibleRuleHosts(t *testing.T) {
	project, pkg, state, value := realizationFixture(t)
	state.Project.Agents = []string{"claude-code", "codex", "copilot"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte(committedProjectText), 0o644)
	override := filepath.Join(project, "AGENTS.override.md")
	writeFixture(t, override, []byte("independent host\n"), 0o644)
	app := &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
	if _, msg, code := runCLI(t, app, "realize", "--project", project); code == 0 || !strings.Contains(msg, "twice in Copilot") {
		t.Fatal(msg)
	}
	writeFixture(t, override, []byte("@AGENTS.md\n"), 0o644)
	if _, msg, code := runCLI(t, app, "realize", "--project", project); code != 0 {
		t.Fatal(msg)
	}
}
