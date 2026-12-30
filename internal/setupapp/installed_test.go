package setupapp

import (
	"context"
	"crypto/sha256"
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
			application := installedApplication(nil, prompter, test.project, test.command)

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
	noticeLead          = "installed_agent_not_selected: Unselected in agents.yaml:\n%s"
	noticeAdd           = "\nTo also save %s in agents.yaml and write their files:\nacr init %s --non-interactive --project PROJECT\nacr realize --project PROJECT"
	noticeGrok          = "\n%s: would load duplicate package skills in Grok if a package ships skills."
	noticeAgyContent    = "\nantigravity: root AGENTS.md exceeds or cannot verify Antigravity's rule limit."
	sharedSkillsProject = "schemaVersion: 6\nagents:\n  - codex\nsharedSkills: true\nfreshness: outdated\n"
	noticeHeldEnd       = "\n"
)

// Every installed agent the project omits is named. The ones one acr init can
// add get project-scoped commands that save the selection and write the files.
func TestRealizeAndCheckNameInstalledAgentsTheProjectOmits(t *testing.T) {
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
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\nantigravity: needs a shared root AGENTS.md.\n", "antigravity, cursor", "cursor", "--agent codex --agent cursor"),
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
		"cursor is offered beside a selected antigravity and codex": {
			stored: strings.Replace(sharedSkillsProject, "  - codex\n", "  - antigravity\n  - codex\n", 1), commands: []string{"cursor-agent"},
			wantNotice: fmt.Sprintf(noticeLead+noticeAdd+"\n", "cursor", "cursor", "--agent antigravity --agent codex --agent cursor"),
		},
		"no command is suggested where realization would refuse the whole selection": {
			stored: "schemaVersion: 7\nagents:\n  - antigravity\n  - claude-code\nfreshness: outdated\n", commands: []string{"agy", "claude", "codex"},
			files:      map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": strings.Repeat("é", 12_001) + "\n"},
			wantReason: "exceeds or cannot verify Antigravity's rule limit",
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
			root := storedProject(t)
			writeTestFile(t, filepath.Join(root, dependency.LockFilename), "schemaVersion: 2\n")
			prompter := &recordingPrompter{interactive: true}
			application := installedApplication(succeeding(), prompter, nil, "claude", "codex")
			args := append(strings.Fields(command), "--project", root)

			_, stderr, exitCode := runSetupCLI(t, application, args...)
			if exitCode != cli.ExitSuccess {
				t.Fatalf("exit = %d, stderr = %q", exitCode, stderr)
			}

			if got := strings.Count(stderr, "installed_agent_not_selected"); got != want.notices {
				t.Fatalf("%s stderr = %q, want %d notices", command, stderr, want.notices)
			}
			if want.notices > 0 && !strings.Contains(stderr, "acr init --agent claude-code --agent codex") {
				t.Fatalf("%s stderr = %q, want the exact command", command, stderr)
			}
			_, asked := prompter.question("unselected-agents")
			if asked != want.asks {
				t.Fatalf("%s asked = %v, want %v", command, asked, want.asks)
			}
		})
	}
}

func TestMissingLockUninstallRefusesBeforeOfferingAgents(t *testing.T) {
	t.Parallel()
	root := storedProject(t)
	projectFile := filepath.Join(root, dependency.ProjectFilename)
	before, err := os.ReadFile(projectFile)
	if err != nil {
		t.Fatal(err)
	}
	refusal := &cli.Error{ExitCode: cli.ExitConflict, Code: "realization_conflict", Message: "ownership is unproven"}
	inner := &scriptedApplication{outcomes: []scriptedOutcome{{err: refusal}}}
	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{"unselected-agents": {Values: []string{"yes"}}}}
	application := installedApplication(inner, prompter, nil, "claude", "codex")
	_, stderr, code := runSetupCLI(t, application, "uninstall", "owner/repo", "--project", root)
	if code != cli.ExitConflict || !strings.Contains(stderr, refusal.Message) {
		t.Fatalf("uninstall: %d %s", code, stderr)
	}
	after, err := os.ReadFile(projectFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, asked := prompter.question("unselected-agents"); asked || string(after) != string(before) {
		t.Fatalf("agent selection changed before ownership was checked: asked=%v, project=%s", asked, after)
	}
}

func TestUninstallYesDoesNotRecreateDeletedLock(t *testing.T) {
	root := storedProject(t)
	lock := filepath.Join(root, dependency.LockFilename)
	writeTestFile(t, lock, "schemaVersion: 2\n")
	prompter := &racingPrompter{recordingPrompter: *yesPrompter(), before: func() {
		if err := os.Remove(lock); err != nil {
			t.Fatal(err)
		}
	}}
	app := installedApplication(realizeapp.NewApplication(nil), prompter, nil, "claude")
	writeTestFile(t, filepath.Join(root, dependency.ProjectFilename), "schemaVersion: 2\nagents: [codex]\ndependencies: [{source: 'github:example/pkg', requested: latest}]\n")
	_, diag, exit := runSetupCLI(t, app, "uninstall", "example/pkg", "--project", root)
	if _, err := os.Lstat(lock); !os.IsNotExist(err) || exit != cli.ExitConflict || !strings.Contains(diag, "which files and hooks it owns") || !reflect.DeepEqual(loadedProject(t, root).Agents, []string{"codex"}) {
		t.Fatalf("lock changed while answering yes: %d, %v, %s", exit, err, diag)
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

// install --agent on a configured project ignores the override and realizes
// the stored selection, so a yes applies and the offer is still made.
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
	root := configuredProject(t, "schemaVersion: 7\nagents:\n  - antigravity\n  - codex\nfreshness: outdated\n")
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("a", 24_001)), 0644); err != nil {
		t.Fatal(err)
	}
	prompter := &recordingPrompter{interactive: true}
	_, stderr, _ := runSetupCLI(t, installedApplication(succeeding(), prompter, nil, "copilot"), "realize", "--project", root)
	if len(prompter.asked) != 0 {
		t.Fatalf("asked %#v for a stored selection that already conflicts, want the notice only", prompter.asked)
	}
	if !strings.Contains(stderr, "Cannot add copilot") || strings.Contains(stderr, "acr init --agent") {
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
	const newer = "schemaVersion: 7\nagents:\n  - antigravity\n  - codex\nfreshness: none\n"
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
	if !reflect.DeepEqual(project.Agents, []string{"antigravity", "codex"}) || project.Freshness != "none" {
		t.Fatalf("agents = %#v, freshness = %q, want the newer selection kept", project.Agents, project.Freshness)
	}
	for _, want := range []string{"changed while ACR asked", "now selects antigravity, codex", "acr init --agent antigravity --agent claude-code --agent codex"} {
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
			if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("a", 24_001)), 0o644); err != nil {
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
	if strings.Contains(stderr, cli.CodeSelectedAgentsChanged) || strings.Count(stderr, cli.CodeSelectedAgentsNotRealized) != 1 || !strings.Contains(stderr, "now selects claude-code, codex; run 'acr realize --project '"+root+"''") {
		t.Fatalf("stderr = %q, want the accepted selection and realize advice despite the malformed lock", stderr)
	}
}

// A command that fails after a yes keeps the selection and says to realize it.
func TestFailedCommandAfterYesSaysToRealize(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{{"update"}, {"uninstall", "example/pkg"}} {
		t.Run(args[0], func(t *testing.T) {
			root := storedProject(t)
			writeTestFile(t, filepath.Join(root, dependency.LockFilename), "schemaVersion: 2\n")
			inner := &scriptedApplication{outcomes: []scriptedOutcome{{err: &cli.Error{ExitCode: cli.ExitOperational, Code: "fetch_failed", Message: "fetch interrupted"}}}}
			application := installedApplication(inner, yesPrompter(), nil, "claude")

			_, stderr, exitCode := runSetupCLI(t, application, append(args, "--project", root)...)

			if exitCode == cli.ExitSuccess {
				t.Fatalf("exit = %d, want the command's failure", exitCode)
			}
			if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"claude-code", "codex"}) {
				t.Fatalf("agents = %#v, want the yes kept", got)
			}
			if strings.Count(stderr, cli.CodeSelectedAgentsNotRealized) != 1 || !strings.Contains(stderr, "now selects claude-code, codex; run 'acr realize --project '"+root+"''") {
				t.Fatalf("stderr = %q, want one notice naming the selection and acr realize", stderr)
			}
		})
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
	want := fmt.Sprintf("\nacr init --agent claude-code --agent codex --non-interactive --project '%s'\nacr realize --project '%s'\n", root, root)
	if exit != cli.ExitSuccess || !strings.Contains(notice, want) || strings.Contains(notice, "--dry-run") {
		t.Fatalf("preview exit %d: %s", exit, notice)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("preview wrote selection %v", got)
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
