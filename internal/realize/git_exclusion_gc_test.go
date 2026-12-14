package realize

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectRemovedWorktreeExclusions(t *testing.T) {
	for _, scenario := range []string{"remove", "prunable", "pending fence"} {
		t.Run(scenario, func(t *testing.T) {
			const child = "ACR_TEST_WORKTREE_GC_FENCE_PROJECT"
			apply := func(project, target string, ledger Ledger) (Plan, error) {
				return NewEngine().Run(project, ledger, []Intent{
					testIntent(target, "generated\n", OwnershipGenerated),
				}, ModeApply, func(Ledger) error { return nil })
			}
			empty := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}
			if project := os.Getenv(child); project != "" {
				exitAtExclusionBoundary(gitExcludePath)
				_, err := apply(project, "interrupted.md", empty)
				t.Fatalf("realization did not stop at exclusion write: %v", err)
			}

			parent := t.TempDir()
			repo := filepath.Join(parent, "main")
			worktree, live := filepath.Join(parent, "removed"), filepath.Join(parent, "live")
			initGit(t, repo)
			git := func(args ...string) string {
				t.Helper()
				out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...).CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v: %s", args, err, out)
				}
				return string(out)
			}
			git("-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "seed")
			git("worktree", "add", "-q", "--detach", live)
			git("worktree", "add", "-q", "--detach", worktree)
			writeFile(t, repo, gitExcludePath, "keep-*.local")
			for _, fixture := range []struct{ root, target string }{{live, "live.md"}, {worktree, "stale.md"}} {
				if _, err := apply(fixture.root, fixture.target, empty); err != nil {
					t.Fatal(err)
				}
			}
			before := readFile(t, repo, gitExcludePath)
			switch scenario {
			case "remove":
				git("worktree", "remove", "--force", worktree)
			case "prunable":
				if err := os.Rename(worktree, filepath.Join(parent, "moved-outside-git")); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(git("worktree", "list", "--porcelain"), "prunable ") {
					t.Fatal("missing worktree is not listed as prunable")
				}
				plan, err := apply(repo, "main.md", empty)
				if err != nil || !strings.Contains(readFile(t, repo, gitExcludePath), "/stale.md\n") {
					t.Fatalf("prunable worktree block was not preserved: %v", err)
				}
				empty = plan.NextLedger
				git("worktree", "prune", "--expire", "now")
			case "pending fence":
				// A separate owner publishes a fence whose before-image
				// includes the stale block. Finish its rollback before GC.
				requireExclusionCrash(t, child, repo)
				crashed := readFile(t, repo, gitExcludePath)
				git("worktree", "remove", "--force", worktree)
				_, err := apply(live, "live.md", empty)
				var busy *TransactionBusyError
				if !errors.As(err, &busy) || !strings.Contains(err.Error(), "In that project, run 'acr realize'") ||
					crashed != readFile(t, repo, gitExcludePath) || !strings.Contains(crashed, "/stale.md\n") {
					t.Fatalf("pending fence did not preserve the exclusion file or name recovery: %v", err)
				}
				if err := RecoverTransactions(t.Context(), repo); err != nil {
					t.Fatal(err)
				}
				if got := readFile(t, repo, gitExcludePath); got != before {
					t.Fatal("recovery did not restore the exact exclusion file")
				}
			}

			plan, err := apply(repo, "main.md", empty)
			if err != nil {
				t.Fatal(err)
			}
			got := readFile(t, repo, gitExcludePath)
			if strings.Contains(got, "/stale.md\n") || !strings.Contains(got, "/live.md\n") ||
				!strings.Contains(got, "/main.md\n") || !strings.HasPrefix(got, "keep-*.local\n") {
				t.Fatalf("unexpected exclusion file after collection: %q", got)
			}
			retry, err := apply(repo, "main.md", plan.NextLedger)
			if err != nil || retry.HasChanges() || readFile(t, repo, gitExcludePath) != got {
				t.Fatalf("collection retry changed state: %+v, %v", retry, err)
			}
		})
	}
}
