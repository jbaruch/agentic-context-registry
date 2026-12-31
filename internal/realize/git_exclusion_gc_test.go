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
		"invalid owner identity", "leading-zero inode", "malformed owner prefix",
		"nonzero trailing bits", "embedded carriage return", "pattern outside scope",
		"invalid commondir", "missing backlink",
		"same common override", "different common override",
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

			// Recovery advice names the directory Git reports, with symlinks resolved.
			parent, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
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
			worktreeProject, staleTarget, stalePattern := worktree, "stale.md", "/stale.md"
			if scenario == "pattern outside scope" {
				worktreeProject = filepath.Join(worktree, "nested")
				stalePattern = "/nested/stale.md"
			}
			if scenario == "malformed owner prefix" {
				worktreeProject = filepath.Join(worktree, "sub")
				staleTarget, stalePattern = "file", "/sub/file"
			}
			if worktreeProject != worktree {
				if err := os.Mkdir(worktreeProject, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, fixture := range []struct{ root, target string }{{worktreeProject, staleTarget}, {live, "live.md"}} {
				if _, err := apply(fixture.root, fixture.target, empty); err != nil {
					t.Fatal(err)
				}
			}
			before := readFile(t, repo, gitExcludePath)
			switch scenario {
			case "same common override", "different common override":
				git("worktree", "remove", "--force", worktree)
				caller := filepath.Join(live, "nested")
				if err := os.Mkdir(caller, 0o755); err != nil {
					t.Fatal(err)
				}
				if scenario == "different common override" {
					foreign := filepath.Join(parent, "foreign")
					initGit(t, foreign)
					gcTestGit(t, foreign, "-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "seed")
					caller = filepath.Join(parent, "caller")
					gcTestGit(t, foreign, "worktree", "add", "-q", "--detach", caller)
				}
				t.Setenv("GIT_COMMON_DIR", filepath.Join(repo, ".git"))
				project, err := os.OpenRoot(caller)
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
				// A foreign linked registration cannot publish a transaction
				// fence in the selected common directory. Exercise the rewrite
				// directly, including insertion and collection in the same plan.
				claim := gitExclusionClaim{root: root}
				_, after, _, _, err := state.planExcludeRewrite(t.Context(), root, gitExcludeName, []string{"caller.md"}, &claim, false)
				if err != nil {
					t.Fatal(err)
				}
				got := string(after)
				if !strings.Contains(got, "/"+state.layout.prefix+"caller.md\n") {
					t.Errorf("generated output is missing its Git exclusion: %q", got)
				}
				if !strings.Contains(got, "/stale.md\n") || !strings.Contains(got, "/live.md\n") {
					t.Errorf("common directory override collected existing exclusions: %q", got)
				}
				return
			case "invalid commondir":
				writeFile(t, slot, "commondir", "../../missing\n")
			case "missing backlink":
				// Simulate a changed identity with an incomplete registration.
				if err := os.Chtimes(filepath.Join(slot, "commondir"), oldStamp.Add(time.Second), oldStamp.Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(filepath.Join(slot, "gitdir")); err != nil {
					t.Fatal(err)
				}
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
			case "invalid owner identity", "leading-zero inode":
				line := gcTestOwnerLine(t, before, stalePattern)
				id, scope, ok := strings.Cut(string(gcTestDecodeOwner(t, line)), "\x00")
				if !ok || !strings.Contains(id, ":") {
					t.Fatal("owner record lacks a registration identity")
				}
				stampStart := strings.LastIndexByte(id, ':') + 1
				invalidID := id[:stampStart] + "invalid-timestamp"
				if scenario == "leading-zero inode" {
					inodeStart := strings.LastIndexByte(id[:stampStart-1], ':') + 1
					invalidID = id[:inodeStart] + "0" + id[inodeStart:]
				}
				begin, end := ownedExcludeMarkers(id, "")
				newBegin, newEnd := ownedExcludeMarkers(invalidID, "")
				replacement := worktreeOwnerComment + base64.RawStdEncoding.EncodeToString([]byte(invalidID+"\x00"+scope))
				malformed := strings.NewReplacer(string(begin), string(newBegin), string(end), string(newEnd), line, replacement).Replace(before)
				writeFile(t, repo, gitExcludePath, malformed)
				if scenario == "invalid owner identity" {
					git("worktree", "remove", "--force", worktree)
				} else {
					before = malformed
				}
			case "malformed owner prefix":
				line := gcTestOwnerLine(t, before, stalePattern)
				id, scope, ok := strings.Cut(string(gcTestDecodeOwner(t, line)), "\x00")
				repository, nested := strings.CutPrefix(scope, "sub/\x00")
				if !ok || !nested {
					t.Fatalf("expected a nested project owner record: %q", line)
				}
				begin, end := ownedExcludeMarkers(id, "sub/")
				newBegin, newEnd := ownedExcludeMarkers(id, "sub")
				replacement := worktreeOwnerComment + base64.RawStdEncoding.EncodeToString([]byte(id+"\x00sub\x00"+repository))
				before = strings.NewReplacer(string(begin), string(newBegin), string(end), string(newEnd), line, replacement).Replace(before)
				writeFile(t, repo, gitExcludePath, before)
				git("worktree", "remove", "--force", worktree)
			case "nonzero trailing bits", "embedded carriage return":
				line := gcTestOwnerLine(t, before, stalePattern)
				record := gcTestDecodeOwner(t, line)
				if scenario == "nonzero trailing bits" && len(record)%3 == 0 {
					// Shorten the fixed timestamp by one digit so the payload has unused bits.
					id, scope, _ := strings.Cut(string(record), "\x00")
					shortID := id[:len(id)-1]
					begin, end := ownedExcludeMarkers(id, "")
					newBegin, newEnd := ownedExcludeMarkers(shortID, "")
					before = strings.NewReplacer(string(begin), string(newBegin), string(end), string(newEnd)).Replace(before)
					record = []byte(shortID + "\x00" + scope)
				}
				encoded := base64.RawStdEncoding.EncodeToString(record)
				var malformed string
				if scenario == "nonzero trailing bits" {
					const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
					last := strings.IndexByte(alphabet, encoded[len(encoded)-1])
					malformed = encoded[:len(encoded)-1] + string(alphabet[last+1])
				} else {
					malformed = encoded[:1] + "\r" + encoded[1:]
				}
				before = strings.Replace(before, line, worktreeOwnerComment+malformed, 1)
				writeFile(t, repo, gitExcludePath, before)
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
				if !errors.As(err, &busy) || !strings.Contains(err.Error(), "In that project, run 'acr realize --project '"+repo+"''") ||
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
			malformedOwner := scenario == "malformed owner prefix" || scenario == "leading-zero inode" ||
				scenario == "nonzero trailing bits" || scenario == "embedded carriage return"
			if malformedOwner && !strings.HasPrefix(got, before) {
				t.Fatalf("collection changed the malformed owner's block: %q", got)
			}
			keepStale := scenario == "marker mismatch" || scenario == "unknown repository" || scenario == "unverified slot" ||
				scenario == "invalid owner identity" || malformedOwner ||
				scenario == "pattern outside scope" ||
				scenario == "invalid commondir" || scenario == "missing backlink"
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

func TestCollectOwnerlessWorktreeExclusions(t *testing.T) {
	for _, scenario := range []string{"removed worktree", "possible nested project", "user negation", "shared info"} {
		t.Run(scenario, func(t *testing.T) {
			repo := t.TempDir()
			initGit(t, repo)
			gcTestGit(t, repo, "-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "seed")
			peer := filepath.Join(t.TempDir(), "peer")
			gcTestGit(t, repo, "worktree", "add", "-q", "--detach", peer)
			layout, err := legacyWorktreeLayout(t.Context(), peer)
			if err != nil {
				t.Fatal(err)
			}
			// A nested scope can still own the block even if its directory
			// is temporarily absent from the registered checkout.
			const prefix = "consumer space/nested/"
			begin, end := ownedExcludeMarkers(layout.worktreeID, prefix)
			const original = "keep-*.local\n"
			before := original + string(begin) + "\n" + gitExcludePattern(prefix+"stale.md") + "\n" + string(end) + "\n"
			caller := repo
			switch scenario {
			case "user negation":
				primary, err := legacyWorktreeLayout(t.Context(), repo)
				if err != nil {
					t.Fatal(err)
				}
				open, close := ownedExcludeMarkers(primary.worktreeID, prefix)
				pattern := gitExcludePattern(prefix + "stale.md")
				before = string(open) + "\n" + pattern + "\n" + string(close) + "\n!" + pattern + "\n" + before
			case "shared info":
				caller = t.TempDir()
				initGit(t, caller)
				info := filepath.Join(caller, ".git", "info")
				if err := os.Rename(info, info+"-original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(layout.info.Path, info); err != nil {
					t.Fatal(err)
				}
			}
			writeFile(t, repo, gitExcludePath, before)
			if scenario == "removed worktree" || scenario == "user negation" {
				gcTestGit(t, repo, "worktree", "remove", peer)
			}

			plan, err := NewEngine().Run(caller, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			after := readFile(t, repo, gitExcludePath)
			if scenario == "removed worktree" {
				if after != original || len(plan.TransactionNotes) != 0 {
					t.Fatalf("expected ownerless block collected, got %q and notes %v", after, plan.TransactionNotes)
				}
				return
			}
			if after != before {
				t.Fatalf("changed a block that must be retained: %q", after)
			}
			exclude := filepath.Join(layout.info.Path, gitExcludeName)
			for _, note := range plan.TransactionNotes {
				if note.Code == "ambiguous_legacy_git_exclusion" && strings.Contains(note.Message, exclude) &&
					strings.Contains(note.Message, string(begin)) && strings.Contains(note.Message, string(end)) &&
					strings.Contains(note.Message, "every registered worktree and nested project") && strings.Contains(note.Message, "no registered owner") {
					return
				}
			}
			t.Fatalf("missing hand-delete diagnostic for %s: %v", exclude, plan.TransactionNotes)
		})
	}
}
