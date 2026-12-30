//go:build !windows

// Native Windows realizes only a Codex selection and supports neither package
// skills nor shell hooks, so this matrix of full realizations cannot succeed
// there. The predicate it checks is platform-independent.

package realizeapp

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
)

// Setup offers an agent selection only when adapter.Selection and
// adapter.RuleHostConflicts report no conflict for a package that ships a
// hook, a rule and a skill. This realizes exactly that package into every
// agent set, shared skill layout and instruction host below, and fails when
// realization and the predicate disagree, so a refusal added to realization
// without the predicate cannot go unnoticed.
func TestSelectionPredicateMatchesRealization(t *testing.T) {
	agents := []string{"antigravity", "claude-code", "codex", "cursor", "grok", "copilot"}
	layouts := map[string]map[string]string{
		"no instruction files": {},
		"root AGENTS.md":       {"AGENTS.md": "Project notes.\n"},
		"codex override":       {"AGENTS.override.md": "Override notes.\n"},
		"claude shares host":   {"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "Project notes.\n"},
		"two hosts":            {"CLAUDE.md": "Claude notes.\n", "AGENTS.md": "Codex notes.\n"},
	}
	refusals, accepted := 0, 0
	for layout, files := range layouts {
		for mask := 1; mask < 1<<len(agents); mask++ {
			var selected []string
			for index, agent := range agents {
				if mask&(1<<index) != 0 {
					selected = append(selected, agent)
				}
			}
			for _, shared := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/shared=%t", layout, strings.Join(selected, "+"), shared), func(t *testing.T) {
					projectRoot, packageRoot, state, value := realizationFixture(t)
					writeFixture(t, filepath.Join(packageRoot, "skills", "guide", "SKILL.md"), []byte("---\nname: guide\ndescription: Guide\n---\n"), 0o644)
					writeFixture(t, filepath.Join(packageRoot, "hooks", "deny.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
					value.Artifacts.Skills = []manifest.SkillArtifact{{ID: "guide", Path: "skills/guide"}}
					value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "deny", Path: "hooks/deny.sh", Event: manifest.HookPreToolUse}}
					state.Project.Agents = selected
					state.Project.SharedSkills = shared
					state.Project.Freshness = "none"
					if err := dependency.WriteState(projectRoot, state); err != nil {
						t.Fatal(err)
					}
					for name, content := range files {
						writeFixture(t, filepath.Join(projectRoot, name), []byte(content), 0o644)
					}

					// Antigravity loads skills only from the shared tree, which needs the owner's approval.
					needsApproval := !shared && slices.Contains(selected, "antigravity")
					conflicts := adapter.Selection{Agents: selected, SharedSkills: shared || needsApproval, Rules: true, Skills: true}.Conflicts()
					snapshot, err := adapter.NewRootSnapshot(projectRoot)
					if err != nil {
						t.Fatal(err)
					}
					hosts, err := adapter.RuleHostConflicts(snapshot, selected, preserve.NewCompiler(), nil)
					if closeErr := snapshot.Close(); err != nil || closeErr != nil {
						t.Fatal(err, closeErr)
					}
					conflicts = append(conflicts, hosts...)

					application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
					_, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot)
					if refused := exitCode != cli.ExitSuccess; refused != (needsApproval || len(conflicts) != 0) {
						t.Fatalf("realize exit = %d, predicate conflicts = %v, stderr = %q", exitCode, conflicts, stderr)
					}
					if needsApproval && len(conflicts) == 0 && !strings.Contains(stderr, "--shared-skills") {
						t.Fatalf("realize must offer sharing, stderr = %q", stderr)
					}
					if len(conflicts) != 0 {
						refusals++
					} else {
						accepted++
					}
				})
			}
		}
	}
	if refusals == 0 || accepted == 0 {
		t.Fatalf("refused %d and accepted %d selections, want both outcomes exercised", refusals, accepted)
	}
}
