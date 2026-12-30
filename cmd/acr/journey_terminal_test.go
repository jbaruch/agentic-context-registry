//go:build darwin || linux

package main

import (
	"bytes"
	"fmt"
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

// journeyInitTerminalSuccess answers the setup questions over a terminal, with
// one unparsable answer first, and proves the selection that reaches
// agents.yaml is the one that was typed.
func journeyInitTerminalSuccess(t *testing.T) int {
	project := newJourneyProject(t, nil)
	master, slave := openTerminalPair(t)
	if _, err := master.WriteString("not-an-agent\nclaude-code cursor\nnone\n"); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	exit := runWith(project.composedClient(), slave, &stdout, &stderr, []string{"init", "--project", project.root})
	if exit != 0 {
		t.Fatalf("interactive init exit = %d\nstdout: %s\nstderr: %s", exit, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "Which agents") {
		t.Fatalf("the agent question was never asked: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "not one of the options") {
		t.Fatalf("an unparsable answer was accepted silently: %q", stderr.String())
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

// journeyInitTerminalCancel proves an empty answer to a question with no
// default declines rather than choosing something nobody asked for.
func journeyInitTerminalCancel(t *testing.T) int {
	project := newJourneyProject(t, nil)
	master, slave := openTerminalPair(t)
	if _, err := master.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	before := project.snapshot()

	// --json is itself a decision not to ask, so the declined answer is only
	// reachable in text mode on a terminal.
	var stdout, stderr bytes.Buffer
	exit := runWith(project.composedClient(), slave, &stdout, &stderr, []string{"init", "--project", project.root})
	if exit != 2 {
		t.Fatalf("a declined setup exit = %d\nstdout: %s\nstderr: %s", exit, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "setup cancelled") {
		t.Fatalf("a declined setup = %q, want the cancellation refusal", stderr.String())
	}
	if stdout.String() != "" {
		t.Fatalf("a declined setup wrote %q to stdout", stdout.String())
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
			master, slave := openTerminalPair(t)
			if _, err := master.WriteString("codex\n"); err != nil {
				t.Fatal(err)
			}
			result := project.runStdin(slave, 0, append(args, "--agent", "antigravity", "--freshness", "none")...)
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
	master, slave := openTerminalPair(t)
	if _, err := master.WriteString("cursor\n"); err != nil {
		t.Fatal(err)
	}
	terminal := project.runStdin(slave, 0, args...)
	// Measure the proposed two-agent host with notes short enough to realize.
	probe := newJourneyProject(t, github)
	const shortNotes = "s\n"
	reverify2Put(t, probe.root, "AGENTS.md", shortNotes, 0644)
	probe.run(0, "install", plugin.source, "--agent", "antigravity", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	size := len(readProjectFile(t, probe, "AGENTS.md")) + len(notes) - len(shortNotes)
	want := fmt.Sprintf("AGENTS.md with package rules comes to %d,%03d bytes; Antigravity reads 24,000.", size/1000, size%1000)
	for _, tc := range []struct{ output, choice string }{{piped.stderr, "Remove Antigravity:"}, {terminal.stderr, "1) cursor"}} {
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
		if !strings.Contains(out.stderr, "\nantigravity: AGENTS.md would exceed 24,000 bytes.\n") || strings.Contains(out.stderr, "--agent antigravity") {
			t.Errorf("acr %s offered a refused agent:\n%s", args[0], out.stderr)
		}
	}
}
