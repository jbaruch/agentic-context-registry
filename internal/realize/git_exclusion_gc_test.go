package realize

import (
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCollectRemovedWorktreeExclusions(t *testing.T) {
	for _, scenario := range []string{
		"remove", "reuse", "prunable", "pending fence", "sibling branch", "registration reappears",
		"foreign repository", "unknown repository", "unverified slot", "marker mismatch", "pending journal",
		"invalid owner identity", "pattern outside scope",
	} {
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
			git := func(args ...string) string { return gcTestGit(t, repo, args...) }
			git("-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "seed")
			git("worktree", "add", "-q", "--detach", live)
			git("worktree", "add", "-q", "--detach", worktree)
			writeFile(t, repo, gitExcludePath, "keep-*.local")
			slot := filepath.Join(repo, ".git", "worktrees", "removed")
			oldStamp := time.Unix(1_700_000_000, 0)
			if err := os.Chtimes(filepath.Join(slot, "commondir"), oldStamp, oldStamp); err != nil {
				t.Fatal(err)
			}
			worktreeProject, stalePattern := worktree, "/stale.md"
			if scenario == "pattern outside scope" {
				worktreeProject = filepath.Join(worktree, "nested")
				stalePattern = "/nested/stale.md"
				if err := os.Mkdir(worktreeProject, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, fixture := range []struct{ root, target string }{{worktreeProject, "stale.md"}, {live, "live.md"}} {
				if _, err := apply(fixture.root, fixture.target, empty); err != nil {
					t.Fatal(err)
				}
			}
			before := readFile(t, repo, gitExcludePath)
			switch scenario {
			case "remove":
				git("worktree", "remove", "--force", worktree)
			case "reuse", "unverified slot":
				git("worktree", "remove", "--force", worktree)
				git("worktree", "add", "-q", "--detach", worktree)
				if _, err := os.Stat(filepath.Join(slot, "commondir")); err != nil {
					t.Fatalf("Git did not reuse the registration slot: %v", err)
				}
				if scenario == "unverified slot" {
					if err := os.Remove(filepath.Join(slot, "commondir")); err != nil {
						t.Fatal(err)
					}
				}
			case "sibling branch", "registration reappears":
				git("worktree", "remove", "--force", worktree)
				original := transactionID
				t.Cleanup(func() { transactionID = original })
				transactionID = func() (string, error) {
					if scenario == "sibling branch" {
						gcTestGit(t, live, "switch", "-q", "-c", "sibling")
					} else {
						git("worktree", "add", "-q", "--detach", worktree)
					}
					return "gc-registration-change", nil
				}
			case "foreign repository":
				foreign := filepath.Join(parent, "foreign")
				initGit(t, foreign)
				info := filepath.Join(foreign, ".git", "info")
				if err := os.Rename(info, info+"-original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(repo, ".git", "info"), info); err != nil {
					t.Fatal(err)
				}
				if _, err := apply(foreign, "foreign.md", empty); err != nil {
					t.Fatal(err)
				}
				if got := readFile(t, repo, gitExcludePath); !strings.HasPrefix(got, before) || !strings.Contains(got, "/foreign.md\n") {
					t.Fatalf("foreign realization changed another repository's blocks: %q", got)
				}
				return
			case "unknown repository":
				line := gcTestOwnerLine(t, before, "/stale.md")
				id, _, ok := strings.Cut(string(gcTestDecodeOwner(t, line)), "\x00")
				if !ok {
					t.Fatal("owner record lacks a project separator")
				}
				legacy := "# ACR WORKTREE OWNER v1 " + base64.RawStdEncoding.EncodeToString([]byte(id+"\x00"))
				writeFile(t, repo, gitExcludePath, strings.Replace(before, line, legacy, 1))
				git("worktree", "remove", "--force", worktree)
			case "marker mismatch":
				line := gcTestOwnerLine(t, before, "/stale.md")
				liveOwner := gcTestOwnerLine(t, before, "/live.md")
				// Keep the stale marker pair but attach a different owner's record.
				writeFile(t, repo, gitExcludePath, strings.Replace(before, line, liveOwner, 1))
				git("worktree", "remove", "--force", worktree)
				git("worktree", "remove", "--force", live)
			case "invalid owner identity":
				line := gcTestOwnerLine(t, before, stalePattern)
				id, scope, ok := strings.Cut(string(gcTestDecodeOwner(t, line)), "\x00")
				if !ok || !strings.Contains(id, ":") {
					t.Fatal("owner record lacks a registration identity")
				}
				invalidID := id[:strings.LastIndexByte(id, ':')+1] + "invalid-timestamp"
				begin, end := ownedExcludeMarkers(id, "")
				newBegin, newEnd := ownedExcludeMarkers(invalidID, "")
				replacement := worktreeOwnerComment + base64.RawStdEncoding.EncodeToString([]byte(invalidID+"\x00"+scope))
				malformed := strings.NewReplacer(string(begin), string(newBegin), string(end), string(newEnd), line, replacement).Replace(before)
				writeFile(t, repo, gitExcludePath, malformed)
				git("worktree", "remove", "--force", worktree)
			case "pattern outside scope":
				modified := strings.Replace(before, stalePattern+"\n", "/outside.md\n", 1)
				writeFile(t, repo, gitExcludePath, modified)
				stalePattern = "/outside.md"
				git("worktree", "remove", "--force", worktree)

			case "pending journal":
				git("worktree", "remove", "--force", worktree)
				project, err := os.OpenRoot(repo)
				if err != nil {
					t.Fatal(err)
				}
				defer project.Close()
				state, err := inspectGit(t.Context(), project, gitIndexOperation)
				if err != nil {
					t.Fatal(err)
				}
				root, err := os.OpenRoot(state.layout.info.Path)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				claim := gitExclusionClaim{root: root, hasJournal: true}
				_, after, _, _, err := state.planExcludeRewrite(t.Context(), root, gitExcludeName, nil, &claim, false)
				if err != nil || string(after) != before {
					t.Fatalf("planned collection with a pending journal: %v, %q", err, after)
				}
				return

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
			if scenario == "registration reappears" {
				if err == nil || !strings.Contains(err.Error(), "worktree registrations changed") || readFile(t, repo, gitExcludePath) != before {
					t.Fatalf("expected rollback when the registration reappears: %v, exclude %q", err, readFile(t, repo, gitExcludePath))
				}
				return
			}

			if err != nil {
				t.Fatal(err)
			}
			got := readFile(t, repo, gitExcludePath)
			keepStale := scenario == "marker mismatch" || scenario == "unknown repository" || scenario == "unverified slot" ||
				scenario == "invalid owner identity" || scenario == "pattern outside scope"
			if strings.Contains(got, stalePattern+"\n") != keepStale ||
				strings.Contains(got, "/live.md\n") != (scenario != "marker mismatch") ||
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

func gcTestGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", repo}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func gcTestOwnerLine(t *testing.T, exclude, pattern string) string {
	t.Helper()
	before, _, found := strings.Cut(exclude, "\n"+pattern+"\n")
	line := before[strings.LastIndexByte(before, '\n')+1:]
	if !found || !strings.HasPrefix(line, worktreeOwnerComment) {
		t.Fatalf("missing worktree owner for %s: %q", pattern, exclude)
	}
	return line
}

func gcTestDecodeOwner(t *testing.T, line string) []byte {
	t.Helper()
	record, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(line, worktreeOwnerComment))
	if err != nil {
		t.Fatal(err)
	}
	return record
}
