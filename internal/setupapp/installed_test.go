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
	for _, want := range []string{"detected_agent_not_selected: grok was detected", "once a package ships a hook", "run 'acr init --agent grok' in the project directory, which leaves out claude-code."} {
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

// What the project tree shows stays selected, as before installed detection.
// The agent only the machine shows is the one left out beside it.
func TestFirstSetupKeepsProjectGrokAndWithholdsInstalledClaudeCode(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	application := installedApplication(nil, &recordingPrompter{interactive: true}, []string{"grok"}, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"grok"}) {
		t.Fatalf("written agents = %#v, want the project's grok kept", got)
	}
	for _, want := range []string{"detected_agent_not_selected: claude-code was detected", "once a package ships a hook", "run 'acr init --agent claude-code' in the project directory, which leaves out grok."} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want %q", stderr, want)
		}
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
			application := installedApplication(nil, prompter, []string{"cursor"}, "grok")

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

// The stored layout decides: with sharedSkills an Antigravity that only the
// machine shows sits beside codex, as the same explicit agent list would.
func TestAgentAllSelectsEveryDetectedAgent(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := configuredProject(t, sharedSkillsProject)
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

// The implicit default keeps a conflict the project tree already shows, but
// all names the whole detected set, so the same conflict refuses it.
func TestAgentAllRefusesAConflictTheProjectTreeShows(t *testing.T) {
	t.Parallel()

	for _, command := range [][]string{{"init"}, {"install", "github:example/team-plugins"}} {
		command := command
		t.Run(command[0], func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			inner := &scriptedApplication{}
			application := installedApplication(inner, &recordingPrompter{interactive: true}, []string{"claude-code", "grok"})

			stdout, stderr, exitCode := runSetupCLI(t, application, append(command, "--project", root, "--agent", "all")...)

			if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "--agent all would select claude-code, grok") ||
				!strings.Contains(stderr, "once a package ships a hook") || strings.Contains(stderr, "for example") {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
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

// The notice wording shared by the rows below.
const (
	noticeLead   = "installed_agent_not_selected: installed on this machine but not selected in agents.yaml: %s; 'acr realize' and 'acr check' cover only the selected agents unless --agent names others."
	noticeAdd    = " To add %s, run 'acr init %s' and then 'acr realize' in the project directory."
	noticeGrok   = " Not offered: %s, because grok also loads the hook and skill files ACR realizes for claude-code and cursor, and realization refuses that combination once a package ships a hook."
	noticeAgy    = " Not offered: antigravity, because antigravity loads package skills only with 'sharedSkills: true' in agents.yaml and package rules only from a root AGENTS.md that codex or claude-code realizes, without cursor."
	noticeCursor = " Not offered: cursor, because cursor would load package rules twice beside antigravity, from AGENTS.md and .cursor/rules, and realization refuses that once a package ships a rule."

	sharedSkillsProject = "schemaVersion: 6\nagents:\n  - codex\nsharedSkills: true\nfreshness: outdated\n"
	noticeHeldEnd       = " To select one anyway, name the whole selection with 'acr init --agent' in the project directory.\n"
)

// Every installed agent the project omits is named. The ones one acr init can
// add get the command, which never mentions --project, so it says where to run.
func TestRealizeAndCheckNameInstalledAgentsTheProjectOmits(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		stored     string
		commands   []string
		wantNotice string
	}{
		"one installed agent missing": {
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "codex"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "claude-code", "claude-code", "--agent claude-code --agent codex"),
		},
		"several installed agents missing": {
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "cursor-agent"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "claude-code, cursor", "claude-code, cursor", "--agent claude-code --agent codex --agent cursor"),
		},
		"everything installed is selected": {stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"codex"}},
		"nothing installed":                {stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n"},
		"grok is named but not offered beside a selected claude-code": {
			stored: "schemaVersion: 2\nagents:\n  - claude-code\nfreshness: outdated\n", commands: []string{"claude", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeGrok+noticeHeldEnd, "grok", "grok"),
		},
		"claude-code and cursor are named but not offered beside a selected grok": {
			stored: "schemaVersion: 7\nagents:\n  - grok\nfreshness: outdated\n", commands: []string{"claude", "cursor-agent", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeGrok+noticeHeldEnd, "claude-code, cursor", "claude-code, cursor"),
		},
		"missing grok and claude-code offer claude-code only": {
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+noticeGrok+noticeHeldEnd, "claude-code, grok", "claude-code", "--agent claude-code --agent codex", "grok"),
		},
		"antigravity is named with its layout requirements": {
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "agy"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+noticeAgy+noticeHeldEnd, "antigravity, claude-code", "claude-code", "--agent claude-code --agent codex"),
		},
		"antigravity is offered where the layout has sharedSkills": {
			stored: sharedSkillsProject, commands: []string{"agy"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity", "antigravity", "--agent antigravity --agent codex"),
		},
		"cursor is not offered beside a selected antigravity and codex": {
			stored: strings.Replace(sharedSkillsProject, "  - codex\n", "  - antigravity\n  - codex\n", 1), commands: []string{"cursor-agent"},
			wantNotice: fmt.Sprintf(noticeLead+noticeCursor+noticeHeldEnd, "cursor"),
		},
		// realize --agent codex succeeds here, and every installed agent is
		// missing from the stored selection.
		"an agents.yaml that selects nothing": {
			stored: "schemaVersion: 2\nagents: []\nfreshness: outdated\n", commands: []string{"claude", "codex"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "claude-code, codex", "claude-code, codex", "--agent claude-code --agent codex"),
		},
	}
	for name, test := range tests {
		test := test
		for _, command := range []string{"realize", "check"} {
			command := command
			t.Run(name+"/"+command, func(t *testing.T) {
				t.Parallel()
				root := configuredProject(t, test.stored)
				application := installedApplication(succeeding(), &recordingPrompter{}, nil, test.commands...)
				if _, err := dependency.LoadState(root); err != nil {
					t.Fatalf("fixture must be readable so a silent row is not a failed read: %v", err)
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

func TestInstalledAgentNoticeStaysSilentWithoutAProjectFile(t *testing.T) {
	t.Parallel()

	application := installedApplication(succeeding(), &recordingPrompter{}, nil, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "check", "--project", t.TempDir())

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("check exit = %d, stderr = %q, want no notice before setup", exitCode, stderr)
	}
}

// The suggested command replaces the selection, so it is printed only when
// the whole selection it would name, stored agents included, has no conflict
// in this project. Otherwise the notice gives the refusal and no command.
func TestInstalledAgentNoticePrintsNoCommandRealizationWouldRefuse(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		stored, file string
		commands     []string
		wantReason   string
	}{
		"stored selection already conflicts": {
			stored: "schemaVersion: 7\nagents:\n  - claude-code\n  - grok\nfreshness: outdated\n", commands: []string{"claude", "grok", "codex"},
			wantReason: "once a package ships a hook",
		},
		"added agent moves the rule host away from a stored one": {
			stored: "schemaVersion: 7\nagents:\n  - grok\nfreshness: outdated\n", file: "AGENTS.override.md", commands: []string{"grok", "codex"},
			wantReason: "not AGENTS.override.md",
		},
	} {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := configuredProject(t, test.stored)
			if test.file != "" {
				if err := os.WriteFile(filepath.Join(root, test.file), []byte("Project notes.\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			application := installedApplication(succeeding(), &recordingPrompter{}, nil, test.commands...)

			_, stderr, exitCode := runSetupCLI(t, application, "realize", "--project", root)

			lead := fmt.Sprintf(noticeLead+" No 'acr init --agent' command is suggested to add codex, because realization would refuse that selection in this project layout: ", "codex")
			if exitCode != cli.ExitSuccess || !strings.HasPrefix(stderr, lead) || !strings.Contains(stderr, test.wantReason) || strings.Contains(stderr, "run 'acr init") {
				t.Fatalf("realize exit = %d, stderr = %q, want the refusal %q and no command", exitCode, stderr, test.wantReason)
			}
		})
	}
}

// acr check answers drift with exit 3. That is the run where an operator is
// reading the output, so the notice must survive it without changing the exit.
func TestInstalledAgentNoticeAccompaniesCheckDrift(t *testing.T) {
	t.Parallel()

	drift := &scriptedApplication{outcomes: []scriptedOutcome{{err: &cli.Error{ExitCode: cli.ExitChanges, Code: "realization_changes", Message: "1 change"}}}}
	root := storedProject(t)
	application := installedApplication(drift, &recordingPrompter{}, nil, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "check", "--project", root)

	if exitCode != cli.ExitChanges || !strings.Contains(stderr, "installed_agent_not_selected: ") || !strings.Contains(stderr, "1 change") {
		t.Fatalf("check exit = %d, stderr = %q, want exit 3 with the drift and the notice", exitCode, stderr)
	}
}

// First-time setup writes no sharedSkills layout, so an Antigravity that is
// only installed is left out, by name, with what selecting it takes.
func TestFirstSetupWithholdsInstalledAntigravityAndNamesIt(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		project    []string
		commands   []string
		wantAgents []string
		wantInit   string
	}{
		"beside codex":             {project: []string{"codex"}, commands: []string{"agy"}, wantAgents: []string{"codex"}, wantInit: "run 'acr init --agent antigravity --agent codex' in the project directory, then add 'sharedSkills: true' to agents.yaml"},
		"the command drops cursor": {commands: []string{"agy", "codex", "cursor-agent"}, wantAgents: []string{"codex", "cursor"}, wantInit: "run 'acr init --agent antigravity --agent codex' in the project directory, which leaves out cursor, then add 'sharedSkills: true' to agents.yaml"},
		"project files select it":  {project: []string{"antigravity", "codex"}, commands: []string{"agy"}, wantAgents: []string{"antigravity", "codex"}},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			application := installedApplication(nil, &recordingPrompter{interactive: true}, test.project, test.commands...)

			_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

			if exitCode != cli.ExitSuccess {
				t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
			}
			if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, test.wantAgents) {
				t.Fatalf("written agents = %#v, want %#v", got, test.wantAgents)
			}
			if test.wantInit == "" {
				if stderr != "" {
					t.Fatalf("stderr = %q, want no notice for a selected antigravity", stderr)
				}
				return
			}
			for _, want := range []string{"detected_agent_not_selected: antigravity was detected", "package skills only with 'sharedSkills: true'", test.wantInit} {
				if !strings.Contains(stderr, want) {
					t.Fatalf("stderr = %q, want %q", stderr, want)
				}
			}
		})
	}
}

// With nothing else detected the refusal still names the agent setup saw.
func TestFirstSetupNamesAWithheldAntigravityWhenNothingElseIsDetected(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	application := installedApplication(nil, &recordingPrompter{interactive: true}, nil, "agy")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitUsage || !strings.Contains(stderr, "detected_agent_not_selected: antigravity was detected") || !strings.Contains(stderr, "no agent adapter selected") {
		t.Fatalf("init exit = %d, stderr = %q, want the refusal and the withheld agent", exitCode, stderr)
	}
	// sharedSkills alone leaves antigravity without a rule host, so the
	// notice must not print a command realization would still refuse.
	if !strings.Contains(stderr, "No 'acr init --agent' command is suggested") || strings.Contains(stderr, "run 'acr init") {
		t.Fatalf("stderr = %q, want no acr init command for antigravity alone", stderr)
	}
	assertNoProjectFile(t, root)
}

func TestAgentAllRefusesAnInstalledAntigravityBeforeWriting(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	application := installedApplication(nil, &recordingPrompter{interactive: true}, []string{"codex"}, "agy")

	stdout, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--agent", "all")

	if exitCode != cli.ExitUsage || stdout != "" {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	for _, want := range []string{"--agent all would select antigravity, codex", "sharedSkills: true", "for example --agent codex"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want %q", stderr, want)
		}
	}
	assertNoProjectFile(t, root)
}

// The project tree shows Antigravity and Codex, so they stay selected, and a
// Cursor only the machine shows is left out: beside them realization refuses
// the first package rule, which Cursor would load twice.
func TestFirstSetupWithholdsInstalledCursorBesideProjectAntigravityAndCodex(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	application := installedApplication(nil, &recordingPrompter{interactive: true}, []string{"antigravity", "codex"}, "cursor-agent")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"antigravity", "codex"}) {
		t.Fatalf("written agents = %#v, want cursor left out", got)
	}
	for _, want := range []string{"detected_agent_not_selected: cursor was detected", "would load package rules twice beside antigravity", "run 'acr init --agent codex --agent cursor' in the project directory, which leaves out antigravity."} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want %q", stderr, want)
		}
	}
}

// With sharedSkills stored, Antigravity and Codex are accepted and Cursor is
// the agent realization tells the operator to remove.
func TestAgentAllRefusesCursorBesideAntigravityAndCodex(t *testing.T) {
	t.Parallel()

	root := configuredProject(t, sharedSkillsProject)
	application := installedApplication(nil, &recordingPrompter{interactive: true}, []string{"antigravity", "codex"}, "cursor-agent")

	stdout, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--agent", "all")

	if exitCode != cli.ExitUsage || stdout != "" {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	for _, want := range []string{"--agent all would select antigravity, codex, cursor", "cursor would load package rules twice beside antigravity", "for example --agent antigravity --agent codex"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want %q", stderr, want)
		}
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("stored agents = %#v, want the refusal to write nothing", got)
	}
}

// Grok does not load AGENTS.override.md, where Codex rules land in this
// project, so realization would refuse the first package rule beside it.
func TestFirstSetupWithholdsGrokWhereItCannotLoadTheRuleHost(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		file       string
		wantAgents []string
	}{
		"override":       {file: "AGENTS.override.md", wantAgents: []string{"codex"}},
		"root AGENTS.md": {file: "AGENTS.md", wantAgents: []string{"codex", "grok"}},
	} {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, test.file), []byte("Project notes.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			application := installedApplication(nil, &recordingPrompter{interactive: true}, []string{"codex"}, "grok")

			_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

			if exitCode != cli.ExitSuccess {
				t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
			}
			if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, test.wantAgents) {
				t.Fatalf("written agents = %#v, want %#v", got, test.wantAgents)
			}
			// codex beside grok is refused in this project whatever else is
			// selected, so the notice has no command to give.
			withheld := strings.Contains(stderr, "detected_agent_not_selected: grok was detected") && strings.Contains(stderr, "not AGENTS.override.md") &&
				strings.Contains(stderr, "No 'acr init --agent' command is suggested, because realization would refuse that selection in this project layout.") &&
				!strings.Contains(stderr, "run 'acr init")
			if want := len(test.wantAgents) == 1; withheld != want {
				t.Fatalf("withheld notice = %t, want %t; stderr = %q", withheld, want, stderr)
			}
		})
	}
}

// install reads --agent only on a first install of a SOURCE. Elsewhere all is
// ignored like any agent name, so neither a failing detection nor a detected
// conflict can refuse an install whose selection it could not change.
func TestInstallIgnoresAgentAllWhereItSelectsNothing(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		configured bool
		args       []string
	}{
		"configured project":           {configured: true, args: []string{"install", "github:example/team-plugins"}},
		"bare install":                 {configured: true, args: []string{"install"}},
		"bare install, no agents.yaml": {args: []string{"install"}},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			if test.configured {
				root = storedProject(t)
			}
			inner := succeeding()
			application := NewApplication(inner, &recordingPrompter{interactive: true}, machineWith("claude", "grok"))
			application.detect = (&failingDetector{}).detect

			_, stderr, exitCode := runSetupCLI(t, application, append(test.args, "--project", root, "--agent", "all")...)

			if exitCode != cli.ExitSuccess {
				t.Fatalf("install exit = %d, stderr = %q", exitCode, stderr)
			}
			if len(inner.calls) != 1 || len(inner.calls[0].Agents) != 0 {
				t.Fatalf("inner invocations = %#v, want one install with no agent override", inner.calls)
			}
			if test.configured {
				if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
					t.Fatalf("stored agents = %#v, want them unchanged", got)
				}
			}
		})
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

func TestFirstSetupPromptOffersInstalledAntigravityUnselected(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":    {Values: []string{"antigravity", "codex"}},
		"freshness": {Values: []string{"outdated"}},
	}}
	root := t.TempDir()
	application := installedApplication(nil, prompter, []string{"codex"}, "agy")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stderr = %q, want an operator's own choice accepted without a notice", exitCode, stderr)
	}
	question, _ := prompter.question("agents")
	if got := selectedOptions(question); !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("pre-selected agents = %#v, want antigravity offered unselected", got)
	}
	for _, option := range question.Options {
		if option.Value == "antigravity" && !strings.Contains(option.Label, "needs sharedSkills") {
			t.Fatalf("antigravity label = %q, want the reason it is unselected", option.Label)
		}
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"antigravity", "codex"}) {
		t.Fatalf("written agents = %#v, want the answer", got)
	}
}
