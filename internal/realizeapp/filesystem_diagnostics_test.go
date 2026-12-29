package realizeapp

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestApplicationFilesystemDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name, target, blocked, alias string
		mode                         os.FileMode
		want                         []string
	}{
		{"unreadable include", "notes.md", "notes.md", "", 0,
			[]string{`AGENTS.md:2: read instruction file "notes.md"`, "permission denied", "read permission and search (execute) permission"}},
		{"non-searchable directory", "notes/style.md", "notes", "", 0o600,
			[]string{`AGENTS.md:2: include "notes/style.md": read project directory "notes"`, "permission denied", "read permission and search (execute) permission"}},
		{"non-searchable directory via alias", "alias/style.md", "notes", "alias", 0o600,
			[]string{`AGENTS.md:2: include "alias/style.md": read project directory "notes"`, "permission denied", "read permission and search (execute) permission"}},
		{"renamed project", "notes.md", "", "", 0,
			[]string{`project "."`, "retry in the owning project", "--project"}},
	} {
		for _, command := range []string{"check", "realize"} {
			t.Run(test.name+"/"+command, func(t *testing.T) {
				if test.blocked != "" && os.Geteuid() == 0 {
					t.Skip("chmod permission denial requires a nonprivileged process")
				}
				project, packageRoot, state, value := realizationFixture(t)
				state.Project.Agents = []string{"codex"}
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(project, "AGENTS.md"), []byte("# User guidance\n@"+test.target+"\n"), 0o640)
				file := test.target
				if test.alias != "" {
					file = filepath.Join(test.blocked, filepath.Base(test.target))
					if err := os.Symlink(test.blocked, filepath.Join(project, test.alias)); err != nil {
						t.Fatal(err)
					}
				}
				writeFixture(t, filepath.Join(project, file), []byte("# Included notes\n"), 0o644)
				before := snapshotClaudeUpgrade(t, project)
				loader := fixtureLoader{root: packageRoot, manifest: value}
				application := &Application{service: NewService(loader)}
				blocked := filepath.Join(project, test.blocked)
				moved := filepath.Join(t.TempDir(), "renamed")
				for _, format := range []string{"text", "json"} {
					if !t.Run(format, func(t *testing.T) {
						if test.blocked == "" {
							// Rename only after project validation, while the run is
							// preparing its adapter inputs.
							application.service = NewService(appliedChangingLoader{packageLoader: loader, change: func() {
								if err := os.Rename(project, moved); err != nil {
									t.Fatal(err)
								}
							}})
						} else if err := os.Chmod(blocked, test.mode); err != nil {
							t.Fatal(err)
						}

						message := filesystemFailure(t, application, command, project, format)
						for _, want := range test.want {
							if !strings.Contains(message, want) {
								t.Errorf("diagnostic %q lacks %q", message, want)
							}
						}
						if strings.Contains(message, project) || strings.Contains(message, moved) || strings.Contains(message, "openat") {
							t.Errorf("diagnostic exposed host path or syscall: %q", message)
						}

						actual := project
						if test.blocked == "" {
							actual = moved
						} else {
							info, err := os.Stat(blocked)
							if err != nil || info.Mode().Perm() != test.mode {
								t.Fatalf("refusal changed permissions: %v, %v", info, err)
							}
							if err := os.Chmod(blocked, before[test.blocked].Mode.Perm()); err != nil {
								t.Fatal(err)
							}
						}
						if !reflect.DeepEqual(before, snapshotClaudeUpgrade(t, actual)) {
							t.Fatal("refusal changed the complete project tree")
						}
						if actual == moved {
							if err := os.Rename(moved, project); err != nil {
								t.Fatal(err)
							}
						}
					}) {
						return
					}
				}
				application.service = NewService(loader)
				for _, retry := range []string{"realize", "check"} {
					if _, stderr, exit := runCLI(t, application, retry, "--project", project); exit != cli.ExitSuccess || stderr != "" {
						t.Fatalf("%s after restoring access: exit = %d, stderr = %q", retry, exit, stderr)
					}
				}
			})
		}
	}
}

func TestApplicationGitDiscoveryLifecycleDiagnostics(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	writeFixture(t, filepath.Join(bin, "git"), []byte(`#!/bin/bash
set -euo pipefail
case "${ACR_TEST_MOVE_BOUNDARY:-}" in
    identity*|standalone|linked-before|linked-after|info)
        if [[ "$5" == rev-parse && "${6:-}" == --show-toplevel ]]; then
            if [[ "$ACR_TEST_MOVE_BOUNDARY" == linked-before ]]; then
                mv "$ACR_TEST_MOVE_SOURCE" "$ACR_TEST_MOVED_PROJECT"
                exec "$ACR_TEST_REAL_GIT" "$@"
            fi
        else
            exec "$ACR_TEST_REAL_GIT" "$@"
        fi
        ;;
    tracked|linked-tracked)
        if [[ "$5" != --literal-pathspecs || "${6:-}" != ls-files ]]; then
            exec "$ACR_TEST_REAL_GIT" "$@"
        fi
        if [[ "$ACR_TEST_MOVE_BOUNDARY" == linked-tracked ]]; then
            mv "$ACR_TEST_MOVE_SOURCE" "$ACR_TEST_MOVED_PROJECT"
            exec "$ACR_TEST_REAL_GIT" "$@"
        fi
        ;;
    aliases)
        if [[ "$5" != --no-literal-pathspecs || "${7:-}" != ls-files ]]; then
            exec "$ACR_TEST_REAL_GIT" "$@"
        fi
        ;;
    *) exec "$ACR_TEST_REAL_GIT" "$@" ;;
esac
status=0
"$ACR_TEST_REAL_GIT" "$@" || status=$?
mv "$ACR_TEST_MOVE_SOURCE" "$ACR_TEST_MOVED_PROJECT"
if [[ -n "${ACR_TEST_REPLACEMENT:-}" ]]; then
    mv "$ACR_TEST_REPLACEMENT" "$2"
fi
exit "$status"
`), 0o755)
	t.Setenv("ACR_TEST_REAL_GIT", realGit)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	const binding = `verify selected directory during Git inspection in project "."`
	for _, fixture := range []struct{ boundary, operation, replacement string }{
		{"identity", binding, ""},
		{"identity-ordinary", binding, "ordinary"},
		{"identity-repository", binding, "Git"},
		{"standalone", binding, ""},
		{"info", "info/exclude", ""},
		{"tracked", binding, "Git"},
		{"aliases", binding, "Git"},
		{"identity-metadata", "verify Git worktree metadata (.git)", ""},
		{"linked-before", "discover Git worktree metadata", ""},
		{"linked-after", "discover Git worktree metadata", ""},
		{"linked-tracked", "verify Git worktree metadata (commondir)", ""},
	} {
		for _, command := range []string{"check", "realize"} {
			for _, format := range []string{"text", "json"} {
				t.Run(fixture.boundary+"/"+command+"/"+format, func(t *testing.T) {
					project, packageRoot, state, value := realizationFixture(t)
					state.Project.Agents = []string{"codex"}
					moveSource := project
					if strings.HasPrefix(fixture.boundary, "linked-") {
						repo := t.TempDir()
						gitFixtureCommand(t, repo, "init", "-q")
						gitFixtureCommand(t, repo, "-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid",
							"-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "seed")
						gitFixtureCommand(t, repo, "worktree", "add", "-q", "--detach", project)
						private := strings.TrimSpace(gitFixtureCommand(t, project, "rev-parse", "--absolute-git-dir"))
						moveSource = filepath.Join(private, "commondir")
					} else if fixture.boundary != "standalone" {
						gitFixtureCommand(t, project, "init", "-q")
						switch fixture.boundary {
						case "identity-metadata":
							moveSource = filepath.Join(project, ".git")
						case "info":
							moveSource = filepath.Join(project, ".git", "info")
						}
					}
					if err := dependency.WriteState(project, state); err != nil {
						t.Fatal(err)
					}
					before := snapshotClaudeUpgrade(t, project)
					moved := filepath.Join(t.TempDir(), "moved")
					replacement := ""
					if fixture.replacement != "" {
						replacement = filepath.Join(t.TempDir(), "replacement")
						writeFixture(t, filepath.Join(replacement, "unrelated.md"), []byte("replacement\n"), 0o640)
						if fixture.replacement == "Git" {
							gitFixtureCommand(t, replacement, "init", "-q")
							gitFixtureCommand(t, replacement, "add", "--", "unrelated.md")
						}
					}
					t.Setenv("ACR_TEST_REPLACEMENT", replacement)
					t.Setenv("ACR_TEST_MOVE_SOURCE", moveSource)
					t.Setenv("ACR_TEST_MOVED_PROJECT", moved)
					t.Setenv("ACR_TEST_MOVE_BOUNDARY", fixture.boundary)
					application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value})}

					remediation := "repair the worktree metadata"
					if moveSource == project {
						remediation = "select that same project at its current location with --project"
					}
					var assertAndMoveReplacement func()
					if replacement != "" {
						wantReplacement := snapshotClaudeUpgrade(t, replacement)
						assertAndMoveReplacement = func() {
							if got := snapshotClaudeUpgrade(t, project); !reflect.DeepEqual(got, wantReplacement) {
								t.Fatal("refusal changed the replacement tree")
							}
							if err := os.Rename(project, replacement); err != nil {
								t.Fatal(err)
							}
						}
					}
					message := filesystemFailure(t, application, command, project, format)
					if !strings.Contains(message, fixture.operation) || !strings.Contains(message, remediation) ||
						strings.Contains(message, moveSource) || strings.Contains(message, project) || strings.Contains(message, moved) ||
						strings.Contains(message, "lstat") || strings.Contains(message, "stat ") {
						t.Fatalf("expected a path-free Git diagnostic, got %q", message)
					}
					if moveSource != project && strings.Contains(message, "--project") {
						t.Fatalf("metadata failure incorrectly suggested a project move: %q", message)
					}
					if assertAndMoveReplacement != nil {
						assertAndMoveReplacement()
					}
					if err := os.Rename(moved, moveSource); err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(before, snapshotClaudeUpgrade(t, project)) {
						t.Fatal("refusal changed the complete project tree")
					}
					t.Setenv("ACR_TEST_MOVE_BOUNDARY", "")
					for _, retry := range []string{"realize", "check"} {
						if _, stderr, exit := runCLI(t, application, retry, "--project", project); exit != cli.ExitSuccess || stderr != "" {
							t.Fatalf("%s after restoring project: exit = %d, stderr = %q", retry, exit, stderr)
						}
					}
				})
			}
		}
	}
}

func filesystemFailure(t *testing.T, application *Application, command, project, format string) string {
	t.Helper()
	return operationalFailure(t, application, command, project, format, "realization_failed")
}

func operationalFailure(t *testing.T, application *Application, command, project, format, errorCode string) string {
	t.Helper()
	args := []string{command, "--project", project}
	if format == "json" {
		args = append(args, "--json")
	}
	stdout, stderr, exit := runCLI(t, application, args...)
	if exit != cli.ExitOperational || stdout != "" {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", exit, stdout, stderr)
	}
	if format != "json" {
		return stderr
	}
	var envelope struct {
		OK      bool   `json:"ok"`
		Command string `json:"command"`
		Error   struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil || envelope.OK || envelope.Command != command || envelope.Error.Code != errorCode {
		t.Fatalf("JSON operational failure = %q, decode error = %v", stderr, err)
	}
	return envelope.Error.Message
}

func TestApplicationPrimaryGitAccessDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod permission denial requires a nonprivileged process")
	}
	for _, fixture := range []struct {
		name, target string
		mode         os.FileMode
		outerGit     bool
	}{
		{"directory search without outer Git", ".git", 0o600, false},
		{"directory search with outer Git", ".git", 0o600, true},
		{"regular HEAD read without outer Git", ".git/HEAD", 0, false},
		{"regular HEAD read with outer Git", ".git/HEAD", 0, true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			project, packageRoot, state, value := realizationFixture(t)
			var outer string
			if fixture.outerGit {
				outer = t.TempDir()
				gitFixtureCommand(t, outer, "init", "-q")
				nested := filepath.Join(outer, "project")
				if err := os.Rename(project, nested); err != nil {
					t.Fatal(err)
				}
				project = nested
			}
			gitFixtureCommand(t, project, "init", "-q")
			state.Project.Agents = []string{"codex"}
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			before := snapshotClaudeUpgrade(t, project)
			outerInfo := filepath.Join(outer, ".git", "info")
			var outerBefore any
			if outer != "" {
				outerBefore = snapshotClaudeUpgrade(t, outerInfo)
			}
			blocked := filepath.Join(project, fixture.target)
			restore := func() {
				if err := os.Chmod(blocked, before[fixture.target].Mode.Perm()); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(restore)
			if err := os.Chmod(blocked, fixture.mode); err != nil {
				t.Fatal(err)
			}
			head := filepath.Join(project, ".git", "HEAD")
			if fixture.target == ".git" {
				if _, err := os.Lstat(head); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("fixture did not deny a metadata lookup: %v", err)
				}
			} else {
				if info, err := os.Lstat(head); err != nil || !info.Mode().IsRegular() {
					t.Fatalf("fixture did not leave a regular HEAD visible: %v", err)
				}
				if file, err := os.Open(head); err == nil {
					file.Close()
					t.Fatal("fixture did not deny reading HEAD")
				} else if !errors.Is(err, os.ErrPermission) {
					t.Fatalf("unexpected HEAD read error: %v", err)
				}
			}
			if outer != "" {
				physicalOuter, err := filepath.EvalSymlinks(outer)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.TrimSpace(gitFixtureCommand(t, project, "rev-parse", "--show-toplevel")); got != physicalOuter {
					t.Fatalf("expected Git to fall back to the outer repository, got %q", got)
				}
			}
			const permissionAction = "restore read and directory search permissions"
			if _, err := realize.TrackedPaths(t.Context(), project, []string{"agents.yaml"}); !errors.Is(err, os.ErrPermission) ||
				!strings.Contains(err.Error(), permissionAction) {
				t.Fatalf("Git inspection did not retain native access denial: %v", err)
			}
			application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value})}
			for _, command := range []string{"check", "realize"} {
				for _, format := range []string{"text", "json"} {
					message := filesystemFailure(t, application, command, project, format)
					for _, want := range []string{"(.git)", "permission denied", permissionAction} {
						if !strings.Contains(message, want) {
							t.Errorf("%s/%s: diagnostic %q lacks %q", command, format, message, want)
						}
					}
					if strings.Contains(message, project) || strings.Contains(message, ".git/HEAD") ||
						outer != "" && strings.Contains(message, outer) ||
						strings.Contains(message, "lstat") || strings.Contains(message, "openat") || strings.Contains(message, "fatal:") {
						t.Errorf("%s/%s: diagnostic exposed a path or native cause: %q", command, format, message)
					}
				}
			}
			if info, err := os.Stat(blocked); err != nil || info.Mode().Perm() != fixture.mode {
				t.Fatalf("refusal changed Git metadata permissions: %v, %v", info, err)
			}
			restore()
			if !reflect.DeepEqual(before, snapshotClaudeUpgrade(t, project)) {
				t.Fatal("metadata refusal changed the project")
			}
			if outer != "" && !reflect.DeepEqual(outerBefore, snapshotClaudeUpgrade(t, outerInfo)) {
				t.Fatal("metadata refusal changed the outer repository's exclusion state")
			}
			for _, retry := range []string{"realize", "check"} {
				if _, stderr, exit := runCLI(t, application, retry, "--project", project); exit != cli.ExitSuccess || stderr != "" {
					t.Fatalf("%s after restoring metadata: exit = %d, stderr = %q", retry, exit, stderr)
				}
			}
		})
	}
}

func TestProjectRenamedAfterInstructionSnapshotOpens(t *testing.T) {
	parent := t.TempDir()
	project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
	writeFixture(t, filepath.Join(project, "AGENTS.md"), []byte("# Native\n@notes.md\n"), 0o644)
	writeFixture(t, filepath.Join(project, "notes.md"), []byte("# Notes\n"), 0o640)
	before := snapshotClaudeUpgrade(t, project)
	snapshot, err := adapter.NewRootSnapshot(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := snapshot.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := os.Rename(project, moved); err != nil {
		t.Fatal(err)
	}
	graph, err := preserve.DiscoverSelectedIncludeGraph(snapshot, []string{"AGENTS.md"})
	if graph != nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scan returned graph %v, error %v, want missing project", graph, err)
	}
	for _, command := range []cli.Command{cli.CommandCheck, cli.CommandRealize} {
		var result *cli.Error
		if !errors.As(realizationError(t.Context(), err, cli.Invocation{Command: command, ProjectDirectory: "."}), &result) || result.ExitCode != cli.ExitOperational || result.Code != "realization_failed" {
			t.Fatalf("%s: want operational realization_failed, got %v", command, result)
		}
		if !strings.Contains(result.Message, `in project "."`) || !strings.Contains(result.Message, "restore the missing path or verify --project") ||
			strings.Contains(result.Message, parent) || strings.Contains(result.Message, "invalid import") {
			t.Errorf("%s: expected redacted project repair guidance, got %q", command, result.Message)
		}
	}
	if !reflect.DeepEqual(before, snapshotClaudeUpgrade(t, moved)) {
		t.Fatal("rename refusal changed the complete project tree")
	}
}

func TestApplicationGitMetadataDiagnostics(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("LC_ALL", "C")
	for _, fixture := range []struct {
		kind, corrupt string
		want          []string
	}{
		{"unreadable .git", "", []string{".git", "permission denied", "restore read and directory search permissions"}},
		{"invalid commondir", "\n", []string{".git", "metadata is invalid", "commondir", "repair the worktree metadata"}},
		{"zero-byte commondir", "", []string{"linked worktree's commondir", "readable, nonempty", "points to the correct common Git directory", "repair or restore the metadata before retrying"}},
	} {
		for _, command := range []string{"check", "realize"} {
			for _, format := range []string{"text", "json"} {
				t.Run(fixture.kind+"/"+command+"/"+format, func(t *testing.T) {
					unreadable := fixture.kind == "unreadable .git"
					if unreadable && os.Geteuid() == 0 {
						t.Skip("chmod permission denial requires a nonprivileged process")
					}
					project, packageRoot, state, value := realizationFixture(t)
					state.Project.Agents = []string{"codex"}
					repo := t.TempDir()
					gitFixtureCommand(t, repo, "init", "-q")
					gitFixtureCommand(t, repo, "-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid",
						"-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "seed")
					gitFixtureCommand(t, repo, "worktree", "add", "-q", "--detach", project)
					private := strings.TrimSpace(gitFixtureCommand(t, project, "rev-parse", "--absolute-git-dir"))
					if err := dependency.WriteState(project, state); err != nil {
						t.Fatal(err)
					}
					application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value})}
					before := snapshotClaudeUpgrade(t, project)
					commonInfo := filepath.Join(repo, ".git", "info")
					beforeCommon := snapshotClaudeUpgrade(t, commonInfo)
					marker := filepath.Join(project, ".git")
					commondir := filepath.Join(private, "commondir")
					original, err := os.ReadFile(commondir)
					if err != nil {
						t.Fatal(err)
					}
					if unreadable {
						if err := os.Chmod(marker, 0); err != nil {
							t.Fatal(err)
						}
					} else if err := os.WriteFile(commondir, []byte(fixture.corrupt), 0o600); err != nil {
						t.Fatal(err)
					}
					message := filesystemFailure(t, application, command, project, format)
					for _, fragment := range fixture.want {
						if !strings.Contains(message, fragment) {
							t.Errorf("Git diagnostic %q lacks %q", message, fragment)
						}
					}
					for _, hidden := range []string{project, repo, private, os.TempDir(), "fatal:", "openat", "failed to read", "failed to open", "error opening"} {
						if strings.Contains(message, hidden) {
							t.Errorf("Git diagnostic exposed %q: %s", hidden, message)
						}
					}
					if unreadable {
						info, err := os.Stat(marker)
						if err != nil || info.Mode().Perm() != 0 {
							t.Fatalf("refusal changed gitfile permissions: %v, %v", info, err)
						}
						if err := os.Chmod(marker, before[".git"].Mode.Perm()); err != nil {
							t.Fatal(err)
						}
					} else {
						if got, err := os.ReadFile(commondir); err != nil || string(got) != fixture.corrupt {
							t.Fatalf("refusal changed commondir: %q, %v", got, err)
						}
						if err := os.WriteFile(commondir, original, 0o600); err != nil {
							t.Fatal(err)
						}
					}
					if !reflect.DeepEqual(before, snapshotClaudeUpgrade(t, project)) {
						t.Fatal("metadata refusal changed the project")
					}
					if !reflect.DeepEqual(beforeCommon, snapshotClaudeUpgrade(t, commonInfo)) {
						t.Fatal("metadata refusal changed the repository's common exclusion state")
					}
					for _, retry := range []string{"realize", "check"} {
						if _, stderr, exit := runCLI(t, application, retry, "--project", project); exit != cli.ExitSuccess || stderr != "" {
							t.Fatalf("%s after restoring metadata: exit = %d, stderr = %q", retry, exit, stderr)
						}
					}
				})
			}
		}
	}
}
