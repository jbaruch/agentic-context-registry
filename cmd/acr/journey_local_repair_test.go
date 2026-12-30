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
				follow := func(step string, want int) string {
					t.Helper()
					fields := strings.Fields(strings.ReplaceAll(step, "'", ""))
					return project.runExact(want, fields[1:]...).stderr
				}
				refusal := project.run(1, args...).stderr
				steps := printedCommand.FindAllStringSubmatch(refusal, -1)
				if !authorized {
					// Only the explicit install it prints may read the directory.
					if strings.Contains(refusal, "sibling.md") || len(steps) == 0 || !strings.Contains(steps[0][1], "--lock-only") {
						t.Fatalf("unauthorized refusal does not print only the authorization step:\n%s", refusal)
					}
					refusal = follow(steps[0][1], 1)
					steps = append(printedCommand.FindAllStringSubmatch(refusal, -1), steps[1:]...)
				}
				if !strings.Contains(refusal, `rules/sibling.md" does not exist`) || !strings.Contains(refusal, "Nothing was written") {
					t.Fatalf("refusal does not lead with the cause:\n%s", refusal)
				}
				if authorized && strings.Contains(refusal, "--lock-only") {
					t.Fatalf("authorized package is sent to authorize again:\n%s", refusal)
				}
				if err := os.WriteFile(rule, contents, 0o644); err != nil {
					t.Fatal(err)
				}
				if len(steps) == 0 {
					t.Fatalf("refusal prints no usable steps:\n%s", refusal)
				}
				for _, step := range steps {
					follow(step[1], 0)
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

// A committed local row can name any directory on this machine. Until an
// explicit install authorizes it, no other command may open anything inside it.
func TestImplicitCommandsLeaveUnauthorizedLocalUnread(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory without permission")
	}
	project := newJourneyProject(t, nil)
	private, sibling := t.TempDir(), t.TempDir()
	for source, fullName := range map[string]string{private: "local/private", sibling: "local/sibling"} {
		if err := dependency.ExtractPackageArchive(newJourneySmallPackage(t, fullName, "1.0.0").archive, source); err != nil {
			t.Fatal(err)
		}
	}
	project.run(0, "install", "file:"+private, "--agent", "codex", "--freshness", "none", "--non-interactive")
	grant := localAuthorizations(t, project.stateHome)
	project.run(0, "install", "file:"+sibling, "--non-interactive")
	for record := range grant {
		if err := os.Remove(record); err != nil {
			t.Fatal(err)
		}
	}
	// Any read inside the directory now fails; a stat of the directory does not.
	if err := os.Chmod(private, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(private, 0o755) })
	for _, args := range [][]string{
		{"list"}, {"list", "--json"}, {"outdated"}, {"outdated", "--json"}, {"check"}, {"update"},
		{"freshness", "run", "--policy", "outdated"}, {"uninstall", "github:local/sibling"}, {"uninstall", "github:local/private"},
	} {
		var stdout, stderr strings.Builder
		runWith(project.composedClient(), strings.NewReader(""), &stdout, &stderr, append(args, "--project", project.root), project.freshness...)
		output := stdout.String() + stderr.String()
		if strings.Contains(output, "permission denied") || strings.Contains(strings.ToLower(output), "fix the local package") {
			t.Fatalf("acr %v read the unauthorized directory:\n%s", args, output)
		}
		if args[0] != "uninstall" || args[1] != "github:local/private" {
			if !strings.Contains(output, "not authorized") || !strings.Contains(output, "--lock-only") {
				t.Fatalf("acr %v does not print the authorization step:\n%s", args, output)
			}
		}
	}
}
