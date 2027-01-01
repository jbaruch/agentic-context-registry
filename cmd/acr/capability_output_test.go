//go:build darwin || linux

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// Local package fixtures reproduce the 35 rules and seven skills in #529
// without resolving releases or depending on the machine's installed agents.
func capabilityPackage(t *testing.T, parent, name string, firstRule, rules, skills int) {
	t.Helper()
	dir := filepath.Join(parent, name)
	var m strings.Builder
	fmt.Fprintf(&m, "schemaVersion: 1\nname: jbaruch/%s\nversion: 1.0.0\nsource:\n  repository: https://github.com/jbaruch/%s\nartifacts:\n", name, name)
	if rules > 0 {
		m.WriteString("  rules:\n")
	}
	for i := 0; i < rules; i++ {
		id := fmt.Sprintf("rule-%02d", firstRule+i)
		fmt.Fprintf(&m, "    - id: %s\n      path: rules/%s.md\n      activation: {mode: always}\n", id, id)
		reverify2Put(t, dir, "rules/"+id+".md", id+"\n", 0644)
	}
	if skills > 0 {
		m.WriteString("  skills:\n")
	}
	for i := 1; i <= skills; i++ {
		id := fmt.Sprintf("skill-%02d", i)
		fmt.Fprintf(&m, "    - {id: %s, path: skills/%s}\n", id, id)
		reverify2Put(t, dir, "skills/"+id+"/SKILL.md", "---\nname: "+id+"\ndescription: Demonstrate the fixture.\n---\nComplete the exercise.\n", 0644)
	}
	if name == "ux-hooks" {
		m.WriteString("  hooks:\n    - {id: guard, path: hooks/guard.sh, event: pre-tool-use}\n")
		reverify2Put(t, dir, "hooks/guard.sh", "#!/bin/sh\nexit 0\n", 0755)
	}
	reverify2Put(t, dir, "agent-plugin.yaml", m.String(), 0644)
}

func TestCapabilityOutput(t *testing.T) {
	for _, scenario := range []string{"owner", "host", "host-recovery", "init-recovery", "multiple", "occupied", "directory", "edited"} {
		t.Run(scenario, func(t *testing.T) {
			p := newJourneyProject(t, nil)
			parent := t.TempDir()
			p.root = filepath.Join(parent, "consumer")
			if err := os.Mkdir(p.root, 0755); err != nil {
				t.Fatal(err)
			}
			capabilityPackage(t, parent, "coding-policy", 1, 18, 4)
			capabilityPackage(t, parent, "software-factory", 19, 17, 3)
			capabilityPackage(t, parent, "ux-skills", 0, 0, 1)
			capabilityPackage(t, parent, "ux-hooks", 0, 0, 0)
			lock := func(name string) {
				p.run(0, "install", "file:../"+name, "--lock-only", "--agent", "codex", "--freshness", "none", "--non-interactive")
			}
			selectAgents := func(agents string) {
				state := loadJourneyState(t, p)
				var settings strings.Builder
				fmt.Fprintf(&settings, "# Team routing decision\nschemaVersion: 13\nagents: [%s]\nfreshness: none\n", agents)
				if len(state.Project.Dependencies) > 0 {
					settings.WriteString("dependencies:\n")
				}
				for _, d := range state.Project.Dependencies {
					fmt.Fprintf(&settings, "  - {source: %s, requested: local, path: %s}\n", d.Source, d.Path)
				}
				reverify2Put(t, p.root, "agents.yaml", settings.String(), 0644)
			}
			switch scenario {
			case "host", "host-recovery", "init-recovery", "multiple":
				addStandaloneScript(t, filepath.Join(parent, "coding-policy"))
			}
			var output strings.Builder
			run := func(label, answer string, code int, args ...string) journeyRun {
				t.Helper()
				var input io.Reader = strings.NewReader("")
				if answer != "" {
					master, slave := openTerminalPair(t)
					if _, err := master.WriteString(answer); err != nil {
						t.Fatal(err)
					}
					input = slave
				}
				r := p.runStdin(input, code, args...)
				fmt.Fprintf(&output, "%s\n$ acr %s\nexit %d\nstdout\n%sstderr\n%s\n", label, strings.Join(args, " "), code, r.stdout, r.stderr)
				return r
			}
			const owner = "claude-code, cursor, antigravity"
			switch scenario {
			case "owner":
				lock("coding-policy")
				lock("software-factory")
				selectAgents(owner)
				run("compatible rule hosts", "", 0, "install", "--non-interactive")
				p.run(0, "check")
				if !loadJourneyState(t, p).Project.SharedSkills {
					t.Fatal("compatible selection did not enable shared skills")
				}
			case "host":
				lock("coding-policy")
				selectAgents("antigravity")
				run("unattended", "", 4, "install", "--non-interactive")
				run("Enter", "\n", 4, "install")
				run("Cancel", "2\n", 4, "install")
				run("Codex", "", 0, "init", "--agent", "antigravity", "--agent", "codex")
				selectAgents("antigravity")
				reverify2Put(t, p.root, "AGENTS.md", "Project instructions.\n", 0644)
				reverify2Put(t, p.root, "CLAUDE.md", "@AGENTS.md\n", 0644)
				run("Claude with import", "", 0, "init", "--agent", "antigravity", "--agent", "claude-code")
				run("realize with host", "", 0, "realize")
			case "host-recovery":
				lock("coding-policy")
				selectAgents("antigravity")
				run("execute host command", "", 0, "init", "--agent", "antigravity", "--agent", "codex", "--non-interactive")
				run("retry original install", "", 0, "install")
			case "init-recovery":
				lock("coding-policy")
				run("request Antigravity", "", 4, "init", "--agent", "antigravity", "--non-interactive")
				run("follow printed command", "", 0, "init", "--agent", "antigravity", "--agent", "codex", "--non-interactive")
				run("load locked packages", "", 0, "realize")
				run("original init", "", 4, "init", "--agent", "antigravity", "--non-interactive")
			case "multiple":
				lock("coding-policy")
				lock("ux-hooks")
				selectAgents("copilot, antigravity, grok")
				run("two adapters", "", 4, "install", "--non-interactive")
				selectAgents("codex")
				lock("software-factory")
				selectAgents(owner + ", grok")
				run("multiple adapters", "", 4, "install", "--non-interactive")
			case "occupied", "directory":
				selectAgents("antigravity")
				const skill = ".agents/skills/acr__jbaruch__ux-skills__skill-01/SKILL.md"
				if scenario == "directory" {
					if err := os.MkdirAll(p.path(skill), 0755); err != nil {
						t.Fatal(err)
					}
				} else {
					reverify2Put(t, p.root, skill, "User-owned copy\n", 0644)
				}
				before := p.snapshot()
				run("occupied shared skill", "", 4, "install", "file:../ux-skills", "--non-interactive")
				p.assertUnchanged(before, "occupied skill")
			case "edited":
				lock("coding-policy")
				selectAgents("codex, antigravity")
				p.run(0, "install", "--non-interactive")
				saved := map[string]string{}
				for i := 1; i <= 4; i++ {
					name := fmt.Sprintf(".agents/skills/acr__jbaruch__coding-policy__skill-%02d/SKILL.md", i)
					original, err := os.ReadFile(p.path(name))
					if err != nil {
						t.Fatal(err)
					}
					saved[name] = string(original)
					reverify2Put(t, p.root, name, "local changes\n", 0644)
				}
				r := run("four edited skills", "", 4, "install", "file:../ux-skills", "--non-interactive")
				for name, data := range saved {
					reverify2Put(t, p.root, name, data, 0644)
				}
				_, cmd, ok := strings.Cut(r.stderr, "Then run ")
				if !ok {
					t.Fatal(r.stderr)
				}

				pasteRecovery(t, t.TempDir(), strings.TrimSpace(cmd))
				p.run(0, "check")
			}
			golden := filepath.Join("testdata", "capabilities", scenario+".golden")
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			// Keep trailing terminal prompt spaces visible in the golden.
			expected := strings.ReplaceAll(string(want), "\\x20\n", " \n")
			actual := strings.ReplaceAll(output.String(), p.root, "<project>")
			if strings.TrimSuffix(actual, "\n") != expected {
				t.Fatalf("command output differs from %s:\n%s", golden, actual)
			}
		})
	}
}

// Grok cannot load the package's standalone script, so removing it is the
// one recovery that keeps Antigravity and Codex.
func recoveryProject(t *testing.T) *journeyProject {
	t.Helper()
	p := newJourneyProject(t, nil)
	parent := t.TempDir()
	p.root = filepath.Join(parent, "team's project")
	if err := os.Mkdir(p.root, 0755); err != nil {
		t.Fatal(err)
	}
	capabilityPackage(t, parent, "ux-hooks", 1, 1, 1)
	addStandaloneScript(t, filepath.Join(parent, "ux-hooks"))
	p.run(0, "install", "file:../ux-hooks", "--lock-only", "--agent", "codex", "--freshness", "none", "--non-interactive")
	settings := "schemaVersion: 7\nagents: [antigravity, grok, codex] # routing\nfreshness: none\ndependencies:\n  - {source: github:jbaruch/ux-hooks, requested: local, path: ../ux-hooks}\n# team notes\n"
	reverify2Put(t, p.root, "agents.yaml", "# team header\n"+settings, 0644)
	return p
}

func TestCapabilityRecoveryKeepsComments(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		p := recoveryProject(t)
		before := p.snapshot()
		cancelled := p.runTerminal("cancel\n", 2, "install")
		if !strings.Contains(cancelled.stderr, "cancelled") || strings.Contains(cancelled.stderr, "Then retry:") {
			t.Fatal(cancelled.stderr)
		}
		p.assertUnchanged(before, "cancelled recovery")
	})
	for _, answer := range []string{"1", "antigravity+codex"} {
		t.Run(answer, func(t *testing.T) {
			p := recoveryProject(t)
			p.runTerminal(answer+"\n", 0, "install")
			if got := loadJourneyState(t, p).Project.Agents; !slices.Equal(got, []string{"antigravity", "codex"}) {
				t.Fatalf("choice %q saved %v", answer, got)
			}
			data, err := os.ReadFile(p.path("agents.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			for _, note := range []string{"# team header\n", "] # routing\n", "\n# team notes\n"} {
				if !strings.Contains(string(data), note) {
					t.Errorf("lost %q in %s", note, data)
				}
			}
		})
	}
}

func TestCapabilityRecoveryCommands(t *testing.T) {
	binary := journeyBuiltBinary(t)
	for _, scenario := range []string{"keep", "install"} {
		t.Run(scenario, func(t *testing.T) {
			p := recoveryProject(t)
			invoking := t.TempDir()
			paste := t.TempDir()
			args := []string{"init", "--agent=antigravity", "--agent", "grok", "--agent", "codex", "--freshness=outdated", "--non-interactive"}
			if scenario == "install" {
				// Reach capability preflight with an already selected policy.
				settings := readProjectFile(t, p, "agents.yaml")
				reverify2Put(t, p.root, "agents.yaml", strings.Replace(settings, "freshness: none", "freshness: outdated", 1), 0644)
				capabilityPackage(t, filepath.Dir(p.root), "another", 1, 1, 0)
				args = []string{"install", "file:../another", "--freshness", "outdated", "--non-interactive"}
			}
			target, err := filepath.Rel(invoking, p.root)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(binary, append(args, "--project", target)...)
			cmd.Dir = invoking
			output, err := cmd.CombinedOutput()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 4 {
				t.Fatalf("capability refusal: %v: %s", err, output)
			}
			refusal := string(output)
			var choices, retries []string
			for line := range strings.SplitSeq(refusal, "\n") {
				if _, command, ok := strings.Cut(line, "Then retry: "); ok {
					retries = append(retries, command)
				}
				if _, command, ok := strings.Cut(line, "Remove grok: "); ok {
					choices = append(choices, command)
				}
			}
			if len(choices) != 1 {
				t.Fatalf("expected one choice in %s", refusal)
			}
			saved := pasteRecovery(t, paste, choices[0])
			project := loadJourneyState(t, p).Project
			if project.Freshness != "outdated" {
				t.Errorf("recovery saved freshness %q: %s", project.Freshness, saved)
			}
			if !slices.Equal(project.Agents, []string{"antigravity", "codex"}) {
				t.Fatalf("recovery saved %v", project.Agents)
			}
			followup := ""
			for line := range strings.SplitSeq(saved, "\n") {
				if cmd, ok := strings.CutPrefix(line, "To load the locked plugins, run "); ok {
					followup = cmd
				}
			}
			if followup == "" {
				t.Fatalf("missing realization command in %s", saved)
			}
			pasteRecovery(t, paste, followup)
			if scenario == "install" {
				if len(retries) != 1 {
					t.Fatalf("missing install command in %s", refusal)
				}
				pasteRecovery(t, paste, retries[0])
				if len(loadJourneyState(t, p).Project.Dependencies) != 2 {
					t.Fatal("install retry lost its source")
				}
			}
			data, err := os.ReadFile(p.path("agents.yaml"))
			if err != nil || !strings.Contains(string(data), "# team header\n") || !strings.Contains(string(data), "] # routing\n") || !strings.Contains(string(data), "# team notes\n") {
				t.Errorf("recovery lost project layout: %s, %v", data, err)
			}
			for _, dir := range []string{invoking, paste} {
				if _, err := os.Stat(filepath.Join(dir, "agents.yaml")); !os.IsNotExist(err) {
					t.Errorf("unexpected caller state: %v", err)
				}
			}
		})
	}
}

func TestCapabilityRecoveryPreview(t *testing.T) {
	p := recoveryProject(t)
	before := p.snapshot()
	r := p.run(4, "init", "--agent", "grok", "--agent", "antigravity", "--agent", "codex", "--track", "--dry-run", "--freshness", "outdated", "--json")
	message, ok := journeyError(t, r.stderr)["message"].(string)
	if !ok {
		t.Fatal(r.stderr)
	}
	var previews int
	for line := range strings.SplitSeq(message, "\n") {
		if !strings.HasPrefix(line, "Remove ") {
			continue
		}
		_, cmd, ok := strings.Cut(line, ": ")
		if !ok {
			t.Fatal(line)
		}
		out := pasteRecovery(t, t.TempDir(), cmd)
		var response struct {
			OK     bool
			Result struct {
				Freshness string
				Tracked   bool `json:"track_realized"`
			}
		}
		if err := json.Unmarshal([]byte(out), &response); err != nil || !response.OK || !response.Result.Tracked || response.Result.Freshness != "outdated" {
			t.Fatalf("preview settings: %s (%v)", out, err)
		}
		p.assertUnchanged(before, cmd)
		previews++
	}
	if previews != 1 {
		t.Fatalf("expected one preview in %s", message)
	}
}

func TestPreflightRenderedRuleLimit(t *testing.T) {
	parent := t.TempDir()
	capabilityPackage(t, parent, "large", 1, 1, 0)
	plugin := filepath.Join(parent, "large")
	// The unmanaged instructions and the package each fit separately.
	reverify2Put(t, plugin, "rules/rule-01.md", strings.Repeat("b", 12000)+"\n", 0644)
	for _, command := range []string{"install", "init"} {
		t.Run(command, func(t *testing.T) {
			p := newJourneyProject(t, nil)
			reverify2Put(t, p.root, "AGENTS.md", strings.Repeat("a", 12000)+"\n", 0644)
			if command == "init" {
				p.run(0, "install", plugin, "--agent", "codex", "--freshness", "none", "--lock-only", "--non-interactive")
			}
			before := p.snapshot()
			if command == "install" {
				p.run(4, "install", plugin, "--agent", "codex", "--agent", "antigravity", "--freshness", "none", "--non-interactive")
			} else {
				out := p.run(4, "init", "--agent", "cursor", "--agent", "antigravity", "--non-interactive")
				if strings.Contains(out.stderr, "Remove cursor:") || !strings.Contains(out.stderr, "Remove antigravity:") {
					t.Fatal(out.stderr)
				}
				p.run(4, "init", "--agent", "codex", "--agent", "antigravity", "--non-interactive")
			}
			p.assertUnchanged(before, "oversized proposed host")
		})
	}
}

func TestLocalReinstallPreservesProjectComment(t *testing.T) {
	p := newJourneyProject(t, nil)
	parent := t.TempDir()
	capabilityPackage(t, parent, "local", 1, 1, 0)
	first := filepath.Join(parent, "local")
	second := filepath.Join(parent, "team's relocated #2")
	p.run(0, "install", first, "--lock-only", "--agent", "codex", "--non-interactive")
	data, err := os.ReadFile(p.path("agents.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	settings := "# maintainers choose this layout\n" + string(data)
	reverify2Put(t, p.root, "agents.yaml", settings, 0644)
	if err := os.Rename(first, second); err != nil {
		t.Fatal(err)
	}
	p.run(0, "install", second, "--non-interactive")
	after, err := os.ReadFile(p.path("agents.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	prefix, suffix, ok := strings.Cut(settings, first)
	if !ok || !strings.HasPrefix(string(after), prefix) || !strings.HasSuffix(string(after), suffix) ||
		loadJourneyState(t, p).Project.Dependencies[0].Path != second {
		t.Fatalf("relocated declaration: %s", after)
	}
}

func TestGrokRuleHostRefusal(t *testing.T) {
	for _, command := range []string{"install", "update"} {
		t.Run(command, func(t *testing.T) {
			github := newJourneyGitHub(t)
			a := newJourneySmallPackage(t, "example/base", "1.0.0")
			github.SeedRelease(a.fullName, a.tag, a.commit, a.archive)
			p := newJourneyProject(t, github)
			p.run(0, "install", a.source, "--agent", "codex", "--agent", "grok", "--freshness", "none", "--non-interactive")
			reverify2Put(t, p.root, "AGENTS.override.md", "Override instructions\n", 0644)
			b := newJourneySmallPackage(t, a.fullName, "2.0.0")
			github.SeedRelease(b.fullName, b.tag, b.commit, b.archive)
			before := p.snapshot()
			out := p.run(cli.ExitConflict, command, a.source, "--json")
			if code := journeyError(t, out.stderr)["code"]; code != "unsupported_adapter_capability" || !strings.Contains(out.stderr, "Move AGENTS.override.md aside") {
				t.Fatalf("override refusal: %s", out.stderr)
			}
			p.assertUnchanged(before, "Grok host refusal")
		})
	}
}

func TestInstallChecksNestedGrokDescriptorsBeforeWriting(t *testing.T) {
	for name, descriptor := range map[string]string{
		"invalid":         "---\nname: [nested\ndescription: Nested example.\n---\n",
		"structured name": "---\nname: [review]\ndescription: Use when: reviewing\n---\n",
		"indented quote":  "---\ndescription:\n  \"Use when: reviewing\nname: review\n---\n",
		"open quote":      "---\ndescription: \"Use when: reviewing\nname: review\n---\n",
		"collision":       "---\nname: skill-01\ndescription: Nested example.\n---\n",
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			capabilityPackage(t, parent, "nested", 0, 0, 1)
			plugin := filepath.Join(parent, "nested")
			reverify2Put(t, plugin, "skills/skill-01/assets/template/SKILL.md", descriptor, 0644)
			p := newJourneyProject(t, nil)
			code := 1
			if name != "collision" {
				code = 4
			}
			out := p.run(code, "install", plugin, "--agent", "grok", "--freshness", "none", "--non-interactive")
			if !strings.Contains(out.stderr, "assets/template/SKILL.md") {
				t.Fatal(out.stderr)
			}
			for _, file := range []string{"agents.yaml", ".agents/registry.lock"} {
				if _, err := os.Stat(filepath.Join(p.root, file)); !os.IsNotExist(err) {
					t.Fatalf("unexpected %s after refused install: %v", file, err)
				}
			}
		})
	}
}

// Antigravity's size and Grok's skill name clash are separate conflicts, so
// no single removal fits; the offer drops both and keeps Cursor.
func TestKeepCursorRecoveryDropsConflictingGrok(t *testing.T) {
	p := newJourneyProject(t, nil)
	dir := t.TempDir()
	capabilityPackage(t, dir, "large", 1, 1, 2)
	plugin := filepath.Join(dir, "large")
	reverify2Put(t, plugin, "rules/rule-01.md", strings.Repeat("a", 24001)+"\n", 0644)
	reverify2Put(t, plugin, "skills/skill-02/SKILL.md", "---\nname: skill-01\ndescription: Conflicting skill.\n---\nDifferent content.\n", 0644)
	p.run(0, "install", plugin, "--agent", "cursor", "--lock-only", "--freshness", "none", "--non-interactive")
	out := p.run(4, "init", "--agent", "cursor", "--agent", "antigravity", "--agent", "grok", "--non-interactive")
	_, line, ok := strings.Cut(out.stderr, "Remove antigravity and grok: ")
	line, _, _ = strings.Cut(line, "\n")
	if !ok || !strings.Contains(line, "--agent cursor") || strings.Contains(line, "--agent grok") || strings.Contains(line, "--agent antigravity") {
		t.Fatal(out.stderr)
	}
	p.run(0, "init", "--agent", "cursor", "--non-interactive")
	p.run(0, "realize")
}

func TestInstallChecksGrokSkillNamesBeforeWriting(t *testing.T) {
	parent := t.TempDir()
	for _, name := range []string{"first", "second"} {
		capabilityPackage(t, parent, name, 0, 0, 1)
		reverify2Put(t, filepath.Join(parent, name), "skills/skill-01/SKILL.md", "---\nname: review\ndescription: Use when: reviewing\n---\n"+name+"\n", 0644)
	}
	for _, agent := range []string{"grok", "claude-code"} {
		t.Run(agent, func(t *testing.T) {
			p := newJourneyProject(t, nil)
			args := []string{"install", filepath.Join(parent, "first"), "--agent", "grok", "--freshness", "none", "--non-interactive"}
			if agent == "claude-code" {
				args = append(args, "--agent", agent)
			}
			p.run(0, args...)
			before := p.snapshot()
			out := p.run(1, "install", filepath.Join(parent, "second"), "--non-interactive")
			if !strings.Contains(out.stderr, "review") || !strings.Contains(out.stderr, "first__skill-01") || !strings.Contains(out.stderr, "second__skill-01") {
				t.Fatal(out.stderr)
			}
			p.assertUnchanged(before, "Grok skill name collision")
		})
	}
}

func TestInstallAdjustsExplicitSharingForGrok(t *testing.T) {
	parent := t.TempDir()
	capabilityPackage(t, parent, "shared", 0, 0, 1)
	// The committed layout assumes Grok's default Claude import, whatever this machine sets.
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "0")
	p := newJourneyProject(t, nil)
	reverify2Put(t, p.root, "agents.yaml", "schemaVersion: 7\nagents: [grok, claude-code]\nfreshness: none\nsharedSkills: true # layout\n", 0644)
	out := p.run(0, "install", filepath.Join(parent, "shared"), "--non-interactive")
	if loadJourneyState(t, p).Project.SharedSkills || !strings.Contains(out.stderr, "Changed sharedSkills from true to false") {
		t.Fatal(out.stderr)
	}
	p.run(0, "check")
	// An agents.yaml written elsewhere can still enable sharing.
	project := readProjectText(t, p.root, "agents.yaml")
	if !strings.Contains(project, "sharedSkills: false") {
		t.Fatal(project)
	}
	writeProjectText(t, p.root, "agents.yaml", strings.Replace(project, "sharedSkills: false", "sharedSkills: true", 1))
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	before := p.snapshot()
	freshness := p.run(4, "freshness", "run", "--policy", "install")
	if !strings.Contains(freshness.output(), "sharedSkills would load package skills twice") {
		t.Fatal(freshness.output())
	}
	p.assertUnchanged(before, "freshness must preserve the configured layout")
	scoped := p.run(2, "realize", "--dry-run", "--agent", "claude-code", "--agent", "grok")
	_, retry, ok := strings.Cut(strings.TrimSpace(scoped.stderr), "Run ")
	if !ok || retry != cli.ProjectCommand(p.root, "acr", "realize", "--dry-run") {
		t.Fatal(scoped.stderr)
	}
	if out := p.run(0, "realize", "--dry-run"); !strings.Contains(out.stderr, "Would change sharedSkills from true to false") {
		t.Fatal(out.stderr)
	}
	p.assertUnchanged(before, "scoped preview and its retry")
	preview := p.run(0, "update", "--dry-run")
	if !strings.Contains(preview.stderr, "Would change sharedSkills from true to false") {
		t.Fatal(preview.stderr)
	}
	p.assertUnchanged(before, "unchanged update preview")
	p.run(0, "update")
	if loadJourneyState(t, p).Project.SharedSkills {
		t.Fatal("update kept the shared copy")
	}
}

func TestInitExpandsAntigravityToAllSix(t *testing.T) {
	parent := t.TempDir()
	capabilityPackage(t, parent, "shared", 0, 0, 1)
	p := newJourneyProject(t, nil)
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	p.run(0, "install", filepath.Join(parent, "shared"), "--agent", "antigravity", "--freshness", "none", "--non-interactive")
	if !loadJourneyState(t, p).Project.SharedSkills {
		t.Fatal("Antigravity alone should enable sharing")
	}
	args := []string{"init", "--non-interactive"}
	for _, agent := range []string{"antigravity", "grok", "claude-code", "codex", "cursor", "copilot"} {
		args = append(args, "--agent", agent)
	}
	out := p.run(0, args...)
	if strings.Count(out.stderr, "Changed sharedSkills from true to false") != 1 || loadJourneyState(t, p).Project.SharedSkills {
		t.Fatal(out.stderr)
	}
	p.run(0, "realize")
	const skill = "/skills/acr__jbaruch__shared__skill-01/SKILL.md"
	if _, err := os.Stat(p.path(".agent" + skill)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p.path(".agents" + skill)); !os.IsNotExist(err) {
		t.Fatalf("old shared skill: %v", err)
	}
	before := p.snapshot()
	p.run(0, args...)
	p.run(0, "realize")
	p.assertUnchanged(before, "repeat six-agent setup")
}

func TestGrokScopedRecoveryCommands(t *testing.T) {
	for _, command := range []string{"install", "check", "init"} {
		t.Run(command, func(t *testing.T) {
			p := newJourneyProject(t, nil)
			dir := t.TempDir()
			const manifest = "schemaVersion: 1\nname: example/scripts\nversion: 1.0.0\nsource: {repository: https://github.com/example/scripts}\nartifacts:\n  scripts: [{id: work, path: work.sh}]\n"
			reverify2Put(t, dir, "agent-plugin.yaml", manifest, 0644)
			reverify2Put(t, dir, "work.sh", "#!/bin/sh\nexit 0\n", 0755)
			refusal := p.run(4, "install", dir, "--agent", "grok", "--agent", "antigravity", "--freshness", "none", "--non-interactive")
			if command == "install" {
				_, retry, found := strings.Cut(refusal.stderr, "acr install ")
				if !found {
					t.Fatal(refusal.stderr)
				}
				line, _, _ := strings.Cut(retry, "\n")
				pasteRecovery(t, t.TempDir(), "acr install "+line)
				if !slices.Equal(loadJourneyState(t, p).Project.Agents, []string{"antigravity", "codex"}) {
					t.Fatal(refusal.stderr)
				}
				return
			}
			p.run(0, "install", dir, "--agent", "codex", "--freshness", "none", "--non-interactive")
			out := p.run(4, command, "--agent", "grok", "--agent", "codex")
			if command == "init" {
				_, line, ok := strings.Cut(out.stderr, "Remove grok: ")
				if !ok {
					t.Fatal(out.stderr)
				}
				line, _, _ = strings.Cut(line, "\n")
				pasteRecovery(t, t.TempDir(), line)
				if !slices.Equal(loadJourneyState(t, p).Project.Agents, []string{"codex"}) {
					t.Fatal(out.stderr)
				}
			} else if strings.Contains(out.stderr, "Then retry: acr check --agent grok") {
				t.Fatal(out.stderr)
			}
		})
	}
}

func TestInitMigratedRuleLimit(t *testing.T) {
	p := newJourneyProject(t, nil)
	parent := t.TempDir()
	capabilityPackage(t, parent, "large", 1, 1, 0)
	plugin := filepath.Join(parent, "large")
	reverify2Put(t, plugin, "rules/rule-01.md", strings.Repeat("b", 12000)+"\n", 0644)
	p.run(0, "install", plugin, "--agent", "codex", "--freshness", "none", "--lock-only", "--non-interactive")
	journeyGit(t, p.root, "init")
	reverify2Put(t, p.root, "CLAUDE.md", strings.Repeat("a", 12000)+"\n", 0644)
	journeyGit(t, p.root, "add", "CLAUDE.md")
	before := p.snapshot()
	out := p.run(4, "init", "--agent", "cursor", "--agent", "antigravity", "--non-interactive")
	if strings.Contains(out.stderr, "Remove cursor:") || !strings.Contains(out.stderr, "Remove antigravity:") {
		t.Fatal(out.stderr)
	}
	p.run(4, "init", "--agent", "codex", "--agent", "antigravity", "--non-interactive")
	p.assertUnchanged(before, "oversized migrated rule host")

	// A migration that fits can keep both rule readers.
	reverify2Put(t, p.root, "CLAUDE.md", "Team instructions.\n", 0644)
	journeyGit(t, p.root, "add", "CLAUDE.md")
	p.run(0, "init", "--agent", "cursor", "--agent", "antigravity", "--non-interactive")
	journeyGit(t, p.root, "rm", "--cached", "--", "CLAUDE.md")
	if err := os.Remove(p.path("CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	p.run(0, "install", "--non-interactive")
	rendered, err := os.ReadFile(p.path("AGENTS.md"))
	if err != nil || !strings.Contains(string(rendered), "Team instructions.") {
		t.Fatalf("realized migrated source: %s, %v", rendered, err)
	}
}

func TestPreflightDuplicateHookConflict(t *testing.T) {
	p := newJourneyProject(t, nil)
	parent := t.TempDir()
	capabilityPackage(t, parent, "ux-hooks", 1, 1, 1)
	plugin := filepath.Join(parent, "ux-hooks")
	p.run(0, "install", plugin, "--agent", "codex", "--agent", "antigravity", "--freshness", "none", "--lock-only", "--non-interactive")
	reverify2Put(t, p.root, ".agent/hooks.json", `{"hooks":{},"hooks":{}}`, 0644)
	before := p.snapshot()
	for _, command := range []string{"realize", "install"} {
		out := p.run(4, command, "--json")
		if code := journeyError(t, out.stderr)["code"]; code != "realization_conflict" {
			t.Fatalf("%s returned %v", command, code)
		}
	}
	p.assertUnchanged(before, "duplicate hook keys")
}

func TestRuleRecoveryWithCodexOverride(t *testing.T) {
	p := newJourneyProject(t, nil)
	dir := t.TempDir()
	capabilityPackage(t, dir, "probe", 1, 1, 1)
	p.run(0, "install", filepath.Join(dir, "probe"), "--agent", "cursor", "--lock-only", "--freshness", "none", "--non-interactive")
	for _, file := range []string{"CLAUDE.md", "AGENTS.override.md"} {
		reverify2Put(t, p.root, file, "@AGENTS.md\n", 0644)
	}
	reverify2Put(t, p.root, "AGENTS.md", "Notes.\n", 0644)
	state := loadJourneyState(t, p)
	state.Project.SchemaVersion = dependency.CurrentSchemaVersion
	state.Project.Agents = []string{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"}
	if err := dependency.WriteState(p.root, state); err != nil {
		t.Fatal(err)
	}
	out := p.run(4, "realize", "--non-interactive")
	if _, choices, found := strings.Cut(out.stderr, "Remove antigravity: "); found {
		line, _, _ := strings.Cut(choices, "\n")
		if strings.Contains(line, "--agent codex") {
			t.Fatalf("recovery leaves Codex without rules: %s", line)
		}
		pasteRecovery(t, p.root, line)
		p.run(0, "realize")
		p.run(0, "check")
	} else if !strings.Contains(out.stderr, "Move AGENTS.override.md aside") {
		t.Fatalf("missing recovery for the active override: %s", out.stderr)
	}
}

func TestRuleOverrideWithMissingUserImport(t *testing.T) {
	p := newJourneyProject(t, nil)
	dir := t.TempDir()
	capabilityPackage(t, dir, "probe", 1, 1, 0)
	p.run(0, "install", filepath.Join(dir, "probe"), "--agent", "codex", "--lock-only", "--freshness", "none", "--non-interactive")
	reverify2Put(t, p.root, "AGENTS.override.md", "Codex notes.\n", 0644)
	reverify2Put(t, p.root, "AGENTS.md", "@CLAUDE.md\n", 0644)
	state := loadJourneyState(t, p)
	for _, agents := range [][]string{{"claude-code", "codex", "cursor"}, {"codex", "cursor"}, {"codex"}} {
		state.Project.Agents = agents
		if err := dependency.WriteState(p.root, state); err != nil {
			t.Fatal(err)
		}
		before := p.snapshot()
		for _, cmd := range []string{"realize", "check"} {
			out := p.run(cli.ExitConflict, cmd)
			for _, want := range []string{"AGENTS.md:1", "CLAUDE.md", "create the missing file", "remove the unresolved import"} {
				if !strings.Contains(out.stderr, want) {
					t.Fatalf("%s %v omitted %q: %s", cmd, agents, want, out.stderr)
				}
			}
			p.assertUnchanged(before, cmd)
		}
	}
}

func TestFirstInstallConflictCommands(t *testing.T) {
	p := newJourneyProject(t, nil)
	parent := t.TempDir()
	capabilityPackage(t, parent, "plugin", 1, 1, 1)
	addStandaloneScript(t, filepath.Join(parent, "plugin"))
	args := []string{"install", filepath.Join(parent, "plugin"), "--project", p.root, "--agent", "grok", "--agent", "antigravity", "--agent", "codex", "--freshness", "none", "--dry-run", "--non-interactive"}
	cmd := exec.Command(journeyBuiltBinary(t), args...)
	output, err := cmd.CombinedOutput()
	if err == nil || cmd.ProcessState.ExitCode() != 4 {
		t.Fatalf("%v: %s", err, output)
	}
	// Removing Antigravity or Codex still leaves Grok without the script.
	if strings.Contains(string(output), "Remove antigravity: ") || strings.Contains(string(output), "Remove codex: ") {
		t.Fatal(string(output))
	}
	for removed, remaining := range map[string]string{"grok": "antigravity, codex"} {
		_, tail, ok := strings.Cut(string(output), "Remove "+removed+": ")
		if !ok {
			t.Fatal(string(output))
		}
		line, _, _ := strings.Cut(tail, "\n")
		if preview := pasteRecovery(t, parent, line); !strings.Contains(preview, remaining) {
			t.Fatal(preview)
		}
	}
}

// Uninstall renews the tracked record, so it must select the layout check selects.
func TestUninstallRestoresSharedAntigravitySkills(t *testing.T) {
	t.Setenv("CURSOR_USER_DATA_DIR", t.TempDir())
	p := newGitJourneyProject(t)
	parent := t.TempDir()
	plugin := func(name, rule, extra string) {
		reverify2Put(t, parent, name+"/agent-plugin.yaml", "schemaVersion: 5\nname: example/"+name+"\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/"+name+"\nartifacts:\n  rules:\n    - {id: always, path: rules/always.md, activation: {mode: always}}\n"+extra, 0644)
		reverify2Put(t, parent, name+"/rules/always.md", rule, 0644)
	}
	plugin("alpha", strings.Repeat("see skills/release/SKILL.md\n", 40), "  skills:\n    - {id: release, path: skills/release}\n")
	reverify2Put(t, parent, "alpha/skills/release/SKILL.md", "---\nname: release\ndescription: Release\n---\nBody.\n", 0644)
	plugin("beta", "small\n", "")
	p.run(0, "init", "--agent", "antigravity", "--agent", "codex", "--agent", "cursor", "--track", "--freshness", "none", "--non-interactive")
	p.run(0, "install", filepath.Join(parent, "alpha"), "--non-interactive")
	p.run(0, "install", filepath.Join(parent, "beta"), "--non-interactive")
	shared, err := os.ReadFile(filepath.Join(p.root, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	// Shared links are one byte longer each, so only the native folders fit.
	reverify2Put(t, parent, "beta/rules/always.md", strings.Repeat("x", 24_000-len(shared)+20)+"\n", 0644)
	p.run(0, "install", "--non-interactive")
	if loadJourneyState(t, p).Project.SharedSkills {
		t.Fatal("padded project kept shared skills")
	}
	p.run(0, "uninstall", "github:example/beta")
	p.run(0, "verify")
	p.run(0, "check")
	if !loadJourneyState(t, p).Project.SharedSkills {
		t.Fatal("uninstall kept native folders although sharing fits")
	}
}
