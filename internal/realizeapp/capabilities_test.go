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

func TestInstallCapabilityPreflightOwnerReport(t *testing.T) {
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
	var refusal *cli.Error
	const want = `antigravity cannot load 35 rules from jbaruch/coding-policy, jbaruch/software-factory.
7 skills pending for Antigravity. To allow Antigravity to share plugin skills, pass --shared-skills to init.
  - Run acr init --agent antigravity --agent codex --shared-skills --non-interactive
Nothing was written. Then retry: acr install`
	if !errors.As(err, &refusal) || refusal.Message != want || !project.SharedSkills {
		t.Fatalf("proposed sharedSkills=%v, error %v", project.SharedSkills, err)
	}
}
