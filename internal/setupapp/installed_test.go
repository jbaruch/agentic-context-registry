package setupapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// machineWith is a host that has exactly the named agent CLIs on PATH and no
// home directory, so a test never observes the machine it runs on.
func machineWith(commands ...string) setup.Host {
	return setup.Host{LookPath: func(name string) (string, error) {
		for _, command := range commands {
			if command == name {
				return "/fake/bin/" + name, nil
			}
		}
		return "", errors.New("not found")
	}}
}

// installedApplication detects projectAgents in the project tree and the
// agents behind commands on the machine.
func installedApplication(inner cli.Application, prompter Prompter, projectAgents []string, commands ...string) *Application {
	application := NewApplication(inner, prompter, machineWith(commands...))
	application.detect = func(context.Context, string) ([]string, error) {
		return append([]string(nil), projectAgents...), nil
	}
	return application
}

func succeeding() *scriptedApplication {
	return &scriptedApplication{outcomes: []scriptedOutcome{{result: cli.Result{Message: "done", Value: map[string]bool{"ok": true}}}}}
}

func assertNoProjectFile(t *testing.T, root string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, dependency.ProjectFilename)); !os.IsNotExist(err) {
		t.Fatalf("a refused command wrote %s: %v", dependency.ProjectFilename, err)
	}
}

// TestFirstSetupSelectsInstalledAgentsBesideProjectFiles is the reported
// defect: a project holding only Codex files, on a machine that also has
// Claude Code, must not select codex alone.
func TestFirstSetupSelectsInstalledAgentsBesideProjectFiles(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := t.TempDir()
	application := installedApplication(nil, prompter, []string{"codex"}, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"claude-code", "codex"}) {
		t.Fatalf("written agents = %#v, want the project agent and the installed one", got)
	}
}

func TestFirstSetupPromptPreselectsInstalledAgents(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":    {Values: []string{"claude-code", "codex"}},
		"freshness": {Values: []string{"outdated"}},
	}}
	root := t.TempDir()
	application := installedApplication(nil, prompter, []string{"codex"}, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	question, asked := prompter.question("agents")
	if !asked {
		t.Fatal("init did not ask the agent question")
	}
	if got := selectedOptions(question); !reflect.DeepEqual(got, []string{"claude-code", "codex"}) {
		t.Fatalf("pre-selected agents = %#v, want the project agent and the installed one", got)
	}
}

func TestFirstInstallSelectsInstalledAgents(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := t.TempDir()
	inner := succeeding()
	application := installedApplication(inner, prompter, []string{"codex"}, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "install", "github:example/team-plugins", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("install exit = %d, stderr = %q", exitCode, stderr)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"claude-code", "codex"}) {
		t.Fatalf("written agents = %#v, want the project agent and the installed one", got)
	}
}

func TestConfiguredProjectKeepsItsSelectionWhateverIsInstalled(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := storedProject(t)
	application := installedApplication(nil, prompter, nil, "claude", "cursor-agent")

	stdout, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess || !strings.Contains(stdout, "already selects codex") {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("stored agents = %#v, want an installed agent to change nothing", got)
	}
}

func TestFirstSetupWithholdsGrokBesideClaudeCodeAndNamesIt(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := t.TempDir()
	application := installedApplication(nil, prompter, nil, "claude", "grok")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"claude-code"}) {
		t.Fatalf("written agents = %#v, want grok left out of the default", got)
	}
	for _, want := range []string{"detected_agent_not_selected: grok was detected", "once a package ships a hook", "acr init --agent claude-code --agent grok"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want %q", stderr, want)
		}
	}
}

func TestFirstSetupKeepsGrokBesideCodex(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := t.TempDir()
	application := installedApplication(nil, prompter, nil, "codex", "grok")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex", "grok"}) {
		t.Fatalf("written agents = %#v, want grok selected beside codex", got)
	}
}

func TestFirstSetupPromptOffersWithheldGrokUnselected(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		answer     []string
		wantNotice bool
	}{
		"operator accepts the default": {answer: []string{"cursor"}, wantNotice: true},
		"operator adds grok":           {answer: []string{"cursor", "grok"}},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
				"agents":    {Values: test.answer},
				"freshness": {Values: []string{"outdated"}},
			}}
			root := t.TempDir()
			application := installedApplication(nil, prompter, []string{"grok"}, "cursor-agent")

			_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root)

			if exitCode != cli.ExitSuccess {
				t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
			}
			question, _ := prompter.question("agents")
			if got := selectedOptions(question); !reflect.DeepEqual(got, []string{"cursor"}) {
				t.Fatalf("pre-selected agents = %#v, want grok offered unselected", got)
			}
			for _, option := range question.Options {
				if option.Value == "grok" && !strings.Contains(option.Label, "not pre-selected") {
					t.Fatalf("grok label = %q, want the reason it is unselected", option.Label)
				}
			}
			if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, test.answer) {
				t.Fatalf("written agents = %#v, want the answer %#v", got, test.answer)
			}
			if noticed := strings.Contains(stderr, "detected_agent_not_selected"); noticed != test.wantNotice {
				t.Fatalf("withheld notice = %t, want %t; stderr = %q", noticed, test.wantNotice, stderr)
			}
		})
	}
}

func TestAgentAllSelectsEveryDetectedAgent(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := storedProject(t)
	application := installedApplication(nil, prompter, []string{"codex"}, "claude", "agy")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--agent", "all")

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	if len(prompter.asked) != 0 {
		t.Fatalf("--agent all asked %d question(s)", len(prompter.asked))
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"antigravity", "claude-code", "codex"}) {
		t.Fatalf("written agents = %#v, want every detected agent", got)
	}
}

func TestAgentAllRefusesAKnownConflictBeforeWriting(t *testing.T) {
	t.Parallel()

	for _, command := range [][]string{{"init"}, {"install", "github:example/team-plugins"}} {
		command := command
		t.Run(command[0], func(t *testing.T) {
			t.Parallel()
			prompter := &recordingPrompter{interactive: true}
			root := t.TempDir()
			inner := &scriptedApplication{}
			application := installedApplication(inner, prompter, nil, "claude", "codex", "grok")

			stdout, stderr, exitCode := runSetupCLI(t, application, append(command, "--project", root, "--agent", "all")...)

			if exitCode != cli.ExitUsage || stdout != "" {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			for _, want := range []string{"--agent all would select claude-code, codex, grok", "once a package ships a hook", "--agent claude-code --agent codex"} {
				if !strings.Contains(stderr, want) {
					t.Fatalf("stderr = %q, want %q", stderr, want)
				}
			}
			if len(inner.calls) != 0 {
				t.Fatalf("a refused --agent all reached the inner application %d time(s)", len(inner.calls))
			}
			assertNoProjectFile(t, root)
		})
	}
}

func TestAgentAllWithNothingDetectedRefuses(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := t.TempDir()

	stdout, stderr, exitCode := runSetupCLI(t, installedApplication(nil, prompter, nil), "init", "--project", root, "--agent", "all", "--json")

	if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, `"code":"no_agent_selected"`) || !strings.Contains(stderr, "--agent all found no supported agent") {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	assertNoProjectFile(t, root)
}

func TestAgentAllSurfacesAFailedProjectDetection(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := t.TempDir()
	application := NewApplication(nil, prompter, machineWith("claude"))
	application.detect = (&failingDetector{}).detect

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--agent", "all")

	if exitCode != cli.ExitOperational || !strings.Contains(stderr, "detection must not run") {
		t.Fatalf("init exit = %d, stderr = %q, want the detection failure reported", exitCode, stderr)
	}
	assertNoProjectFile(t, root)
}

// TestAgentAllOnRealizeAndCheckLeavesConflictsToRealization passes the grok
// and claude-code pair through: those commands know the packages, so their
// own refusal decides whether a hook makes the pair unusable.
func TestAgentAllOnRealizeAndCheckLeavesConflictsToRealization(t *testing.T) {
	t.Parallel()

	for _, command := range []string{"realize", "check"} {
		command := command
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			inner := succeeding()
			root := storedProject(t)
			application := installedApplication(inner, &recordingPrompter{}, []string{"codex"}, "claude", "grok")

			_, stderr, exitCode := runSetupCLI(t, application, command, "--project", root, "--agent", "all")

			if exitCode != cli.ExitSuccess {
				t.Fatalf("%s exit = %d, stderr = %q", command, exitCode, stderr)
			}
			if len(inner.calls) != 1 || !reflect.DeepEqual(inner.calls[0].Agents, []string{"claude-code", "codex", "grok"}) {
				t.Fatalf("inner invocations = %#v, want every detected agent", inner.calls)
			}
		})
	}
}

func TestRealizeAndCheckNameInstalledAgentsTheProjectOmits(t *testing.T) {
	t.Parallel()

	const stored = "schemaVersion: %d\nagents:\n  - %s\nfreshness: outdated\n"
	tests := map[string]struct {
		schema     int
		agent      string
		commands   []string
		wantNotice string
	}{
		"one installed agent missing": {
			schema: 2, agent: "codex", commands: []string{"claude", "codex"},
			wantNotice: "installed_agent_not_selected: installed on this machine but not selected in agents.yaml: claude-code; nothing is realized for an agent the project does not select. To add, run 'acr init --agent claude-code --agent codex' and then 'acr realize'.\n",
		},
		"several installed agents missing": {
			schema: 2, agent: "codex", commands: []string{"claude", "agy"},
			wantNotice: "installed_agent_not_selected: installed on this machine but not selected in agents.yaml: antigravity, claude-code; nothing is realized for an agent the project does not select. To add, run 'acr init --agent antigravity --agent claude-code --agent codex' and then 'acr realize'.\n",
		},
		"everything installed is selected": {schema: 2, agent: "codex", commands: []string{"codex"}},
		"nothing installed":                {schema: 2, agent: "codex"},
		"grok is not offered beside a selected claude-code": {
			schema: 2, agent: "claude-code", commands: []string{"claude", "grok"},
		},
		"claude-code is not offered beside a selected grok": {
			schema: 7, agent: "grok", commands: []string{"claude", "cursor-agent", "grok"},
		},
		"missing grok and claude-code offer claude-code only": {
			schema: 2, agent: "codex", commands: []string{"claude", "grok"},
			wantNotice: "installed_agent_not_selected: installed on this machine but not selected in agents.yaml: claude-code; nothing is realized for an agent the project does not select. To add, run 'acr init --agent claude-code --agent codex' and then 'acr realize'.\n",
		},
	}
	for name, test := range tests {
		test := test
		for _, command := range []string{"realize", "check"} {
			command := command
			t.Run(name+"/"+command, func(t *testing.T) {
				t.Parallel()
				root := configuredProject(t, fmt.Sprintf(stored, test.schema, test.agent))
				application := installedApplication(succeeding(), &recordingPrompter{}, nil, test.commands...)
				if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{test.agent}) {
					t.Fatalf("fixture agents = %#v, want %q readable so a silent row is not a failed read", got, test.agent)
				}

				stdout, stderr, exitCode := runSetupCLI(t, application, command, "--project", root)

				if exitCode != cli.ExitSuccess || !strings.Contains(stdout, "done") {
					t.Fatalf("%s exit = %d, stdout = %q, stderr = %q; a notice must not fail the command", command, exitCode, stdout, stderr)
				}
				if stderr != test.wantNotice {
					t.Fatalf("%s stderr = %q, want %q", command, stderr, test.wantNotice)
				}
			})
		}
	}
}

// A stored grok beside claude-code is valid until a package ships a hook. The
// suggested command replaces the selection, so it must repeat grok.
func TestInstalledAgentNoticeKeepsEveryStoredAgentInItsCommand(t *testing.T) {
	t.Parallel()

	root := configuredProject(t, "schemaVersion: 7\nagents:\n  - claude-code\n  - grok\nfreshness: outdated\n")
	application := installedApplication(succeeding(), &recordingPrompter{}, nil, "claude", "grok", "codex")
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"claude-code", "grok"}) {
		t.Fatalf("fixture agents = %#v, want claude-code and grok readable", got)
	}

	_, stderr, exitCode := runSetupCLI(t, application, "realize", "--project", root)

	want := "installed_agent_not_selected: installed on this machine but not selected in agents.yaml: codex; nothing is realized for an agent the project does not select. To add, run 'acr init --agent claude-code --agent codex --agent grok' and then 'acr realize'.\n"
	if exitCode != cli.ExitSuccess || stderr != want {
		t.Fatalf("realize exit = %d, stderr = %q, want %q", exitCode, stderr, want)
	}
}

func TestInstalledAgentNoticeIsEchoedInJSON(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	application := installedApplication(succeeding(), &recordingPrompter{}, nil, "claude")

	stdout, _, exitCode := runSetupCLI(t, application, "check", "--project", root, "--json")

	if exitCode != cli.ExitSuccess || !strings.Contains(stdout, `"notices":[{"code":"installed_agent_not_selected"`) {
		t.Fatalf("check exit = %d, stdout = %q, want the notice in the envelope", exitCode, stdout)
	}
}

func TestInstalledAgentNoticeIsLimitedToSuccessfulRealizeAndCheck(t *testing.T) {
	t.Parallel()

	failed := &scriptedApplication{outcomes: []scriptedOutcome{{err: &cli.Error{ExitCode: cli.ExitOperational, Code: "realization_failed", Message: "boom"}}}}
	tests := map[string]struct {
		inner *scriptedApplication
		args  []string
	}{
		"failed realize": {inner: failed, args: []string{"realize"}},
		"other command":  {inner: succeeding(), args: []string{"list"}},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := storedProject(t)
			application := installedApplication(test.inner, &recordingPrompter{}, nil, "claude")

			_, stderr, _ := runSetupCLI(t, application, append(test.args, "--project", root)...)

			if strings.Contains(stderr, "installed_agent_not_selected") {
				t.Fatalf("stderr = %q, want no installed-agent notice", stderr)
			}
		})
	}
}
