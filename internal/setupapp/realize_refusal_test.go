package setupapp

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
)

// Only a refusal of the selection holds back the agents it adds. A failure
// such as an unreadable file says nothing about the agent.
func TestRealizeRefusalsWithholdOnlySelectionConflicts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: 2, Agents: []string{"claude-code"}, Freshness: "none",
			Dependencies: []dependency.Declaration{{Source: "github:example/plugin", Requested: "v1.0.0"}}},
		Lock: dependency.Lockfile{SchemaVersion: 2, Dependencies: []dependency.LockedDependency{{
			Source: "github:example/plugin", Requested: "v1.0.0", Kind: dependency.ResolutionRelease, ReleaseID: 1, Tag: "v1.0.0", PackageVersion: "1.0.0",
			Commit: strings.Repeat("a", 40), ContentHash: "sha256:" + strings.Repeat("b", 64),
		}}},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		err      error
		withheld bool
	}{
		"io failure": {err: &cli.Error{ExitCode: cli.ExitOperational, Code: "realization_failed", Message: "read .claude/skills/x/SKILL.md: permission denied",
			Cause: fmt.Errorf("read: %w", fs.ErrPermission)}},
		"stale copy": {err: &cli.Error{ExitCode: cli.ExitOperational, Code: "realization_failed", Message: "Git tracks old skill copies that an agent would load twice: .cursor/skills/x."}},
		"conflict":   {err: &cli.Error{ExitCode: cli.ExitConflict, Code: "realization_conflict", Message: "two outputs claim one file."}, withheld: true},
		"grok skill": {err: &cli.Error{ExitCode: cli.ExitOperational, Code: "realization_failed", Message: "Grok loads both a and b as \"review\".", Cause: realizeapp.ErrGrokSkillCollision}, withheld: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			application := &Application{check: func(context.Context, *os.Root, *dependency.State, []byte, []string) error { return test.err }}
			conflicts := application.withRealizeRefusals(context.Background(), root, []string{"claude-code"},
				func([]string) []adapter.SelectionConflict { return nil })([]string{"claude-code", "grok"})
			if test.withheld != (len(conflicts) == 1 && len(conflicts[0].Agents) == 1 && conflicts[0].Agents[0] == "grok") || !test.withheld && len(conflicts) != 0 {
				t.Fatalf("conflicts = %+v, want withheld %t", conflicts, test.withheld)
			}
		})
	}
}
