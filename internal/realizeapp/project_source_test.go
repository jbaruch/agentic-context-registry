package realizeapp

import (
	"maps"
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
	beforeSubset := string(readFile(t, filepath.Join(project, "AGENTS.md")))
	if _, msg, code := runCLI(t, app, "realize", "--project", project, "--agent", "claude-code"); code != 0 || beforeSubset != string(readFile(t, filepath.Join(project, "AGENTS.md"))) {
		t.Fatalf("Claude subset changed shared host or failed: %s", msg)
	}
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
	git("add", "-f", "CLAUDE.md")
	requireTrackedHostRefusal(t, project, app, "CLAUDE.md")
	git("rm", "--cached", "--", "CLAUDE.md")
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

func TestProjectSourceSubsetRequiresExistingHost(t *testing.T) {
	project, pkg, state, value := realizationFixture(t)
	state.Project.Agents = []string{"codex", "claude-code"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	gitFixtureCommand(t, project, "init", "-q")
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte(committedProjectText), 0o644)
	app := &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
	before := hashProjectTree(t, project)
	for _, command := range []string{"check", "realize"} {
		_, msg, code := runCLI(t, app, command, "--project", project, "--agent", "claude-code")
		if code != 1 || !strings.Contains(msg, "AGENTS.md") || !strings.Contains(msg, "acr realize") || !strings.Contains(msg, "codex") {
			t.Errorf("%s exited %d with %q, want refusal with host and remedy", command, code, msg)
		}
		if !maps.Equal(before, hashProjectTree(t, project)) {
			t.Errorf("%s changed the project", command)
		}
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
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte(committedProjectText), 0644)
	git := func(args ...string) string { return gitFixtureCommand(t, project, args...) }
	git("add", "AGENTS.md")
	requireTrackedHostRefusal(t, project, app, "AGENTS.md")
	git("rm", "--cached", "--", "AGENTS.md")
	if err := os.Remove(host); err != nil {
		t.Fatal(err)
	}
	run()
	gitFixtureCommand(t, project, "check-ignore", "AGENTS.md")
	rebuilt := string(readFile(t, host))
	if strings.Count(rebuilt, committedProjectText) != 1 || strings.Count(rebuilt, "# Guidance") != 1 || strings.Index(rebuilt, committedProjectText) > strings.Index(rebuilt, "# Guidance") {
		t.Fatal(rebuilt)
	}
}

func requireTrackedHostRefusal(t *testing.T, project string, app *Application, host string) {
	t.Helper()
	tree := hashProjectTree(t, project)
	index := gitFixtureCommand(t, project, "ls-files", "--stage")
	exclude := filepath.Join(project, ".git", "info", "exclude")
	before := string(readFile(t, exclude))
	if _, msg, code := runCLI(t, app, "realize", "--project", project); code == 0 || !strings.Contains(msg, "git rm --cached -- "+host) {
		t.Fatal(msg)
	}
	if !maps.Equal(tree, hashProjectTree(t, project)) || index != gitFixtureCommand(t, project, "ls-files", "--stage") || before != string(readFile(t, exclude)) {
		t.Fatal("tracked host refusal changed project, index or exclusions")
	}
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
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte(committedProjectText), 0644)
	if _, msg, code := runCLI(t, NewApplication(nil), "realize", "--project", project); code != 0 {
		t.Fatal(msg)
	}
	if _, err := os.Stat(filepath.Join(project, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("non-Git project generated a host: %v", err)
	}
	gitFixtureCommand(t, project, "init", "-q")
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte("<!-- acr:example -->\n"), 0644)
	if _, msg, code := runCLI(t, NewApplication(nil), "realize", "--project", project); code == 0 || !strings.Contains(msg, "AGENTS.source.md") {
		t.Fatal(msg)
	}
	if _, err := os.Stat(filepath.Join(project, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("invalid source generated a host: %v", err)
	}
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
	gitFixtureCommand(t, project, "init", "-q")
	override := filepath.Join(project, ".claude", "CLAUDE.md")
	writeFixture(t, override, []byte("independent host\n"), 0o644)
	app := &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
	if _, msg, code := runCLI(t, app, "realize", "--project", project); code == 0 || !strings.Contains(msg, "twice in Copilot") {
		t.Fatal(msg)
	}
	writeFixture(t, override, []byte("@../AGENTS.md\n"), 0o644)
	if _, msg, code := runCLI(t, app, "realize", "--project", project); code != 0 {
		t.Fatal(msg)
	}
}

func TestCodexProjectSourceShadowed(t *testing.T) {
	project, _, app := freshCheckout(t, nil)
	gitFixtureCommand(t, project, "init", "-q")
	hostPath := filepath.Join(project, "AGENTS.md")
	if err := os.Remove(hostPath); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(project, "AGENTS.source.md")
	override := filepath.Join(project, "AGENTS.override.md")
	const overrideText = "# Codex project instructions\n"
	writeFixture(t, source, []byte(committedProjectText), 0644)
	writeFixture(t, override, []byte(overrideText), 0644)
	before := hashProjectTree(t, project)
	if _, msg, code := runCLI(t, app, "realize", "--project", project); code == 0 || !strings.Contains(msg, "AGENTS.override.md") || !maps.Equal(before, hashProjectTree(t, project)) {
		t.Fatal(msg)
	}
	writeFixture(t, source, []byte(committedProjectText+"\n"+overrideText), 0644)
	if err := os.Remove(override); err != nil {
		t.Fatal(err)
	}
	if _, msg, code := runCLI(t, app, "realize", "--project", project); code != 0 {
		t.Fatal(msg)
	}
	host := string(readFile(t, hostPath))
	if !strings.Contains(host, committedProjectText+"\n"+overrideText) {
		t.Fatalf("generated host is missing merged project instructions: %q", host)
	}
}

func TestTrackedProjectSourceRetainsClaudeImport(t *testing.T) {
	project, pkg, state, value := realizationFixture(t)
	state.Project.TrackRealized = true
	state.Project.Agents = []string{"claude-code"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	gitFixtureCommand(t, project, "init", "-q")
	writeFixture(t, filepath.Join(project, "AGENTS.source.md"), []byte(committedProjectText), 0644)
	writeFixture(t, filepath.Join(project, "CLAUDE.md"), []byte("@AGENTS.source.md\n"), 0644)
	app := &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
	for range 2 {
		if _, msg, code := runCLI(t, app, "realize", "--project", project); code != 0 {
			t.Fatal(msg)
		}
	}
	body := string(readFile(t, filepath.Join(project, "AGENTS.source.md")))
	if !strings.HasPrefix(body, committedProjectText) || !strings.Contains(body, "# Guidance") || string(readFile(t, filepath.Join(project, "CLAUDE.md"))) != "@AGENTS.source.md\n" {
		t.Fatal(body)
	}
}

func TestCursorSubsetChecksRetainedProjectSource(t *testing.T) {
	project, _, state, _ := realizationFixture(t)
	state.Project.Dependencies, state.Lock.Dependencies = nil, nil
	state.Project.Agents = []string{"codex", "cursor"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	gitFixtureCommand(t, project, "init", "-q")
	source := filepath.Join(project, "AGENTS.source.md")
	writeFixture(t, source, []byte("First version.\n"), 0644)
	app := NewApplication(nil)
	realizeProject(t, app, project)
	check := []string{"check", "--agent", "cursor", "--project", project}
	if _, stderr, code := runCLI(t, app, check...); code != 0 {
		t.Fatalf("current root: %s", stderr)
	}
	writeFixture(t, source, []byte("Updated instructions.\n"), 0644)
	if _, stderr, code := runCLI(t, app, check...); code == 0 || !strings.Contains(stderr, "--agent codex") {
		t.Fatalf("stale root: exit %d, %s", code, stderr)
	}
	realizeProject(t, app, project)
	if _, stderr, code := runCLI(t, app, check...); code != 0 {
		t.Fatalf("refreshed root: %s", stderr)
	}
}
