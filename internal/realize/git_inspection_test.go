package realize

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestGitDiscoveryRefusesDamagedMetadata(t *testing.T) {
	parent := t.TempDir()
	initGit(t, parent)
	t.Setenv("GIT_CEILING_DIRECTORIES", parent)
	for _, damage := range []string{"empty .git", "empty HEAD", "missing objects"} {
		t.Run(damage, func(t *testing.T) {
			project := filepath.Join(parent, damage)
			initGit(t, project)
			head := filepath.Join(project, ".git", "HEAD")
			var err error
			switch damage {
			case "empty .git":
				if err = os.RemoveAll(filepath.Dir(head)); err == nil {
					err = os.Mkdir(filepath.Dir(head), 0o755)
				}
			case "empty HEAD":
				err = os.Truncate(head, 0)
			case "missing objects":
				err = os.RemoveAll(filepath.Join(project, ".git", "objects"))
			}
			if err != nil {
				t.Fatal(err)
			}
			_, err = inspectGitFixture(t, t.Context(), project, nil)
			if err == nil || !strings.Contains(err.Error(), "repair the worktree metadata") {
				t.Fatalf("discovery with %s: %v", damage, err)
			}
		})
	}
}

func TestGitInspectionRejectsCheckIgnoreStderrOnSuccess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Git shim requires a Unix shell")
	}
	root := t.TempDir()
	shim := filepath.Join(root, "git")
	if err := os.WriteFile(shim, []byte("#!/bin/bash\nset -euo pipefail\nprintf 'ignored\\n'\nprintf 'ignore warning\\n' >&2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	args := []string{"check-ignore", "--", "ignored"}
	command, ctx, cancel := newInspectionGitCommand(t.Context(), root, append([]string{"--no-pager"}, args...)...)
	defer cancel()
	output, err := runPreparedInspectionGit(ctx, command, "inspect ignore rules", args...)
	if output != nil || err == nil || err.Error() != "git check-ignore wrote to stderr: ignore warning; resolve the Git warning above and retry" {
		t.Fatalf("Git inspection = %q, %v; want the stderr error and no output", output, err)
	}
}

func TestGitInspectionProjectDirectoryDisappeared(t *testing.T) {
	t.Parallel()
	requireGit(t)
	for _, name := range []string{"missing checkout", "denied ancestor"} {
		t.Run(name, func(t *testing.T) {
			if name == "denied ancestor" {
				if os.Geteuid() == 0 {
					t.Skip("chmod permission denial requires a nonprivileged process")
				}
				parent := t.TempDir()
				project := filepath.Join(parent, "project")
				if err := os.Mkdir(project, 0o700); err != nil {
					t.Fatal(err)
				}
				root, err := os.OpenRoot(project)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				if err := os.Chmod(parent, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(parent, 0o700); err != nil {
						t.Error(err)
					}
				})
				_, err = (commandGitInspector{}).Inspect(t.Context(), root, nil)
				if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "could not verify directory access") ||
					!strings.Contains(err.Error(), "permission denied") ||
					strings.Contains(err.Error(), parent) || strings.Contains(err.Error(), "no longer names") {
					t.Fatalf("expected path-free, unverifiable access without claiming a move, got %v", err)
				}
				return
			}
			project := filepath.Join(t.TempDir(), "missing")
			_, err := RunInspectionGit(t.Context(), project, "inspect Git worktree", "rev-parse", "--show-toplevel")
			var exit *exec.ExitError
			var metadata *GitMetadataError
			if !errors.As(err, &metadata) || !errors.As(err, &exit) || exit.ExitCode() != 128 ||
				!strings.Contains(err.Error(), `could not enter the selected project directory`) ||
				!strings.Contains(err.Error(), "verify --project") || strings.Contains(err.Error(), project) {
				t.Fatalf("Git inspection error = %v, want a relative project location and original Git exit", err)
			}
		})
	}
}

func TestTrackedRealizationReadsIndexWithoutExclusionDirectory(t *testing.T) {
	project := t.TempDir()
	initGit(t, project)
	writeFile(t, project, "tracked.md", "tracked\n")
	if output, err := exec.CommandContext(t.Context(), "git", "-C", project, "add", "--", "tracked.md").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v: %s", err, output)
	}
	writeFile(t, project, "untracked.md", "untracked\n")
	indexBefore := readFile(t, project, ".git/index")
	for _, fixture := range []struct {
		name                        string
		missingExclude, trackedOnly bool
	}{
		{"ordinary checkout", false, false},
		{"tracked-only checkout without exclusions", true, true},
		{"ordinary checkout without exclusions", true, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			if fixture.missingExclude {
				info := filepath.Join(project, ".git", "info")
				if err := os.Rename(info, info+"-saved"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Rename(info+"-saved", info); err != nil {
						t.Error(err)
					}
				})
			}
			ctx := t.Context()
			if fixture.trackedOnly {
				ctx = WithoutGitExclusion(ctx)
			}
			got, err := TrackedPaths(ctx, project, []string{"tracked.md", "untracked.md"})
			if fixture.missingExclude && !fixture.trackedOnly {
				var metadata *GitMetadataError
				if !errors.As(err, &metadata) || metadata.component != gitExclude || !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("inspection with no exclusion directory = %v", err)
				}
			} else if err != nil || !got["tracked.md"] || got["untracked.md"] {
				t.Fatalf("tracked paths = %v, %v", got, err)
			}
			if gotIndex := readFile(t, project, ".git/index"); gotIndex != indexBefore {
				t.Fatal("Git tracking inspection modified the index")
			}
		})
	}
}

func TestGitDiscoveryRespectsCeilings(t *testing.T) {
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initGit(t, repo)
	parent := filepath.Join(repo, "parent")
	project := filepath.Join(parent, "project")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, parent)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(parent, alias); err != nil {
		t.Fatal(err)
	}
	list := func(entries ...string) string { return strings.Join(entries, string(os.PathListSeparator)) }
	for _, test := range []struct {
		name, ceilings string
		standalone     bool
	}{
		{"nested discovery", "", false},
		{"outer ceiling leaves nested Git eligible", repo, false},
		{"nearest strict ceiling wins", list(repo, parent), true},
		{"selected project is not its own ceiling", project, false},
		{"partial component does not match", list("", filepath.Join(repo, "par")), false},
		{"canonicalized ceiling alias", alias, true},
		{"literal ceiling alias", list("", repo, alias), false},
		{"literal trailing slash on ancestor", list("", parent+"/"), true},
		{"literal dot component is not normalized", list("", parent+"/."), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GIT_CEILING_DIRECTORIES", test.ceilings)
			git := exec.CommandContext(t.Context(), "git", "-C", project, "rev-parse", "--show-toplevel")
			git.Env = append(git.Environ(), "LC_ALL=C")
			output, gitErr := git.CombinedOutput()
			if test.standalone {
				if gitErr == nil || !strings.Contains(string(output), "not a git repository") {
					t.Fatalf("Git discovered a checkout beyond its ceiling: %s, %v", output, gitErr)
				}
			} else if gitErr != nil || strings.TrimSpace(string(output)) != parent {
				t.Fatalf("Git did not discover the nested repo: %s, %v", output, gitErr)
			}
			got, err := inspectGitFixture(t, t.Context(), project, nil)
			if err != nil || got.enabled == test.standalone || got.enabled && got.layout.prefix != "project/" {
				t.Fatalf("inspection did not match Git: enabled=%t layout=%+v, %v", got.enabled, got.layout, err)
			}
		})
	}
}

func TestGitDiscoveryUsesPhysicalCeilingSpelling(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	parent, alias := filepath.Join(root, "PaReNt"), filepath.Join(root, "parent")
	if err := os.MkdirAll(filepath.Join(parent, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	initGit(t, parent)
	info, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	aliased, err := os.Stat(alias)
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("filesystem does not support case aliases")
	}
	if err != nil || !os.SameFile(info, aliased) {
		t.Fatalf("fixture did not establish a case alias: %v", err)
	}
	project := filepath.Join(alias, "child")
	for _, ceiling := range []string{parent, alias} {
		t.Run(filepath.Base(ceiling), func(t *testing.T) {
			t.Setenv("GIT_CEILING_DIRECTORIES", ceiling)
			git := exec.CommandContext(t.Context(), "git", "-C", project, "rev-parse", "--show-toplevel")
			git.Env = append(git.Environ(), "LC_ALL=C")
			out, gitErr := git.CombinedOutput()
			hidden := ceiling == parent
			if hidden {
				if gitErr == nil || !strings.Contains(string(out), "not a git repository") {
					t.Fatalf("physical ceiling did not hide the fixture from Git: %s, %v", out, gitErr)
				}
			} else if gitErr != nil || strings.TrimSpace(string(out)) != parent {
				t.Fatalf("alias ceiling did not leave the fixture visible to Git: %s, %v", out, gitErr)
			}
			got, err := inspectGitFixture(t, t.Context(), project, nil)
			if err != nil || got.enabled == hidden || got.enabled && got.layout.project.path != project {
				t.Fatalf("discovery changed Git eligibility or the selected path: enabled=%t, %v", got.enabled, err)
			}
		})
	}
	if os.Geteuid() != 0 {
		head := filepath.Join(parent, ".git", "HEAD")
		info, err := os.Stat(head)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(head, info.Mode().Perm()); err != nil {
				t.Error(err)
			}
		})
		if err := os.Chmod(head, 0); err != nil {
			t.Fatal(err)
		}
		t.Setenv("GIT_CEILING_DIRECTORIES", alias)
		_, err = inspectGitFixture(t, t.Context(), project, nil)
		if !errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), root) {
			t.Fatalf("eligible HEAD denial was not reported safely: %v", err)
		}
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", parent)
	t.Setenv("PATH", t.TempDir())
	if got, err := inspectGitFixture(t, t.Context(), project, nil); err != nil || got.enabled {
		t.Fatalf("ceiling-hidden project required Git: enabled=%t, %v", got.enabled, err)
	}
}

func TestGitDiscoveryAcrossDeviceBoundary(t *testing.T) {
	repo := t.TempDir()
	initGit(t, repo)
	project := filepath.Join(repo, "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	parent, err := os.Stat(repo)
	if err != nil {
		t.Fatal(err)
	}
	device, _, ok := filesystemIdentity(parent)
	if !ok {
		t.Fatal("no filesystem identity for the Git fixture")
	}
	// Model a project mount on a different device without mounting a volume.
	for _, test := range []struct {
		setting string
		found   bool
	}{
		{"", false}, {"oFF", false}, {"0x0", false}, {"YeS", true}, {"-1k", true},
	} {
		across, valid := gitDiscoveryAcrossFilesystems(test.setting)
		got, err := enclosingGitMarker(project, "", across, device^1)
		if !valid || err != nil || (got.info != nil) != test.found {
			t.Fatalf("marker across device boundary with %q: found=%t, %v", test.setting, got.info != nil, err)
		}
	}
	if _, valid := gitDiscoveryAcrossFilesystems("0b1"); valid {
		t.Fatal("Git does not accept binary-prefixed discovery settings")
	}
}

func TestGitDiscoveryHonorsExplicitSelection(t *testing.T) {
	repo, enclosing := t.TempDir(), t.TempDir()
	initGit(t, repo)
	if err := os.Symlink("missing", filepath.Join(enclosing, ".git")); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(enclosing, "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
	t.Setenv("GIT_WORK_TREE", project)
	got, err := inspectGitFixture(t, t.Context(), project, nil)
	if err != nil || !got.enabled || got.layout.prefix != "" {
		t.Fatalf("explicit Git selection was vetoed by an unrelated marker: %+v, %v", got.layout, err)
	}
	t.Setenv("GIT_DIR", filepath.Join(repo, "missing"))
	if _, err := inspectGitFixture(t, t.Context(), project, nil); err == nil || strings.Contains(err.Error(), repo) {
		t.Fatalf("failed explicit selection became standalone or exposed a path: %v", err)
	}
}

func TestGitInspectionCleansHelpersAfterLeaderExit(t *testing.T) {
	for _, test := range []struct {
		name   string
		stream string
		cancel bool
	}{
		{name: "stdout", stream: "stdout"},
		{name: "stderr", stream: "stderr"},
		{name: "caller cancellation", stream: "stdout", cancel: true},
	} {
		for _, exitCode := range []int{0, 23} {
			t.Run(fmt.Sprintf("%s/exit-%d", test.name, exitCode), func(t *testing.T) {
				root := t.TempDir()
				// Only the test owns the writer. The helper cannot finish
				// unprompted, but also cannot outlive the test process.
				hold, release, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer hold.Close()
				defer release.Close()
				lifetime, lifeWriter, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer lifetime.Close()
				defer lifeWriter.Close()
				const shim = `#!/bin/bash
set -euo pipefail
(
	case "$ACR_TEST_GIT_STREAM" in
		stdout) exec 2>/dev/null ;;
		stderr) exec >/dev/null ;;
	esac
	exec 0<&3
	printf 'READY\n' >&4
	exec /bin/cat
) &
printf 'Git leader diagnostic\n' >&2
printf '%*s' "$ACR_TEST_DIAGNOSTIC_LIMIT" '' >&2
exit "$ACR_TEST_GIT_EXIT"
`
				writeFile(t, root, "git", shim)
				if err := os.Chmod(filepath.Join(root, "git"), 0o755); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				command := exec.CommandContext(ctx, filepath.Join(root, "git"), "-C", root, "ls-files")
				command.ExtraFiles = []*os.File{hold, lifeWriter}
				command.Env = append(command.Environ(),
					"ACR_TEST_GIT_STREAM="+test.stream,
					"ACR_TEST_GIT_EXIT="+strconv.Itoa(exitCode),
					"ACR_TEST_DIAGNOSTIC_LIMIT="+strconv.Itoa(gitInspectionDiagnosticLimit))
				draining := make(chan struct{})
				proceed := make(chan struct{}, 1)
				finished := make(chan struct{})
				var result error
				go func() {
					defer close(finished)
					_, result = runInspectionGitCommand(ctx, command, "inspect targets with git ls-files", func(stdout, stderr *os.File, diagnosticReady <-chan struct{}) error {
						// Wait has reaped the leader. The diagnostic prefix is
						// readable even when the helper holds stderr open.
						<-diagnosticReady
						close(draining)
						<-proceed
						if test.cancel {
							return nil
						}
						if test.stream == "stderr" {
							return stderr.SetReadDeadline(time.Unix(1, 0))
						}
						return stdout.SetReadDeadline(time.Unix(1, 0))
					})
				}()
				defer func() {
					// Teardown cannot count as evidence of helper shutdown.
					cancel()
					if err := release.Close(); err != nil {
						t.Error(err)
					}
					select {
					case proceed <- struct{}{}:
					default:
					}
					<-finished
				}()
				// The Go test runner bounds missing events.
				select {
				case <-draining:
				case <-finished:
					t.Fatalf("Git inspection returned before post-exit drain: %v", result)
				}
				events := bufio.NewReader(lifetime)
				if line, err := events.ReadString('\n'); err != nil || line != "READY\n" {
					t.Fatalf("Git helper readiness = %q, %v, want READY", line, err)
				}
				if err := lifeWriter.Close(); err != nil {
					t.Fatal(err)
				}
				if test.cancel {
					cancel()
				}
				proceed <- struct{}{}
				<-finished
				err = result
				wantErr := exec.ErrWaitDelay
				if test.cancel {
					wantErr = context.Canceled
					if errors.Is(err, exec.ErrWaitDelay) {
						t.Errorf("cancellation waited for the pipe deadline: %v", err)
					}
				}
				if !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "git ls-files") ||
					!strings.Contains(err.Error(), "Git inspection") || !strings.Contains(err.Error(), "retry") {
					t.Errorf("pipe stall error = %v, want actionable %v", err, wantErr)
				}
				var exitErr *exec.ExitError
				if exitCode == 0 {
					if errors.As(err, &exitErr) {
						t.Errorf("successful leader reported as failed: %v", err)
					}
				} else {
					const prefix = "Git leader diagnostic\n"
					wantStderr := prefix + strings.Repeat(" ", gitInspectionDiagnosticLimit-len(prefix))
					if !errors.As(err, &exitErr) || exitErr.ExitCode() != exitCode || string(exitErr.Stderr) != wantStderr {
						t.Errorf("error = %v, want Git exit %d and exact captured stderr", err, exitCode)
					}
				}

				// Neither closing Git's output reader nor fixture teardown
				// can produce EOF on this independent lifetime pipe.
				if b, lifeErr := events.ReadByte(); !errors.Is(lifeErr, io.EOF) {
					t.Fatalf("Git helper lifetime did not reach EOF while the hold was unreleased: byte %q, %v\ninspection result: %v", b, lifeErr, err)
				}
			})
		}
	}
}

func TestGitExclusionHandoffRejectsMissingOrReplacedInfo(t *testing.T) {
	t.Parallel()
	for _, access := range []string{"read-only", "new claim", "held claim"} {
		for _, replacement := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replacement=%t", access, replacement), func(t *testing.T) {
				project := t.TempDir()
				initGit(t, project)
				const original = "keep-original.local\n"
				writeFile(t, project, gitExcludePath, original)
				selected, err := os.OpenRoot(project)
				if err != nil {
					t.Fatal(err)
				}
				defer selected.Close()
				state, err := (commandGitInspector{}).Inspect(t.Context(), selected, []string{"AGENTS.md"})
				if err != nil {
					t.Fatal(err)
				}
				layout := state.layout
				var claim *gitExclusionClaim
				if access != "read-only" {
					claim = new(gitExclusionClaim)
					t.Cleanup(func() {
						if err := claim.close(); err != nil {
							t.Error(err)
						}
					})
					if access == "held claim" {
						if err := claim.acquire(t.Context(), selected, layout, ""); err != nil {
							t.Fatal(err)
						}
					}
				}
				moved := filepath.Join(filepath.Dir(layout.info.Path), "saved-info")
				if err := os.Rename(layout.info.Path, moved); err != nil {
					t.Fatal(err)
				}
				const other = "keep-replacement.local\n"
				if replacement {
					writeFile(t, layout.info.Path, gitExcludeName, other)
				}
				opened, err := openGitExclusion(t.Context(), selected, layout, claim)
				var metadata *GitMetadataError
				want := gitMissing
				if replacement {
					want = gitChanged
				}
				if opened != nil || !errors.As(err, &metadata) || metadata.component != gitExclude || metadata.reason != want ||
					strings.Contains(err.Error(), layout.info.Path) || !strings.Contains(err.Error(), "retry") {
					t.Fatalf("exclusion handoff = %v, %v; want a path-free %s diagnostic", opened, err, want)
				}
				if !replacement && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing directory cause was lost: %v", err)
				}
				if got := readFile(t, moved, gitExcludeName); got != original {
					t.Fatalf("moved exclusion changed: %q", got)
				}
				if replacement {
					if got := readFile(t, layout.info.Path, gitExcludeName); got != other {
						t.Fatalf("replacement exclusion changed: %q", got)
					}
					if err := os.Rename(layout.info.Path, moved+"-replacement"); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Rename(moved, layout.info.Path); err != nil {
					t.Fatal(err)
				}
				opened, err = openGitExclusion(t.Context(), selected, layout, claim)
				if err != nil {
					t.Fatalf("retry after restoring info: %v", err)
				}
				if claim == nil {
					defer opened.Close()
				}
			})
		}
	}
}

func TestGitExclusionHandoffRejectsRenamedProjectBehindAlias(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	initGit(t, repo)
	project, moved := filepath.Join(repo, "consumer"), filepath.Join(repo, "renamed")
	writeFile(t, project, "AGENTS.md", "Local instructions\n")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(project, alias); err != nil {
		t.Fatal(err)
	}
	selected, err := os.OpenRoot(alias)
	if err != nil {
		t.Fatal(err)
	}
	defer selected.Close()
	layout, err := requireGitLayout(t.Context(), selected)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(project, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, alias); err != nil {
		t.Fatal(err)
	}
	if err := verifyGitProject(selected); err != nil {
		t.Fatalf("alias must still select the originally opened directory: %v", err)
	}
	opened, err := layout.openExclusion(selected)
	if opened != nil {
		defer opened.Close()
	}
	if opened != nil || err == nil || !strings.Contains(err.Error(), "selected path no longer names the original directory") ||
		strings.Contains(err.Error(), repo) || strings.Contains(err.Error(), alias) {
		t.Fatalf("exclusion handoff = %v, %v; want a path-free project move diagnostic", opened, err)
	}
	current, err := requireGitLayout(t.Context(), selected)
	if err != nil || current.prefix != "renamed/" {
		t.Fatalf("fresh discovery after rename = %q, %v; want the new project prefix", current.prefix, err)
	}
}
