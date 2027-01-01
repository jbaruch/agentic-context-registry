//go:build darwin || linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// Uninstall stops at Antigravity's limit and prints steps that end in the
// uninstall the person asked for, not a realize they never ran.
func TestUninstallAntigravityLimitRetriesUninstall(t *testing.T) {
	setup := func(t *testing.T) *journeyProject {
		p := newJourneyProject(t, nil)
		p.root = filepath.Join(p.root, "team's project")
		if err := os.Mkdir(p.root, 0o755); err != nil {
			t.Fatal(err)
		}
		parent := t.TempDir()
		capabilityPackage(t, parent, "large", 1, 1, 0)
		capabilityPackage(t, parent, "small", 1, 1, 0)
		reverify2Put(t, parent, "large/rules/rule-01.md", strings.Repeat("b", 12000)+"\n", 0644)
		reverify2Put(t, p.root, "AGENTS.md", strings.Repeat("a", 12000)+"\n", 0644)
		p.run(0, "install", filepath.Join(parent, "large"), "--agent", "codex", "--freshness", "none", "--lock-only", "--non-interactive")
		p.run(0, "install", filepath.Join(parent, "small"), "--lock-only", "--non-interactive")
		state := loadJourneyState(t, p)
		state.Project.Agents = []string{"antigravity", "codex"}
		if err := dependency.WriteState(p.root, state); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const source = "github:jbaruch/small"
	hasSmall := func(p *journeyProject) bool {
		for _, dep := range loadJourneyState(t, p).Project.Dependencies {
			if strings.Contains(dep.Source, "small") || strings.Contains(dep.Path, "small") {
				return true
			}
		}
		return false
	}
	for _, flag := range []string{"", "--dry-run"} {
		t.Run("flag "+flag, func(t *testing.T) {
			p := setup(t)
			args := []string{"uninstall", source, "--non-interactive"}
			if flag != "" {
				args = append(args, flag)
			}
			out := p.run(4, args...)
			if strings.Contains(out.stderr, "acr realize") || !strings.Contains(out.stderr, "Then retry: acr uninstall ") || !strings.Contains(out.stderr, source) {
				t.Fatalf("refusal does not name the uninstall:\n%s", out.stderr)
			}
			var steps []string
			for _, line := range strings.Split(out.stderr, "\n") {
				for _, lead := range []string{"Remove antigravity: ", "When ready to save this selection, run ", "Then retry: "} {
					if _, command, ok := strings.Cut(line, lead); ok {
						steps = append(steps, command)
					}
				}
			}
			if len(steps) < 2 {
				t.Fatalf("no steps to run:\n%s", out.stderr)
			}
			for _, step := range steps[:len(steps)-1] {
				pasteRecovery(t, t.TempDir(), step)
			}
			if flag == "" {
				pasteRecovery(t, t.TempDir(), steps[len(steps)-1])
				if hasSmall(p) {
					t.Fatal("printed steps left the package installed")
				}
				p.run(0, "check")
			} else {
				// A preview leaves the package in place; the applied steps are not part of it.
				pasteRecovery(t, t.TempDir(), steps[len(steps)-1])
				if !hasSmall(p) {
					t.Fatal("dry run removed the package")
				}
			}
		})
	}
	t.Run("json", func(t *testing.T) {
		p := setup(t)
		out := p.run(4, "uninstall", source, "--json")
		if strings.Contains(out.stdout+out.stderr, "acr realize") || !strings.Contains(out.stdout+out.stderr, "acr uninstall") {
			t.Fatalf("json refusal does not name the uninstall:\n%s%s", out.stdout, out.stderr)
		}
	})
	t.Run("lock only", func(t *testing.T) {
		p := setup(t)
		p.run(0, "uninstall", source, "--lock-only")
		if hasSmall(p) {
			t.Fatal("lock-only uninstall kept the package")
		}
	})
}
