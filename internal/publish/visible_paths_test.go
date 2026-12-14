package publish

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// isolatedGit keeps the test's Git away from the developer's configuration and
// from any repository above the temporary directory.
func isolatedGit(t *testing.T) string {
	t.Helper()
	parent := t.TempDir()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CEILING_DIRECTORIES", parent)
	return parent
}

func initRepository(t *testing.T, directory string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"init", "-q", "--template="}, append(args, directory)...)...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s (%v)", output, err)
	}
}

func TestWorktreeTellsNoGitViewFromGitFailures(t *testing.T) {
	t.Run("directory outside any repository", func(t *testing.T) {
		directory := filepath.Join(isolatedGit(t), "plain")
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		inside, err := commandGitSource{}.Worktree(context.Background(), directory)
		if err != nil || inside {
			t.Fatalf("Worktree() = %t, %v; want no Git view and no error", inside, err)
		}
	})

	t.Run("bare repository", func(t *testing.T) {
		directory := filepath.Join(isolatedGit(t), "bare.git")
		initRepository(t, directory, "--bare")
		inside, err := commandGitSource{}.Worktree(context.Background(), directory)
		if err != nil || inside {
			t.Fatalf("Worktree() = %t, %v; want no Git view and no error", inside, err)
		}
	})

	t.Run("git executable missing", func(t *testing.T) {
		directory := filepath.Join(isolatedGit(t), "plain")
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", t.TempDir())
		inside, err := commandGitSource{}.Worktree(context.Background(), directory)
		if err != nil || inside {
			t.Fatalf("Worktree() = %t, %v; want no Git view and no error", inside, err)
		}
	})

	t.Run("missing directory is left to the manifest load", func(t *testing.T) {
		missing := filepath.Join(isolatedGit(t), "missing")
		inside, err := commandGitSource{}.Worktree(context.Background(), missing)
		if err != nil || inside {
			t.Fatalf("Worktree() = %t, %v; want no Git view and no error", inside, err)
		}
	})

	t.Run("unreadable root is a filesystem failure", func(t *testing.T) {
		directory := filepath.Join(t.TempDir(), "loop")
		if err := os.Symlink("loop", directory); err != nil {
			t.Fatal(err)
		}
		if _, err := (commandGitSource{}).Worktree(context.Background(), directory); err == nil {
			t.Fatal("Worktree() silently disabled Git filtering for an unreadable root")
		}
	})

	t.Run("work tree", func(t *testing.T) {
		directory := filepath.Join(isolatedGit(t), "tree")
		initRepository(t, directory)
		if err := os.WriteFile(filepath.Join(directory, "a.md"), []byte("a"), 0o644); err != nil {
			t.Fatal(err)
		}
		inside, err := commandGitSource{}.Worktree(context.Background(), directory)
		if err != nil || !inside {
			t.Fatalf("Worktree() = %t, %v", inside, err)
		}
	})

	t.Run("unreadable repository configuration is an error", func(t *testing.T) {
		directory := filepath.Join(isolatedGit(t), "broken")
		initRepository(t, directory)
		config, err := os.OpenFile(filepath.Join(directory, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := config.WriteString("[core\n"); err != nil {
			t.Fatal(err)
		}
		if err := config.Close(); err != nil {
			t.Fatal(err)
		}
		inside, err := commandGitSource{}.Worktree(context.Background(), directory)
		var failure *gitError
		if err == nil || inside || !errors.As(err, &failure) {
			t.Fatalf("Worktree() inside = %t, error = %v; want the Git failure", inside, err)
		}
		_, filterErr := packageListing(context.Background(), directory, commandGitSource{})
		var refusal *Error
		if !errors.As(filterErr, &refusal) || refusal.Code != CodeGitAccess {
			t.Fatalf("packageListing() error = %v, want %s rather than an unfiltered walk", filterErr, CodeGitAccess)
		}
	})
}

func TestWorktreeOwnershipRefusalDoesNotEnableFallback(t *testing.T) {
	repo, _ := packageRepository(t, false)
	// The refused path itself contains the not-a-repository text, so a
	// substring match on Git's diagnostic would wrongly enable the fallback.
	collision := filepath.Join(filepath.Dir(repo), "fatal: not a git repository")
	if err := os.Rename(repo, collision); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
	_, err := PackageListing(context.Background(), collision)
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != CodeGitAccess || !strings.Contains(err.Error(), "dubious ownership") {
		t.Fatalf("ownership refusal = %v", err)
	}
}
