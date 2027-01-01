package setupapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
func TestFirstSetupWithholdsConflictingAgentsAndNamesThem(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		project    []string
		commands   []string
		files      map[string]string
		detectTree bool
		wantAgents []string
		wantNotice []string
	}{
		"all readers share the import setup adds beside owner notes": {
			files:      map[string]string{"CLAUDE.md": "Owner instructions.\n"},
			commands:   []string{"claude", "codex", "cursor-agent", "grok", "copilot", "agy"},
			wantAgents: []string{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"},
			wantNotice: []string{"Grok", "acr outdated"},
		},
		"grok beside claude-code and cursor": {
			files:    map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "Project rules.\n"},
			commands: []string{"claude", "cursor-agent", "grok"}, wantAgents: []string{"claude-code", "cursor", "grok"},
			wantNotice: []string{"Grok", "acr outdated"},
		},
		"project grok beside installed claude-code and cursor": {
			files:   map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "Project rules.\n"},
			project: []string{"grok"}, commands: []string{"claude", "cursor-agent"}, wantAgents: []string{"claude-code", "cursor", "grok"},
			wantNotice: []string{"Grok", "acr outdated"},
		},
		"antigravity beside codex and cursor": {
			commands: []string{"agy", "codex", "cursor-agent"}, wantAgents: []string{"antigravity", "codex", "cursor"},
		},
		"cursor beside project antigravity and codex": {
			project: []string{"antigravity", "codex"}, commands: []string{"cursor-agent"}, wantAgents: []string{"antigravity", "codex", "cursor"},
		},
		"cursor provides root rules for antigravity": {
			commands: []string{"agy", "cursor-agent"}, wantAgents: []string{"antigravity", "cursor"},
		},
		"grok where codex rules land in AGENTS.override.md": {
			project: []string{"codex"}, commands: []string{"grok"}, files: map[string]string{"AGENTS.override.md": "Project notes.\n"}, wantAgents: []string{"codex"},
			wantNotice: []string{"detected_agent_not_selected: grok was detected", "Move AGENTS.override.md aside", "To select it, which leaves out codex, run:\nacr init --agent grok --project PROJECT"},
		},
		"installed antigravity where codex rules land in AGENTS.override.md": {
			project: []string{"codex"}, commands: []string{"agy"}, files: map[string]string{"AGENTS.override.md": "Project notes.\n"}, wantAgents: []string{"codex"},
			wantNotice: []string{"detected_agent_not_selected: antigravity was detected", "Move AGENTS.override.md aside"},
		},
		"project codex and grok with codex also installed in an override layout": {
			detectTree: true, commands: []string{"codex"},
			files:      map[string]string{"AGENTS.override.md": "Project notes.\n", ".grok/config.toml": ""},
			wantAgents: []string{"codex"},
			wantNotice: []string{"detected_agent_not_selected: grok was detected", "Move AGENTS.override.md aside", "To select it, which leaves out codex, run:\nacr init --agent grok --project PROJECT"},
		},
		"refusing project antigravity keeps project grok and installed cursor": {
			detectTree: true, commands: []string{"cursor-agent"},
			files:      map[string]string{"AGENTS.md": "Read @[guide](guide.md).\n", "guide.md": "Project guide.\n", "GEMINI.md": "Project notes.\n", ".grok/config.toml": ""},
			wantAgents: []string{"codex", "cursor", "grok"},
			wantNotice: []string{"detected_agent_not_selected: antigravity was detected", "contains an inline include"},
		},
		"grok beside codex with a root AGENTS.md": {
			project: []string{"codex"}, commands: []string{"grok"}, files: map[string]string{"AGENTS.md": "Project notes.\n"}, wantAgents: []string{"codex", "grok"},
			wantNotice: []string{"Grok", "acr outdated"},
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
				want = strings.ReplaceAll(want, "PROJECT", "'"+root+"'")
				if !strings.Contains(stderr, want) {
					t.Fatalf("stderr = %q, want %q", stderr, want)
				}
			}
		})
	}
}

func TestFirstSetupPromptOffersWithheldAgentsUnselected(t *testing.T) {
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
		"operator omits antigravity":           {project: []string{"claude-code"}, command: "agy", wantSelect: []string{"claude-code", "antigravity"}, answer: []string{"claude-code"}},
		"operator accepts antigravity":         {project: []string{"claude-code"}, command: "agy", wantSelect: []string{"claude-code", "antigravity"}, answer: []string{"antigravity", "claude-code"}},
		"oversized root withholds antigravity": {project: []string{"claude-code"}, command: "agy", withheld: "antigravity", label: "rule limit", wantSelect: []string{"claude-code"}, answer: []string{"claude-code"}, wantNotice: true},
		"grok is pre-selected":                 {project: []string{"claude-code", "cursor"}, command: "grok", wantSelect: []string{"claude-code", "cursor", "grok"}, answer: []string{"claude-code", "cursor", "grok"}},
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
			if test.withheld == "antigravity" {
				if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("a", 24_001)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if test.command == "grok" {
				for name, content := range map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "Project rules.\n"} {
					if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0644); err != nil {
						t.Fatal(err)
					}
				}
			}
			application := installedApplication(succeeding(), prompter, test.project, test.command)

			_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root)

			if exitCode != cli.ExitSuccess {
				t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
			}
			question, _ := prompter.question("agents")
			if got := selectedOptions(question); !reflect.DeepEqual(got, test.wantSelect) {
				t.Fatalf("pre-selected agents = %#v, want %v", got, test.wantSelect)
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

// --agent all includes installed agents alongside the stored project selection.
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

func TestAgentAllRefusesOversizedAntigravityRootBeforeWriting(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("a", 24001)), 0644); err != nil {
		t.Fatal(err)
	}
	inner := &scriptedApplication{}
	app := installedApplication(inner, &recordingPrompter{interactive: true}, []string{"antigravity"})
	stdout, stderr, code := runSetupCLI(t, app, "init", "--agent", "all", "--project", root)
	if code != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "--agent all would select antigravity") ||
		!strings.Contains(stderr, "24,000-byte") || strings.Contains(stderr, "for example") || len(inner.calls) != 0 {
		t.Fatalf("init exit %d, stdout %q, stderr %q, inner calls %d", code, stdout, stderr, len(inner.calls))
	}
	assertNoProjectFile(t, root)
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
// and claude-code pair through: check knows the packages, so its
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
	noticeLead          = "installed_agent_not_selected: Also installed here: %s."
	noticeAdd           = " To add %s, run:\nacr init %s --non-interactive --project PROJECT && acr realize --project PROJECT"
	noticeNone          = " None can be added. For the reasons, run acr check --json --project PROJECT."
	sharedSkillsProject = "schemaVersion: 6\nagents:\n  - codex\nsharedSkills: true\nfreshness: outdated\n"
)

// Every installed agent the project omits is named. The ones one acr init can
// add get project-scoped commands that save the selection and write the files.
func TestRealizeAndCheckNameInstalledAgentsTheProjectOmits(t *testing.T) {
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
		"offer all five missing agents": {
			stored:     "schemaVersion: 2\nagents: [codex]\nfreshness: outdated\n",
			commands:   []string{"agy", "claude", "codex", "copilot", "cursor", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity, claude-code, copilot, cursor, grok", "antigravity, claude-code, copilot, cursor, grok", "--agent antigravity --agent claude-code --agent codex --agent copilot --agent cursor --agent grok"),
		},
		"everything installed is selected": {stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"codex"}},
		"nothing installed":                {stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n"},
		"grok is offered beside a selected claude-code and cursor": {
			files:  map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "Project rules.\n"},
			stored: "schemaVersion: 2\nagents:\n  - claude-code\n  - cursor\nfreshness: outdated\n", commands: []string{"claude", "cursor-agent", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "grok", "grok", "--agent claude-code --agent cursor --agent grok"),
		},
		"claude-code and cursor are offered beside a selected grok": {
			files:  map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "Project rules.\n"},
			stored: "schemaVersion: 7\nagents:\n  - grok\nfreshness: outdated\n", commands: []string{"claude", "cursor-agent", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "claude-code, cursor", "claude-code, cursor", "--agent claude-code --agent cursor --agent grok"),
		},
		"Claude and Grok can share the root beside Codex": {
			files:  map[string]string{"CLAUDE.md": "Separate Claude instructions.\n"},
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "grok"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "claude-code, grok", "claude-code, grok", "--agent claude-code --agent codex --agent grok"),
		},
		"antigravity is offered beside codex without sharedSkills": {
			stored: "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n", commands: []string{"claude", "agy"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity, claude-code", "antigravity, claude-code", "--agent antigravity --agent claude-code --agent codex"),
		},
		"antigravity is offered where the layout has sharedSkills": {
			stored: sharedSkillsProject, commands: []string{"agy"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity", "antigravity", "--agent antigravity --agent codex"),
		},
		"active override keeps Antigravity out of the Cursor offer": {
			stored: sharedSkillsProject, commands: []string{"agy", "cursor-agent"},
			files:      map[string]string{"AGENTS.override.md": "Project notes.\n"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity (needs a shared root AGENTS.md), cursor", "cursor", "--agent codex --agent cursor"),
		},
		"oversized root withholds antigravity even with sharedSkills": {
			stored: sharedSkillsProject, commands: []string{"agy"},
			files:      map[string]string{"AGENTS.md": strings.Repeat("é", 12_001) + "\n"},
			wantNotice: fmt.Sprintf(noticeLead+"\n", "antigravity (root AGENTS.md exceeds or cannot verify Antigravity's rule limit)"),
		},
		"preserved inline include with a managed block withholds antigravity": {
			stored: sharedSkillsProject, commands: []string{"agy"}, managedBody: "Package rules.\n",
			files:      map[string]string{"AGENTS.md": "Read @[guide](guide.md).\n", "guide.md": "Project guide.\n"},
			wantNotice: fmt.Sprintf(noticeLead+"\n", "antigravity (root AGENTS.md exceeds or cannot verify Antigravity's rule limit)"),
		},
		"inline include in a replaceable managed block allows antigravity": {
			stored: sharedSkillsProject, commands: []string{"agy"}, managedBody: "Read @[guide](guide.md).\n",
			files:      map[string]string{"AGENTS.md": "Project notes.\n", "guide.md": "Project guide.\n"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "antigravity", "antigravity", "--agent antigravity --agent codex"),
		},
		"cursor is offered beside a selected antigravity and codex": {
			stored: strings.Replace(sharedSkillsProject, "  - codex\n", "  - antigravity\n  - codex\n", 1), commands: []string{"cursor-agent"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "cursor", "cursor", "--agent antigravity --agent codex --agent cursor"),
		},
		"no command is suggested where realization would refuse the whole selection": {
			stored: "schemaVersion: 7\nagents:\n  - antigravity\n  - claude-code\nfreshness: outdated\n", commands: []string{"agy", "claude", "codex"},
			files:      map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": strings.Repeat("é", 12_001) + "\n"},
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
		for _, command := range []string{"realize", "check"} {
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

				args := []string{command, "--project", root}
				if command == "realize" {
					args = append(args, "--non-interactive")
				}
				stdout, stderr, exitCode := runSetupCLI(t, application, args...)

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
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("a", 24001)), 0644); err != nil {
		t.Fatal(err)
	}
	application := installedApplication(nil, &recordingPrompter{interactive: true}, nil, "agy")

	_, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitUsage || !strings.Contains(stderr, "detected_agent_not_selected: antigravity was detected") || !strings.Contains(stderr, "no agent adapter selected") {
		t.Fatalf("init exit = %d, stderr = %q, want the refusal and the withheld agent", exitCode, stderr)
	}
	// The only detected agent cannot load this root.
	if strings.Contains(stderr, "run 'acr init") {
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

func TestUnattendedInstallReportsSharingOverAnExplicitFalse(t *testing.T) {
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
	if saved := loadedProject(t, root); code != 0 || !strings.Contains(stderr, "Changed sharedSkills from false to true") || !saved.SharedSkills || len(saved.Dependencies) != 1 {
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

// The text notice is one short line with each agent's short reason; the full
// reasons stay in the JSON message.
func TestInstalledAgentNoticeKeepsReasonsOnlyInJSON(t *testing.T) {
	t.Parallel()

	stored := "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n"
	commands := []string{"codex", "agy"}
	root := configuredProject(t, stored)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("a", 24_001)), 0o644); err != nil {
		t.Fatal(err)
	}

	_, stderr, _ := runSetupCLI(t, installedApplication(succeeding(), &recordingPrompter{}, nil, commands...), "check", "--project", root)
	if want := "installed_agent_not_selected: Also installed here: antigravity (root AGENTS.md exceeds or cannot verify Antigravity's rule limit).\n"; stderr != want {
		t.Fatalf("text stderr = %q, want %q", stderr, want)
	}
	stdout, _, _ := runSetupCLI(t, installedApplication(succeeding(), &recordingPrompter{}, nil, commands...), "check", "--project", root, "--json")
	if !strings.Contains(stdout, "Not offered: antigravity, because proposed AGENTS.md exceeds Antigravity's 24,000-byte rule limit") {
		t.Fatalf("json stdout = %q, want the per-agent reason", stdout)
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

func TestInitWithDeclaredPackagesAndNoLock(t *testing.T) {
	root := configuredProject(t, "schemaVersion: 2\nagents: [codex]\nfreshness: none\ndependencies: [{source: github:example/minimal-plugin, requested: local, path: package}]\n")
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	if err := os.CopyFS(filepath.Join(root, "package"), os.DirFS("../../examples/minimal")); err != nil {
		t.Fatal(err)
	}
	app := installedApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, nil, "codex")
	out, diag, exit := runSetupCLI(t, app, "init", "--agent", "codex", "--freshness", "none", "--project", root)
	grant := "acr install file:package --lock-only --project '" + root + "'"
	install := "acr install --project '" + root + "'"
	if exit != 0 || !strings.HasSuffix(strings.TrimSpace(out), grant+"\n"+install) {
		t.Fatalf("init exit %d: %s %s", exit, out, diag)
	}
	for _, args := range [][]string{{"install", "file:package", "--lock-only"}, {"install"}} {
		if _, diag, exit := runSetupCLI(t, app, append(args, "--project", root)...); exit != 0 {
			t.Fatalf("suggested install failed: %s", diag)
		}
	}
}

func TestFirstInitInstallPreview(t *testing.T) {
	root := t.TempDir()
	app := installedApplication(nil, &recordingPrompter{}, nil, "antigravity")
	out, diag, exit := runSetupCLI(t, app, "init", "--agent", "antigravity", "--freshness", "none", "--project", root)
	_, command, found := strings.Cut(out, "acr install ")
	if exit != 0 || !found || !strings.Contains(command, "OWNER/REPO") || strings.Contains(out, "coding-policy") {
		t.Fatalf("init: %s %s", out, diag)
	}
	command = strings.Replace(command, "OWNER/REPO", "example/guide", 1)
	preview := cli.ApplicationFunc(func(ctx context.Context, in cli.Invocation) (cli.Result, error) {
		if !in.DryRun || in.Source != "github:example/guide" || in.ProjectDirectory != root {
			t.Fatalf("preview: %+v", in)
		}
		return cli.Result{}, nil
	})
	args, err := exec.CommandContext(t.Context(), "sh", "-c", `set -- install `+strings.TrimSpace(command)+`; printf '%s\0' "$@"`).Output()
	if err != nil {
		t.Fatal(err)
	}
	if _, diag, exit := runSetupCLI(t, preview, strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00")...); exit != 0 {
		t.Fatalf("%s: %s", command, diag)
	}
}

func TestInteractiveCheckExplainsEachOmission(t *testing.T) {
	root := storedProject(t)
	writeTestFile(t, filepath.Join(root, "AGENTS.override.md"), "Project notes.\n")
	app := installedApplication(succeeding(), &recordingPrompter{interactive: true}, nil, "claude", "grok")
	_, notice, exit := runSetupCLI(t, app, "check", "--project", root)
	if exit != 0 || !strings.Contains(notice, "claude-code, grok") || !strings.Contains(notice, "\ngrok: Move AGENTS.override.md aside so Codex reads AGENTS.md. Preserve any needed notes in the project instructions.\n") {
		t.Fatalf("exit %d: %s", exit, notice)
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

// A terminal enables sharing the same way an unattended run does.
func TestTerminalInstallSharesSkillsWithoutAsking(t *testing.T) {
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
	if code != 0 || len(prompt.asked) != 0 || !loadedProject(t, root).SharedSkills || !strings.Contains(stderr, "Changed sharedSkills from false to true") {
		t.Fatalf("questions %+v, exit %d: %s", prompt.asked, code, stderr)
	}
}

func TestInstallChecksNewRuleWithAddedAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("local package installs require Unix")
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := configuredProject(t, "schemaVersion: 6\nagents: [antigravity, codex]\nfreshness: none\n")
	source := scriptsPackage(t)
	prompt := &recordingPrompter{interactive: true, answers: map[string]Answer{"install-setup": {Values: []string{"add"}}}}
	app := NewApplication(realizeapp.NewApplication(nil), prompt, machineWith(), unreachableGitHub{})
	before := hashTree(t, root)
	args := []string{"install", "--project", root, "--agent", "grok", "--lock-only", "file:" + source}
	for _, extra := range [][]string{{"--dry-run"}, nil} {
		_, stderr, code := runSetupCLI(t, app, append(args, extra...)...)
		question, asked := prompt.question("delivery-agent")
		if code != cli.ExitUsage || !asked || !strings.Contains(question.Prompt, "script") || !strings.Contains(stderr, "cancelled") || !reflect.DeepEqual(hashTree(t, root), before) {
			t.Fatalf("incompatible addition %v: exit %d: %s", extra, code, stderr)
		}
	}
}

// Parse the printed shell command and confine its execution to this fixture.
// scriptsPackage ships one standalone script, which Grok and Copilot cannot
// load and Antigravity loads only beside Codex, Cursor or Claude Code.
func scriptsPackage(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "agent-plugin.yaml"), "schemaVersion: 1\nname: example/scripts\nversion: 1.0.0\nsource: {repository: https://github.com/example/scripts}\nartifacts:\n  scripts: [{id: work, path: work.sh}]\n")
	writeTestFile(t, filepath.Join(dir, "work.sh"), "#!/bin/sh\nexit 0\n")
	return dir
}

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
		for _, keep := range []string{"Antigravity"} {
			t.Run(format+"/"+keep, func(t *testing.T) {
				base := t.TempDir()
				root := filepath.Join(base, "project")
				if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
					t.Fatalf("git init: %s: %v", out, err)
				}
				if err := os.CopyFS(filepath.Join(base, "plugin"), os.DirFS(scriptsPackage(t))); err != nil {
					t.Fatal(err)
				}
				app := NewApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, machineWith("grok"), unreachableGitHub{})
				stdout, message, code := runSetupCLI(t, app, "install", "--project", root, "--agent", "codex", "--agent", "grok", "--agent=antigravity", "--freshness", "none", "--dry-run", format, "../plugin")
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
				marker := "Remove grok: acr "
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
				want := []string{"antigravity", "codex"}
				if !slices.Equal(saved.Agents, want) || saved.Freshness != "none" || saved.SharedSkills || len(saved.Dependencies) != 1 {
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
	source := scriptsPackage(t)
	app := NewApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, machineWith(), unreachableGitHub{})
	if _, stderr, code := runSetupCLI(t, app, "install", "file:"+source, "--lock-only", "--agent", "codex", "--freshness", "none", "--project", root); code != 0 {
		t.Fatal(stderr)
	}
	_, message, code := runSetupCLI(t, app, "realize", "--project", root, "--agent", "codex", "--agent", "grok")
	if code != cli.ExitConflict {
		t.Fatalf("expected conflict, exit %d: %s", code, message)
	}
	for _, prefix := range []string{"Remove grok: ", "Then retry: "} {
		_, rest, ok := strings.Cut(message, prefix)
		if !ok {
			t.Fatal(message)
		}
		line, _, _ := strings.Cut(rest, "\n")
		if _, stderr, code := runSetupCLI(t, app, printedSetupArgs(t, root, line)...); code != 0 {
			t.Fatalf("%s: %s", line, stderr)
		}
	}
	if saved := loadedProject(t, root); !slices.Equal(saved.Agents, []string{"codex"}) || saved.Freshness != "none" {
		t.Fatalf("recovery saved %+v", saved)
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
			if len(prompt.asked) != 0 || code != 0 || loadedProject(t, root).SharedSkills {
				t.Fatalf("questions %+v, exit %d: %s", prompt.asked, code, stderr)
			}
		})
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
			layout := projectLayout(t.Context(), root, setup.Selection{}, &contents, nil)
			// Only standalone scripts limit a combination: Grok and Copilot
			// cannot load them, and Antigravity needs a script producer.
			compatible := func(agents []string) bool {
				return fixture.name != "scripts" || !slices.Contains(agents, "grok") && !slices.Contains(agents, "copilot") &&
					(!slices.Contains(agents, "antigravity") || slices.ContainsFunc(agents, func(id string) bool { return id == "codex" || id == "cursor" || id == "claude-code" }))
			}
			all := setup.Union(setup.SupportedAgents())
			wantDefaults := slices.DeleteFunc(slices.Clone(all), func(id string) bool { return !compatible([]string{id, "codex"}) })
			if defaults, _ := setup.CompatibleDefaults(nil, all, layout); !slices.Equal(defaults, wantDefaults) {
				t.Errorf("%s: six detected agents preselect %v, want %v", fixture.name, defaults, wantDefaults)
			}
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
					if (code == 0) != compatible(requested) || (code == 0) != (len(conflicts) == 0) {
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
							subset := mask
							wantAgents = setup.Union(requested)
							for _, removed := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(label, "Remove "), ": "), " and ") {
								i := slices.Index(wantAgents, removed)
								if i < 0 {
									t.Fatal(line)
								}
								wantAgents = slices.Delete(wantAgents, i, i+1)
								subset &^= 1 << slices.Index(setup.SupportedAgents(), removed)
							}
							got = append(got, subset)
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
					// The fewest removals: two only when no single removal fits.
					var want []int
					for i := range setup.SupportedAgents() {
						subset := mask &^ (1 << i)
						if subset != mask && valid[subset] {
							want = append(want, subset)
						}
					}
					if len(want) == 0 {
						for i := range setup.SupportedAgents() {
							for j := i + 1; j < len(setup.SupportedAgents()); j++ {
								pair := 1<<i | 1<<j
								if subset := mask &^ pair; mask&pair == pair && subset != 0 && valid[subset] {
									want = append(want, subset)
								}
							}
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

func TestFirstSetupPreselectsEveryInstalledAgent(t *testing.T) {
	all := []string{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"}
	for _, command := range []string{"init", "install"} {
		t.Run(command, func(t *testing.T) {
			root := t.TempDir()
			pkg := filepath.Join(root, "package")
			if err := os.CopyFS(pkg, os.DirFS(filepath.Join("..", "..", "examples", "minimal"))); err != nil {
				t.Fatal(err)
			}
			skill := filepath.Join(pkg, "skills", "demo")
			if err := os.MkdirAll(skill, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: demo\ndescription: Example.\n---\nDemo.\n"), 0644); err != nil {
				t.Fatal(err)
			}
			manifest := filepath.Join(pkg, "agent-plugin.yaml")
			content, err := os.ReadFile(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(manifest, append(content, []byte("\n  skills: [{id: demo, path: skills/demo}]\n")...), 0644); err != nil {
				t.Fatal(err)
			}
			prompt := &recordingPrompter{interactive: true, answers: map[string]Answer{"agents": {Values: all}, "freshness": {Values: []string{"none"}}}}
			app := installedApplication(realizeapp.NewApplication(nil), prompt, nil, "agy", "claude", "codex", "copilot", "cursor", "grok")
			run := func(args ...string) {
				t.Helper()
				if _, stderr, exit := runSetupCLI(t, app, append(args, "--project", root)...); exit != cli.ExitSuccess {
					t.Fatal(stderr)
				}
			}
			if command == "init" {
				run("init")
			}
			run("install", pkg)
			if loadedProject(t, root).SharedSkills {
				t.Fatal("all six defaults would give Grok duplicate skills")
			}
			if _, err := os.Stat(filepath.Join(root, ".agent/skills/acr__example__minimal-plugin__demo/SKILL.md")); err != nil {
				t.Fatal(err)
			}
			q, ok := prompt.question("agents")
			if !ok || !reflect.DeepEqual(selectedOptions(q), setup.SupportedAgents()) || !reflect.DeepEqual(loadedProject(t, root).Agents, all) {
				t.Fatalf("default selection: %+v", q)
			}
			run("realize")
			run("check")
		})
	}
}

func TestManualFreshnessAtInitAndCheck(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		agents  []string
		policy  string
		want    int
		gitRoot bool
	}{
		{[]string{"grok"}, "install", 1, false},
		{[]string{"copilot"}, "outdated", 1, false},
		{[]string{"copilot", "grok"}, "outdated", 1, false},
		{[]string{"claude-code", "grok"}, "outdated", 1, false},
		{[]string{"copilot"}, "none", 0, false},
		{[]string{"copilot"}, "install", 0, true},
		{[]string{"copilot", "claude-code"}, "install", 1, false},
		{[]string{"copilot", "claude-code"}, "install", 1, true},
	} {
		t.Run(fmt.Sprintf("%s/%s/git=%t", strings.Join(tc.agents, "+"), tc.policy, tc.gitRoot), func(t *testing.T) {
			root := t.TempDir()
			if tc.gitRoot {
				if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
					t.Fatalf("%v %s", err, out)
				}
			}
			app := installedApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, nil)
			args := []string{"init", "--freshness", tc.policy}
			for _, agent := range tc.agents {
				args = append(args, "--agent", agent)
			}
			for _, command := range [][]string{args, {"realize"}, {"check"}} {
				out, diag, code := runSetupCLI(t, app, append(command, "--project", root)...)
				if command[0] == "realize" && code == 0 {
					continue
				}
				if code != 0 || strings.Count(diag, "acr outdated") != tc.want || tc.want == 1 && !strings.Contains(diag, "at session start") {
					t.Fatalf("%v %s %v: exit %d %s %s", tc.agents, tc.policy, command, code, out, diag)
				}
				if tc.want == 1 && command[0] == "check" {
					_, advice, _ := strings.Cut(diag, "acr outdated")
					line, _, _ := strings.Cut(advice, "\n")
					if line != " --project '"+root+"'" {
						t.Fatalf("unscoped: %s", diag)
					}
					if out, diag, code := runSetupCLI(t, app, "outdated", "--project", root); code != 0 {
						t.Fatalf("manual check: %s %s", out, diag)
					}
				}
			}
		})
	}
}

// pastedCommands runs the acr lines printed after marker in sh and returns
// the arguments each one passes to acr.
func pastedCommands(t *testing.T, text, marker string) [][]string {
	t.Helper()
	_, rest, found := strings.Cut(text, marker)
	if !found {
		t.Fatalf("%q not in %q", marker, text)
	}
	var commands [][]string
	for _, line := range strings.Split(rest, "\n") {
		if !strings.HasPrefix(line, "acr ") {
			break
		}
		out, err := exec.CommandContext(t.Context(), "sh", "-c", "acr() { printf '%s\\0' \"$@\"; }\n"+line).Output()
		if err != nil {
			t.Fatalf("%s: %v", line, err)
		}
		commands = append(commands, strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"))
	}
	if len(commands) == 0 {
		t.Fatalf("no command after %q in %q", marker, text)
	}
	return commands
}

func TestFirstStepCommandsPasteIntoShell(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := filepath.Join(t.TempDir(), `owner's "first" project`)
	writeTestFile(t, filepath.Join(root, "AGENTS.override.md"), "Project notes.\n")

	withheld := NewApplication(nil, &recordingPrompter{interactive: true}, machineWith("grok"))
	withheld.detect = func(context.Context, string) ([]string, error) { return []string{"codex"}, nil }
	if _, stderr, exit := runSetupCLI(t, withheld, "init", "--project", root, "--non-interactive"); exit != 0 {
		t.Fatalf("init exit %d: %s", exit, stderr)
	} else if got := pastedCommands(t, stderr, "run:\n"); !slices.Equal(got[0], []string{"init", "--agent", "grok", "--project", root}) {
		t.Fatalf("withheld agent command: %q", got)
	}

	cancelled := NewApplication(nil, NewTerminalPrompter(strings.NewReader(""), io.Discard, true), setup.Host{})
	cancelled.detect = func(context.Context, string) ([]string, error) { return []string{"codex"}, nil }
	_, err := cancelled.Execute(t.Context(), cli.Invocation{Command: cli.CommandInit, ProjectDirectory: root, Output: cli.OutputText})
	var refusal *cli.Error
	if !errors.As(err, &refusal) || refusal.Code != "setup_cancelled" {
		t.Fatalf("cancelled init: %v", err)
	}
	if got := pastedCommands(t, refusal.TextMessage, "run:\n"); !slices.Equal(got[0], []string{"init", "--project", root}) {
		t.Fatalf("cancelled setup command: %q", got)
	}

	writeTestFile(t, filepath.Join(root, dependency.ProjectFilename), "schemaVersion: 2\nagents: [codex]\nfreshness: none\ndependencies: [{source: github:example/minimal-plugin, requested: local, path: package}]\n")
	if err := os.CopyFS(filepath.Join(root, "package"), os.DirFS("../../examples/minimal")); err != nil {
		t.Fatal(err)
	}
	app := installedApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, nil, "codex")
	out, diag, exit := runSetupCLI(t, app, "init", "--agent", "codex", "--freshness", "none", "--project", root)
	if exit != 0 {
		t.Fatalf("init exit %d: %s %s", exit, out, diag)
	}
	for _, args := range pastedCommands(t, out, "To install the declared packages, run:\n") {
		if project := args[len(args)-1]; project != root {
			t.Fatalf("%q targets %q", args, project)
		}
		if _, diag, exit := runSetupCLI(t, app, args...); exit != 0 {
			t.Fatalf("%q: %s", args, diag)
		}
	}
	if _, err := os.Stat(filepath.Join(root, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}

	// A teammate's clone has the committed lock but no local grant, and
	// realize alone refuses a local package until it is granted.
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	out, diag, exit = runSetupCLI(t, app, "init", "--agent", "codex", "--freshness", "none", "--project", root)
	if exit != 0 || strings.Contains(out, "To load the locked plugins") {
		t.Fatalf("clone init exit %d: %s %s", exit, out, diag)
	}
	commands := pastedCommands(t, out, "To install the declared packages, run:\n")
	if len(commands) != 2 || commands[0][0] != "install" || !slices.Contains(commands[0], "--lock-only") {
		t.Fatalf("clone commands: %q", commands)
	}
	for _, args := range commands {
		if _, diag, exit := runSetupCLI(t, app, args...); exit != 0 {
			t.Fatalf("%q: %s", args, diag)
		}
	}
}

func TestInitPinsUnlockedTesslBeforeInstall(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, dependency.ProjectFilename), "schemaVersion: 2\ndependencies: [{source: tessl:owner/plugin, requested: 1.2.3}]\n")
	app := installedApplication(realizeapp.NewApplication(nil), &recordingPrompter{}, nil, "codex")
	out, diag, exit := runSetupCLI(t, app, "init", "--agent", "codex", "--freshness", "outdated", "--project", root)
	if exit != 0 {
		t.Fatalf("init exit %d: %s %s", exit, out, diag)
	}
	got := pastedCommands(t, out, "To install the declared packages, restore the reviewed lock or run:\n")
	want := [][]string{{"install", "tessl:owner/plugin@1.2.3", "--lock-only", "--project", root}, {"install", "--project", root}}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Fatalf("commands %q, want %q", got, want)
	}
}
