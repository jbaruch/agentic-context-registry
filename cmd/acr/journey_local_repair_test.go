package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// A command ends at a backtick or newline outside its shell quotes.
var printedCommand = regexp.MustCompile("(?:run `?|retry: |re-run `)(acr (?:'[^']*'|\"[^\"]*\"|[^'\"`\n])*)")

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
					args := printedArgs(t, step)
					return project.runExact(want, args...).stderr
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

// A project reached through a symlink resolves "../plugin" beside the link,
// the same way for every command and for every printed step pasted elsewhere.
func TestLinkedProjectLocalParentPath(t *testing.T) {
	for _, linkedCwd := range []bool{false, true} {
		t.Run(map[bool]string{false: "project flag", true: "working directory"}[linkedCwd], func(t *testing.T) {
			project := newJourneyProject(t, nil)
			base := t.TempDir()
			target, links, elsewhere := filepath.Join(base, "real", "project"), filepath.Join(base, "links"), filepath.Join(base, "elsewhere")
			for _, dir := range []string{target, links, elsewhere} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, filepath.Join(links, "project")); err != nil {
				t.Fatal(err)
			}
			// The package sits beside the link; a decoy sits beside the target.
			for dir, fullName := range map[string]string{filepath.Join(links, "plugin"): "local/linked", filepath.Join(base, "real", "plugin"): "local/decoy"} {
				if err := dependency.ExtractPackageArchive(newJourneySmallPackage(t, fullName, "1.0.0").archive, dir); err != nil {
					t.Fatal(err)
				}
			}
			project.root = target
			var scope []string
			cwd := filepath.Join(links, "project")
			if !linkedCwd {
				cwd, scope = links, []string{"--project", "./project"}
			}
			run := func(want int, args ...string) journeyRun {
				t.Helper()
				t.Chdir(cwd)
				return project.runExact(want, append(args, scope...)...)
			}
			run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
			run(0, "install", "file:../plugin", "--non-interactive")
			for _, args := range [][]string{{"list"}, {"check"}, {"update"}, {"realize"}, {"check"}} {
				out := run(0, args...)
				if strings.Contains(out.stdout+out.stderr, "not authorized") {
					t.Fatalf("acr %v:\n%s%s", args, out.stdout, out.stderr)
				}
			}
			for record := range localAuthorizations(t, project.stateHome) {
				if err := os.Remove(record); err != nil {
					t.Fatal(err)
				}
			}
			refusal := run(1, "check").stderr
			steps := printedCommand.FindAllStringSubmatch(refusal, -1)
			if len(steps) == 0 || !strings.Contains(steps[0][1], "file:../plugin") {
				t.Fatalf("no authorization step:\n%s", refusal)
			}
			for _, step := range steps {
				t.Chdir(elsewhere)
				args := printedArgs(t, step[1])
				project.runExact(0, args...)
			}
			listed := run(0, "list").stdout
			if !strings.Contains(listed, "github:local/linked") || strings.Contains(listed, "local/decoy") || strings.Contains(listed, "not authorized") {
				t.Fatalf("pasted steps named another directory:\n%s", listed)
			}
			run(0, "uninstall", "github:local/linked")
		})
	}
}
