package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adaptertest"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestLocalInstallManifestVersionAdvice(t *testing.T) {
	project := newJourneyProject(t, nil)
	writeProjectText(t, project.root, "pkg/agent-plugin.yaml", "schemaVersion: 99\n")
	result := project.run(cli.ExitOperational, "install", "./pkg", "--agent", "codex", "--non-interactive")
	if !strings.Contains(result.stderr, "version 99 is not supported\nuse schemaVersion 1, 2, 3, 4 or 5") {
		t.Fatalf("install stderr = %q", result.stderr)
	}
}

func TestLocalBuiltCLIJourney(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	binary := journeyBuiltBinary(t)
	t.Run("refuse bare name then install explicit path", func(t *testing.T) {
		project := newJourneyProject(t, nil)
		pkg := newJourneyPackage(t, "local/hint", "1.0.0")
		source := project.path("my-plugin")
		if err := os.Mkdir(source, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
			t.Fatal(err)
		}
		const bare = "my-plugin"
		beforeInstall := project.snapshot()
		storeBefore := snapshotProjectTree(t, project.stateHome)
		refused := project.runBinary(binary, 2, "install", bare, "--json")
		failure := journeyError(t, refused.stderr)
		if refused.stdout != "" || failure["code"] != "usage" ||
			!strings.Contains(failure["message"].(string), `or "./my-plugin" for a local directory`) {
			t.Fatalf("bare local name: stdout=%q stderr=%q", refused.stdout, refused.stderr)
		}
		project.assertUnchanged(beforeInstall, "bare local name refusal")
		assertTreeUnchanged(t, storeBefore, project.stateHome, "bare local name authorization store")
		project.runBinary(binary, 0, "install", "./"+bare, "--agent", "codex", "--freshness", "none", "--non-interactive")
		state := loadJourneyState(t, project)
		if len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Kind != dependency.ResolutionLocal ||
			state.Lock.Dependencies[0].Source != "github:local/hint" || state.Lock.Dependencies[0].Path != bare {
			t.Fatalf("explicit local install dispatch: %+v", state)
		}
	})
	project := newJourneyProject(t, nil)
	pkg := newJourneyPackage(t, "local/example", "1.0.0")
	source := filepath.Join(t.TempDir(), "plugin@dev")
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "README.md"), []byte("undeclared\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	originalSource := snapshotProjectTree(t, source)
	pathFromProject, err := filepath.Rel(project.root, source)
	if err != nil {
		t.Fatal(err)
	}
	project.runBinary(binary, 0, "install", "file:"+pathFromProject, "--agent", "codex", "--agent", "claude-code", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	state := loadJourneyState(t, project)
	if state.Project.SchemaVersion != 5 || state.Lock.Dependencies[0].Kind != dependency.ResolutionLocal || state.Lock.Dependencies[0].Path != filepath.ToSlash(pathFromProject) {
		t.Fatalf("state: %+v", state)
	}
	project.runBinary(binary, 0, "realize")
	project.runBinary(binary, 0, "check")
	list := project.runBinary(binary, 0, "list")
	if !strings.Contains(list.output(), "local") || !strings.Contains(list.output(), "authorized on this machine") {
		t.Fatalf("list missing local warning: %s", list.output())
	}
	if !reflect.DeepEqual(originalSource, snapshotProjectTree(t, source)) {
		t.Fatal("install/realize mutated source")
	}
	before := project.snapshot()
	project.runBinary(binary, 0, "install")
	project.assertUnchanged(before, "unchanged local refresh")
	if err := os.WriteFile(filepath.Join(source, "rules/boundaries.md"), []byte("# Edited local guidance\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"realize"}, {"realize", "--dry-run"}, {"check"}} {
		result := project.runBinary(binary, 1, args...)
		if !strings.Contains(result.output(), "local_source_changed") {
			t.Fatalf("wrong drift refusal: %s", result.output())
		}
		project.assertUnchanged(before, "locked local drift")
	}
	project.runBinary(binary, 0, "install")
	project.runBinary(binary, 0, "realize")
	project.runBinary(binary, 0, "check")
	// A fresh clone has only committed state and no transaction claim paths.
	copied := &journeyProject{t: t, root: t.TempDir(), stateHome: t.TempDir()}
	if err := os.Mkdir(filepath.Join(copied.root, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"agents.yaml", ".agents/registry.lock"} {
		data, err := os.ReadFile(filepath.Join(project.root, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(copied.root, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	copiedBefore := copied.snapshot()
	copied.runBinary(binary, 1, "realize")
	copied.assertUnchanged(copiedBefore, "unauthorized clone before recovery")
	// A second machine has identical project/source bytes but no local grant.
	project.stateHome = t.TempDir()
	t.Setenv("ACR_STATE_HOME", project.stateHome)
	before = project.snapshot()
	for _, args := range [][]string{{"realize"}, {"check"}, {"install"}, {"freshness", "run", "--policy", "install"}} {
		result := project.runBinary(binary, 1, args...)
		if !strings.Contains(result.output(), "local_source_unauthorized") || !strings.Contains(result.output(), "acr install file:"+pathFromProject) {
			t.Fatalf("implicit adoption: %s", result.output())
		}
		project.assertUnchanged(before, "unauthorized local source")
	}
	project.runBinary(binary, 0, "list")
	project.runBinary(binary, 0, "outdated")
	project.runBinary(binary, 0, "install", "file:"+pathFromProject)
	project.runBinary(binary, 0, "realize")
	// Freshness install refreshes edits only after explicit directory consent.
	if err := os.WriteFile(filepath.Join(source, "rules/boundaries.md"), []byte("# Freshness revision\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	clock := newJourneyClock()
	project.useClock(clock)
	if err := (freshness.Store{BaseDirectory: project.stateHome}).Write(project.root, clock.Now().Add(-freshness.Window), freshness.PolicyInstall, freshness.OutcomeFailed); err != nil {
		t.Fatal(err)
	}
	updated := project.run(0, "freshness", "run", "--policy", "install")
	if strings.Contains(updated.stderr, "local_dependency:") || !strings.Contains(updated.stderr, "refreshed .agents/registry.lock") {
		t.Fatalf("local refresh: %s", updated.stderr)
	}
	clock.Advance(freshness.Window)
	if result := project.run(0, "freshness", "run", "--policy", "install"); result.output() != "" {
		t.Fatalf("unchanged local source produced session output: %q", result.output())
	}
	project.runBinary(binary, 0, "check")
	// Uninstall needs neither the source nor the grant.
	if err := os.RemoveAll(source); err != nil {
		t.Fatal(err)
	}
	project.stateHome = t.TempDir()
	t.Setenv("ACR_STATE_HOME", project.stateHome)
	project.runBinary(binary, 0, "uninstall", pkg.source)
	state = loadJourneyState(t, project)
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Project.Dependencies) != 0 || len(state.Lock.Dependencies) != 0 || len(ledger.Targets) != 0 {
		t.Fatalf("uninstall left local ownership: %+v", state)
	}
	if state.Project.SchemaVersion != 2 || state.Lock.SchemaVersion != 2 {
		t.Fatalf("uninstall did not downgrade schema: %+v", state)
	}
}

func TestLocalMatchesReleaseNativeOutput(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	remote := newJourneyGitHub(t)
	pkg := newJourneyPackage(t, "local/parity", "1.0.0")
	remote.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	project := newJourneyProject(t, remote)
	source := t.TempDir()
	if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
		t.Fatal(err)
	}
	project.run(0, "init", "--agent", "codex", "--agent", "claude-code", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	project.run(0, "install", "file:"+source)
	project.run(0, "realize")
	local := loadJourneyState(t, project)
	before := project.snapshot()
	project.run(0, "install", pkg.source)
	released := loadJourneyState(t, project)
	if released.Lock.Dependencies[0].ContentHash != local.Lock.Dependencies[0].ContentHash {
		t.Fatal("release/local inventory hashes differ")
	}
	if released.Project.SchemaVersion != 2 || released.Lock.SchemaVersion != 2 || released.Project.Dependencies[0].Path != "" {
		t.Fatalf("remote replacement retained local declaration: %+v", released)
	}
	project.run(0, "realize")
	after := project.snapshot()
	for _, statePath := range []string{"agents.yaml", ".agents/registry.lock"} {
		delete(before, statePath)
		delete(after, statePath)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("local/release native output differs\nbefore=%v\nafter=%v", before, after)
	}
	if !reflect.DeepEqual(local.Lock.Realization, loadJourneyState(t, project).Lock.Realization) {
		t.Fatal("local/release ledger differs")
	}
}

func TestProjectAcrossSymlinkParent(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("Unix traversal of .. after a symlink")
	}
	binary := journeyBuiltBinary(t)
	for _, name := range []string{"init", "init from advice", "list", "install", "realize"} {
		t.Run(name, func(t *testing.T) {
			b := newJourneyProject(t, nil)
			a := t.TempDir()
			writeProjectText(t, a, "agents.yaml", "caller bytes\n")
			writeProjectText(t, a, "future/marker", "caller bytes\n")
			if err := os.Mkdir(b.path("child"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(b.path("child"), filepath.Join(a, "link")); err != nil {
				t.Fatal(err)
			}
			before := snapshotProjectTree(t, a)
			t.Chdir(a)
			const project = "link/.."
			replay := func(command string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "sh", "-ec", `acr() { "$binary" "$@"; }`+"\n"+command)
				cmd.Dir = t.TempDir()
				cmd.Env = append(cmd.Environ(), "binary="+binary)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("replay %q: %v\n%s", command, err, output)
				}
			}
			switch name {
			case "init":
				b.runExact(0, "init", "--agent", "codex", "--freshness", "none", "--project", project)
				if got := readProjectFile(t, b, "agents.yaml"); !strings.Contains(got, "codex") {
					t.Fatal(got)
				}
			case "init from advice":
				diag := b.runExact(2, "migrate", "tessl", "--agent", "codex", "--project", project+"/future").stderr
				_, command, ok := strings.Cut(diag, "with acr init ")
				if !ok {
					t.Fatal(diag)
				}
				if err := os.Mkdir(b.path("future"), 0700); err != nil {
					t.Fatal(err)
				}
				replay("acr init " + strings.Replace(strings.TrimSuffix(strings.TrimSpace(command), "."), "--agent NAME", "--agent codex --freshness none --non-interactive", 1))
				if got := readProjectText(t, b.root, "future/agents.yaml"); !strings.Contains(got, "codex") {
					t.Fatal(got)
				}
			default:
				pkg := newJourneySmallPackage(t, "local/selected", "1.0.0")
				if err := dependency.ExtractPackageArchive(pkg.archive, b.path("pkg")); err != nil {
					t.Fatal(err)
				}
				writeProjectText(t, b.root, "agents.yaml", "schemaVersion: 5\nagents: [codex]\nfreshness: none\ndependencies: [{source: github:local/selected, requested: local, path: pkg}]\n")
				switch name {
				case "list":
					missing := b.runExact(0, "list", "--project", project).stdout
					var commands []string
					for _, line := range strings.Split(missing, "\n") {
						if _, command, ok := strings.Cut(line, ", run acr "); ok && line[0] >= '1' && line[0] <= '9' {
							commands = append(commands, "acr "+command)
						}
					}
					if len(commands) != 2 || !strings.Contains(commands[0], "file:pkg") {
						t.Fatal(missing)
					}
					replay(strings.Join(commands, "\n"))
				case "install":
					b.runExact(0, "install", "file:pkg", "--project", project)
				case "realize":
					b.run(0, "install", "file:pkg", "--lock-only")
					b.runExact(0, "realize", "--project", project)
				}
				if got := loadJourneyState(t, b).Lock.Dependencies; len(got) != 1 || got[0].Source != pkg.source {
					t.Fatalf("locked packages: %+v", got)
				}
				if got := readProjectFile(t, b, "AGENTS.md"); !strings.Contains(got, "local/selected") {
					t.Fatal(got)
				}
			}
			assertTreeUnchanged(t, before, a, name)
		})
	}
}

func TestLocalInstallBesideSymlinkedProject(t *testing.T) {
	project := newJourneyProject(t, nil)
	link := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(project.root, link); err != nil {
		t.Fatal(err)
	}
	project.root = link
	pkg := newJourneySmallPackage(t, "local/sibling", "1.0.0")
	if err := dependency.ExtractPackageArchive(pkg.archive, project.path("../sibling")); err != nil {
		t.Fatal(err)
	}
	project.run(0, "install", "file:../sibling", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "install")
	if got := loadJourneyState(t, project).Lock.Dependencies[0].Path; got != "../sibling" {
		t.Fatalf("locked path = %q", got)
	}
}

func TestLocalDotInstallUsesSelectedProject(t *testing.T) {
	binary := journeyBuiltBinary(t)
	project := newJourneyProject(t, nil)
	pkg := newJourneySmallPackage(t, "local/self", "1.0.0")
	if err := dependency.ExtractPackageArchive(pkg.archive, project.root); err != nil {
		t.Fatal(err)
	}
	project.runBinary(binary, 0, "install", ".", "--agent", "codex", "--freshness", "none", "--non-interactive")
	original := loadJourneyState(t, project).Lock.Dependencies[0]
	if original.Path != "." {
		t.Fatalf("dot path became %q", original.Path)
	}
	project.runBinary(binary, 0, "realize")
	project.runBinary(binary, 0, "install", "./")
	if got := loadJourneyState(t, project).Lock.Dependencies[0]; got.ContentHash != original.ContentHash {
		t.Fatalf("native outputs changed local inventory: %+v", got)
	}
	for _, file := range pkg.files {
		if body, err := os.ReadFile(filepath.Join(project.root, file.path)); err != nil || string(body) != file.body {
			t.Fatalf("source file changed: %s %v", file.path, err)
		}
	}
}

func TestLocalUninstallRevokesAuthorizationWithoutLockRow(t *testing.T) {
	project := newJourneyProject(t, nil)
	pkg := newJourneySmallPackage(t, "local/missing-lock", "1.0.0")
	source := t.TempDir()
	if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
		t.Fatal(err)
	}
	project.run(0, "install", "file:"+source, "--agent", "codex", "--freshness", "none", "--non-interactive")
	state := loadJourneyState(t, project)
	state.Lock.Dependencies = nil
	if err := dependency.WriteState(project.root, state); err != nil {
		t.Fatal(err)
	}
	project.run(0, "uninstall", pkg.source)
	records := 0
	if err := filepath.WalkDir(filepath.Join(project.stateHome, "local"), func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".json") {
			records++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if records != 0 {
		t.Fatal("uninstall retained directory authorization after missing lock")
	}
}

func TestSymlinkedClaudeInstructionHost(t *testing.T) {
	t.Setenv("ACR_VERSION_CHECK", "off")
	pkg := minimalPluginArg(t)

	t.Run("auto-detect claude and codex", func(t *testing.T) {
		project := claudeAliasProject(t, "AGENTS.md")
		project.run(0, installArgs(pkg)...)
		assertAgents(t, project.root, "claude-code", "codex")
		realizeClaudeAlias(t, project, "codex")
	})

	t.Run("claude-code alone", func(t *testing.T) {
		project := claudeAliasProject(t, "AGENTS.md")
		project.run(0, installArgs(pkg, "claude-code")...)
		realizeClaudeAlias(t, project, "claude-code")
	})

	t.Run("codex alone leaves the symlink untouched", func(t *testing.T) {
		project := claudeAliasProject(t, "AGENTS.md")
		project.run(0, installArgs(pkg, "codex")...)
		realizeClaudeAlias(t, project, "codex")
	})

	t.Run("chain of symlinks", func(t *testing.T) {
		project := newGitJourneyProject(t)
		writeProjectText(t, project.root, "AGENTS.md", "# Agents\n")
		if err := os.Symlink("AGENTS.md", filepath.Join(project.root, "mid")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("mid", filepath.Join(project.root, "CLAUDE.md")); err != nil {
			t.Fatal(err)
		}
		project.run(0, installArgs(pkg)...)
		project.run(0, "realize")
		assertOneManagedBlock(t, project.root, "AGENTS.md", "codex")
		assertLink(t, project.root, "CLAUDE.md", "mid")
		assertLink(t, project.root, "mid", "AGENTS.md")
	})

	for _, hops := range []int{1, 2, 31, 32, 33, 39, 40, 41, 64, 300} {
		t.Run(fmt.Sprintf("native limit/%d links", hops), func(t *testing.T) {
			project := newGitJourneyProject(t)
			// Resolve the project prefix, as classification does, before
			// asking the OS how many instruction links it can read.
			project.root = canonicalJourneyTarget(t, project.root)
			writeProjectText(t, project.root, "AGENTS.md", "# Agents\n")
			next := "AGENTS.md"
			for i := hops - 1; i >= 1; i-- {
				name := fmt.Sprintf("hop-%d", i)
				if err := os.Symlink(next, filepath.Join(project.root, name)); err != nil {
					t.Fatal(err)
				}
				next = name
			}
			if err := os.Symlink(next, filepath.Join(project.root, "CLAUDE.md")); err != nil {
				t.Fatal(err)
			}
			_, nativeErr := os.ReadFile(filepath.Join(project.root, "CLAUDE.md"))
			switch {
			case nativeErr == nil:
				project.run(0, installArgs(pkg)...)
				project.run(0, "realize")
				assertOneManagedBlock(t, project.root, "AGENTS.md", "codex")
				project.run(0, "check")
			case errors.Is(nativeErr, syscall.ELOOP):
				before := snapshotProjectTree(t, project.root)
				result := project.run(1, installArgs(pkg)...)
				assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", next, "too many symlink hops")
				assertNoSetupState(t, project.root)
				assertTreeUnchanged(t, before, project.root, "native-limit install refusal")
				project.run(0, installArgs(pkg, "claude-code")...)
				before = snapshotProjectTree(t, project.root)
				result = project.run(1, "realize")
				assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", next, "too many symlink hops")
				assertTreeUnchanged(t, before, project.root, "native-limit realization refusal")
			default:
				t.Fatalf("unexpected native alias read error: %v", nativeErr)
			}
			assertLink(t, project.root, "CLAUDE.md", next)
		})
	}

	t.Run("dangling install writes no state", func(t *testing.T) {
		project := claudeAliasProject(t, "missing.md")
		result := project.run(1, installArgs(pkg)...)
		assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", "missing.md", "symlink target is missing")
		assertNoSetupState(t, project.root)
	})

	for _, spelling := range []string{"relative", "absolute", "chain", "absolute chain"} {
		for _, suffix := range []string{"/", "/.", "//", "/.."} {
			t.Run("regular file suffix/"+spelling+suffix, func(t *testing.T) {
				project := newGitJourneyProject(t)
				writeProjectText(t, project.root, "AGENTS.md", "# Agents\n")
				target := "AGENTS.md" + suffix
				if strings.Contains(spelling, "chain") {
					if err := os.Symlink("AGENTS.md", filepath.Join(project.root, "mid")); err != nil {
						t.Fatal(err)
					}
					target = "mid" + suffix
				}
				if strings.HasPrefix(spelling, "absolute") {
					// filepath.Join would erase the directory-traversal suffix.
					target = project.root + "/" + target
				}
				if err := os.Symlink(target, filepath.Join(project.root, "CLAUDE.md")); err != nil {
					t.Fatal(err)
				}
				if _, err := os.ReadFile(filepath.Join(project.root, "CLAUDE.md")); !errors.Is(err, syscall.ENOTDIR) {
					t.Fatalf("OS read error = %v, want ENOTDIR", err)
				}
				before := snapshotProjectTree(t, project.root)
				result := project.run(1, installArgs(pkg)...)
				assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", target, "symlink target is not a regular file")
				assertNoSetupState(t, project.root)
				assertTreeUnchanged(t, before, project.root, "refused auto-detected install")

				project.run(0, installArgs(pkg, "claude-code", "codex")...)
				before = snapshotProjectTree(t, project.root)
				result = project.run(1, "realize")
				assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", target, "symlink target is not a regular file")
				assertTreeUnchanged(t, before, project.root, "refused realization")
			})
		}
	}

	t.Run("dangling realize", func(t *testing.T) {
		project := claudeAliasProject(t, "missing.md")
		project.run(0, installArgs(pkg, "claude-code")...)
		before := readProjectText(t, project.root, "AGENTS.md")
		result := project.run(1, "realize")
		assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", "missing.md", "symlink target is missing")
		if got := readProjectText(t, project.root, "AGENTS.md"); got != before {
			t.Fatalf("realize wrote AGENTS.md:\n%s", got)
		}
		assertLink(t, project.root, "CLAUDE.md", "missing.md")
	})

	t.Run("relative escape", func(t *testing.T) {
		project := claudeAliasProject(t, "../secret.md")
		writeProjectText(t, filepath.Dir(project.root), "secret.md", "Outside instructions\n")
		result := project.run(1, installArgs(pkg)...)
		assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", canonicalJourneyTarget(t, filepath.Join(project.root, "..", "secret.md")), "symlink escapes the project")
		assertNoSetupState(t, project.root)

		explicit := claudeAliasProject(t, "../secret.md")
		writeProjectText(t, filepath.Dir(explicit.root), "secret.md", "Outside instructions\n")
		explicit.run(0, installArgs(pkg, "claude-code")...)
		before := readProjectText(t, explicit.root, "AGENTS.md")
		realized := explicit.run(1, "realize")
		assertSymlinkRefusalText(t, realized.stderr, "CLAUDE.md", canonicalJourneyTarget(t, filepath.Join(explicit.root, "..", "secret.md")), "symlink escapes the project")
		if got := readProjectText(t, explicit.root, "AGENTS.md"); got != before {
			t.Fatalf("realize wrote through an escaping symlink:\n%s", got)
		}
		assertLink(t, explicit.root, "CLAUDE.md", "../secret.md")
	})

	t.Run("absolute escape", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "secret.md")
		if err := os.WriteFile(outside, []byte("SECRET-BYTES"), 0o644); err != nil {
			t.Fatal(err)
		}
		project := claudeAliasProject(t, outside)
		result := project.run(1, installArgs(pkg)...)
		assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", canonicalJourneyTarget(t, outside), "symlink escapes the project")
		if strings.Contains(result.stderr, "SECRET-BYTES") {
			t.Fatalf("refusal included outside file contents: %s", result.stderr)
		}
		assertNoSetupState(t, project.root)
	})

	t.Run("absolute dotdot escape refuses install and realize", func(t *testing.T) {
		project := newGitJourneyProject(t)
		writeProjectText(t, project.root, "AGENTS.md", "# Agents\n")
		outside := t.TempDir()
		writeProjectText(t, outside, "sub/placeholder.md", "# Sub\n")
		writeProjectText(t, outside, "AGENTS.md", "Outside instructions\n")
		if err := os.Symlink(filepath.Join(outside, "sub"), filepath.Join(project.root, "sc")); err != nil {
			t.Fatal(err)
		}
		target := project.root + "/sc/../AGENTS.md"
		if err := os.Symlink(target, filepath.Join(project.root, "CLAUDE.md")); err != nil {
			t.Fatal(err)
		}
		// The kernel reads the outside file; ACR must not treat this as AGENTS.md.
		if got := readProjectText(t, project.root, "CLAUDE.md"); got != "Outside instructions\n" {
			t.Fatalf("kernel resolved CLAUDE.md to %q", got)
		}
		result := project.run(1, installArgs(pkg)...)
		assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", canonicalJourneyTarget(t, outside+"/AGENTS.md"), "symlink escapes the project")
		assertNoSetupState(t, project.root)
		project.run(0, installArgs(pkg, "claude-code")...)
		realized := project.run(1, "realize")
		assertSymlinkRefusalText(t, realized.stderr, "CLAUDE.md", canonicalJourneyTarget(t, outside+"/AGENTS.md"), "symlink escapes the project")
		assertLink(t, project.root, "CLAUDE.md", target)
		if got := readProjectText(t, project.root, "AGENTS.md"); got != "# Agents\n" {
			t.Fatalf("realize wrote in-project AGENTS.md: %q", got)
		}
		if got := readProjectText(t, outside, "AGENTS.md"); got != "Outside instructions\n" {
			t.Fatalf("realize wrote outside AGENTS.md: %q", got)
		}
	})

	t.Run("non-regular directory and chain", func(t *testing.T) {
		project := newGitJourneyProject(t)
		if err := os.Mkdir(filepath.Join(project.root, "subdir"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeProjectText(t, project.root, "AGENTS.md", "# Agents\n")
		if err := os.Symlink("subdir", filepath.Join(project.root, "CLAUDE.md")); err != nil {
			t.Fatal(err)
		}
		result := project.run(1, installArgs(pkg)...)
		assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", "subdir", "symlink target is not a regular file")
		assertNoSetupState(t, project.root)

		chain := newGitJourneyProject(t)
		if err := os.Mkdir(filepath.Join(chain.root, "subdir"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeProjectText(t, chain.root, "AGENTS.md", "# Agents\n")
		if err := os.Symlink("subdir", filepath.Join(chain.root, "mid")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("mid", filepath.Join(chain.root, "CLAUDE.md")); err != nil {
			t.Fatal(err)
		}
		chain.run(0, installArgs(pkg, "claude-code")...)
		realized := chain.run(1, "realize")
		assertSymlinkRefusalText(t, realized.stderr, "CLAUDE.md", "mid", "symlink target is not a regular file")
		assertLink(t, chain.root, "CLAUDE.md", "mid")
		assertLink(t, chain.root, "mid", "subdir")
		if strings.Contains(readProjectText(t, chain.root, "AGENTS.md"), "<!-- acr:begin") {
			t.Fatal("realize wrote a block after a non-regular symlink chain")
		}
	})

	for _, host := range []struct{ path, target, agent string }{
		{"AGENTS.md", "notes.md", "codex"},
		{"AGENTS.override.md", "notes.md", "codex"},
		{".claude/CLAUDE.md", "../notes.md", "claude-code"},
	} {
		t.Run("unsupported host/"+host.path, func(t *testing.T) {
			project := newGitJourneyProject(t)
			writeProjectText(t, project.root, "notes.md", "# Notes\n")
			link := project.path(host.path)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(host.target, link); err != nil {
				t.Fatal(err)
			}
			result := project.run(1, installArgs(pkg)...)
			assertSymlinkRefusalText(t, result.stderr, host.path, host.target, "symlinks are not supported at this instruction host")
			assertNoSetupState(t, project.root)

			project.run(0, installArgs(pkg, host.agent)...)
			before := snapshotProjectTree(t, project.root)
			result = project.run(1, "realize")
			assertSymlinkRefusalText(t, result.stderr, host.path, host.target, "symlinks are not supported at this instruction host")
			assertTreeUnchanged(t, before, project.root, "unsupported instruction host realization refusal")
		})
	}

	t.Run("nested symlink is skipped", func(t *testing.T) {
		project := newGitJourneyProject(t)
		writeProjectText(t, project.root, "AGENTS.md", "# Agents\n")
		if err := os.Mkdir(filepath.Join(project.root, "docs"), 0o755); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "secret.md")
		if err := os.WriteFile(outside, []byte("SECRET-NESTED"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(project.root, "docs", "AGENTS.md")); err != nil {
			t.Fatal(err)
		}
		project.run(0, installArgs(pkg, "codex")...)
		project.run(0, "realize")
		body := readProjectText(t, project.root, "AGENTS.md")
		if strings.Count(body, "<!-- acr:begin") != 1 || strings.Contains(body, "SECRET-NESTED") {
			t.Fatalf("nested symlink changed realization:\n%s", body)
		}
		assertLink(t, project.root, "docs/AGENTS.md", outside)
	})

	t.Run("GEMINI.md is not a claude alias", func(t *testing.T) {
		alone := newGitJourneyProject(t)
		if err := os.Symlink("AGENTS.md", filepath.Join(alone.root, "GEMINI.md")); err != nil {
			t.Fatal(err)
		}
		result := alone.run(2, installArgs(pkg)...)
		if !strings.Contains(result.stderr, "no agent adapter selected") || strings.Contains(result.stderr, "must be a regular file") {
			t.Fatalf("GEMINI.md symlink error = %s", result.stderr)
		}
		assertNoSetupState(t, alone.root)

		withAgents := newGitJourneyProject(t)
		writeProjectText(t, withAgents.root, "AGENTS.md", "# Agents\n")
		if err := os.Symlink("/tmp/gemini-outside.md", filepath.Join(withAgents.root, "GEMINI.md")); err != nil {
			t.Fatal(err)
		}
		withAgents.run(0, installArgs(pkg)...)
		assertAgents(t, withAgents.root, "codex")
		recorded := readProjectText(t, withAgents.root, dependency.ProjectFilename)
		if strings.Contains(recorded, "claude-code") {
			t.Fatalf("GEMINI.md selected claude-code:\n%s", recorded)
		}
		withAgents.run(0, "realize")
		if strings.Contains(readProjectText(t, withAgents.root, "AGENTS.md"), "SECRET") {
			t.Fatal("GEMINI.md symlink was followed")
		}
	})
}

func TestInitAdapterProjectSchema(t *testing.T) {
	t.Setenv("ACR_VERSION_CHECK", "off")
	for _, test := range []struct {
		agent        string
		schema       int
		detectFrom   string
		mergedAgents []string
	}{
		{agent: "grok", schema: 7, mergedAgents: []string{"codex", "grok"}},
		{agent: "copilot", schema: 13, mergedAgents: []string{"codex", "copilot"}},
		{agent: "antigravity", schema: 6, detectFrom: ".agents/GEMINI.md", mergedAgents: []string{"antigravity", "codex"}},
	} {
		t.Run(test.agent+"/fresh", func(t *testing.T) {
			project := newGitJourneyProject(t)
			args := []string{"init", "--freshness", "none", "--non-interactive"}
			if test.detectFrom != "" {
				writeProjectText(t, project.root, test.detectFrom, "# Workspace instructions\n")
			} else {
				args = append(args, "--agent", test.agent)
			}
			project.run(0, args...)
			state := loadJourneyState(t, project)
			if state.Project.SchemaVersion != test.schema || !reflect.DeepEqual(state.Project.Agents, []string{test.agent}) {
				t.Fatalf("fresh agents.yaml = %+v; want %s under schemaVersion %d", state.Project, test.agent, test.schema)
			}
			if got := readProjectText(t, project.root, dependency.LockFilename); got != "schemaVersion: 2\n" {
				t.Fatalf("fresh registry.lock = %q; want baseline lock", got)
			}
		})

		t.Run(test.agent+"/existing local project", func(t *testing.T) {
			project := newGitJourneyProject(t)
			project.run(0, installArgs(minimalPluginArg(t), "codex")...)
			project.run(0, "realize")
			project.run(0, "check")
			oldState := loadJourneyState(t, project)
			if oldState.Project.SchemaVersion != 5 || oldState.Lock.SchemaVersion != 5 {
				t.Fatalf("starting state = %+v; want project and lock version 5", oldState)
			}
			lock := readProjectText(t, project.root, dependency.LockFilename)
			instructions := readProjectText(t, project.root, "AGENTS.md")
			project.run(0, "init", "--agent", "codex", "--agent", test.agent, "--non-interactive")
			state := loadJourneyState(t, project)
			if state.Project.SchemaVersion != test.schema || !reflect.DeepEqual(state.Project.Agents, test.mergedAgents) {
				t.Fatalf("updated agents.yaml = %+v; want %v under schemaVersion %d", state.Project, test.mergedAgents, test.schema)
			}
			if readProjectText(t, project.root, dependency.LockFilename) != lock || readProjectText(t, project.root, "AGENTS.md") != instructions {
				t.Fatalf("adding %s changed registry.lock or existing Codex instructions", test.agent)
			}

			project.run(0, "init", "--agent", "codex", "--non-interactive")
			if state := loadJourneyState(t, project); state.Project.SchemaVersion != 5 {
				t.Fatalf("agents.yaml without %s = %+v; want local schemaVersion 5", test.agent, state.Project)
			}
			if readProjectText(t, project.root, dependency.LockFilename) != lock {
				t.Fatalf("removing %s changed registry.lock", test.agent)
			}
		})
	}

	t.Run("older version refused", func(t *testing.T) {
		project := newGitJourneyProject(t)
		const projectYAML = "schemaVersion: 6\nagents:\n    - grok\n"
		writeProjectText(t, project.root, dependency.ProjectFilename, projectYAML)
		run := project.run(1, "check")
		if !strings.Contains(run.stdout+run.stderr, "agents.yaml selects grok under schemaVersion 6\nset schemaVersion 7") {
			t.Fatalf("check output = %q %q; want the Grok schema refusal", run.stdout, run.stderr)
		}
		if got := readProjectText(t, project.root, dependency.ProjectFilename); got != projectYAML {
			t.Fatalf("refused check rewrote agents.yaml: %q", got)
		}
	})
}

func TestAntigravityLeafAliasKeepsCodexSetup(t *testing.T) {
	t.Setenv("ACR_VERSION_CHECK", "off")
	pkg := minimalPluginArg(t)
	for name, args := range map[string][]string{
		"init":    {"init", "--freshness", "none", "--non-interactive"},
		"install": installArgs(pkg),
	} {
		t.Run(name, func(t *testing.T) {
			project := newGitJourneyProject(t)
			writeProjectText(t, project.root, "AGENTS.md", "# Agents\n")
			writeProjectText(t, project.root, ".codex/config.toml", "")
			for _, dir := range []string{".agents/skills", ".agent"} {
				if err := os.MkdirAll(project.path(dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("../.agents/skills", project.path(".agent/skills")); err != nil {
				t.Fatal(err)
			}
			project.run(0, args...)
			assertAgents(t, project.root, "codex")
			if body := readProjectText(t, project.root, dependency.ProjectFilename); strings.Contains(body, "antigravity") {
				t.Fatalf("leaf alias selected antigravity:\n%s", body)
			}
		})
	}
}

func TestInstructionAliasRootCaseContainment(t *testing.T) {
	t.Setenv("ACR_VERSION_CHECK", "off")
	requireCaseInsensitiveInstructions(t)
	pkg := minimalPluginArg(t)
	for _, absolute := range []bool{false, true} {
		for _, agents := range [][]string{{"claude-code"}, {"claude-code", "codex"}} {
			t.Run(fmt.Sprintf("absolute=%t/%s", absolute, strings.Join(agents, "+")), func(t *testing.T) {
				project := newJourneyProject(t, nil)
				project.root = filepath.Join(project.root, "relative-rootcase")
				if err := os.Mkdir(project.root, 0o755); err != nil {
					t.Fatal(err)
				}
				command := exec.Command("git", "init", "--quiet")
				command.Dir = project.root
				if output, err := command.CombinedOutput(); err != nil {
					t.Fatalf("git init: %v %s", err, output)
				}
				original := "\xef\xbb\xbf# Agents\r\nwithout final newline"
				writeProjectText(t, project.root, "AGENTS.md", original)
				canonical := canonicalJourneyTarget(t, project.root)
				varied := strings.ToUpper(filepath.Base(canonical))
				if varied == filepath.Base(canonical) {
					t.Fatal("fixture needs a case-varied project basename")
				}
				alias := "../" + varied + "/AGENTS.md"
				if absolute {
					alias = filepath.Join(filepath.Dir(canonical), varied, "AGENTS.md")
				}
				if err := os.Chmod(project.path("AGENTS.md"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(alias, project.path("CLAUDE.md")); err != nil {
					t.Fatal(err)
				}
				if body, err := os.ReadFile(project.path("CLAUDE.md")); err != nil || string(body) != original {
					t.Fatalf("native root-case read = %q, %v", body, err)
				}
				linkBefore, err := os.Lstat(project.path("CLAUDE.md"))
				if err != nil {
					t.Fatal(err)
				}
				project.run(0, installArgs(pkg)...)
				assertAgents(t, project.root, "claude-code", "codex")
				args := []string{"realize"}
				for _, agent := range agents {
					args = append(args, "--agent", agent)
				}
				project.run(0, args...)
				body := readProjectText(t, project.root, "AGENTS.md")
				if strings.Count(body, "<!-- acr:begin") != 1 || !strings.HasPrefix(body, original) {
					t.Fatalf("shared target = %q", body)
				}
				state, err := dependency.LoadState(project.root)
				if err != nil {
					t.Fatal(err)
				}
				ledger, err := realize.DecodeLedger(state.Lock.Realization)
				if err != nil || len(ledger.Targets) != 1 || ledger.Targets[0].Path != "AGENTS.md" || ledger.Targets[0].Entries[0].Adapter != agents[len(agents)-1] {
					t.Fatalf("ledger = %#v, %v; want one stored-spelling destination", ledger, err)
				}
				checkArgs := append([]string{"check"}, args[1:]...)
				project.run(0, checkArgs...)
				project.run(0, args...)
				if got := readProjectText(t, project.root, "AGENTS.md"); got != body {
					t.Fatalf("repeat realization changed target: %q", got)
				}
				project.run(0, checkArgs...)
				project.run(0, "uninstall", "github:example/minimal-plugin")
				if got := readProjectText(t, project.root, "AGENTS.md"); got != original {
					t.Fatalf("uninstall restored %q, want %q", got, original)
				}
				info, err := os.Stat(project.path("AGENTS.md"))
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("target permissions changed: %v, %v", info, err)
				}
				project.run(0, "check")
				assertLink(t, project.root, "CLAUDE.md", alias)
				assertInstructionLinkMetadata(t, project.path("CLAUDE.md"), linkBefore)
				assertNoInstructionJournal(t, project.root)
			})
		}
	}

	const mismatch = "case-equivalent instruction destination spellings are unsupported"
	const reserved = "reserved project state"
	for _, fixture := range []struct{ stored, alias, extra, component, reason string }{
		{"AGENTS.md", "agents.md", "", "agents.md", mismatch},
		{"Docs/AGENTS.md", "docs/AGENTS.md", "", "docs", mismatch},
		{"notes.md", "notes.md", "agents.override.md", "AGENTS.override.md", mismatch},
		{"notes.md", "notes.md", ".Claude/CLAUDE.md", ".claude", mismatch},
		{"notes.md", "notes.md", ".claude/claude.md", "CLAUDE.md", mismatch},
		{"AGENTS.md", ".GIT/config", "", "", reserved},
		{"AGENTS.md", "AGENTS.YAML", "", "", reserved},
		{"AGENTS.md", ".AGENTS/registry.lock", "", "", reserved},
	} {
		t.Run(fixture.stored+"/"+fixture.alias+"/"+fixture.extra, func(t *testing.T) {
			project := newGitJourneyProject(t)
			writeProjectText(t, project.root, fixture.stored, "# Instructions\n")
			if fixture.extra != "" {
				writeProjectText(t, project.root, fixture.extra, "# Unselected host\n")
			}
			switch fixture.alias {
			case "AGENTS.YAML":
				writeProjectText(t, project.root, "agents.yaml", "schemaVersion: 1\nagents: [claude-code, codex]\n")
			case ".AGENTS/registry.lock":
				writeProjectText(t, project.root, ".agents/registry.lock", "schemaVersion: 1\n")
			}
			if err := os.Symlink(fixture.alias, project.path("CLAUDE.md")); err != nil {
				t.Fatal(err)
			}
			linkBefore, err := os.Lstat(project.path("CLAUDE.md"))
			if err != nil {
				t.Fatal(err)
			}
			before := snapshotProjectTree(t, project.root)
			// A project YAML fixture is already configured, so first install
			// skips detection. Its reserved alias still has to refuse realization.
			if fixture.alias != "AGENTS.YAML" {
				var reservedBefore string
				if fixture.reason == reserved {
					reservedBefore = readProjectText(t, project.root, fixture.alias)
				}
				result := project.run(1, installArgs(pkg)...)
				assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", fixture.alias, fixture.reason)
				if fixture.reason == mismatch {
					for _, want := range []string{fixture.component, "align on-disk native-host names and link-target spelling"} {
						if !strings.Contains(result.stderr, want) {
							t.Fatalf("refusal = %q, want %q", result.stderr, want)
						}
					}
					if strings.Contains(result.stderr, "escapes the project") {
						t.Fatal(result.stderr)
					}
				} else if got := readProjectText(t, project.root, fixture.alias); got != reservedBefore {
					t.Fatal("detection modified reserved bytes")
				}
				assertTreeUnchanged(t, before, project.root, "case-equivalent detection refusal")
				if fixture.alias != ".AGENTS/registry.lock" {
					assertNoSetupState(t, project.root)
				}
			}
			project.run(0, installArgs(pkg, "claude-code", "codex")...)
			before = snapshotProjectTree(t, project.root)
			var reservedBefore string
			if fixture.reason == reserved {
				reservedBefore = readProjectText(t, project.root, fixture.alias)
			}
			result := project.run(1, "realize", "--agent", "claude-code", "--agent", "codex")
			assertSymlinkRefusalText(t, result.stderr, "CLAUDE.md", fixture.alias, fixture.reason)
			assertTreeUnchanged(t, before, project.root, "case-equivalent realization refusal")
			if fixture.reason == reserved && readProjectText(t, project.root, fixture.alias) != reservedBefore {
				t.Fatal("realization modified reserved bytes")
			}
			assertLink(t, project.root, "CLAUDE.md", fixture.alias)
			assertInstructionLinkMetadata(t, project.path("CLAUDE.md"), linkBefore)
			assertNoInstructionJournal(t, project.root)
		})
	}
}

func TestRegularInstructionIncludeKeepsObservedSpelling(t *testing.T) {
	t.Setenv("ACR_VERSION_CHECK", "off")
	requireCaseInsensitiveInstructions(t)
	project := newGitJourneyProject(t)
	writeProjectText(t, project.root, "agents.md", "# Instructions\n")
	writeProjectText(t, project.root, "CLAUDE.md", "@AGENTS.md\n")
	project.run(0, installArgs(minimalPluginArg(t))...)
	assertAgents(t, project.root, "claude-code", "codex")
	args := []string{"realize", "--agent", "claude-code", "--agent", "codex"}
	project.run(0, args...)
	body := readProjectText(t, project.root, "agents.md")
	if strings.Count(body, "<!-- acr:begin") != 1 {
		t.Fatalf("shared host = %q", body)
	}
	project.run(0, "check")
	project.run(0, args...)
	if got := readProjectText(t, project.root, "agents.md"); got != body {
		t.Fatal("repeat changed host")
	}
	project.run(0, "uninstall", "github:example/minimal-plugin")
	if got := readProjectText(t, project.root, "agents.md"); got != "# Instructions\n" {
		t.Fatalf("restored host = %q", got)
	}
	if got := readProjectText(t, project.root, "CLAUDE.md"); got != "@AGENTS.md\n" {
		t.Fatalf("import changed = %q", got)
	}
	project.run(0, "check")
	assertNoInstructionJournal(t, project.root)
}

func requireCaseInsensitiveInstructions(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	writeProjectText(t, dir, "CaseProbe", "probe\n")
	info, err := os.Stat(filepath.Join(dir, "caseprobe"))
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("native probe found a case-sensitive filesystem")
	}
	if err != nil {
		t.Fatal(err)
	}
	exact, err := os.Stat(filepath.Join(dir, "CaseProbe"))
	if err != nil || !os.SameFile(exact, info) {
		t.Fatalf("case probe identity mismatch: %v", err)
	}
	t.Log("native probe confirmed a case-insensitive filesystem")
}

func assertInstructionLinkMetadata(t *testing.T, filename string, before os.FileInfo) {
	t.Helper()
	after, err := os.Lstat(filename)
	if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatalf("instruction symlink metadata changed: %v, %v", after, err)
	}
}

func assertNoInstructionJournal(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, ".agents", ".acr-transactions"))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != ".lock" {
			t.Fatalf("pending transaction remains: %s", entry.Name())
		}
	}
}

func minimalPluginArg(t *testing.T) string {
	t.Helper()
	absolute, err := filepath.Abs(filepath.Join("..", "..", "examples", "minimal"))
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(absolute, "agent-plugin.yaml"))
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("examples/minimal: %v", err)
	}
	return "file:" + absolute
}

func installArgs(pkg string, agents ...string) []string {
	args := []string{"install", pkg, "--freshness", "none", "--non-interactive", "--lock-only"}
	for _, agent := range agents {
		args = append(args, "--agent", agent)
	}
	return args
}

func newGitJourneyProject(t *testing.T) *journeyProject {
	t.Helper()
	project := newJourneyProject(t, nil)
	command := exec.Command("git", "init", "--quiet")
	command.Dir = project.root
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, output)
	}
	return project
}

func claudeAliasProject(t *testing.T, linkTarget string) *journeyProject {
	t.Helper()
	project := newGitJourneyProject(t)
	writeProjectText(t, project.root, "AGENTS.md", "# Agents\n")
	if err := os.Symlink(linkTarget, filepath.Join(project.root, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	return project
}

func realizeClaudeAlias(t *testing.T, project *journeyProject, adapterID string) {
	t.Helper()
	project.run(0, "realize")
	assertOneManagedBlock(t, project.root, "AGENTS.md", adapterID)
	assertLink(t, project.root, "CLAUDE.md", "AGENTS.md")
	if _, err := os.Lstat(filepath.Join(project.root, ".claude", "CLAUDE.md")); !os.IsNotExist(err) {
		t.Fatalf("realization created .claude/CLAUDE.md: %v", err)
	}
	project.run(0, "check")
	before := readProjectText(t, project.root, "AGENTS.md")
	project.run(0, "realize")
	if got := readProjectText(t, project.root, "AGENTS.md"); got != before {
		t.Fatalf("second realize changed AGENTS.md\nbefore:\n%s\nafter:\n%s", before, got)
	}
	assertLink(t, project.root, "CLAUDE.md", "AGENTS.md")
	project.run(0, "check")
	project.run(0, "uninstall", "github:example/minimal-plugin")
	if got := readProjectText(t, project.root, "AGENTS.md"); got != "# Agents\n" {
		t.Fatalf("uninstall left %q", got)
	}
	assertLink(t, project.root, "CLAUDE.md", "AGENTS.md")
	project.run(0, "check")
}

func assertOneManagedBlock(t *testing.T, root, name, adapterID string) {
	t.Helper()
	body := readProjectText(t, root, name)
	if strings.Count(body, "<!-- acr:begin") != 1 || !strings.Contains(body, "adapter="+adapterID) || !strings.HasPrefix(body, "# Agents\n") || !strings.Contains(body, "project-guidance") {
		t.Fatalf("%s block:\n%s", name, body)
	}
}

func assertAgents(t *testing.T, root string, agents ...string) {
	t.Helper()
	body := readProjectText(t, root, dependency.ProjectFilename)
	for _, agent := range agents {
		if !strings.Contains(body, agent) {
			t.Fatalf("agents.yaml missing %s:\n%s", agent, body)
		}
	}
}

func assertLink(t *testing.T, root, name, target string) {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Lstat(filename)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s mode = %v, want a symlink", name, info.Mode())
	}
	got, err := os.Readlink(filename)
	if err != nil {
		t.Fatal(err)
	}
	if got != target {
		t.Fatalf("%s -> %q, want %q", name, got, target)
	}
}

func assertNoSetupState(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{dependency.ProjectFilename, ".agents", dependency.LockFilename} {
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); !os.IsNotExist(err) {
			t.Fatalf("%s left behind after detection refusal: %v", name, err)
		}
	}
}

func assertSymlinkRefusalText(t *testing.T, message, path, target, reason string) {
	t.Helper()

	wants := []string{fmt.Sprintf("%q: refused symlink target ", path), target, reason}
	avoids := []string{"must be a regular file, not a symlink or special file"}
	if path == "CLAUDE.md" {
		wants = append(wants, "point project-root CLAUDE.md to a regular file inside the project")
		avoids = append(avoids, "replace the link", "symlinks are not supported")
	} else {
		wants = append(wants, "replace the link with a regular file")
		avoids = append(avoids, "point project-root CLAUDE.md")
	}
	for _, want := range wants {
		if !strings.Contains(message, want) {
			t.Fatalf("refusal %q, want %q", message, want)
		}
	}
	for _, avoid := range avoids {
		if strings.Contains(message, avoid) {
			t.Fatalf("refusal %q, contains misleading guidance %q", message, avoid)
		}
	}
}

func writeProjectText(t *testing.T, root, name, content string) {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readProjectText(t *testing.T, root, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func canonicalJourneyTarget(t *testing.T, filename string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(filename)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func TestHookFileRecovery(t *testing.T) {
	t.Run("several blocked files", func(t *testing.T) {
		for _, kind := range []string{"directory", "malformed"} {
			p := newGitJourneyProject(t)
			parent := t.TempDir()
			capabilityPackage(t, parent, "ux-hooks", 1, 1, 0)
			blocked := []string{".agent/hooks.json", ".claude/settings.json", ".codex/config.toml", ".cursor/hooks.json", ".grok/hooks/acr.json"}
			for _, name := range blocked {
				if kind == "directory" {
					if err := os.MkdirAll(p.path(name), 0755); err != nil {
						t.Fatal(err)
					}
				} else {
					reverify2Put(t, p.root, name, "{", 0644)
				}
			}
			args := []string{"install", filepath.Join(parent, "ux-hooks"), "--non-interactive", "--freshness", "none"}
			for _, agent := range []string{"antigravity", "claude-code", "codex", "cursor", "grok"} {
				args = append(args, "--agent", agent)
			}
			out := p.run(4, args...).output()
			for _, name := range blocked {
				if !strings.Contains(out, "- "+name+": ") {
					t.Fatalf("%s: one refusal must list %s: %s", kind, name, out)
				}
			}
		}
	})
	for _, tc := range []struct{ agent, path string }{
		{"antigravity", ".agent/hooks.json"}, {"antigravity", ".agents/hooks.json"},
		{"claude-code", ".claude/settings.json"}, {"codex", ".codex/config.toml"},
		{"cursor", ".cursor/hooks.json"}, {"grok", ".grok/hooks/acr.json"}, {"copilot", ".github/hooks/acr.json"},
	} {
		for _, stage := range []string{"install", "realize", "freshness"} {
			for _, kind := range []string{"directory", "symlink", "malformed"} {
				t.Run(tc.path+"/"+stage+"/"+kind, func(t *testing.T) {
					p := newGitJourneyProject(t)
					parent := t.TempDir()
					capabilityPackage(t, parent, "ux-hooks", 1, 1, 0)
					pkg := filepath.Join(parent, "ux-hooks")
					install := []string{"install", pkg, "--agent", tc.agent, "--non-interactive", "--freshness", "none"}
					if tc.agent == "antigravity" {
						install = append(install, "--agent", "codex")
					}
					path := p.path(tc.path)
					args := install
					if stage != "install" {
						if tc.path == ".agents/hooks.json" && stage == "realize" {
							install = append(install, "--lock-only")
						}
						if tc.agent == "claude-code" {
							reverify2Put(t, p.root, tc.path, `{"env":{"KEEP":"yes"}}`, 0644)
						}
						p.run(0, install...)
						if tc.path != ".agents/hooks.json" {
							if err := os.Remove(path); err != nil {
								t.Fatal(err)
							}
						}
						args = []string{"realize"}
						if tc.path == ".agents/hooks.json" {
							args = append(args, "--agent", "antigravity", "--agent", "codex")
						}
						if stage == "freshness" {
							reverify2Put(t, pkg, "rules/rule-01.md", "Edited locally\n", 0644)
							args = []string{"freshness", "run", "--policy", "install"}
						}
					}
					if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
						t.Fatal(err)
					}
					reason := kind
					switch kind {
					case "directory":
						if err := os.Mkdir(path, 0755); err != nil {
							t.Fatal(err)
						}
					case "symlink":
						if err := os.Symlink(pkg, path); err != nil {
							t.Fatal(err)
						}
					case "malformed":
						reverify2Put(t, p.root, tc.path, "{", 0644)
						reason = "JSON"
						if tc.agent == "codex" {
							reason = "TOML"
						}
					}
					out := p.run(4, args...).output()
					_, retry, found := strings.Cut(out, "Move the listed files elsewhere, then run\n")
					cmd, _, _ := strings.Cut(retry, "\n")
					if !found || cmd != cli.ProjectCommand(p.root, "acr", "install") || !strings.Contains(out, tc.path+": ") || !strings.Contains(out, reason) || strings.Count(out, "\nacr install ") != 1 || strings.Contains(out, "acr realize --") || strings.Contains(out, "--dry-run") {
						t.Fatal(out)
					}
					if err := os.Rename(path, p.path("saved")); err != nil {
						t.Fatal(err)
					}
					pasteRecovery(t, parent, cmd)
					if data, err := os.ReadFile(p.path(strings.Replace(tc.path, ".agents/hooks.json", ".agent/hooks.json", 1))); err != nil || !strings.Contains(string(data), "guard") {
						t.Fatalf("hook missing after retry: %s, %v", data, err)
					}
				})
			}
		}
	}
}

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
