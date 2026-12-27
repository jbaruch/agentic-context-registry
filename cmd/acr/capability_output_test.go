//go:build darwin || linux

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	for _, scenario := range []string{"owner", "host", "host-recovery", "init-recovery", "multiple", "explicit-install", "explicit-realize", "explicit-init", "occupied", "directory", "edited"} {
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
			selectAgents := func(agents string, off bool) {
				state := loadJourneyState(t, p)
				var settings strings.Builder
				fmt.Fprintf(&settings, "# Team routing decision\nschemaVersion: 7\nagents: [%s]\nfreshness: none\n", agents)
				if off {
					settings.WriteString("sharedSkills: false # Keep skills private to each agent\n")
				}
				if len(state.Project.Dependencies) > 0 {
					settings.WriteString("dependencies:\n")
				}
				for _, d := range state.Project.Dependencies {
					fmt.Fprintf(&settings, "  - {source: %s, requested: local, path: %s}\n", d.Source, d.Path)
				}
				reverify2Put(t, p.root, "agents.yaml", settings.String(), 0644)
			}
			var output strings.Builder
			run := func(label, answer string, code int, args ...string) {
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
			}
			const owner = "claude-code, cursor, antigravity"
			switch scenario {
			case "owner":
				lock("coding-policy")
				lock("software-factory")
				selectAgents(owner, false)
				run("unattended", "", 4, "install", "--non-interactive")
				run("TTY", "3\n", 4, "install")
				run("JSON", "", 4, "install", "--json")
				run("realize", "", 4, "realize")
				run("init", "", 4, "init", "--agent", "claude-code", "--agent", "cursor", "--agent", "antigravity", "--non-interactive")
				run("keep Cursor", "", 0, "init", "--agent", "claude-code", "--agent", "cursor", "--non-interactive")
				run("install with Cursor", "", 0, "install", "--non-interactive")
				run("keep Antigravity", "", 0, "init", "--agent", "antigravity", "--agent", "codex", "--agent", "claude-code", "--non-interactive")
				run("install with Antigravity", "", 0, "install", "--non-interactive")
			case "host":
				lock("coding-policy")
				selectAgents("antigravity", false)
				run("unattended", "", 4, "install", "--non-interactive")
				run("Enter", "\n", 4, "install")
				run("Cancel", "3\n", 4, "install")
				run("Claude without import", "2\n", 4, "install")
				run("Codex", "1\n", 0, "install")
				selectAgents("antigravity", false)
				reverify2Put(t, p.root, "CLAUDE.md", "@AGENTS.md\n", 0644)
				run("Claude with import", "2\n", 0, "install")
				run("init host prompt", "1\n", 0, "init", "--agent", "antigravity", "--freshness", "none")
				selectAgents("antigravity", false)
				run("realize host prompt", "1\n", 0, "realize")
			case "host-recovery":
				lock("coding-policy")
				selectAgents("antigravity", false)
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
				selectAgents("claude-code, antigravity, grok", false)
				run("two adapters", "", 4, "install", "--non-interactive")
				lock("software-factory")
				selectAgents(owner+", grok", false)
				run("multiple adapters", "", 4, "install", "--non-interactive")
			case "explicit-install", "explicit-realize", "explicit-init":
				command := strings.TrimPrefix(scenario, "explicit-")
				lock("ux-skills")
				selectAgents("antigravity", true)
				args := []string{command}
				if command == "init" {
					args = append(args, "--agent", "antigravity", "--freshness", "none")
				}
				run("preview", "", 4, append(args, "--dry-run")...)
				run("apply", "", 4, append(args, "--non-interactive")...)
				run("repeat", "", 4, append(args, "--non-interactive")...)
				run("keep", "\n", 4, args...)
				run("enable", "2\n", 0, args...)
			case "occupied", "directory":
				selectAgents("antigravity", false)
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
				selectAgents("codex, antigravity", false)
				p.run(0, "install", "--non-interactive")
				for i := 1; i <= 4; i++ {
					reverify2Put(t, p.root, fmt.Sprintf(".agents/skills/acr__jbaruch__coding-policy__skill-%02d/SKILL.md", i), "local changes\n", 0644)
				}
				run("four edited skills", "", 4, "install", "file:../ux-skills", "--non-interactive")
			}
			golden := filepath.Join("testdata", "capabilities", scenario+".golden")
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			// Keep trailing terminal prompt spaces visible in the golden.
			expected := strings.ReplaceAll(string(want), "\\x20\n", " \n")
			if strings.TrimSuffix(output.String(), "\n") != expected {
				t.Fatalf("command output differs from %s:\n%s", golden, output.String())
			}
		})
	}
}
