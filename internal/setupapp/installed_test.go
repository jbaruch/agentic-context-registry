package setupapp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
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
		"operator adds antigravity":    {project: []string{"codex"}, command: "agy", withheld: "antigravity", label: "needs sharedSkills", wantSelect: []string{"codex"}, answer: []string{"antigravity", "codex"}},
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
			application := installedApplication(nil, prompter, test.project, test.command)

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
		absent   string
	}{
		"init, installed conflict with an alternative": {
			command: []string{"init", "--non-interactive", "--dry-run"}, commands: []string{"claude", "codex", "grok"},
			want: []string{
				"--agent all would select claude-code, codex, grok\ngrok loads root AGENTS.md",
				"once a package ships a rule\nnothing was written\nName the agents instead, for example --agent claude-code --agent codex",
			},
		},
		"install, installed conflict with an alternative": {
			command: []string{"install", "github:example/team-plugins", "--non-interactive"}, commands: []string{"claude", "codex", "grok"},
			want: []string{"once a package ships a rule", "acr install github:example/team-plugins", "--agent claude-code --agent codex"},
		},
		"init, project conflict with no alternative": {
			command: []string{"init"}, project: []string{"claude-code", "cursor", "grok"},
			want:   []string{"--agent all would select claude-code, cursor, grok", "Grok would load the same package skill"},
			absent: "for example",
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
			if test.absent != "" && strings.Contains(stderr, test.absent) {
				t.Fatalf("stderr = %q, want no %q", stderr, test.absent)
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
	noticeLead          = "installed_agent_not_selected: Unselected in agents.yaml:\n%s"
	noticeAdd           = "\nTo also save %s in agents.yaml and write their files:\nacr init %s --non-interactive --project PROJECT\nacr realize --project PROJECT"
	noticeGrok          = "\n%s: would load duplicate package skills in Grok if a package ships skills."
	noticeGrokRules     = "\n%s: does not load this project's package rule file exactly once."
	noticeAgy           = "\nantigravity: needs sharedSkills and a root AGENTS.md from codex or claude-code."
	noticeAgyContent    = "\nantigravity: root AGENTS.md exceeds or cannot verify Antigravity's rule limit."
	noticeCursor        = "\ncursor: would load package rules twice beside antigravity."
	sharedSkillsProject = "schemaVersion: 6\nagents:\n  - codex\nsharedSkills: true\nfreshness: outdated\n"
	noticeHeldEnd       = "\n"
)

// Every installed agent the project omits is named. The ones one acr init can
// add get project-scoped commands that save the selection and write the files.
func TestCheckNamesInstalledAgentsTheProjectOmits(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		stored      string
		commands    []string
		wantNotice  string
		wantReason  string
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
			wantNotice: fmt.Sprintf(noticeLead+noticeGrok+noticeHeldEnd, "grok", "grok"),
		},
		"claude-code is named but not offered beside a selected grok and the offered cursor": {
			stored: "schemaVersion: 7\nagents:\n  - grok\nfreshness: outdated\n", commands: []string{"claude", "cursor-agent", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+noticeGrok+noticeHeldEnd, "claude-code, cursor", "cursor", "--agent cursor --agent grok", "claude-code"),
		},
		"missing grok and claude-code offer claude-code only": {
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+noticeGrokRules+noticeHeldEnd, "claude-code, grok", "claude-code", "--agent claude-code --agent codex", "grok"),
		},
		"antigravity is named with its layout requirements": {
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "agy"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+noticeAgy+noticeHeldEnd, "antigravity, claude-code", "claude-code", "--agent claude-code --agent codex"),
		},
		"antigravity is offered where the layout has sharedSkills": {
			stored: sharedSkillsProject, commands: []string{"agy"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity", "antigravity", "--agent antigravity --agent codex"),
		},
		"cursor is offered when the override layout withholds antigravity": {
			stored: sharedSkillsProject, commands: []string{"agy", "cursor-agent"},
			files:      map[string]string{"AGENTS.override.md": "Project notes.\n"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+noticeAgy+noticeHeldEnd, "antigravity, cursor", "cursor", "--agent codex --agent cursor"),
		},
		"oversized root withholds antigravity even with sharedSkills": {
			stored: sharedSkillsProject, commands: []string{"agy"},
			files:      map[string]string{"AGENTS.md": strings.Repeat("é", 12_001) + "\n"},
			wantNotice: fmt.Sprintf(noticeLead, "antigravity") + noticeAgyContent + noticeHeldEnd,
		},
		"preserved inline include with a managed block withholds antigravity": {
			stored: sharedSkillsProject, commands: []string{"agy"}, managedBody: "Package rules.\n",
			files:      map[string]string{"AGENTS.md": "Read @[guide](guide.md).\n", "guide.md": "Project guide.\n"},
			wantNotice: fmt.Sprintf(noticeLead, "antigravity") + noticeAgyContent + noticeHeldEnd,
		},
		"inline include in a replaceable managed block allows antigravity": {
			stored: sharedSkillsProject, commands: []string{"agy"}, managedBody: "Read @[guide](guide.md).\n",
			files:      map[string]string{"AGENTS.md": "Project notes.\n", "guide.md": "Project guide.\n"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity", "antigravity", "--agent antigravity --agent codex"),
		},
		"cursor is not offered beside a selected antigravity and codex": {
			stored: strings.Replace(sharedSkillsProject, "  - codex\n", "  - antigravity\n  - codex\n", 1), commands: []string{"cursor-agent"},
			wantNotice: fmt.Sprintf(noticeLead+noticeCursor+noticeHeldEnd, "cursor"),
		},
		"no command is suggested where realization would refuse the whole selection": {
			stored: "schemaVersion: 7\nagents:\n  - claude-code\n  - cursor\n  - grok\nfreshness: outdated\n", commands: []string{"claude", "cursor-agent", "grok", "codex"},
			files:      map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "Project notes.\n"},
			wantReason: "would load duplicate package skills in Grok",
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
				if test.wantReason != "" {
					lead := fmt.Sprintf(noticeLead+"\nCannot add codex: ", "codex")
					if !strings.HasPrefix(stderr, lead) || !strings.Contains(stderr, test.wantReason) || strings.Contains(stderr, "run 'acr init") {
						t.Fatalf("%s stderr = %q, want the refusal %q and no command", command, stderr, test.wantReason)
					}
					return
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

func TestInstallProtectsExplicitSharing(t *testing.T) {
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
	var flags string
	for _, extra := range [][]string{{"--dry-run"}, nil} {
		_, stderr, code := runSetupCLI(t, app, append(args, extra...)...)
		_, line, found := strings.Cut(stderr, "\nacr init ")
		line, _, _ = strings.Cut(line, "\n")
		var scoped bool
		flags, scoped = strings.CutSuffix(line, " --project '"+root+"'")
		if code != cli.ExitUsage || !found || !scoped || !reflect.DeepEqual(before, hashTree(t, root)) {
			t.Fatalf("expected scoped sharing recovery with %v: %d %s", extra, code, stderr)
		}
	}
	_, stderr, code := runSetupCLI(t, app, append([]string{"init", "--project", root}, strings.Fields(flags)...)...)
	if code != 0 || !loadedProject(t, root).SharedSkills {
		t.Fatalf("explicit opt-in %d: %s", code, stderr)
	}
	_, stderr, code = runSetupCLI(t, app, "install", "--non-interactive", "--project", root, "--", "file:"+source)
	if code != 0 || len(loadedProject(t, root).Dependencies) != 1 {
		t.Fatalf("retry after opt-in %d: %s", code, stderr)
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

// Only commands that apply the stored selection can act on a yes.
func TestCommandsReportUnselectedAgentsOnce(t *testing.T) {
	t.Parallel()

	for command, want := range map[string]struct {
		notices int
		asks    bool
	}{
		"install":              {1, true},
		"update":               {1, true},
		"uninstall owner/repo": {1, true},
		"realize":              {1, true},
		"resume owner/repo":    {1, false},
		"install --lock-only":  {1, false},
		"check":                {1, false},
		"freshness run":        {},
		"outdated":             {1, false},
		"verify":               {1, false},
		"list":                 {},
	} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			root := configuredProject(t, "schemaVersion: 2\nagents: [claude-code]\nfreshness: outdated\n")
			prompter := &recordingPrompter{interactive: true}
			application := installedApplication(succeeding(), prompter, nil, "claude", "grok")
			args := append(strings.Fields(command), "--project", root)

			_, stderr, exitCode := runSetupCLI(t, application, args...)
			if exitCode != cli.ExitSuccess {
				t.Fatalf("exit = %d, stderr = %q", exitCode, stderr)
			}

			if got := strings.Count(stderr, "installed_agent_not_selected"); got != want.notices {
				t.Fatalf("%s stderr = %q, want %d notices", command, stderr, want.notices)
			}
			if want.notices > 0 && !strings.Contains(stderr, "acr init --agent claude-code --agent grok") {
				t.Fatalf("%s stderr = %q, want the exact command", command, stderr)
			}
			_, asked := prompter.question("unselected-agents")
			if asked != want.asks {
				t.Fatalf("%s asked = %v, want %v", command, asked, want.asks)
			}
		})
	}
}

// An interactive terminal with --non-interactive reports the notice and the
// command, and never asks.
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
			if _, asked := prompter.question("unselected-agents"); asked {
				t.Fatal("asked to add agents under --non-interactive")
			}
			if !strings.Contains(stderr, "installed_agent_not_selected") || !strings.Contains(stderr, "acr init --agent claude-code --agent codex") {
				t.Fatalf("stderr = %q, want the notice and command", stderr)
			}
		})
	}
}

// A matching request keeps the existing selection and the ordinary offer.
func TestInstallAgentOverrideStillOffersUnselectedAgents(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{"unselected-agents": {Values: []string{"no"}}}}
	application := installedApplication(succeeding(), prompter, nil, "claude", "codex")

	runSetupCLI(t, application, "install", "--agent", "codex", "--project", root)

	if _, asked := prompter.question("unselected-agents"); !asked {
		t.Fatal("want the offer on install --agent for a configured project")
	}
}

// --agent narrows the run, so a yes would not apply to it: no question, the
// notice still reports.
func TestAgentNarrowedRunReportsWithoutAsking(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	prompter := &recordingPrompter{interactive: true}
	application := installedApplication(succeeding(), prompter, nil, "claude", "codex")

	_, stderr, _ := runSetupCLI(t, application, "realize", "--agent", "codex", "--project", root)

	if _, asked := prompter.question("unselected-agents"); asked {
		t.Fatal("asked to add agents on a run --agent narrows")
	}
	if !strings.Contains(stderr, "installed_agent_not_selected") {
		t.Fatalf("stderr = %q, want the notice", stderr)
	}
}

func TestInteractiveRunOffersToAddUnselectedAgents(t *testing.T) {
	t.Parallel()

	for _, answer := range []string{"yes", "no"} {
		t.Run(answer, func(t *testing.T) {
			t.Parallel()
			root := storedProject(t)
			inner := succeeding()
			var duringRun []string
			inner.during = func() { duringRun = loadedProject(t, root).Agents }
			prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{"unselected-agents": {Values: []string{answer}}}}
			application := installedApplication(inner, prompter, nil, "claude")

			_, stderr, exitCode := runSetupCLI(t, application, "update", "--project", root)

			if exitCode != cli.ExitSuccess || len(inner.calls) != 1 {
				t.Fatalf("exit = %d, calls = %d, stderr = %q", exitCode, len(inner.calls), stderr)
			}
			if _, asked := prompter.question("unselected-agents"); !asked {
				t.Fatal("want the offer to add the agent")
			}
			if answer == "yes" && !reflect.DeepEqual(duringRun, []string{"claude-code", "codex"}) {
				t.Fatalf("agents when the command ran = %#v, want the yes applied before it", duringRun)
			}
			got := loadedProject(t, root).Agents
			if answer == "yes" && !reflect.DeepEqual(got, []string{"claude-code", "codex"}) {
				t.Fatalf("agents = %#v, want claude-code added", got)
			}
			if answer == "no" && !reflect.DeepEqual(got, []string{"codex"}) {
				t.Fatalf("agents = %#v, want them unchanged", got)
			}
			if (answer == "yes") == strings.Contains(stderr, "installed_agent_not_selected") {
				t.Fatalf("answer %s stderr = %q: notice must remain only when declined", answer, stderr)
			}
		})
	}
}

func TestOfferIsNeverAskedForConflictsDryRunsOrFreshness(t *testing.T) {
	t.Parallel()

	dryRun := &recordingPrompter{interactive: true}
	runSetupCLI(t, installedApplication(succeeding(), dryRun, nil, "claude"), "realize", "--dry-run", "--project", storedProject(t))
	if len(dryRun.asked) != 0 {
		t.Fatalf("asked %#v on a dry run, want no prompt", dryRun.asked)
	}
	root := configuredProject(t, "schemaVersion: 7\nagents:\n  - claude-code\n  - cursor\n  - grok\nsharedSkills: true\nfreshness: outdated\n")
	prompter := &recordingPrompter{interactive: true}
	_, stderr, _ := runSetupCLI(t, installedApplication(succeeding(), prompter, nil, "claude", "grok", "copilot"), "realize", "--project", root)
	if len(prompter.asked) != 0 {
		t.Fatalf("asked %#v for a stored selection that already conflicts, want the notice only", prompter.asked)
	}
	if !strings.Contains(stderr, "copilot sees two package skill trees") || strings.Contains(stderr, "acr init --agent") {
		t.Fatalf("stderr = %q, want the conflict and no command", stderr)
	}
}

// An interactive terminal never asks inside a machine-readable run.
func TestOfferIsNeverAskedUnderJSON(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	prompter := &recordingPrompter{interactive: true}
	application := installedApplication(succeeding(), prompter, nil, "claude")

	runSetupCLI(t, application, "realize", "--project", root, "--json")

	if len(prompter.asked) != 0 {
		t.Fatalf("asked %#v under --json, want no question", prompter.asked)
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

// A yes never overwrites a selection written while the question waited.
func TestYesKeepsASelectionChangedWhileAsking(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	const newer = "schemaVersion: 2\nagents:\n  - codex\n  - cursor\nfreshness: none\n"
	prompter := &racingPrompter{
		recordingPrompter: *yesPrompter(),
		before: func() {
			if err := os.WriteFile(filepath.Join(root, dependency.ProjectFilename), []byte(newer), 0o644); err != nil {
				t.Error(err)
			}
		},
	}
	inner := succeeding()
	application := installedApplication(inner, prompter, nil, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "update", "--project", root)

	if exitCode != cli.ExitSuccess || len(inner.calls) != 1 {
		t.Fatalf("exit = %d, calls = %d, stderr = %q, want the command to run", exitCode, len(inner.calls), stderr)
	}
	project := loadedProject(t, root)
	if !reflect.DeepEqual(project.Agents, []string{"codex", "cursor"}) || project.Freshness != "none" {
		t.Fatalf("agents = %#v, freshness = %q, want the newer selection kept", project.Agents, project.Freshness)
	}
	for _, want := range []string{"changed while ACR asked", "now selects codex, cursor", "acr init --agent claude-code --agent codex --agent cursor"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want %q", stderr, want)
		}
	}
	if got := strings.Count(stderr, "installed_agent_not_selected"); got != 1 {
		t.Fatalf("stderr = %q, want one notice, got %d", stderr, got)
	}
}

// A change to any other field while the question waits also voids the yes.
func TestYesWritesNothingWhenAnotherFieldChangedWhileAsking(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	const newer = "schemaVersion: 2\nagents:\n  - codex\nfreshness: none\n"
	prompter := &racingPrompter{
		recordingPrompter: *yesPrompter(),
		before: func() {
			if err := os.WriteFile(filepath.Join(root, dependency.ProjectFilename), []byte(newer), 0o644); err != nil {
				t.Error(err)
			}
		},
	}
	application := installedApplication(succeeding(), prompter, nil, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "update", "--project", root)

	if exitCode != cli.ExitSuccess {
		t.Fatalf("exit = %d, stderr = %q", exitCode, stderr)
	}
	got, err := os.ReadFile(filepath.Join(root, dependency.ProjectFilename))
	if err != nil || string(got) != newer {
		t.Fatalf("agents.yaml = %q, err = %v, want the concurrent change untouched", got, err)
	}
	if !strings.Contains(stderr, "changed while ACR asked") || !strings.Contains(stderr, "now selects codex") {
		t.Fatalf("stderr = %q, want the live state and command", stderr)
	}
}

// When agents.yaml changes after a yes and the command then fails, the notice
// reports the live selection and gives no realize advice for dropped agents.
func TestFailedCommandReportsLiveSelectionAfterChange(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	inner := &scriptedApplication{outcomes: []scriptedOutcome{{err: &cli.Error{ExitCode: cli.ExitOperational, Code: "fetch_failed", Message: "fetch interrupted"}}}}
	inner.during = func() {
		if err := os.WriteFile(filepath.Join(root, dependency.ProjectFilename), []byte("schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n"), 0o644); err != nil {
			t.Error(err)
		}
	}
	application := installedApplication(inner, yesPrompter(), nil, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "update", "--project", root)

	if exitCode == cli.ExitSuccess {
		t.Fatalf("exit = %d, want the command's failure", exitCode)
	}
	if strings.Count(stderr, cli.CodeSelectedAgentsChanged) != 1 || strings.Contains(stderr, cli.CodeSelectedAgentsNotRealized) || !strings.Contains(stderr, "no longer all selected") || strings.Contains(stderr, "run 'acr realize'") {
		t.Fatalf("stderr = %q, want the live selection and no realize advice", stderr)
	}
}

// The yes is judged against the live instruction layout under the claim: a
// layout that changed while ACR asked writes nothing and says why.
func TestYesWritesNothingWhenTheLayoutRefusesAfterAsking(t *testing.T) {
	t.Parallel()

	root := configuredProject(t, sharedSkillsProject)
	prompter := &racingPrompter{
		recordingPrompter: *yesPrompter(),
		before: func() {
			if err := os.WriteFile(filepath.Join(root, "AGENTS.override.md"), []byte("Project notes.\n"), 0o644); err != nil {
				t.Error(err)
			}
		},
	}
	inner := succeeding()
	application := installedApplication(inner, prompter, nil, "agy")

	_, stderr, exitCode := runSetupCLI(t, application, "update", "--project", root)

	if exitCode != cli.ExitSuccess || len(inner.calls) != 1 {
		t.Fatalf("exit = %d, calls = %d, stderr = %q, want the command to run", exitCode, len(inner.calls), stderr)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("agents = %#v, want nothing written", got)
	}
	if !strings.Contains(stderr, "the yes was not written") || strings.Count(stderr, "installed_agent_not_selected") != 1 {
		t.Fatalf("stderr = %q, want one notice with the refusal", stderr)
	}
}

func writeInvalidStateFile(t *testing.T, root, filename, body string) {
	t.Helper()
	path := filepath.Join(root, filename)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInvalidStateSkipsOfferAndNamesFile(t *testing.T) {
	t.Parallel()

	const invalidPolicy = "schemaVersion: 2\nagents: [codex]\nfreshness: bogus\n"
	for _, test := range []struct {
		name, project, lock, filename string
	}{
		{"malformed project", "schemaVersion: 2\nagents: [\n", "", dependency.ProjectFilename},
		{"invalid policy", invalidPolicy, "", dependency.ProjectFilename},
		{"malformed lock", "", "dependencies: [\n", dependency.LockFilename},
		{"invalid lock entry", "", "schemaVersion: 2\ndependencies: [{}]\n", dependency.LockFilename},
		{"lock schema fails before policy", invalidPolicy, "schemaVersion: 999\n", dependency.LockFilename},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := storedProject(t)
			if test.project != "" {
				writeInvalidStateFile(t, root, dependency.ProjectFilename, test.project)
			}
			if test.lock != "" {
				writeInvalidStateFile(t, root, dependency.LockFilename, test.lock)
			}
			prompter := yesPrompter()
			application := installedApplication(succeeding(), prompter, nil, "claude")

			_, stderr, _ := runSetupCLI(t, application, "update", "--project", root)

			if _, asked := prompter.question("unselected-agents"); asked {
				t.Fatalf("asked to add agents with an invalid %s", test.filename)
			}
			if !strings.Contains(stderr, "could not load the project state") || !strings.Contains(stderr, "did not offer") || !strings.Contains(stderr, test.filename) {
				t.Fatalf("stderr = %q, want the skipped offer to identify %s for repair", stderr, test.filename)
			}
		})
	}
}

func TestSymlinkedStateDirectorySkipsOfferAndNamesDirectory(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".agents")); err != nil {
		t.Fatal(err)
	}
	prompter := yesPrompter()
	application := installedApplication(succeeding(), prompter, nil, "claude")

	_, stderr, _ := runSetupCLI(t, application, "update", "--project", root)

	if _, asked := prompter.question("unselected-agents"); asked {
		t.Fatal("asked to add agents with a symlinked state directory")
	}
	if !strings.Contains(stderr, "did not offer") || !strings.Contains(stderr, ".agents must be a directory") ||
		strings.Contains(stderr, "fix "+dependency.LockFilename) || strings.Contains(stderr, "fix the file it names") {
		t.Fatalf("stderr = %q, want the refusal to direct repair to the state directory", stderr)
	}
}

func TestMalformedLockAfterYesKeepsRealizeAdvice(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	inner := &scriptedApplication{outcomes: []scriptedOutcome{{err: &cli.Error{ExitCode: cli.ExitOperational, Code: "fetch_failed", Message: "fetch interrupted"}}}}
	inner.during = func() { writeInvalidStateFile(t, root, dependency.LockFilename, "dependencies: [\n") }
	application := installedApplication(inner, yesPrompter(), nil, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "update", "--project", root)

	if exitCode != cli.ExitOperational || !strings.Contains(stderr, "fetch interrupted") {
		t.Fatalf("exit = %d, stderr = %q, want the original command failure", exitCode, stderr)
	}
	if strings.Contains(stderr, cli.CodeSelectedAgentsChanged) || strings.Count(stderr, cli.CodeSelectedAgentsNotRealized) != 1 || !strings.Contains(stderr, "now selects claude-code, codex; run 'acr realize'") {
		t.Fatalf("stderr = %q, want the accepted selection and realize advice despite the malformed lock", stderr)
	}
}

// A command that fails after a yes keeps the selection and says to realize it.
func TestFailedCommandAfterYesSaysToRealize(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	inner := &scriptedApplication{outcomes: []scriptedOutcome{{err: &cli.Error{ExitCode: cli.ExitOperational, Code: "fetch_failed", Message: "fetch interrupted"}}}}
	application := installedApplication(inner, yesPrompter(), nil, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "update", "--project", root)

	if exitCode == cli.ExitSuccess {
		t.Fatalf("exit = %d, want the command's failure", exitCode)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"claude-code", "codex"}) {
		t.Fatalf("agents = %#v, want the yes kept", got)
	}
	if strings.Count(stderr, cli.CodeSelectedAgentsNotRealized) != 1 || !strings.Contains(stderr, "now selects claude-code, codex; run 'acr realize'") {
		t.Fatalf("stderr = %q, want one notice naming the selection and acr realize", stderr)
	}
}

// A pending journal that would restore agents.yaml blocks the write, so the
// offer only reports and realization recovers the journal.
func TestPendingAgentsJournalLeavesTheOfferReportOnly(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	content, err := os.ReadFile(filepath.Join(root, dependency.ProjectFilename))
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(root, ".agents", ".acr-transactions", "interrupted")
	if err := os.MkdirAll(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"schemaVersion":1,"id":"interrupted","entries":[{"path":%q,"afterExists":true,"afterHash":"sha256:%x","afterMode":420}]}`,
		dependency.ProjectFilename, sha256.Sum256(content))
	if err := os.WriteFile(filepath.Join(journal, "manifest.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	prompter := yesPrompter()
	inner := succeeding()
	application := installedApplication(inner, prompter, nil, "claude")

	_, stderr, exitCode := runSetupCLI(t, application, "realize", "--project", root)

	if exitCode != cli.ExitSuccess || len(inner.calls) != 1 {
		t.Fatalf("exit = %d, calls = %d, stderr = %q, want realize to run", exitCode, len(inner.calls), stderr)
	}
	if _, asked := prompter.question("unselected-agents"); asked {
		t.Fatal("asked to add agents while a journal blocks the write")
	}
	if !strings.Contains(stderr, "installed_agent_not_selected") || !strings.Contains(stderr, "acr init --agent claude-code --agent codex") {
		t.Fatalf("stderr = %q, want the notice and command", stderr)
	}
}

func yesPrompter() *recordingPrompter {
	return &recordingPrompter{interactive: true, answers: map[string]Answer{"unselected-agents": {Values: []string{"yes"}}}}
}

// The first-run setup question already settled the selection.
func TestFirstInstallDoesNotOfferAgentsTheSetupQuestionJustLeftOut(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":            {Values: []string{"codex"}},
		"freshness":         {Values: []string{"outdated"}},
		"unselected-agents": {Values: []string{"yes"}},
	}}
	inner := succeeding()
	application := installedApplication(inner, prompter, nil, "claude")

	if _, err := application.Execute(t.Context(), installInvocation(root)); err != nil {
		t.Fatal(err)
	}

	if _, asked := prompter.question("agents"); !asked {
		t.Fatal("want the first-run agents question")
	}
	if _, asked := prompter.question("unselected-agents"); asked {
		t.Fatalf("asked %#v, want no offer right after the setup question", prompter.asked)
	}
	if inner.chosen == nil || !reflect.DeepEqual(inner.chosen.Agents, []string{"codex"}) {
		t.Fatalf("chosen = %#v, want the setup answer", inner.chosen)
	}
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
	want := fmt.Sprintf("\nacr init --agent claude-code --agent codex --non-interactive --project '%s'\nacr realize --project '%s'\n", root, root)
	if exit != cli.ExitSuccess || !strings.Contains(notice, want) || strings.Contains(notice, "--dry-run") {
		t.Fatalf("preview exit %d: %s", exit, notice)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("preview wrote selection %v", got)
	}
}

func TestInstallAsksBeforeSharingSkills(t *testing.T) {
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
	prompt := &recordingPrompter{interactive: true, answers: map[string]Answer{"shared-skills": {Values: []string{"no"}}}}
	app := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith(), unreachableGitHub{})
	before := hashTree(t, root)
	args := []string{"install", "--project", root, "file:" + source}
	_, stderr, code := runSetupCLI(t, app, args...)
	q, ok := prompt.question("shared-skills")
	if !ok || !reflect.DeepEqual(selectedOptions(q), []string{"no"}) || !strings.Contains(q.Prompt, ".agents/skills") || code != cli.ExitUsage || !reflect.DeepEqual(hashTree(t, root), before) {
		t.Fatalf("declined sharing: question %+v, exit %d: %s", q, code, stderr)
	}
	prompt.answers = map[string]Answer{"shared-skills": {Values: []string{"yes"}}}
	_, stderr, code = runSetupCLI(t, app, args...)
	if code != 0 || !loadedProject(t, root).SharedSkills {
		t.Fatalf("approved sharing: exit %d: %s", code, stderr)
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
		if code != cli.ExitConflict || !strings.Contains(stderr, "twice") || !reflect.DeepEqual(hashTree(t, root), before) {
			t.Fatalf("incompatible addition %v: exit %d: %s", extra, code, stderr)
		}
	}
}

func TestInitAddingAntigravityProtectsLockedSkills(t *testing.T) {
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
	before := hashTree(t, root)
	args := []string{"init", "--project", root, "--agent", "codex", "--agent", "antigravity"}
	for _, extra := range [][]string{{"--non-interactive"}, nil} {
		_, stderr, code := runSetupCLI(t, app, append(args, extra...)...)
		if code != cli.ExitUsage || !reflect.DeepEqual(before, hashTree(t, root)) {
			t.Fatalf("unapproved sharing %v: exit %d: %s", extra, code, stderr)
		}
	}
	if _, ok := prompt.question("shared-skills"); !ok {
		t.Fatal("init skipped the sharing question")
	}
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
				if err := os.CopyFS(filepath.Join(base, "plugin"), os.DirFS("../adaptertest/testdata/skill-reference-boundary/package")); err != nil {
					t.Fatal(err)
				}
				app := NewApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, machineWith(), unreachableGitHub{})
				stdout, message, code := runSetupCLI(t, app, "install", "--project", root, "--agent", "cursor", "--agent=antigravity", "--freshness", "none", format, "../plugin")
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
				for _, marker := range []string{"Keep " + keep + ": acr ", "Then retry: acr "} {
					_, rest, found := strings.Cut(message, marker)
					line, _, _ := strings.Cut(rest, "\n")
					flags, source, scoped := strings.Cut(line, " --project '"+root+"'")
					if !found || !scoped {
						t.Fatalf("missing scoped %s in %s", marker, message)
					}
					args := append(strings.Fields(flags), "--project", root)
					args = append(args, strings.Fields(source)...)
					if out, stderr, code := runSetupCLI(t, app, args...); code != 0 {
						t.Fatalf("%s exited %d: %s %s", line, code, out, stderr)
					}
				}
				saved := loadedProject(t, root)
				if !contains(saved.Agents, strings.ToLower(keep)) || saved.SharedSkills != (keep == "Antigravity") || len(saved.Dependencies) != 1 {
					t.Fatalf("recovery saved %+v", saved)
				}
			})
		}
	}
}

func TestInitWithoutSkills(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	for _, agent := range setup.SupportedAgents() {
		t.Run(agent, func(t *testing.T) {
			root := t.TempDir()
			prompt := &recordingPrompter{interactive: true, answers: map[string]Answer{
				"shared-skills": {Values: []string{"no"}},
			}}
			app := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith(), unreachableGitHub{})
			_, stderr, code := runSetupCLI(t, app, "init", "--project", root, "--agent", agent, "--freshness", "none")
			if _, asked := prompt.question("shared-skills"); asked || code != 0 || loadedProject(t, root).SharedSkills {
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
		{"pending skill", "antigravity", "run\nacr init ", nil, []string{"install", "file:" + source, "--non-interactive"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := configuredProject(t, "schemaVersion: 6\nagents: ["+tc.saved+"]\nfreshness: none\nsharedSkills: false\n")
			if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %s: %v", out, err)
			}
			prompt := &recordingPrompter{interactive: true, answers: map[string]Answer{
				"agents": {Values: []string{"antigravity"}}, "shared-skills": {Values: []string{"yes"}},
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
			_, rest, ok := strings.Cut(stderr, tc.marker)
			line, _, _ := strings.Cut("init "+rest, "\n")
			flags, scoped := strings.CutSuffix(line, " --project '"+root+"'")
			if !ok || !scoped {
				t.Fatalf("missing init command (exit %d): %s", code, stderr)
			}
			if stderr, code := run(strings.Fields(flags)...); code != 0 {
				t.Errorf("printed %s exited %d: %s", line, code, stderr)
			}
			if stderr, code := run(tc.command...); code != 0 {
				t.Errorf("retry exited %d: %s", code, stderr)
			}
			project := loadedProject(t, root)
			if !project.SharedSkills || !contains(project.Agents, "antigravity") {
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
