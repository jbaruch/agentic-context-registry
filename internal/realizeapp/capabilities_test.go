package realizeapp

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"testing/fstest"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestInstallCapabilityPreflightAcceptsAntigravityRulesAndSkills(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	packages := []adapter.Package{{Source: "github:jbaruch/coding-policy"}, {Source: "github:jbaruch/software-factory"}}
	for i := range packages {
		packages[i].Root = fstest.MapFS{"r.md": &fstest.MapFile{Data: []byte("Rule.\n")}, "s/SKILL.md": &fstest.MapFile{Data: []byte("---\nname: example\ndescription: Example.\n---\n")}}
	}
	for i := 0; i < 35; i++ {
		artifacts := &packages[i%2].Manifest.Artifacts
		artifacts.Rules = append(artifacts.Rules, manifest.RuleArtifact{Path: "r.md", ID: fmt.Sprintf("rule-%d", i)})
		if i < 7 {
			artifacts.Skills = append(artifacts.Skills, manifest.SkillArtifact{Path: "s", ID: fmt.Sprintf("skill-%d", i)})
		}
	}
	project := dependency.Project{Agents: []string{"antigravity"}, Freshness: "none"}
	err = checkProjectCapabilities(t.Context(), root, &project, packages, cli.CommandInstall)
	if err != nil || !project.SharedSkills {
		t.Fatalf("proposed sharedSkills=%v, error %v", project.SharedSkills, err)
	}
}

// The installed-agent advice only needs the refusal, so it gets no
// alternative selections to render.
func TestRefusalOnlyCheckSearchesNoAlternatives(t *testing.T) {
	packages := []adapter.Package{{Source: "github:example/scripts", Root: fstest.MapFS{"run.sh": &fstest.MapFile{Data: []byte("#!/bin/sh\n"), Mode: 0o755}}}}
	packages[0].Manifest.Artifacts.Scripts = []manifest.ScriptArtifact{{ID: "run", Path: "run.sh"}}
	for _, refusalOnly := range []bool{false, true} {
		root, err := os.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		ctx := WithSelectionChoice(t.Context(), nil)
		if refusalOnly {
			ctx = WithRefusalOnly(t.Context())
		}
		project := dependency.Project{Agents: []string{"claude-code", "grok"}, Freshness: "none"}
		err = checkProjectCapabilities(ctx, root, &project, packages, cli.CommandCheck)
		var refused *adapter.UnsupportedError
		if !errors.As(err, &refused) || (len(refused.Choices) == 0) != refusalOnly {
			t.Fatalf("refusal only %v: error %v", refusalOnly, err)
		}
	}
}
