package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

var printedCommand = regexp.MustCompile("(?:run |retry: |re-run `)(acr [^`\\n]*)")

func localAuthorizations(t *testing.T, stateHome string) map[string]bool {
	t.Helper()
	found := map[string]bool{}
	records, err := filepath.Glob(filepath.Join(stateHome, "local", "*", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		found[record] = true
	}
	return found
}

// TestLocalMissingFileStepsConverge follows the printed steps for a local
// package that lost a declared file, with and without this machine's grant.
func TestLocalMissingFileStepsConverge(t *testing.T) {
	for _, authorized := range []bool{false, true} {
		for _, command := range []string{"update", "uninstall"} {
			name := command + " unauthorized"
			if authorized {
				name = command + " authorized"
			}
			t.Run(name, func(t *testing.T) {
				project := newJourneyProject(t, nil)
				broken, sibling := t.TempDir(), t.TempDir()
				for source, fullName := range map[string]string{broken: "local/broken", sibling: "local/sibling"} {
					if err := dependency.ExtractPackageArchive(newJourneySmallPackage(t, fullName, "1.0.0").archive, source); err != nil {
						t.Fatal(err)
					}
				}
				project.run(0, "install", "file:"+broken, "--agent", "codex", "--freshness", "none", "--non-interactive")
				brokenGrant := localAuthorizations(t, project.stateHome)
				project.run(0, "install", "file:"+sibling, "--non-interactive")
				if !authorized {
					for record := range brokenGrant {
						if err := os.Remove(record); err != nil {
							t.Fatal(err)
						}
					}
				}
				rule := filepath.Join(broken, "rules/sibling.md")
				contents, err := os.ReadFile(rule)
				if err != nil || os.Remove(rule) != nil {
					t.Fatalf("remove declared file: %v", err)
				}
				args := []string{command}
				if command == "uninstall" {
					args = append(args, "github:local/sibling")
				}
				refusal := project.run(1, args...).stderr
				if !strings.Contains(refusal, `rules/sibling.md" does not exist`) || !strings.Contains(refusal, "Nothing was written") {
					t.Fatalf("refusal does not lead with the cause:\n%s", refusal)
				}
				if authorized && strings.Contains(refusal, "--lock-only") {
					t.Fatalf("authorized package is sent to authorize again:\n%s", refusal)
				}
				if err := os.WriteFile(rule, contents, 0o644); err != nil {
					t.Fatal(err)
				}
				steps := printedCommand.FindAllStringSubmatch(refusal, -1)
				if len(steps) == 0 || !authorized && !strings.Contains(steps[0][1], "--lock-only") {
					t.Fatalf("refusal prints no usable steps:\n%s", refusal)
				}
				for _, step := range steps {
					fields := strings.Fields(strings.ReplaceAll(step[1], "'", ""))
					project.runExact(0, fields[1:]...)
				}
			})
		}
	}
}

// A directory that never opened or loaded has no package name to print and
// nothing to authorize, so the only step is the original command.
func TestInstallUnusableLocalDirectory(t *testing.T) {
	project := newJourneyProject(t, nil)
	source := filepath.Join(t.TempDir(), "pkg")
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	before := project.snapshot()
	refuse := func(cause string) {
		t.Helper()
		refusal := project.run(1, "install", "file:"+source, "--non-interactive").stderr
		steps := printedCommand.FindAllStringSubmatch(refusal, -1)
		if !strings.Contains(refusal, cause) || !strings.Contains(refusal, "Nothing was written.") || len(steps) != 1 || strings.Contains(steps[0][1], "--lock-only") {
			t.Fatalf("want the cause %q and one step:\n%s", cause, refusal)
		}
	}
	refuse("cannot open local directory")
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	reverify2Put(t, source, "agent-plugin.yaml", "x: [\n", 0o644)
	refuse("yaml: line 2")
	project.assertUnchanged(before, "refused local installs")
}
