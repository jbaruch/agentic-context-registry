package publish

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// revokeAccess sets path to the revoked mode until the returned restore runs;
// cleanup restores it too so the temporary directory can be removed.
func revokeAccess(t *testing.T, path string, revoked, mode os.FileMode) func() {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root bypasses the permission checks this regression needs")
	}
	if err := os.Chmod(path, revoked); err != nil {
		t.Fatal(err)
	}
	restore := func() {
		if err := os.Chmod(path, mode); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(restore)
	return restore
}

func validationInventory(root string) ([]string, error) {
	list, err := PackageListing(context.Background(), root)
	if err != nil {
		return nil, err
	}
	_, files, err := manifest.LoadListed(root, list)
	return files, err
}

func assertUnreadablePath(t *testing.T, stage string, err error, path string) {
	t.Helper()
	var refusal *Error
	var unreadable *unreadablePathError
	if !errors.As(err, &refusal) || refusal.Code != CodeGitAccess || !errors.As(err, &unreadable) {
		t.Fatalf("%s error = %v, want %s from a Git permission warning", stage, err, CodeGitAccess)
	}
	for _, want := range []string{path, "Permission denied", "read access", "repository root"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("%s error %q does not contain %q", stage, err.Error(), want)
		}
	}
	if strings.Contains(err.Error(), "fsck") || strings.Contains(err.Error(), "commit or remove") {
		t.Fatalf("%s error kept unrelated advice: %v", stage, err)
	}
}

func TestGitPermissionWarningsRefuseValidationAndPublicationUntilAccessReturns(t *testing.T) {
	committed := []string{"agent-plugin.yaml", "guidance.md", "skills/advocate/SKILL.md"}

	t.Run("unreadable directory inside the package", func(t *testing.T) {
		repo, root := packageRepository(t, true)
		tagPackage(t, repo)
		private := filepath.Join(root, "skills/advocate/private")
		writeHostileFile(t, private, "notes.md", "# Notes\n")
		restore := revokeAccess(t, private, 0, 0o755)

		_, err := validationInventory(root)
		assertUnreadablePath(t, "validation", err, "package/skills/advocate/private/")
		_, err = NewBuilder("test").Prepare(context.Background(), root)
		assertUnreadablePath(t, "publication", err, "package/skills/advocate/private/")

		restore()
		files, err := validationInventory(root)
		if want := append(slices.Clone(committed), "skills/advocate/private/notes.md"); err != nil || !slices.Equal(files, want) {
			t.Fatalf("restored validation = %+q, %v; want %+q", files, err, want)
		}
		_, err = NewBuilder("test").Prepare(context.Background(), root)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != CodeDirtyWorktree {
			t.Fatalf("restored publication = %v, want %s for the readable untracked file", err, CodeDirtyWorktree)
		}
	})

	t.Run("unreadable ignore file", func(t *testing.T) {
		repo, root := packageRepository(t, true)
		writeHostileFile(t, root, ".gitignore", "*.log\n")
		writeHostileFile(t, root, "skills/advocate/debug.log", "local only\n")
		tagPackage(t, repo)
		ignoreFile := filepath.Join(root, ".gitignore")
		restore := revokeAccess(t, ignoreFile, 0, 0o644)

		// Without the ignore rule Git lists debug.log and calls the worktree dirty.
		_, err := validationInventory(root)
		assertUnreadablePath(t, "validation", err, "package/.gitignore")
		_, err = NewBuilder("test").Prepare(context.Background(), root)
		assertUnreadablePath(t, "publication", err, "package/.gitignore")
		// check-ignore answers "not ignored" with exit 1 after the same warning.
		_, err = commandGitSource{}.Ignored(context.Background(), root, "skills/advocate/debug.log")
		var exitStatus *gitError
		if errors.As(err, &exitStatus) {
			t.Fatalf("Ignored() = %v, want a permission failure rather than an exit status answer", err)
		}
		assertUnreadablePath(t, "ignore decision", gitAccessError(context.Background(), "inspect ignore rules", err), "package/.gitignore")

		restore()
		files, err := validationInventory(root)
		if err != nil || !slices.Equal(files, committed) {
			t.Fatalf("restored validation = %+q, %v; want %+q without the ignored log", files, err, committed)
		}
		if _, err := NewBuilder("test").Prepare(context.Background(), root); err != nil {
			t.Fatalf("restored publication = %v", err)
		}
	})

	t.Run("unreadable directory outside the package", func(t *testing.T) {
		repo, root := packageRepository(t, true)
		tagPackage(t, repo)
		other := filepath.Join(repo, "other")
		writeHostileFile(t, other, "draft.md", "# Draft\n")
		restore := revokeAccess(t, other, 0, 0o755)

		// The package listing never enters other/, so validation stays complete.
		files, err := validationInventory(root)
		if err != nil || !slices.Equal(files, committed) {
			t.Fatalf("validation = %+q, %v; want %+q", files, err, committed)
		}
		// Status cannot see the untracked file there and would report clean.
		_, err = NewBuilder("test").Prepare(context.Background(), root)
		assertUnreadablePath(t, "publication", err, "other/")

		restore()
		_, err = NewBuilder("test").Prepare(context.Background(), root)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != CodeDirtyWorktree {
			t.Fatalf("restored publication = %v, want %s for the readable untracked file", err, CodeDirtyWorktree)
		}
	})

	t.Run("searchless directory hiding a tracked modification", func(t *testing.T) {
		repo, root := packageRepository(t, true)
		other := filepath.Join(repo, "other")
		writeHostileFile(t, other, "draft.md", "# Draft\n")
		tagPackage(t, repo)
		writeHostileFile(t, other, "draft.md", "# Draft\nUncommitted.\n")
		// Read without execute, as after chmod -R a-x: status can list other/
		// but cannot lstat draft.md, prints only "other/draft.md: Permission
		// denied" with exit 0 and would report the worktree clean.
		restore := revokeAccess(t, other, 0o644, 0o755)

		_, err := NewBuilder("test").Prepare(context.Background(), root)
		assertUnreadablePath(t, "publication", err, "other/draft.md")

		restore()
		_, err = NewBuilder("test").Prepare(context.Background(), root)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != CodeDirtyWorktree {
			t.Fatalf("restored publication = %v, want %s for the tracked modification", err, CodeDirtyWorktree)
		}
	})
}

// finishedCommand runs a real process that writes stdout and stderr, as Git does.
func finishedCommand(t *testing.T, script string) (*exec.Cmd, []byte, string, error) {
	t.Helper()
	command := exec.Command("sh", "-c", script)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	return command, output, stderr.String(), err
}

func TestGitStderrIsFatalOnlyForUnreadablePathWarnings(t *testing.T) {
	args := []string{"status", "--porcelain=v1"}

	command, output, stderr, err := finishedCommand(t, "printf 'listing'; echo 'warning: unrelated advice' >&2; echo 'hint: more chatter' >&2")
	got, err := finishGitCommand(context.Background(), command, output, stderr, err, args)
	if err != nil || string(got) != "listing" {
		t.Fatalf("unrelated stderr = %q, %v; want the successful listing", got, err)
	}

	for _, warning := range []string{
		"warning: could not open directory 'skills/private/': Permission denied",
		"warning: unable to access 'skills/.gitignore': Permission denied",
		"skills/draft.md: Permission denied",
	} {
		command, output, stderr, err = finishedCommand(t, "printf 'listing'; echo 'hint: chatter' >&2; echo \""+warning+"\" >&2")
		_, err = finishGitCommand(context.Background(), command, output, stderr, err, args)
		var unreadable *unreadablePathError
		if !errors.As(err, &unreadable) || unreadable.exitCode != 0 || unreadable.cause != nil || !strings.Contains(err.Error(), warning) || !strings.Contains(err.Error(), "hint: chatter") {
			t.Fatalf("warning %q = %v, want an unreadable path failure keeping Git's stderr", warning, err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := finishGitCommand(ctx, command, output, stderr, nil, args); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled warning %q = %v, want %v", warning, err, context.Canceled)
		}
	}
}
