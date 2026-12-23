package realizeapp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// TestExcludedSkillFilesAreNotRealized covers every adapter's skill tree. The
// package root still holds the excluded files, as a GitHub tarball does.
func TestExcludedSkillFilesAreNotRealized(t *testing.T) {
	for _, test := range []struct {
		name   string
		agents []string
		shared bool
		tree   string
	}{
		{"claude-code", []string{"claude-code"}, false, ".claude/skills"},
		{"codex", []string{"codex"}, false, ".codex/skills"},
		{"cursor", []string{"cursor"}, false, ".cursor/skills"},
		{"grok", []string{"grok"}, false, ".grok/skills"},
		{"copilot", []string{"copilot"}, false, ".github/skills"},
		{"antigravity", []string{"codex", "antigravity"}, true, ".agents/skills"},
	} {
		t.Run(test.name, func(t *testing.T) {
			projectRoot, packageRoot, state, value := realizationFixture(t)
			for name, mode := range map[string]os.FileMode{
				"SKILL.md":                    0o644,
				"scripts/run.mjs":             0o755,
				"scripts/run.test.mjs":        0o755,
				"tests/test_run.py":           0o644,
				"__pycache__/run.cpython.pyc": 0o644,
			} {
				content := []byte("content\n")
				if name == "SKILL.md" {
					content = []byte("---\nname: guide\ndescription: Guide\n---\n")
				}
				writeFixture(t, filepath.Join(packageRoot, "skills", "guide", filepath.FromSlash(name)), content, mode)
			}
			value.SchemaVersion = manifest.SchemaVersionExclude
			value.Exclude = []string{"skills/**/tests/", "*.test.mjs", "__pycache__/"}
			value.Artifacts.Skills = []manifest.SkillArtifact{{ID: "guide", Path: "skills/guide"}}
			state.Project.Agents = test.agents
			state.Project.SharedSkills = test.shared
			state.Project.Freshness = "none"
			if err := dependency.WriteState(projectRoot, state); err != nil {
				t.Fatal(err)
			}
			application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			if stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot); exitCode != cli.ExitSuccess {
				t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			skill := filepath.Join(projectRoot, filepath.FromSlash(test.tree), "acr__example__all-agents__guide")
			for name, want := range map[string]bool{
				"SKILL.md":             true,
				"scripts/run.mjs":      true,
				"scripts/run.test.mjs": false,
				"tests":                false,
				"__pycache__":          false,
			} {
				_, err := os.Stat(filepath.Join(skill, filepath.FromSlash(name)))
				if present := err == nil; present != want {
					t.Errorf("%s/%s present = %v, want %v (%v)", test.tree, name, present, want, err)
				}
			}
			if stdout, stderr, exitCode := runCLI(t, application, "check", "--project", projectRoot); exitCode != cli.ExitSuccess {
				t.Fatalf("check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
		})
	}
}
