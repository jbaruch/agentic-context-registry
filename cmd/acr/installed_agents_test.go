//go:build !windows

// The native Windows binary composes no setup application: it detects no
// installed agent and refuses init, so these composition tests have nothing
// to run against there. The fixture CLIs are POSIX shell scripts as well.

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/dependencytest"
	"github.com/jbaruch/agentic-context-registry/internal/freshnessapp"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
	"github.com/jbaruch/agentic-context-registry/internal/setupapp"
)

// installedAgentHost gives the in-process setup tests their fixture commands.
func installedAgentHost(commands ...string) setup.Host {
	return setup.Host{LookPath: func(name string) (string, error) {
		if slices.Contains(commands, name) {
			return "/fixture/bin/" + name, nil
		}
		return "", exec.ErrNotFound
	}}
}

// TestComposedBinarySelectsAnInstalledAgentBesideProjectFiles drives the
// shipped composition over the reported case: a project with only Codex files
// on a machine that also has Claude Code. Setup selects both.
func TestComposedBinarySelectsAnInstalledAgentBesideProjectFiles(t *testing.T) {
	for _, test := range []struct {
		name        string
		installed   []string
		projectFile string
		args        []string
	}{
		{name: "implicit selection combines project and installed agents", installed: []string{"claude"}, projectFile: "AGENTS.md"},
		{name: "explicit all selects installed agents in an empty project", installed: []string{"claude", "codex"}, args: []string{"--agent", "all"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			bin := t.TempDir()
			for _, name := range test.installed {
				if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			project := t.TempDir()
			if test.projectFile != "" {
				if err := os.WriteFile(filepath.Join(project, test.projectFile), []byte("# Agents\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			args := append([]string{"init", "--project", project, "--freshness", "none", "--non-interactive"}, test.args...)
			stdout, stderr, exit := runACR(t, journeyBuiltBinary(t), args, replaceEnv(os.Environ(), map[string]string{
				"PATH": bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME": t.TempDir(), "ACR_STATE_HOME": t.TempDir(), "GH_TOKEN": "", "GITHUB_TOKEN": "",
			}))
			if exit != 0 || !strings.Contains(stdout, "Selected agents in agents.yaml with freshness none:\nclaude-code, codex\n") {
				t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exit, stdout, stderr)
			}
		})
	}
}

// Accept the actual prompt defaults and install the package in a Git checkout
// so Grok has a native hook to write. A saved but unrealizable selection fails
// the install itself, even if the setup question looked correct.
func TestGrokFirstInstallDefaults(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, skills := range []bool{false, true} {
		pkg := grokSetupPackage(t, skills)
		remote := dependencytest.NewRemote()
		remote.Latest[pkg.source] = dependency.Release{ID: 1, Tag: pkg.tag}
		remote.Commits[pkg.source+"@refs/tags/"+pkg.tag] = pkg.commit
		remote.Archives[pkg.source+"@"+pkg.commit] = pkg.archive
		for mask := 1; mask < 8; mask++ {
			var commands, installed []string
			for i, agent := range []string{"claude-code", "cursor", "grok"} {
				if mask&(1<<i) != 0 {
					installed = append(installed, agent)
					commands = append(commands, []string{"claude", "cursor-agent", "grok"}[i])
				}
			}
			sources := []string{pkg.source}
			if mask == 7 {
				sources = append(sources, "./package")
			}
			for _, source := range sources {
				t.Run(fmt.Sprintf("%s/skills=%t/%s", strings.Join(installed, "+"), skills, source), func(t *testing.T) {
					root := t.TempDir()
					if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
						t.Fatalf("git init: %s: %v", out, err)
					}
					if source == "./package" {
						dir := filepath.Join(root, "package")
						if err := os.Mkdir(dir, 0755); err != nil {
							t.Fatal(err)
						}
						if err := dependency.ExtractPackageArchive(pkg.archive, dir); err != nil {
							t.Fatal(err)
						}
					}
					host := installedAgentHost(commands...)
					run := func(answer string) (int, string) {
						var stderr bytes.Buffer
						prompt := setupapp.NewTerminalPrompter(strings.NewReader(answer), &stderr, true)
						app := setupapp.NewApplication(realizeapp.NewApplication(remote), prompt, host)
						runner := cli.New(io.Discard, &stderr, app, cli.Build{Version: "test"})
						code := runner.Run(adapter.WithGrokSystemFiles(t.Context(), t.TempDir()), []string{"install", source, "--project", root, "--freshness", "none"})
						return code, stderr.String()
					}
					if skills && mask == 7 {
						if code, stderr := run(""); code != cli.ExitUsage || !strings.Contains(stderr, "setup cancelled") {
							t.Fatalf("cancelled setup exit %d: %s", code, stderr)
						}
						for _, path := range []string{dependency.ProjectFilename, dependency.LockFilename} {
							if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
								t.Fatalf("%s after cancellation: %v", path, err)
							}
						}
					}
					code, stderr := run("\n")
					if code != 0 {
						t.Fatalf("install exit %d: %s", code, stderr)
					}
					project, err := dependency.LoadProject(root)
					if err != nil {
						t.Fatal(err)
					}
					want := installed
					if skills && mask == 7 {
						for _, tree := range []string{".cursor/skills", ".grok/skills"} {
							if _, err := os.Stat(filepath.Join(root, tree)); !os.IsNotExist(err) {
								t.Fatalf("redundant tree %s: %v", tree, err)
							}
						}
						if _, err := os.Stat(filepath.Join(root, ".claude/skills/acr__example__defaults__guide/SKILL.md")); err != nil {
							t.Fatal(err)
						}
					}
					if !slices.Equal(project.Agents, want) {
						t.Fatalf("saved agents %v, want %v", project.Agents, want)
					}
					if slices.Contains(want, "grok") && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
						if _, err := os.Stat(filepath.Join(root, ".grok/hooks/acr.json")); err != nil {
							t.Fatalf("Grok hook: %v", err)
						}
					}
				})
			}
		}
	}
}

func grokSetupPackage(t *testing.T, skills bool) *journeyPackage {
	t.Helper()
	const name = "example/defaults"
	metadata := "schemaVersion: 1\nname: " + name + "\nversion: 1.0.0\nsource:\n  repository: https://github.com/" + name + "\nartifacts:\n  hooks:\n    - id: start\n      event: session-start\n      path: hooks/start.sh\n"
	files := []journeyFile{{path: "hooks/start.sh", body: "#!/bin/sh\nexit 0\n", executable: true}}
	if skills {
		metadata += "  skills:\n    - id: guide\n      path: skills/guide\n"
		files = append(files, journeyFile{path: "skills/guide/SKILL.md", body: "---\nname: guide\ndescription: Project guide\n---\n"})
	}
	return newJourneyPackageFrom(t, name, "1.0.0", append(files, journeyFile{path: "agent-plugin.yaml", body: metadata}))
}

// firstInstallCLI runs install and freshness against a real local package. Its
// directory has a space so the refusal's printed shell command needs quoting.
func firstInstallCLI(t *testing.T, skills bool, answer string, commands ...string) (*cli.Runner, string, *bytes.Buffer) {
	t.Helper()
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	host := installedAgentHost(commands...)
	root := t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	dir := filepath.Join(root, "local package")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := dependency.ExtractPackageArchive(grokSetupPackage(t, skills).archive, dir); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	prompt := setupapp.NewTerminalPrompter(strings.NewReader(answer), &stderr, true)
	app := setupapp.NewApplication(freshnessapp.NewApplication(nil), prompt, host)
	return cli.New(io.Discard, &stderr, app, cli.Build{Version: "test"}), root, &stderr
}

// Standalone scripts exercise the verified selection's refusal and retry
// even though Claude, Cursor and Grok now share ordinary package skills.
func addStandaloneScript(t *testing.T, dir string) {
	t.Helper()
	manifestPath := filepath.Join(dir, "agent-plugin.yaml")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, []byte("  scripts:\n    - id: helper\n      path: helper.sh\n")...)
	if err := os.WriteFile(manifestPath, data, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "helper.sh"), []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestVerifiedGrokExplicitRefusal(t *testing.T) {
	runner, root, stderr := firstInstallCLI(t, true, "")
	addStandaloneScript(t, filepath.Join(root, "local package"))
	code := runner.Run(t.Context(), []string{"install", "./local package", "--project", root, "--freshness", "none", "--non-interactive", "--agent", "claude-code", "--agent", "cursor", "--agent", "grok"})
	if code != cli.ExitConflict {
		t.Errorf("refusal exit %d: %s", code, stderr)
	}
	for _, path := range []string{dependency.ProjectFilename, dependency.LockFilename} {
		if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
			t.Errorf("after refusal %s: %v", path, err)
		}
	}
	_, retry, ok := strings.Cut(stderr.String(), "Remove grok: acr install ")
	if !ok {
		t.Fatalf("no retry in %q", stderr)
	}
	// Let the shell parse the command exactly as pasted, then run the
	// recovered argv through the same CLI.
	command := "acr() { printf '%s\\0' \"$@\"; }\nacr install " + strings.SplitN(retry, "\n", 2)[0]
	output, err := exec.Command("/bin/sh", "-c", command).Output()
	if err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	code = runner.Run(t.Context(), strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00"))
	if code != 0 {
		t.Fatalf("retry exit %d: %s", code, stderr)
	}
	project, err := dependency.LoadProject(root)
	if err != nil || !slices.Equal(project.Agents, []string{"claude-code", "cursor"}) || project.Freshness != "none" {
		t.Fatalf("retried project %+v: %v", project, err)
	}
}

func TestVerifiedGrokTerminalRetry(t *testing.T) {
	runner, root, stderr := firstInstallCLI(t, true, "1 3 5\n\n", "claude", "cursor-agent", "grok")
	addStandaloneScript(t, filepath.Join(root, "local package"))
	code := runner.Run(t.Context(), []string{"install", "./local package", "--project", root, "--freshness", "none"})
	if code != 0 || strings.Count(stderr.String(), "Which agents") != 1 || !strings.Contains(stderr.String(), "\nContinue without Grok?\n") ||
		strings.Count(stderr.String(), "(cannot load standalone package scripts in this selection)") != 2 {
		t.Fatalf("retry exit %d: %s", code, stderr)
	}
	project, err := dependency.LoadProject(root)
	if err != nil || !slices.Equal(project.Agents, []string{"claude-code", "cursor"}) {
		t.Fatalf("accepted default %v: %v", project.Agents, err)
	}
}

func TestVerifiedSixAgentSelection(t *testing.T) {
	testVerifiedSelection(t, true, []string{"agy", "claude", "codex", "copilot", "cursor-agent", "grok"}, []string{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"})
}

func TestVerifiedHookOnlySelection(t *testing.T) {
	testVerifiedSelection(t, false, []string{"agy", "claude", "cursor-agent", "grok"}, []string{"antigravity", "claude-code", "cursor", "grok"})
}

func testVerifiedSelection(t *testing.T, skills bool, commands, want []string) {
	t.Helper()
	for _, tc := range []struct {
		name  string
		flags []string
	}{
		{"Enter", nil},
		{"all", []string{"--agent", "all", "--non-interactive"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, root, stderr := firstInstallCLI(t, skills, "\n", commands...)
			args := []string{"install", "./local package", "--project", root, "--freshness", "none"}
			if code := runner.Run(t.Context(), append(args, tc.flags...)); code != 0 {
				t.Fatalf("install exit %d: %s", code, stderr)
			}
			project, err := dependency.LoadProject(root)
			if err != nil || !slices.Equal(project.Agents, want) {
				t.Fatalf("hook hosts %v: %v", project.Agents, err)
			}
		})
	}
}

func TestVerifiedGrokOfferInExplicitStatus(t *testing.T) {
	runner, root, stderr := firstInstallCLI(t, false, "", "claude", "cursor-agent", "grok")
	if code := runner.Run(t.Context(), []string{"install", "./local package", "--project", root, "--freshness", "none", "--agent", "claude-code", "--agent", "cursor", "--lock-only", "--non-interactive"}); code != 0 {
		t.Fatalf("install exit %d: %s", code, stderr)
	}
	if !strings.Contains(stderr.String(), "acr init --agent claude-code --agent cursor --agent grok") {
		t.Errorf("lock-only install lost its verified manifest: %s", stderr)
	}
	for _, policy := range []string{"install", "none"} {
		stderr.Reset()
		if code := runner.Run(t.Context(), []string{"freshness", "run", "--project", root, "--policy", policy}); code != 0 || strings.Contains(stderr.String(), "installed_agent_not_selected") {
			t.Fatalf("freshness %s exit %d: %s", policy, code, stderr)
		}
	}
	stderr.Reset()
	if code := runner.Run(t.Context(), []string{"check", "--project", root}); code != 0 || !strings.Contains(stderr.String(), "Also installed here: grok. To choose agents, run acr init --project") {
		t.Fatalf("explicit check exit %d: %s", code, stderr)
	}
}

// The rule links the skill, so its rendered size depends on the skill folder
// each candidate selection would use. The withheld notice and the refusal of
// the same selection must still report one size.
func TestAntigravitySizeIsReportedOnce(t *testing.T) {
	runner, root, stderr := firstInstallCLI(t, true, "", "agy", "claude", "codex", "copilot", "cursor-agent", "grok")
	dir := oversizedAntigravityRules(t, root)
	size := regexp.MustCompile(`Antigravity reads 24,000 bytes; AGENTS\.md would be ([0-9,]+)\.`)
	base := []string{"install", "file:" + dir, "--project", root, "--freshness", "none", "--non-interactive"}
	if status := runner.Run(t.Context(), append(slices.Clone(base), "--dry-run")); status != 0 {
		t.Fatalf("automatic preview: %d %s", status, stderr)
	}
	withheld := size.FindStringSubmatch(stderr.String())
	stderr.Reset()
	status := runner.Run(t.Context(), append(base, "--agent", "all"))
	refused := size.FindAllStringSubmatch(stderr.String(), -1)
	if withheld == nil || status != cli.ExitConflict || len(refused) != 1 || refused[0][1] != withheld[1] {
		t.Fatalf("withheld size %q, refusal %d %q:\n%s", withheld, status, refused, stderr)
	}
	if text := stderr.String(); strings.Contains(text, "Shorten") || strings.Contains(text, "cannot load") {
		t.Fatalf("refusal repeats the size or advises editing package rules:\n%s", text)
	}
}

// The picker says why it leaves an installed agent unselected.
func TestPickerNamesOversizedAntigravity(t *testing.T) {
	runner, root, stderr := firstInstallCLI(t, true, "\n", "agy", "claude", "codex")
	dir := oversizedAntigravityRules(t, root)
	if status := runner.Run(t.Context(), []string{"install", "file:" + dir, "--project", root, "--freshness", "none"}); status != 0 {
		t.Fatalf("install: %d %s", status, stderr)
	}
	row := regexp.MustCompile(`\n  \d\) antigravity \(AGENTS\.md too large\)[^\n]*\n`)
	if text := stderr.String(); !row.MatchString(text) || strings.Contains(row.FindString(text), "[selected]") {
		t.Fatalf("picker row:\n%s", text)
	}
}

// oversizedAntigravityRules adds a rule to the local package under root that
// makes the rendered AGENTS.md exceed Antigravity's limit, and returns the package.
func oversizedAntigravityRules(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "local package")
	f, err := os.OpenFile(filepath.Join(dir, "agent-plugin.yaml"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("  rules:\n    - id: links\n      path: links.md\n      activation:\n        mode: always\n"); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	links := strings.Repeat("Read [the guide](skills/guide/SKILL.md).\n", 400)
	if err = os.WriteFile(filepath.Join(dir, "links.md"), []byte(links), 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFirstInstallChecksRenderedAntigravityRoot(t *testing.T) {
	for _, tc := range []struct {
		name               string
		explicit, relative bool
	}{
		{"all", true, false},
		{"all with relative project", true, true},
		{"automatic", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, root, stderr := firstInstallCLI(t, false, "\n", "agy", "claude", "codex", "copilot", "cursor-agent", "grok")
			dir := filepath.Join(root, "local package")
			f, err := os.OpenFile(filepath.Join(dir, "agent-plugin.yaml"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.WriteString("  rules:\n    - id: guide\n      path: guide.md\n      activation:\n        mode: always\n"); err != nil {
				t.Fatal(err)
			}
			if err = f.Close(); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, "guide.md"), []byte(strings.Repeat("a", 12000)), 0644); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("b", 12000)), 0644); err != nil {
				t.Fatal(err)
			}
			project := root
			if tc.relative {
				cwd, err := os.Getwd()
				if err != nil {
					t.Fatal(err)
				}
				project, err = filepath.Rel(cwd, root)
				if err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"install", "file:" + dir, "--project", project, "--freshness", "none", "--non-interactive"}
			if tc.explicit {
				args = append(args, "--agent", "all")
			}
			status := runner.Run(t.Context(), args)
			if tc.explicit {
				if status != cli.ExitConflict || !strings.Contains(stderr.String(), "24,000") || !strings.Contains(stderr.String(), "Remove antigravity: ") {
					t.Fatalf("explicit selection: %d %s", status, stderr)
				}
				for _, name := range []string{"agents.yaml", ".agents/registry.lock", ".agents/.gitignore"} {
					if _, err = os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
						t.Fatalf("unexpected %s: %v", name, err)
					}
				}
			} else {
				st, err := dependency.LoadProject(root)
				if err != nil {
					t.Fatal(err)
				}
				if status != 0 || !slices.Equal(st.Agents, []string{"claude-code", "codex", "copilot", "cursor", "grok"}) || strings.Count(stderr.String(), "24,000") != 1 || strings.Contains(stderr.String(), "To add antigravity") {
					t.Fatalf("automatic selection: %d %v %s", status, st.Agents, stderr)
				}
			}
		})
	}
}

// Antigravity cannot load a skill without a description, so realize refuses
// any selection with Antigravity. The installed-agent advice must not offer one.
func TestInstalledAntigravityOfferSkipsAnUndescribedSkill(t *testing.T) {
	project := newGitJourneyProject(t)
	bin := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	writeProjectText(t, bin, "agy", "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, "agy"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	project.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
	dir := t.TempDir()
	writeProjectText(t, dir, "agent-plugin.yaml", "schemaVersion: 1\nname: example/one\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/one\nartifacts:\n  skills:\n    - id: review\n      path: skills/review\n")
	writeProjectText(t, dir, "skills/review/SKILL.md", "---\nname: review\n---\nReview.\n")
	project.run(0, "install", "file:"+dir, "--non-interactive")
	notice := project.run(0, "check").stderr
	if strings.Contains(notice, "--agent antigravity") || !strings.Contains(notice, "Also installed here: antigravity (Antigravity cannot load skill from github:example/one: set description") {
		t.Fatalf("check offered a selection realize refuses:\n%s", notice)
	}
}

// Grok loads both packages' skills under one name, so realize refuses any
// selection with Grok. The installed-agent advice must not offer one.
func TestInstalledGrokOfferSkipsASkillNameCollision(t *testing.T) {
	project := newGitJourneyProject(t)
	bin := t.TempDir()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(git, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	writeProjectText(t, bin, "grok", "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, "grok"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("GROK_HOME", t.TempDir())
	project.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
	for _, name := range []string{"one", "two"} {
		dir := t.TempDir()
		writeProjectText(t, dir, "agent-plugin.yaml", "schemaVersion: 1\nname: example/"+name+"\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/"+name+"\nartifacts:\n  skills:\n    - id: review\n      path: skills/review\n")
		writeProjectText(t, dir, "skills/review/SKILL.md", "---\nname: review\ndescription: Review a change.\n---\nReview.\n")
		project.run(0, "install", "file:"+dir, "--non-interactive")
	}
	notice := project.run(0, "check").stderr
	if strings.Contains(notice, "--agent grok") || !strings.Contains(notice, `Also installed here: grok (Grok loads both acr__example__one__review and acr__example__two__review as "review"`) {
		t.Fatalf("check offered a selection realize refuses:\n%s", notice)
	}
	// A second agent that does fit must not hide why Grok is left out.
	writeProjectText(t, bin, "codex", "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(bin, "codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	notice = project.run(0, "check").stderr
	if !strings.Contains(notice, "To add codex, run:") || !strings.Contains(notice, "grok (Grok loads both") {
		t.Fatalf("check left out Grok without a reason:\n%s", notice)
	}
}
