package setupapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/lockpolicy"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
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

// First-time setup keeps what the project tree shows and leaves out an agent
// that only the machine shows when realization would refuse the pair, naming
// it with what selecting it takes.
func TestFirstSetupSelectsCompatibleInstalledAgents(t *testing.T) {
	t.Parallel()

	const skills = "Grok would load the same package skill"
	tests := map[string]struct {
		project    []string
		commands   []string
		files      map[string]string
		detectTree bool
		wantAgents []string
		wantNotice []string
	}{
		"grok beside claude-code and cursor": {
			commands: []string{"claude", "cursor-agent", "grok"}, wantAgents: []string{"claude-code", "cursor"},
			wantNotice: []string{"detected_agent_not_selected: grok was detected", skills, "run 'acr init --agent cursor --agent grok' in the project directory, which leaves out claude-code."},
		},
		"project shows both skill trees and grok": {
			project: []string{"claude-code", "cursor", "grok"}, wantAgents: []string{"claude-code", "cursor"},
			wantNotice: []string{"detected_agent_not_selected: grok was detected", skills},
		},
		"project grok stays beside installed claude-code and cursor": {
			project: []string{"grok"}, commands: []string{"claude", "cursor-agent"}, wantAgents: []string{"cursor", "grok"},
			wantNotice: []string{"detected_agent_not_selected: claude-code was detected", skills, "run 'acr init --agent claude-code --agent cursor' in the project directory, which leaves out grok."},
		},
		"antigravity needs sharedSkills and the command drops cursor": {
			commands: []string{"agy", "codex", "cursor-agent"}, wantAgents: []string{"codex", "cursor"},
			wantNotice: []string{"detected_agent_not_selected: antigravity was detected", "package skills only with 'sharedSkills: true'", "run 'acr init --agent antigravity --agent codex --shared-skills' in the project directory, which leaves out cursor (this shares plugin skills through .agents/skills)"},
		},
		"cursor beside project antigravity and codex": {
			project: []string{"antigravity", "codex"}, commands: []string{"cursor-agent"}, wantAgents: []string{"antigravity", "codex"},
			wantNotice: []string{"detected_agent_not_selected: cursor was detected", "would load package rules twice beside antigravity", "run 'acr init --agent codex --agent cursor' in the project directory, which leaves out antigravity."},
		},
		"grok where codex rules land in AGENTS.override.md": {
			project: []string{"codex"}, commands: []string{"grok"}, files: map[string]string{"AGENTS.override.md": "Project notes.\n"}, wantAgents: []string{"codex"},
			wantNotice: []string{"detected_agent_not_selected: grok was detected", "not AGENTS.override.md", "run 'acr init --agent grok' in the project directory, which leaves out codex."},
		},
		"project codex and grok with codex also installed in an override layout": {
			detectTree: true, commands: []string{"codex"},
			files:      map[string]string{"AGENTS.override.md": "Project notes.\n", ".grok/config.toml": ""},
			wantAgents: []string{"codex"},
			wantNotice: []string{"detected_agent_not_selected: grok was detected", "not AGENTS.override.md", "run 'acr init --agent grok' in the project directory, which leaves out codex."},
		},
		"refusing project antigravity keeps project grok and installed cursor": {
			detectTree: true, commands: []string{"cursor-agent"},
			files:      map[string]string{"AGENTS.md": "Read @[guide](guide.md).\n", "guide.md": "Project guide.\n", "GEMINI.md": "Project notes.\n", ".grok/config.toml": ""},
			wantAgents: []string{"codex", "cursor", "grok"},
			wantNotice: []string{"detected_agent_not_selected: antigravity was detected", "contains an inline include"},
		},
		"grok beside codex with a root AGENTS.md": {
			project: []string{"codex"}, commands: []string{"grok"}, files: map[string]string{"AGENTS.md": "Project notes.\n"}, wantAgents: []string{"codex", "grok"},
		},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			for name, content := range test.files {
				path := filepath.Join(root, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			application := NewApplication(nil, &recordingPrompter{interactive: true}, machineWith(test.commands...))
			if !test.detectTree {
				application.detect = func(context.Context, string) ([]string, error) { return test.project, nil }
			}

			_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

			if exitCode != cli.ExitSuccess {
				t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
			}
			if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, test.wantAgents) {
				t.Fatalf("written agents = %#v, want %#v", got, test.wantAgents)
			}
			if len(test.wantNotice) == 0 && stderr != "" {
				t.Fatalf("stderr = %q, want no notice", stderr)
			}
			for _, want := range test.wantNotice {
				if !strings.Contains(stderr, want) {
					t.Fatalf("stderr = %q, want %q", stderr, want)
				}
			}
		})
	}
}

func TestFirstSetupPromptOffersWithheldGrokUnselected(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		project    []string
		command    string
		withheld   string
		label      string
		wantSelect []string
		answer     []string
		wantNotice bool
	}{
		"operator accepts the default": {project: []string{"claude-code", "cursor"}, command: "grok", withheld: "grok", label: "not pre-selected", wantSelect: []string{"claude-code", "cursor"}, answer: []string{"claude-code", "cursor"}, wantNotice: true},
		"operator adds grok":           {project: []string{"claude-code", "cursor"}, command: "grok", withheld: "grok", label: "not pre-selected", wantSelect: []string{"claude-code", "cursor"}, answer: []string{"claude-code", "cursor", "grok"}},
		"operator adds antigravity":    {project: []string{"codex"}, command: "agy", withheld: "antigravity", label: "not pre-selected", wantSelect: []string{"codex"}, answer: []string{"antigravity", "codex"}},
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
			application := installedApplication(succeeding(), prompter, test.project, test.command)

			_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root)

			if exitCode != cli.ExitSuccess {
				t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
			}
			question, _ := prompter.question("agents")
			if got := selectedOptions(question); !reflect.DeepEqual(got, test.wantSelect) {
				t.Fatalf("pre-selected agents = %#v, want %#v", got, test.wantSelect)
			}
			for _, option := range question.Options {
				if option.Value == test.withheld && !strings.Contains(option.Label, test.label) {
					t.Fatalf("%s label = %q, want the reason it is unselected", test.withheld, option.Label)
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

func TestAgentAllUsesPlannedClaudeImport(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.source.md"), []byte("Project guidance\n"), 0644); err != nil {
		t.Fatal(err)
	}
	app := installedApplication(nil, &recordingPrompter{}, []string{"codex", "claude-code", "copilot"})
	_, msg, code := runSetupCLI(t, app, "init", "--project", root, "--agent", "all")
	if code != cli.ExitSuccess || !reflect.DeepEqual(loadedProject(t, root).Agents, []string{"claude-code", "codex", "copilot"}) {
		t.Fatalf("init exit %d: %s", code, msg)
	}
}

func TestAgentAllRefusesAKnownConflictBeforeWriting(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		command  []string
		project  []string
		commands []string
		want     []string
	}{
		"init, installed conflict with an alternative": {
			command: []string{"init", "--non-interactive", "--dry-run"}, commands: []string{"claude", "codex", "grok"},
			want: []string{
				"--agent all would select claude-code, codex, grok\ngrok loads root AGENTS.md",
				"once a package ships a rule\nnothing was written\nName the agents instead.\nRemove grok: acr init --agent claude-code --agent codex",
			},
		},
		"init, project agents with a skill conflict": {
			command: []string{"init"}, project: []string{"claude-code", "cursor", "grok"},
			want: []string{"--agent all would select claude-code, cursor, grok", "Grok would load the same package skill", "Remove grok: acr init --agent claude-code --agent cursor"},
		},
		"init, no single removal fits": {
			command: []string{"init"}, project: []string{"antigravity", "claude-code", "codex", "cursor", "grok"},
			want: []string{"--agent all would select antigravity, claude-code, codex, cursor, grok", "Name the agents instead.\nRetry with: acr init --agent antigravity --agent claude-code --agent codex --shared-skills"},
		},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			inner := &scriptedApplication{}
			application := installedApplication(inner, &recordingPrompter{interactive: true}, test.project, test.commands...)

			stdout, stderr, exitCode := runSetupCLI(t, application, append(append([]string(nil), test.command...), "--project", root, "--agent", "all")...)

			if exitCode != cli.ExitUsage || stdout != "" {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			for _, want := range test.want {
				if !strings.Contains(stderr, want) {
					t.Fatalf("stderr = %q, want %q", stderr, want)
				}
			}
			if test.command[0] == "init" && len(inner.calls) != 0 {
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

// TestAgentAllOnCheckLeavesConflictsToRealization passes the grok
// and claude-code pair through: check knows the packages, so its
// own refusal decides whether a hook makes the pair unusable.
func TestAgentAllOnCheckLeavesConflictsToRealization(t *testing.T) {
	t.Parallel()

	for _, command := range []string{"check"} {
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
	noticeLead          = "installed_agent_not_selected: Also installed here: %s."
	noticeAdd           = " To add %s, run:\nacr init %s --non-interactive --project PROJECT && acr realize --project PROJECT"
	noticeNone          = " None can be added. For the reasons, run acr check --json --project PROJECT."
	sharedSkillsProject = "schemaVersion: 6\nagents:\n  - codex\nsharedSkills: true\nfreshness: outdated\n"
)

// Every installed agent the project omits is named. The ones one acr init can
// add get project-scoped commands that save the selection and write the files.
func TestCheckNamesInstalledAgentsTheProjectOmits(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		stored      string
		commands    []string
		wantNotice  string
		files       map[string]string
		managedBody string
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
		"grok is named but not offered beside a selected claude-code and cursor": {
			stored: "schemaVersion: 2\nagents:\n  - claude-code\n  - cursor\nfreshness: outdated\n", commands: []string{"claude", "cursor-agent", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeNone+"\n", "grok"),
		},
		"claude-code is named but not offered beside a selected grok and the offered cursor": {
			stored: "schemaVersion: 7\nagents:\n  - grok\nfreshness: outdated\n", commands: []string{"claude", "cursor-agent", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "claude-code, cursor", "cursor", "--agent cursor --agent grok"),
		},
		"missing grok and claude-code offer claude-code only": {
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "claude-code, grok", "claude-code", "--agent claude-code --agent codex"),
		},
		"antigravity is named though only claude-code can be added": {
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "agy"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity, claude-code", "claude-code", "--agent claude-code --agent codex"),
		},
		"antigravity is offered where the layout has sharedSkills": {
			stored: sharedSkillsProject, commands: []string{"agy"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity", "antigravity", "--agent antigravity --agent codex"),
		},
		"cursor is offered when the override layout withholds antigravity": {
			stored: sharedSkillsProject, commands: []string{"agy", "cursor-agent"},
			files:      map[string]string{"AGENTS.override.md": "Project notes.\n"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity, cursor", "cursor", "--agent codex --agent cursor"),
		},
		"oversized root withholds antigravity even with sharedSkills": {
			stored: sharedSkillsProject, commands: []string{"agy"},
			files:      map[string]string{"AGENTS.md": strings.Repeat("é", 12_001) + "\n"},
			wantNotice: fmt.Sprintf(noticeLead+noticeNone+"\n", "antigravity"),
		},
		"preserved inline include with a managed block withholds antigravity": {
			stored: sharedSkillsProject, commands: []string{"agy"}, managedBody: "Package rules.\n",
			files:      map[string]string{"AGENTS.md": "Read @[guide](guide.md).\n", "guide.md": "Project guide.\n"},
			wantNotice: fmt.Sprintf(noticeLead+noticeNone+"\n", "antigravity"),
		},
		"inline include in a replaceable managed block allows antigravity": {
			stored: sharedSkillsProject, commands: []string{"agy"}, managedBody: "Read @[guide](guide.md).\n",
			files:      map[string]string{"AGENTS.md": "Project notes.\n", "guide.md": "Project guide.\n"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity", "antigravity", "--agent antigravity --agent codex"),
		},
		"cursor is not offered beside a selected antigravity and codex": {
			stored: strings.Replace(sharedSkillsProject, "  - codex\n", "  - antigravity\n  - codex\n", 1), commands: []string{"cursor-agent"},
			wantNotice: fmt.Sprintf(noticeLead+noticeNone+"\n", "cursor"),
		},
		"no command is suggested where realization would refuse the whole selection": {
			stored: "schemaVersion: 7\nagents:\n  - claude-code\n  - cursor\n  - grok\nfreshness: outdated\n", commands: []string{"claude", "cursor-agent", "grok", "codex"},
			files:      map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "Project notes.\n"},
			wantNotice: fmt.Sprintf(noticeLead+noticeNone+"\n", "codex"),
		},
		// Every installed agent is missing from the stored selection.
		"an agents.yaml that selects nothing": {
			stored: "schemaVersion: 2\nagents: []\nfreshness: outdated\n", commands: []string{"claude", "codex"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "claude-code, codex", "claude-code, codex", "--agent claude-code --agent codex"),
		},
	}
	for name, test := range tests {
		test := test
		for _, command := range []string{"check"} {
			command := command
			t.Run(name+"/"+command, func(t *testing.T) {
				t.Parallel()
				root := configuredProject(t, test.stored)
				for name, content := range test.files {
					if name == "AGENTS.md" && test.managedBody != "" {
						owner := adapter.OwnerRef{Source: "github:example/team-plugins", ArtifactID: "rules"}
						insertion := adapter.MarkdownInsertion{
							Owner: owner, AdapterID: "codex", BlockID: adapter.CanonicalMarkdownBlockID(owner, "codex"), Body: []byte(test.managedBody),
						}
						compiled, err := preserve.NewCompiler().CompileMarkdown(t.Context(), adapter.MarkdownCompileRequest{
							Target:  adapter.SharedTarget{Path: name, Observed: &adapter.ObservedFile{Content: []byte(content), Mode: 0o644}},
							Desired: []adapter.MarkdownInsertion{insertion},
						})
						if err != nil {
							t.Fatal(err)
						}
						content = string(compiled.Candidate.Content)
					}
					if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				application := installedApplication(succeeding(), &recordingPrompter{}, nil, test.commands...)
				if _, err := dependency.LoadState(root); err != nil {
					t.Fatalf("fixture must be readable so a silent row is not a failed read: %v", err)
				}

				stdout, stderr, exitCode := runSetupCLI(t, application, command, "--project", root)

				if exitCode != cli.ExitSuccess || !strings.Contains(stdout, "done") {
					t.Fatalf("%s exit = %d, stdout = %q, stderr = %q; a notice must not fail the command", command, exitCode, stdout, stderr)
				}
				if stderr != strings.ReplaceAll(test.wantNotice, "PROJECT", "'"+root+"'") {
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

func TestInstallExpandsAgentAllOnBareAndConfiguredInstalls(t *testing.T) {
	t.Parallel()
	inner := succeeding()
	app := installedApplication(inner, &recordingPrompter{}, []string{"codex"}, "claude")
	_, stderr, code := runSetupCLI(t, app, "install", "--project", t.TempDir(), "--agent", "all")
	if code != 0 || len(inner.calls) != 1 || !reflect.DeepEqual(inner.calls[0].OfferedAgents, []string{"claude-code", "codex"}) {
		t.Fatalf("bare install --agent all: calls %+v, stderr %s", inner.calls, stderr)
	}
	_, stderr, code = runSetupCLI(t, app, "install", "--project", storedProject(t), "--agent", "all")
	if code != cli.ExitUsage || !strings.Contains(stderr, "acr init --project") || len(inner.calls) != 1 {
		t.Fatal(stderr)
	}
}

func TestInstallProtectsPolicyWithoutAgents(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"--agent", "cursor"}} {
		root := configuredProject(t, "schemaVersion: 2\nagents: []\nfreshness: none\n")
		app := installedApplication(dependency.NewApplication(nil), &recordingPrompter{}, nil)
		_, stderr, code := runSetupCLI(t, app, append([]string{"install", "--project", root, "--non-interactive", "--freshness", "outdated"}, args...)...)
		project := loadedProject(t, root)
		if code != cli.ExitUsage || !strings.Contains(stderr, "none to outdated") || project.Freshness != "none" || len(project.Agents) != 0 {
			t.Errorf("unapproved change with %v: %d %s %+v", args, code, stderr, project)
		}
	}
}

func TestInstallConfirmsOneAddition(t *testing.T) {
	t.Parallel()
	root := storedProject(t)
	prompt := &recordingPrompter{interactive: true}
	app := installedApplication(dependency.NewApplication(nil), prompt, nil)
	args := []string{"install", "--project", root, "--agent", "cursor", "--agent", "codex"}
	_, stderr, code := runSetupCLI(t, app, args...)
	q, ok := prompt.question("install-setup")
	if code != cli.ExitUsage || !ok || len(q.Options) != 2 || q.Options[0].Value != "add" || q.Options[1].Value != "cancel" {
		t.Fatalf("confirmation: %+v, %d %s", q, code, stderr)
	}
}

func TestInstallPreviewRequiresTheSameSetupAsApply(t *testing.T) {
	t.Parallel()
	root := storedProject(t)
	app := installedApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, nil)
	before := hashTree(t, root)
	args := []string{"install", "--project", root, "--agent", "cursor", "--freshness", "none", "--non-interactive"}
	_, refusal, code := runSetupCLI(t, app, args...)
	out, preview, previewCode := runSetupCLI(t, app, append(args, "--dry-run")...)
	if code != cli.ExitUsage || previewCode != code || preview != refusal || !strings.Contains(preview, cli.ProjectCommand(root, "acr", "init")+"\n") || !strings.Contains(preview, "acr init --agent NAME ... --non-interactive") || strings.Contains(preview, "--agent cursor") || strings.Contains(out, "Rerun without") {
		t.Fatalf("apply %d %s, preview %d %s %s", code, refusal, previewCode, out, preview)
	}
	if !reflect.DeepEqual(before, hashTree(t, root)) {
		t.Fatal("refused setup changed the project")
	}
}

func TestInstallPolicyRecoveryWithoutAgents(t *testing.T) {
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	app := lockpolicy.NewApplication(installedApplication(dependency.NewApplication(nil), &recordingPrompter{}, nil))
	if _, stderr, code := runSetupCLI(t, app, "install", "--lock-only", "--project", root, "--freshness", "install", "--non-interactive"); code != 0 {
		t.Fatal(stderr)
	}
	if out, err := exec.Command("git", "-C", root, "check-ignore", dependency.LockFilename).CombinedOutput(); err != nil {
		t.Fatalf("initial lock should be ignored: %s %v", out, err)
	}
	if _, stderr, code := runSetupCLI(t, app, "install", "--project", root, "--freshness", "none", "--non-interactive"); code != cli.ExitUsage || !strings.Contains(stderr, "acr init --project '"+root+"'") {
		t.Fatalf("recovery %d: %s", code, stderr)
	}
	_, stderr, code := runSetupCLI(t, app, "init", "--freshness", "none", "--non-interactive", "--project", root)
	project := loadedProject(t, root)
	if code != 0 || project.Freshness != "none" || len(project.Agents) != 0 {
		t.Fatalf("init %d: %s %+v", code, stderr, project)
	}
	status, err := exec.Command("git", "-C", root, "status", "--porcelain", "-uall").CombinedOutput()
	if err != nil || !strings.Contains(string(status), dependency.LockFilename) {
		t.Fatalf("lock should be visible: %s %v", status, err)
	}
}

func TestInstallEnablesExplicitlyDisabledSharing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("native Windows does not support local package installs")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := configuredProject(t, "schemaVersion: 6\nfreshness: none\nsharedSkills: false\n")
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	app := NewApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, machineWith(), unreachableGitHub{})
	source := filepath.Join(t.TempDir(), "team skill")
	if err := os.CopyFS(source, os.DirFS("../preserve/testdata/markdown-existing/package")); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	args := []string{"install", "--project", root, "--agent", "antigravity", "--non-interactive", "file:" + source}
	_, stderr, code := runSetupCLI(t, app, append(args, "--dry-run")...)
	if code != 0 || !strings.Contains(stderr, "Would change sharedSkills from false to true") || !reflect.DeepEqual(before, hashTree(t, root)) {
		t.Fatalf("preview %d: %s", code, stderr)
	}
	_, stderr, code = runSetupCLI(t, app, args...)
	if code != 0 || !loadedProject(t, root).SharedSkills || !strings.Contains(stderr, "Changed sharedSkills from false to true") {
		t.Fatalf("install %d: %s", code, stderr)
	}
}

func TestInstallRechecksPolicyAfterConfirmation(t *testing.T) {
	t.Parallel()
	for _, agents := range []string{"[codex]", "[]"} {
		root := configuredProject(t, "schemaVersion: 2\nagents: "+agents+"\nfreshness: outdated\n")
		newer := "schemaVersion: 2\nagents: [cursor]\nfreshness: install\n"
		prompt := &racingPrompter{
			recordingPrompter: recordingPrompter{interactive: true, answers: map[string]Answer{"install-setup": {Values: []string{"change"}}}},
			before: func() {
				if err := os.WriteFile(filepath.Join(root, dependency.ProjectFilename), []byte(newer), 0644); err != nil {
					t.Fatal(err)
				}
			},
		}
		app := installedApplication(dependency.NewApplication(nil), prompt, nil)
		_, stderr, code := runSetupCLI(t, app, "install", "--project", root, "--freshness", "none", "--lock-only")
		if code == 0 || !strings.Contains(stderr, "agents.yaml changed") || loadedProject(t, root).Freshness != "install" {
			t.Fatalf("stale approval for %s: %d %s", agents, code, stderr)
		}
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
	if !strings.Contains(stdout, "acr init --agent claude-code --agent codex --json") {
		t.Fatalf("stdout = %q, want the exact command in the JSON notice", stdout)
	}
}

// The text notice is one short line; the reasons stay in the JSON message.
func TestInstalledAgentNoticeKeepsReasonsOnlyInJSON(t *testing.T) {
	t.Parallel()

	stored := "schemaVersion: 2\nagents:\n  - claude-code\n  - cursor\nfreshness: outdated\n"
	commands := []string{"claude", "cursor-agent", "grok"}
	root := configuredProject(t, stored)

	_, stderr, _ := runSetupCLI(t, installedApplication(succeeding(), &recordingPrompter{}, nil, commands...), "check", "--project", root)
	if want := "installed_agent_not_selected: Also installed here: grok. None can be added. For the reasons, run acr check --json --project '" + root + "'.\n"; stderr != want {
		t.Fatalf("text stderr = %q, want %q", stderr, want)
	}
	stdout, _, _ := runSetupCLI(t, installedApplication(succeeding(), &recordingPrompter{}, nil, commands...), "check", "--project", root, "--json")
	if !strings.Contains(stdout, "Not offered: grok, because Grok would load the same package skill from multiple directories") {
		t.Fatalf("json stdout = %q, want the per-agent reason", stdout)
	}
}

func TestOutdatedDefersAgentCompatibilityToCheck(t *testing.T) {
	t.Parallel()
	root := configuredProject(t, "schemaVersion: 2\nagents: [claude-code, cursor]\nfreshness: outdated\n")
	app := installedApplication(succeeding(), &recordingPrompter{}, nil, "grok")
	_, stderr, code := runSetupCLI(t, app, "outdated", "--project", root)
	want := "Also installed here: grok. To see which can be added, run acr check --json --project '" + root + "'"
	if code != cli.ExitSuccess || !strings.Contains(stderr, want) {
		t.Fatalf("outdated exit %d, stderr %q, want %q", code, stderr, want)
	}
}

func TestInstalledAgentNoticeIsLimitedToSuccessfulCommands(t *testing.T) {
	t.Parallel()

	failed := &scriptedApplication{outcomes: []scriptedOutcome{{err: &cli.Error{ExitCode: cli.ExitOperational, Code: "realization_failed", Message: "boom"}}}}
	tests := map[string]struct {
		inner *scriptedApplication
		args  []string
	}{
		"failed realize": {inner: failed, args: []string{"realize"}},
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

func TestRoutineCommandsKeepSavedAgents(t *testing.T) {
	t.Parallel()
	for _, command := range []string{
		"install", "update", "uninstall owner/repo", "realize", "resume owner/repo",
		"install --lock-only", "check", "freshness run", "outdated", "verify", "list",
		"install --agent codex", "realize --agent codex",
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			root := storedProject(t)
			prompt := &recordingPrompter{interactive: true}
			app := installedApplication(succeeding(), prompt, nil, "claude", "codex")
			_, stderr, exit := runSetupCLI(t, app, append(strings.Fields(command), "--project", root)...)
			want := ""
			if command == "check" {
				want = "installed_agent_not_selected: Also installed here: claude-code. To choose agents, run acr init --project '" + root + "'.\n"
			}
			if exit != 0 || len(prompt.asked) != 0 || stderr != want || !reflect.DeepEqual(loadedProject(t, root).Agents, []string{"codex"}) {
				t.Fatalf("exit %d, questions %+v, stderr %q", exit, prompt.asked, stderr)
			}
		})
	}
}

// Scripted output stays available on a terminal with --non-interactive.
func TestInteractiveNonInteractiveFlagReportsWithoutAsking(t *testing.T) {
	t.Parallel()

	for _, command := range []string{"update", "realize", "uninstall owner/repo"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			root := storedProject(t)
			prompter := &recordingPrompter{interactive: true}
			application := installedApplication(succeeding(), prompter, nil, "claude")

			_, stderr, exitCode := runSetupCLI(t, application, append(strings.Fields(command), "--non-interactive", "--project", root)...)

			if exitCode != cli.ExitSuccess {
				t.Fatalf("exit = %d, stderr = %q", exitCode, stderr)
			}
			if !strings.Contains(stderr, "installed_agent_not_selected") || !strings.Contains(stderr, "acr init --agent claude-code --agent codex") {
				t.Fatalf("stderr = %q, want the notice and command", stderr)
			}
		})
	}
}

// A plain unattended realization must not prompt or advertise other agents.
func TestOfferIsNeverAskedWithoutATerminal(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{}
	_, stderr, _ := runSetupCLI(t, installedApplication(succeeding(), prompter, nil, "claude"), "realize", "--project", storedProject(t))

	if len(prompter.asked) != 0 || stderr != "" {
		t.Fatalf("asked %#v, stderr = %q, want silence", prompter.asked, stderr)
	}
}

// racingPrompter runs before inside Ask, as another acr init would while the
// question waits.
type racingPrompter struct {
	recordingPrompter
	before func()
}

func (prompter *racingPrompter) Ask(ctx context.Context, question Question) (Answer, error) {
	prompter.before()
	return prompter.recordingPrompter.Ask(ctx, question)
}

// An edit while the prompt is open belongs to the next local install. The
// selection, lock and hooks of this install all describe the same snapshot.
func TestLocalFirstInstallUsesPromptedSnapshot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("native Windows does not support local package installs")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root, source := t.TempDir(), t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	const metadata = "schemaVersion: 1\nname: example/local\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/local\nartifacts:\n  hooks:\n    - id: start\n      event: session-start\n      path: start.sh\n"
	write := func(path, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(source, path), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("agent-plugin.yaml", metadata, 0644)
	const verifiedHook = "#!/bin/sh\nexit 0\n"
	write("start.sh", verifiedHook, 0755)
	agents := []string{"claude-code", "cursor", "grok"}
	prompt := &racingPrompter{
		recordingPrompter: recordingPrompter{interactive: true, answers: map[string]Answer{"agents": {Values: agents}}},
		before: func() {
			if err := os.Mkdir(filepath.Join(source, "guide"), 0755); err != nil {
				t.Fatal(err)
			}
			write("start.sh", "#!/bin/sh\nexit 1\n", 0755)
			write("guide/SKILL.md", "---\nname: guide\ndescription: Project guide\n---\n", 0644)
			write("agent-plugin.yaml", metadata+"  skills:\n    - id: guide\n      path: guide\n", 0644)
		},
	}
	app := installedApplication(realizeapp.NewApplication(nil), prompt, nil, "claude", "cursor-agent", "grok")
	_, stderr, exit := runSetupCLI(t, app, "install", "file:"+source, "--project", root, "--freshness", "none")
	if exit != cli.ExitSuccess {
		t.Fatalf("install exit %d: %s", exit, stderr)
	}
	if q, _ := prompt.question("agents"); !reflect.DeepEqual(selectedOptions(q), agents) {
		t.Fatalf("preselected agents = %v, want %v", selectedOptions(q), agents)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, agents) {
		t.Fatalf("saved agents = %v, want %v", got, agents)
	}
	hook, err := os.ReadFile(filepath.Join(root, ".claude/hooks/acr__example__local__start/start.sh"))
	if err != nil || string(hook) != verifiedHook {
		t.Fatalf("realized hook %q, %v; want the verified copy", hook, err)
	}
	_, stderr, exit = runSetupCLI(t, app, "realize", "--project", root, "--non-interactive", "--json")
	if exit != cli.ExitOperational || !strings.Contains(stderr, cli.CodeLocalSourceChanged) {
		t.Fatalf("next run must check the live source, exit %d: %s", exit, stderr)
	}
}

func TestUnattendedMaintenanceLeavesOptionalAgentSelectionToStatus(t *testing.T) {
	t.Parallel()
	root := storedProject(t)
	for _, command := range []string{"update", "realize"} {
		app := installedApplication(succeeding(), &recordingPrompter{}, nil, "claude")
		_, stderr, exit := runSetupCLI(t, app, command, "--project", root)
		if exit != 0 || stderr != "" {
			t.Errorf("%s exit %d: %s", command, exit, stderr)
		}
	}
}

func TestPreviewOffersCommandsThatSaveTheOptionalAgents(t *testing.T) {
	t.Parallel()
	root := storedProject(t)
	app := installedApplication(succeeding(), &recordingPrompter{}, nil, "claude")
	_, notice, exit := runSetupCLI(t, app, "realize", "--dry-run", "--project", root)
	want := fmt.Sprintf("To add claude-code, run:\nacr init --agent claude-code --agent codex --non-interactive --project '%s' && acr realize --project '%s'\n", root, root)
	if exit != cli.ExitSuccess || !strings.Contains(notice, want) || strings.Contains(notice, "--dry-run") {
		t.Fatalf("preview exit %d: %s", exit, notice)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("preview wrote selection %v", got)
	}
}

func TestInstallEnablesSharingWithoutAsking(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := configuredProject(t, "schemaVersion: 6\nagents: [antigravity]\nfreshness: none\nsharedSkills: false # private\n")
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	source := filepath.Join(t.TempDir(), "plugin")
	if err := os.CopyFS(source, os.DirFS("../preserve/testdata/markdown-existing/package")); err != nil {
		t.Fatal(err)
	}
	prompt := &recordingPrompter{interactive: true}
	app := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith(), unreachableGitHub{})
	_, stderr, code := runSetupCLI(t, app, "install", "--project", root, "file:"+source)
	if code != 0 || !loadedProject(t, root).SharedSkills || strings.Count(stderr, "shared_skills_enabled") != 1 {
		t.Fatalf("install: exit %d, questions %+v: %s", code, prompt.asked, stderr)
	}
}

func TestInstallChecksNewRuleWithAddedAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := configuredProject(t, "schemaVersion: 6\nagents: [antigravity, codex]\nfreshness: none\n")
	source := filepath.Join(t.TempDir(), "rules")
	if err := os.CopyFS(source, os.DirFS("../../examples/minimal")); err != nil {
		t.Fatal(err)
	}
	prompt := &recordingPrompter{interactive: true, answers: map[string]Answer{"install-setup": {Values: []string{"add"}}}}
	app := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith(), unreachableGitHub{})
	before := hashTree(t, root)
	args := []string{"install", "--project", root, "--agent", "cursor", "--lock-only", "file:" + source}
	for _, extra := range [][]string{{"--dry-run"}, nil} {
		_, stderr, code := runSetupCLI(t, app, append(args, extra...)...)
		question, asked := prompt.question("delivery-agent")
		if code != cli.ExitUsage || !asked || !strings.Contains(question.Prompt, "twice") || !strings.Contains(stderr, "cancelled") || !reflect.DeepEqual(hashTree(t, root), before) {
			t.Fatalf("incompatible addition %v: exit %d: %s", extra, code, stderr)
		}
	}
}

func TestInitAddingAntigravityEnablesSharing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := configuredProject(t, "schemaVersion: 6\nagents: [codex]\nfreshness: none\nsharedSkills: false # private\n")
	source := filepath.Join(t.TempDir(), "skill")
	if err := os.CopyFS(source, os.DirFS("../preserve/testdata/markdown-existing/package")); err != nil {
		t.Fatal(err)
	}
	prompt := &recordingPrompter{interactive: true}
	app := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith(), unreachableGitHub{})
	if _, stderr, code := runSetupCLI(t, app, "install", "--lock-only", "--project", root, "file:"+source); code != 0 {
		t.Fatal(stderr)
	}
	_, stderr, code := runSetupCLI(t, app, "init", "--project", root, "--agent", "codex", "--agent", "antigravity", "--non-interactive")
	if code != 0 || !loadedProject(t, root).SharedSkills || strings.Count(stderr, "shared_skills_enabled") != 1 {
		t.Fatalf("init: exit %d, questions %+v: %s", code, prompt.asked, stderr)
	}
}

// Parse the printed shell command and confine its execution to this fixture.
func printedSetupArgs(t *testing.T, root, command string) []string {
	t.Helper()
	out, err := exec.Command("sh", "-c", `acr() { printf '%s\0' "$@"; }; `+command).Output()
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	args := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	i := slices.Index(args, "--project")
	if i < 0 || i+1 >= len(args) || args[i+1] != root {
		t.Fatalf("expected a command scoped to %s, got %s", root, command)
	}
	return args
}

func TestInstallConflictRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	for _, format := range []string{"--non-interactive", "--json"} {
		for _, keep := range []string{"Cursor", "Antigravity"} {
			t.Run(format+"/"+keep, func(t *testing.T) {
				base := t.TempDir()
				root := filepath.Join(base, "project")
				if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
					t.Fatalf("git init: %s: %v", out, err)
				}
				fixture := "../../examples/minimal"
				if format == "--json" {
					fixture = "../adaptertest/testdata/skill-reference-boundary/package"
				}
				if err := os.CopyFS(filepath.Join(base, "plugin"), os.DirFS(fixture)); err != nil {
					t.Fatal(err)
				}
				app := NewApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, machineWith("cursor"), unreachableGitHub{})
				stdout, message, code := runSetupCLI(t, app, "install", "--project", root, "--agent", "codex", "--agent", "cursor", "--agent=antigravity", "--freshness", "none", "--dry-run", format, "../plugin")
				if code != cli.ExitConflict {
					t.Fatalf("expected conflict, exit %d: %s %s", code, stdout, message)
				}
				if format == "--json" {
					var response struct {
						Error struct{ Message string }
					}
					if err := json.Unmarshal([]byte(message), &response); err != nil {
						t.Fatal(err)
					}
					message = response.Error.Message
				}
				marker := "Remove " + map[string]string{"Cursor": "antigravity", "Antigravity": "cursor"}[keep] + ": acr "
				sharing := keep == "Antigravity" && format == "--json"
				_, rest, found := strings.Cut(message, marker)
				line, _, _ := strings.Cut(rest, "\n")
				if !found {
					t.Fatalf("missing %s in %s", marker, message)
				}
				args := printedSetupArgs(t, root, "acr "+line)
				if out, stderr, code := runSetupCLI(t, app, args...); code != 0 {
					t.Fatalf("%s exited %d: %s %s", line, code, out, stderr)
				}
				assertNoProjectFile(t, root)
				i := slices.Index(args, "--dry-run")
				if i < 0 {
					t.Fatalf("expected install preview: %s", line)
				}
				if out, stderr, code := runSetupCLI(t, app, slices.Delete(args, i, i+1)...); code != 0 {
					t.Fatalf("apply exited %d: %s %s", code, out, stderr)
				}
				saved := loadedProject(t, root)
				want := []string{"codex", "cursor"}
				if keep == "Antigravity" {
					want = []string{"antigravity", "codex"}
				}
				if !slices.Equal(saved.Agents, want) || saved.Freshness != "none" || saved.SharedSkills != sharing || len(saved.Dependencies) != 1 {
					t.Fatalf("recovery saved %+v", saved)
				}
			})
		}
	}
}

func TestRealizeConflictRetryUsesSavedChoice(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := t.TempDir()
	source := filepath.Join(t.TempDir(), "rules")
	if err := os.CopyFS(source, os.DirFS("../../examples/minimal")); err != nil {
		t.Fatal(err)
	}
	app := NewApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, machineWith(), unreachableGitHub{})
	if _, stderr, code := runSetupCLI(t, app, "install", "file:"+source, "--lock-only", "--agent", "codex", "--freshness", "none", "--project", root); code != 0 {
		t.Fatal(stderr)
	}
	_, message, code := runSetupCLI(t, app, "realize", "--project", root, "--agent", "cursor", "--agent", "antigravity")
	if code != cli.ExitConflict {
		t.Fatalf("expected conflict, exit %d: %s", code, message)
	}
	for _, prefix := range []string{"Remove cursor: ", "Then retry: "} {
		_, rest, ok := strings.Cut(message, prefix)
		if !ok {
			t.Fatal(message)
		}
		line, _, _ := strings.Cut(rest, "\n")
		if _, stderr, code := runSetupCLI(t, app, printedSetupArgs(t, root, line)...); code != 0 {
			t.Fatalf("%s: %s", line, stderr)
		}
	}
	if saved := loadedProject(t, root); !slices.Equal(saved.Agents, []string{"antigravity", "codex"}) || saved.Freshness != "none" {
		t.Fatalf("recovery saved %+v", saved)
	}

	// A saved conflict reaches the interactive recovery question without --agent.
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = append(state.Project.Agents, "cursor")
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	prompt := &recordingPrompter{interactive: true}
	interactive := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith(), unreachableGitHub{})
	_, message, code = runSetupCLI(t, interactive, "realize", "--project", root)
	if _, asked := prompt.question("delivery-agent"); !asked || code != cli.ExitUsage || !strings.HasSuffix(strings.TrimSpace(message), "Nothing was written.") || !reflect.DeepEqual(before, hashTree(t, root)) {
		t.Fatalf("cancelled realize exit %d: %s", code, message)
	}
}

func TestInitWithoutSkills(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	for _, agent := range setup.SupportedAgents() {
		t.Run(agent, func(t *testing.T) {
			root := t.TempDir()
			prompt := &recordingPrompter{interactive: true}
			app := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith(), unreachableGitHub{})
			_, stderr, code := runSetupCLI(t, app, "init", "--project", root, "--agent", agent, "--freshness", "none")
			if code != 0 || loadedProject(t, root).SharedSkills {
				t.Fatalf("questions %+v, exit %d: %s", prompt.asked, code, stderr)
			}
		})
	}
}

func TestAntigravitySharingRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	source := filepath.Join(t.TempDir(), "skill")
	if err := os.CopyFS(source, os.DirFS("../preserve/testdata/markdown-existing/package")); err != nil {
		t.Fatal(err)
	}
	rules := filepath.Join(t.TempDir(), "rules")
	if err := os.CopyFS(rules, os.DirFS("../../examples/minimal")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, saved, marker string
		locked, command     []string
	}{
		{"rule host", "antigravity", "Run acr init ", []string{source, rules}, []string{"install", "--non-interactive"}},
		{"installed agent", "codex", "\nacr init ", []string{source}, []string{"realize", "--non-interactive"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := configuredProject(t, "schemaVersion: 6\nagents: ["+tc.saved+"]\nfreshness: none\nsharedSkills: false\n")
			if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %s: %v", out, err)
			}
			prompt := &recordingPrompter{interactive: true, answers: map[string]Answer{
				"agents": {Values: []string{"antigravity"}},
			}}
			app := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith("agy"), unreachableGitHub{})
			run := func(args ...string) (string, int) {
				_, stderr, code := runSetupCLI(t, app, append(args, "--project", root)...)
				return stderr, code
			}
			for _, path := range tc.locked {
				if stderr, code := run("install", "--lock-only", "file:"+path); code != 0 {
					t.Fatal(stderr)
				}
			}
			stderr, code := run(tc.command...)
			if tc.name == "rule host" {
				if code != cli.ExitConflict || strings.Contains(stderr, "acr init") || !strings.Contains(stderr, "companion agent") {
					t.Fatal(stderr)
				}
				return
			}
			_, rest, ok := strings.Cut(stderr, tc.marker)
			if !ok {
				t.Fatalf("missing init command (exit %d): %s", code, stderr)
			}
			line, tail, _ := strings.Cut("acr init "+rest, "\n")
			if before, after, joined := strings.Cut(line, " && "); joined {
				line, tail = before, after+"\n"+tail
			}
			if _, stderr, exit := runSetupCLI(t, app, printedSetupArgs(t, root, line)...); exit != 0 {
				t.Fatalf("printed %s exited %d: %s", line, exit, stderr)
			}
			if code != cli.ExitSuccess {
				_, tail, ok = strings.Cut(tail, "Then retry: ")
				if !ok {
					t.Fatalf("missing retry in %s", stderr)
				}
			}
			command, _, _ := strings.Cut(tail, "\n")
			if _, stderr, code := runSetupCLI(t, app, printedSetupArgs(t, root, command)...); code != 0 {
				t.Errorf("retry exited %d: %s", code, stderr)
			}
			project := loadedProject(t, root)
			want := []string{"antigravity"}
			if tc.saved == "codex" {
				want = append(want, "codex")
			}
			if !project.SharedSkills || !slices.Equal(project.Agents, want) || project.Freshness != "none" || len(project.Dependencies) == 0 {
				t.Fatalf("recovery saved %+v", project)
			}
		})
	}
}

func TestAntigravityWithheldRecovery(t *testing.T) {
	root := t.TempDir()
	app := installedApplication(nil, &recordingPrompter{}, nil, "agy", "codex")
	args := []string{"init", "--project", root, "--non-interactive"}
	_, stderr, code := runSetupCLI(t, app, args...)
	_, rest, ok := strings.Cut(stderr, "run 'acr init ")
	flags, _, closed := strings.Cut(rest, "'")
	if code != 0 || !ok || !closed {
		t.Fatalf("missing recovery (exit %d): %s", code, stderr)
	}
	if _, stderr, code := runSetupCLI(t, app, append([]string{"init", "--project", root}, strings.Fields(flags)...)...); code != 0 {
		t.Fatal(stderr)
	}
	if _, stderr, code := runSetupCLI(t, app, args...); code != 0 {
		t.Fatal(stderr)
	}
	if saved := loadedProject(t, root); !saved.SharedSkills || !contains(saved.Agents, "antigravity") {
		t.Fatalf("recovery saved %+v", saved)
	}
}

func TestSelectionConflictMatrix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	scripts := t.TempDir()
	writeTestFile(t, filepath.Join(scripts, "agent-plugin.yaml"), "schemaVersion: 1\nname: example/scripts\nversion: 1.0.0\nsource: {repository: https://github.com/example/scripts}\nartifacts:\n  scripts: [{id: work, path: work.sh}]\n")
	writeTestFile(t, filepath.Join(scripts, "work.sh"), "#!/bin/sh\nexit 0\n")
	for _, fixture := range []struct{ name, path string }{
		{"skills", "../preserve/testdata/markdown-existing/package"},
		{"rules", "../../examples/minimal"},
		{"scripts", scripts},
	} {
		source := filepath.Join(t.TempDir(), "plugin's files")
		if err := os.CopyFS(source, os.DirFS(fixture.path)); err != nil {
			t.Fatal(err)
		}
		for _, command := range []string{"install", "init"} {
			root := t.TempDir()
			app := NewApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, machineWith(), unreachableGitHub{})
			if fixture.name == "scripts" && command == "install" {
				t.Run("scripts/lock-only", func(t *testing.T) {
					project := t.TempDir()
					_, msg, code := runSetupCLI(t, app, "install", source, "--project", project, "--lock-only", "--agent", "grok", "--agent", "antigravity", "--freshness", "none")
					reason, retry, found := strings.Cut(msg, "acr install ")
					if code != cli.ExitUsage || !found || !strings.Contains(reason, "grok") || !strings.Contains(reason, "antigravity") {
						t.Fatal(msg)
					}
					line, _, _ := strings.Cut(retry, "\n")
					args := printedSetupArgs(t, project, "acr install "+line)
					if _, stderr, code := runSetupCLI(t, app, args...); code != 0 || !slices.Contains(args, "--lock-only") {
						t.Fatalf("%s exited %d: %s", line, code, stderr)
					}
				})
			}
			preview := command == "init"
			if preview {
				_, msg, code := runSetupCLI(t, app, "install", source, "--agent", "codex", "--freshness", "none", "--lock-only", "--project", root)
				if code != 0 {
					t.Fatal(msg)
				}
			}
			// Every one-removal subset has a smaller mask. Use its actual CLI
			// outcome as the independent expectation for the printed alternatives.
			contents := cli.PackageContents{Rules: fixture.name == "rules", Skills: fixture.name == "skills", Scripts: fixture.name == "scripts"}
			layout := projectLayout(t.Context(), root, false, false, &contents)
			valid := map[int]bool{}
			for mask := 1; mask < 64; mask++ {
				t.Run(fmt.Sprintf("%s/%s/%02d", fixture.name, command, mask), func(t *testing.T) {
					project := root
					args := []string{command, "--freshness", "none"}
					if preview {
						args = append(args, "--dry-run")
					} else {
						project = t.TempDir()
						args = append(args, source)
					}
					args = append(args, "--project", project)
					var requested []string
					for i, id := range setup.SupportedAgents() {
						if mask&(1<<i) != 0 {
							requested = append(requested, id)
							args = append(args, "--agent", id)
						}
					}
					_, msg, code := runSetupCLI(t, app, args...)
					conflicts := layout.Conflicts(requested)
					if (code == 0) != (len(conflicts) == 0) {
						t.Fatalf("selection %v: conflicts %v, exit %d: %s", requested, conflicts, code, msg)
					}
					valid[mask] = code == 0
					if code == 0 {
						return
					}
					if !strings.Contains(msg, "cannot load") && !strings.Contains(msg, "would load") {
						t.Fatal(msg)
					}
					var got []int
					for line := range strings.SplitSeq(msg, "\n") {
						label, retry, found := strings.Cut(line, "acr ")
						if !found || !strings.HasPrefix(retry, "install ") && !strings.HasPrefix(retry, "init ") {
							continue
						}
						var wantAgents []string
						if label == "Retry with: " {
							wantAgents = []string{"antigravity", "codex"}
						} else {
							removed := strings.TrimSuffix(strings.TrimPrefix(label, "Remove "), ": ")
							wantAgents = setup.Union(requested)
							i := slices.Index(wantAgents, removed)
							if i < 0 {
								t.Fatal(line)
							}
							wantAgents = slices.Delete(wantAgents, i, i+1)
							got = append(got, mask&^(1<<slices.Index(setup.SupportedAgents(), removed)))
						}
						argv := printedSetupArgs(t, project, "acr "+retry)
						if slices.Contains(argv, "--dry-run") != preview || !strings.Contains(retry, "--freshness none") || argv[0] != command || !preview && !slices.Contains(argv, source) {
							t.Fatal(line)
						}
						var ids []string
						for i, arg := range argv {
							if arg == "--agent" {
								ids = append(ids, argv[i+1])
							}
						}
						if !slices.Equal(ids, wantAgents) {
							t.Fatalf("%s: want %v", line, wantAgents)
						}
						out, stderr, code := runSetupCLI(t, app, argv...)
						if code != 0 {
							t.Fatalf("%s exited %d: %s %s", line, code, out, stderr)
						}
						if !preview {
							saved := loadedProject(t, project)
							if !slices.Equal(saved.Agents, wantAgents) || saved.Freshness != "none" || len(saved.Dependencies) != 1 || saved.Dependencies[0].Path != source {
								t.Fatalf("%s saved %+v", line, saved)
							}
							// Each alternative starts with an empty project at the printed path.
							if err := os.Rename(project, filepath.Join(t.TempDir(), "installed")); err != nil {
								t.Fatal(err)
							}
							if err := os.Mkdir(project, 0755); err != nil {
								t.Fatal(err)
							}
							continue
						}
						names := strings.Join(ids, ", ")
						exact := strings.Contains(out, " for "+names+".") || strings.Contains(out, "\n"+names+"\n") || len(ids) == 1 && (strings.Contains(out, "select "+names+" with freshness") || strings.Contains(out, "selects "+names+" with freshness"))
						if !exact {
							t.Fatalf("%s exited %d: %s %s", line, code, out, stderr)
						}
					}
					var want []int
					for i := range setup.SupportedAgents() {
						subset := mask &^ (1 << i)
						if subset != mask && valid[subset] {
							want = append(want, subset)
						}
					}
					slices.Sort(want)
					slices.Sort(got)
					if !slices.Equal(got, want) {
						t.Fatalf("offered %v, want %v: %s", got, want, msg)
					}
				})
			}
		}
	}
}

// acceptingPrompter presses Enter on every question: the preselected options.
type acceptingPrompter struct{ asked []string }

func (*acceptingPrompter) Interactive() bool { return true }

func (p *acceptingPrompter) Ask(_ context.Context, question Question) (Answer, error) {
	p.asked = append(p.asked, question.ID)
	return Answer{Values: selectedOptions(question)}, nil
}

// A first install keeps Antigravity preselected and turns sharing on itself,
// with one notice, unattended or with Enter alone.
func TestFirstInstallKeepsAntigravityAndEnablesSharing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	for name, prompt := range map[string]Prompter{"non-interactive": &recordingPrompter{}, "Enter only": &acceptingPrompter{}} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			root := t.TempDir()
			source := filepath.Join(t.TempDir(), "plugin")
			if err := os.CopyFS(source, os.DirFS("../preserve/testdata/markdown-existing/package")); err != nil {
				t.Fatal(err)
			}
			app := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith("agy", "codex"), unreachableGitHub{})
			args := []string{"install", "--project", root, "--freshness", "none", "file:" + source}
			if name == "non-interactive" {
				args = append(args, "--non-interactive")
			}
			_, stderr, code := runSetupCLI(t, app, args...)
			project := loadedProject(t, root)
			if code != 0 || !project.SharedSkills || !slices.Equal(project.Agents, []string{"antigravity", "codex"}) || strings.Count(stderr, "shared_skills_enabled") != 1 {
				t.Fatalf("exit %d, project %+v: %s", code, project, stderr)
			}
			if p, ok := prompt.(*acceptingPrompter); ok && !slices.Equal(p.asked, []string{"agents"}) {
				t.Fatalf("questions %v, want only the agents", p.asked)
			}
		})
	}
}

// With every agent detected, the default drops an agent only for a conflict
// that sharing does not solve, and names it.
func TestFirstInstallWithEveryAgentDetected(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := t.TempDir()
	source := filepath.Join(t.TempDir(), "plugin")
	if err := os.CopyFS(source, os.DirFS("../preserve/testdata/markdown-existing/package")); err != nil {
		t.Fatal(err)
	}
	app := NewApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, machineWith("claude", "codex", "cursor-agent", "agy", "grok", "copilot"), unreachableGitHub{})
	_, stderr, code := runSetupCLI(t, app, "install", "--project", root, "--freshness", "none", "--non-interactive", "file:"+source)
	project := loadedProject(t, root)
	if code != 0 || !project.SharedSkills || !slices.Contains(project.Agents, "antigravity") {
		t.Fatalf("exit %d, project %+v: %s", code, project, stderr)
	}
	for _, agent := range setup.SupportedAgents() {
		if !slices.Contains(project.Agents, agent) && !strings.Contains(stderr, "detected_agent_not_selected: "+agent+" was detected") {
			t.Errorf("%s left out without a notice: %s", agent, stderr)
		}
	}
}
