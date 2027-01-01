//go:build darwin || linux

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// terminalJourneys covers the questions acr asks on a real terminal. The
// answers travel through an actual pseudo-terminal, so the interactive path
// is proven by the same probe that decides it in production.
func terminalJourneys() []journeyCase {
	return []journeyCase{
		{leaf: "init", name: "pty-selection-and-reprompt", kind: journeySuccess, run: journeyInitTerminalSuccess},
		{leaf: "init", name: "pty-cancel", kind: journeyRefusal, run: journeyInitTerminalCancel},
	}
}

func (p *journeyProject) runTerminal(answer string, want int, args ...string) journeyRun {
	t := p.t
	t.Helper()
	t.Setenv("CI", "")
	if err := os.Unsetenv("CI"); err != nil {
		t.Fatal(err)
	}
	master, stdin := openTerminalPair(t)
	if _, err := master.WriteString(answer); err != nil {
		t.Fatal(err)
	}
	output, stdout := openTerminalPair(t)
	diagnostics, stderr := openTerminalPair(t)
	out, messages := captureTerminal(t, output), captureTerminal(t, diagnostics)
	full := append(args, "--project", p.root)
	exit := runWith(p.composedClient(), stdin, stdout, stderr, full, p.freshness...)
	const end = "<<end>>"
	for _, stream := range []*os.File{stdout, stderr} {
		if _, err := stream.WriteString(end); err != nil {
			t.Fatal(err)
		}
	}
	r := journeyRun{args: full, stdout: out.text(t, end), stderr: messages.text(t, end), exit: exit}
	if exit != want {
		t.Fatalf("%v exited %d, want %d: %s", args, exit, want, r.output())
	}
	return r
}

func TestInitUnattended(t *testing.T) {
	for _, mode := range []string{"stdout", "stderr", "CI"} {
		t.Run(mode, func(t *testing.T) {
			p := newJourneyProject(t, nil)
			t.Setenv("CI", "")
			if err := os.Unsetenv("CI"); err != nil {
				t.Fatal(err)
			}
			master, slave := openTerminalPair(t)
			if _, err := master.WriteString("codex\nnone\n"); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr io.Writer = slave, slave
			switch mode {
			case "stdout":
				stdout = io.Discard
			case "stderr":
				stderr = io.Discard
			case "CI":
				t.Setenv("CI", "true")
			}
			before := p.snapshot()
			exit := runWith(p.composedClient(), slave, stdout, stderr, []string{"init", "--project", p.root}, p.freshness...)
			if exit != 2 {
				t.Fatalf("%s: exit %d, expected unattended refusal", mode, exit)
			}
			p.assertUnchanged(before, mode)
		})
	}
}

// journeyInitTerminalSuccess answers the setup questions over a terminal, with
// one unparsable answer first, and proves the selection that reaches
// agents.yaml is the one that was typed.
func journeyInitTerminalSuccess(t *testing.T) int {
	project := newJourneyProject(t, nil)
	stderr := project.runTerminal("not-an-agent\nclaude-code cursor\nnone\n", 0, "init").stderr
	if !strings.Contains(stderr, "Which agents") {
		t.Fatalf("the agent question was never asked: %q", stderr)
	}
	if !strings.Contains(stderr, `Unknown choice "not-an-agent"`) {
		t.Fatalf("an unparsable answer was accepted silently: %q", stderr)
	}
	state := loadJourneyState(t, project)
	if !reflect.DeepEqual(state.Project.Agents, []string{"claude-code", "cursor"}) {
		t.Fatalf("agents = %v, want the typed selection", state.Project.Agents)
	}
	if state.Project.Freshness != "none" {
		t.Fatalf("freshness = %q, want the typed policy", state.Project.Freshness)
	}
	return len(state.Project.Agents)
}

// journeyInitTerminalCancel cancels an unanswered agent selection before setup writes.
func journeyInitTerminalCancel(t *testing.T) int {
	project := newJourneyProject(t, nil)
	before := project.snapshot()
	r := project.runTerminal("cancel\n", 2, "init")
	stdout, stderr := r.stdout, r.stderr
	if !strings.Contains(stderr, "setup cancelled") {
		t.Fatalf("a declined setup = %q, want the cancellation refusal", stderr)
	}
	if stdout != "" {
		t.Fatalf("a declined setup wrote %q to stdout", stdout)
	}
	project.assertUnchanged(before, "a declined interactive setup")
	if _, err := os.Stat(project.path("agents.yaml")); err == nil {
		t.Fatal("a declined setup wrote agents.yaml")
	}
	return 1
}

func TestAntigravitySelectsItsOwnRuleHost(t *testing.T) {
	for _, command := range []string{"install", "init"} {
		t.Run(command, func(t *testing.T) {
			github := newJourneyGitHub(t)
			plugin := newJourneyPackage(t, "example/alpha", "1.0.0")
			github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
			project := newJourneyProject(t, github)
			args := []string{command}
			if command == "install" {
				args = append(args, plugin.source)
			} else {
				project.run(0, "install", plugin.source, "--lock-only", "--agent", "codex", "--freshness", "none", "--non-interactive")
			}
			result := project.runTerminal("codex\n", 0, append(args, "--agent", "antigravity", "--freshness", "none")...)
			state := loadJourneyState(t, project)
			if strings.Contains(result.stderr, "Which agent") || strings.Count(result.stderr, "Enabled shared skills") != 1 || !state.Project.SharedSkills || !reflect.DeepEqual(state.Project.Agents, []string{"antigravity"}) {
				t.Fatalf("selection: %+v\n%s", state.Project, result.stderr)
			}
		})
	}
}

func TestInitExplainsOversizedAntigravityBeforeChoices(t *testing.T) {
	github := newJourneyGitHub(t)
	files := newJourneySmallPackage(t, "example/big", "1.0.0").files
	files[1].body = strings.Repeat("r", 12000) + "\n"
	plugin := newJourneyPackageFrom(t, "example/big", "1.0.0", files)
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	project := newJourneyProject(t, github)
	project.run(0, "install", plugin.source, "--lock-only", "--agent", "codex", "--freshness", "none", "--non-interactive")
	notes := strings.Repeat("s", 12000) + "\n"
	reverify2Put(t, project.root, "AGENTS.md", notes, 0644)
	args := []string{"init", "--agent", "antigravity", "--agent", "cursor", "--freshness", "none"}
	piped := project.run(4, append(args, "--non-interactive")...)
	terminal := project.runTerminal("1\n", 0, args...)
	// Measure the proposed two-agent host with notes short enough to realize.
	probe := newJourneyProject(t, github)
	const shortNotes = "s\n"
	reverify2Put(t, probe.root, "AGENTS.md", shortNotes, 0644)
	probe.run(0, "install", plugin.source, "--agent", "antigravity", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	size := len(readProjectFile(t, probe, "AGENTS.md")) + len(notes) - len(shortNotes)
	want := fmt.Sprintf("Antigravity reads 24,000 bytes; AGENTS.md would be %d,%03d.", size/1000, size%1000)
	for _, tc := range []struct{ output, choice string }{{piped.stderr, "Remove antigravity:"}, {terminal.stderr, "Continue without Antigravity?"}} {
		before, _, found := strings.Cut(tc.output, tc.choice)
		if !found || !strings.Contains(before, want) {
			t.Errorf("missing size and limit before %s: %s", tc.choice, tc.output)
		}
	}
}

// An installed agent realization would refuse is not offered again.
func TestOversizedAntigravityIsNotOfferedAgain(t *testing.T) {
	github := newJourneyGitHub(t)
	files := newJourneySmallPackage(t, "example/big", "1.0.0").files
	files[1].body = strings.Repeat("r", 12000) + "\n"
	plugin := newJourneyPackageFrom(t, "example/big", "1.0.0", files)
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	project := newJourneyProject(t, github)
	reverify2Put(t, project.root, "AGENTS.md", strings.Repeat("s", 12000)+"\n", 0644)
	project.run(0, "install", plugin.source, "--agent", "codex", "--freshness", "none", "--non-interactive")
	if err := os.MkdirAll(filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"check"}, {"install", "--non-interactive"}} {
		out := project.run(0, args...)
		if !strings.Contains(out.stderr, "Also installed here: antigravity (AGENTS.md too large).\n") || strings.Contains(out.stderr, "--agent antigravity") {
			t.Errorf("acr %s offered a refused agent:\n%s", args[0], out.stderr)
		}
	}
}

// The installed-agent advisory reads no package after a command that read none.
func TestInstalledAgentAdviceStaysOfflineAfterVerify(t *testing.T) {
	github := newJourneyGitHub(t)
	plugin := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	project := newJourneyProject(t, github)
	project.run(0, "install", plugin.source, "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "realize", "--track")
	if err := os.MkdirAll(filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity"), 0o755); err != nil {
		t.Fatal(err)
	}
	github.ResetRequests()
	out := project.run(0, "verify")
	if !strings.Contains(out.stderr, "Also installed here: antigravity. To see which can be added, run acr check") || strings.Contains(out.stderr, "acr init") {
		t.Fatalf("verify must name the agent without an unchecked command:\n%s", out.stderr)
	}
	if requests := github.Requests(); len(requests) != 0 {
		t.Fatalf("verify reached the network: %v", requests)
	}
}

// Accepting "Continue without Antigravity" at a terminal during realize
// realizes the remaining agents and removes Antigravity from agents.yaml.
func TestRealizeContinuesWithoutAntigravityAtTerminal(t *testing.T) {
	github := newJourneyGitHub(t)
	files := newJourneySmallPackage(t, "example/big", "1.0.0").files
	files[1].body = strings.Repeat("r", 12000) + "\n"
	plugin := newJourneyPackageFrom(t, "example/big", "1.0.0", files)
	github.SeedRelease(plugin.fullName, plugin.tag, plugin.commit, plugin.archive)
	project := newJourneyProject(t, github)
	reverify2Put(t, project.root, "AGENTS.md", strings.Repeat("s", 12000)+"\n", 0644)
	project.run(0, "install", plugin.source, "--agent", "codex", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	agentsYAML := readProjectFile(t, project, "agents.yaml")
	reverify2Put(t, project.root, "agents.yaml", strings.Replace(strings.Replace(agentsYAML, "schemaVersion: 2", "schemaVersion: 6", 1), "    - codex", "    - antigravity\n    - codex", 1), 0644)
	if !strings.Contains(readProjectFile(t, project, "agents.yaml"), "antigravity") {
		t.Fatalf("agents.yaml was not edited:\n%s", agentsYAML)
	}
	result := project.runTerminal("1\n", 0, "realize")
	if !strings.Contains(result.stderr, "Continue without Antigravity?") {
		t.Fatalf("no choice offered:\n%s", result.stderr)
	}
	if got := readProjectFile(t, project, "agents.yaml"); strings.Contains(got, "antigravity") {
		t.Errorf("antigravity stayed in agents.yaml:\n%s", got)
	}
	if !reflect.DeepEqual(loadJourneyState(t, project).Project.Agents, []string{"codex", "cursor"}) {
		t.Errorf("agents: %+v", loadJourneyState(t, project).Project.Agents)
	}
	for _, path := range []string{".cursor", ".codex"} {
		if _, err := os.Stat(project.path(path)); err != nil {
			t.Errorf("%s missing: %v", path, err)
		}
	}
	project.run(0, "check")
}
