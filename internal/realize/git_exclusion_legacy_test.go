package realize

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const legacyGenerated = excludeBegin + "\n/generated.txt\n" + excludeEnd + "\n"

func TestLegacyRetirementRechecksWorktreesBeforeWrite(t *testing.T) {
	for _, cause := range []string{"added", "replaced", "probe", "edited during relist"} {
		t.Run(cause, func(t *testing.T) {
			switch cause {
			case "added", "replaced":
				testRegistrationChange(t, cause == "replaced")
			case "probe":
				dir := t.TempDir()
				initGit(t, dir)
				writeFile(t, dir, gitExcludePath, legacyGenerated)
				project, err := os.OpenRoot(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer project.Close()
				state, err := inspectGit(t.Context(), project, gitIndexOperation)
				if err != nil {
					t.Fatal(err)
				}
				probe := gitExclusionClaim{probeOnly: true}
				if err := probe.acquire(t.Context(), project, state.layout, ""); err != nil {
					t.Fatal(err)
				}
				defer probe.close()
				_, after, _, _, err := state.planExcludeRewrite(t.Context(), probe.root, gitExcludeName, []string{"generated.txt"}, &probe, true)
				if err != nil || !strings.Contains(string(after), legacyGenerated) || !strings.Contains(string(after), worktreeExcludeBegin) {
					t.Fatalf("probe should propose only the owned edit: %q, %v", after, err)
				}
			case "edited during relist":
				dir := t.TempDir()
				root, err := os.OpenRoot(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				writeFile(t, dir, gitExcludeName, legacyGenerated)
				before, err := snapshotFile(root, gitExcludeName)
				if err != nil {
					t.Fatal(err)
				}
				claim := gitExclusionClaim{root: root, checkWorktrees: func() error {
					return root.WriteFile(gitExcludeName, []byte("user edit\n"), 0o644)
				}}
				err = applyGitExclusion(root, "test", &claim, gitExcludeName, nil, 0o644, &gitExclusionChange{before: before})
				if err == nil || readFile(t, dir, gitExcludeName) != "user edit\n" {
					t.Fatalf("lost concurrent edit: %v", err)
				}
			}
		})
	}
}

func testRegistrationChange(t *testing.T, replace bool) {
	dir := t.TempDir()
	initGit(t, dir)
	if out, err := exec.Command("git", "-C", dir, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "--allow-empty", "-qm", "Seed").CombinedOutput(); err != nil {
		t.Fatalf("seed: %v: %s", err, out)
	}
	peer := filepath.Join(t.TempDir(), "peer")
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", dir, "worktree"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("worktree %v: %v: %s", args, err, out)
		}
	}
	before := legacyGenerated
	if replace {
		git("add", "--detach", peer)
		layout, err := legacyWorktreeLayout(t.Context(), peer)
		if err != nil {
			t.Fatal(err)
		}
		begin, end := ownedExcludeMarkers(layout.worktreeID, "")
		before += string(begin) + "\n" + encodeWorktreeOwner(layout.worktreeID, "", layout.exclusionRepositoryID()) + "\n/generated.txt\n" + string(end) + "\n"
	}
	writeFile(t, dir, gitExcludePath, before)
	original := transactionID
	t.Cleanup(func() { transactionID = original })
	transactionID = func() (string, error) {
		if replace {
			git("remove", peer)
		}
		git("add", "--detach", peer)
		return "registration-change", nil
	}
	intent := testIntent("generated.txt", "managed\n", OwnershipGenerated)
	_, err := NewEngine().Run(dir, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "worktree registrations changed") || readFile(t, dir, gitExcludePath) != before {
		t.Fatalf("expected retirement rollback after registration change, got %v, exclude %q", err, readFile(t, dir, gitExcludePath))
	}
}

func TestLegacyScanChecksDistinctGitCaseVariant(t *testing.T) {
	for _, fixture := range []struct {
		name, path, want string
	}{
		{"case-variant Git directory", ".GIT/nested/.agents", "non-directory .agents"},
		{"folded journal entry", "nested/.AGENTS/.ACR-TRANSACTIONS/pending/manifest.json", "pending worktree journal"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			dir := t.TempDir()
			initGit(t, dir)
			layout, err := legacyWorktreeLayout(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			aliasesGit := false
			if fixture.name == "case-variant Git directory" {
				err := os.Mkdir(filepath.Join(dir, ".GIT"), 0o755)
				aliasesGit = errors.Is(err, os.ErrExist)
				if err != nil && !aliasesGit {
					t.Fatal(err)
				}
			}
			writeFile(t, dir, fixture.path, "unverifiable")
			err = inspectWorktreeJournals(t.Context(), dir, layout)
			if aliasesGit {
				if err != nil {
					t.Fatalf("scan entered verified Git metadata: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), fixture.want) {
				t.Fatalf("scan = %v, want %q", err, fixture.want)
			}
		})
	}
}

func TestLegacyRetirementDefersUnreadablePeerMetadata(t *testing.T) {
	for _, fixture := range []struct {
		name    string
		omitted bool
	}{
		{"visible peer with unreadable metadata", false},
		{"registration omitted by Git", true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			main := t.TempDir()
			initGit(t, main)
			before, project := legacyGenerated, main
			if fixture.omitted {
				// Without the gitdir backlink Git omits this registration.
				writeFile(t, main, ".git/worktrees/peer/HEAD", "ref: refs/heads/peer\n")
			} else {
				skipWhenPermissionsDoNotBind(t)

				if out, err := exec.Command("git", "-C", main, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "--allow-empty", "-qm", "Seed").CombinedOutput(); err != nil {
					t.Fatalf("seed: %v: %s", err, out)
				}
				project = filepath.Join(t.TempDir(), "peer")
				if out, err := exec.Command("git", "-C", main, "worktree", "add", "--detach", project).CombinedOutput(); err != nil {
					t.Fatalf("worktree add: %v: %s", err, out)
				}
				marker := filepath.Join(main, ".git")
				makeGitDirectorySearchOnly(t, marker)
				layout, err := legacyWorktreeLayout(t.Context(), main)
				if err != nil {
					t.Fatalf("Git must still be able to verify the peer: %v", err)
				}
				begin, end := ownedExcludeMarkers(layout.worktreeID, "")
				before += string(begin) + "\n" + encodeWorktreeOwner(layout.worktreeID, "", layout.exclusionRepositoryID()) + "\n/generated.txt\n" + string(end) + "\n"
			}

			writeFile(t, main, gitExcludePath, before)

			intent := testIntent("generated.txt", "managed\n", OwnershipGenerated)
			plan, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
			if err != nil {
				t.Fatalf("realize with unreadable peer metadata: %v", err)
			}
			if after := readFile(t, main, gitExcludePath); !strings.HasPrefix(after, before) || after == before {
				t.Fatalf("expected legacy block and new owned block, got %q", after)
			}
			if !slices.ContainsFunc(plan.TransactionNotes, func(note TransactionNote) bool {
				return note.Code == "ambiguous_legacy_git_exclusion"
			}) {
				t.Fatalf("missing legacy exclusion notice: %v", plan.TransactionNotes)
			}
		})
	}
}

func makeGitDirectorySearchOnly(t *testing.T, directory string) {
	t.Helper()
	if err := os.Chmod(directory, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(directory, 0o755); err != nil {
			t.Error(err)
		}
	})
	file, err := os.Open(directory)
	if err == nil {
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		t.Skip("chmod did not prevent opening the Git directory")
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
}

func TestLegacyWorktreeLayoutIgnoresRepositoryOverrides(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	initGit(t, dir)
	initGit(t, other)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", dir)
	layout, err := legacyWorktreeLayout(t.Context(), dir)
	if err != nil || filepath.Base(filepath.Dir(layout.private.Path)) != filepath.Base(dir) {
		t.Fatalf("private directory = %s, %v", layout.private.Path, err)
	}
}

func TestLegacyRetirementDropsStalePatterns(t *testing.T) {
	repo := t.TempDir()
	initGit(t, repo)
	gcTestGit(t, repo, "-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "seed")
	peer := filepath.Join(t.TempDir(), "peer")
	gcTestGit(t, repo, "worktree", "add", "-q", "--detach", peer)
	writeFile(t, repo, gitExcludePath, excludeBegin+"\n/generated.txt\n/obsolete.txt\n"+excludeEnd+"\n")

	apply := func(project string) Plan {
		t.Helper()
		intent := testIntent("generated.txt", "managed\n", OwnershipGenerated)
		plan, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	apply(peer)
	if got := readFile(t, repo, gitExcludePath); !strings.Contains(got, "/obsolete.txt\n") {
		t.Fatalf("legacy block retired before the primary worktree had an owned block: %q", got)
	}
	withOwner := readFile(t, repo, gitExcludePath)
	_, peerBlock, _ := strings.Cut(withOwner, worktreeExcludeBegin)
	owner := gcTestOwnerLine(t, peerBlock, "/generated.txt")
	writeFile(t, repo, gitExcludePath, strings.Replace(withOwner, owner+"\n", "", 1))
	plan := apply(repo)
	if !strings.Contains(readFile(t, repo, gitExcludePath), "/obsolete.txt\n") || len(plan.TransactionNotes) == 0 {
		t.Fatal("retired the legacy block using a peer block without its v2 owner")
	}
	plan = apply(peer)
	if got := readFile(t, repo, gitExcludePath); strings.Contains(got, "/obsolete.txt\n") || strings.Count(got, "/generated.txt\n") != 2 {
		t.Fatalf("expected only the two worktree blocks, got %q", got)
	}
	if len(plan.TransactionNotes) != 0 {
		t.Fatalf("unexpected retirement notes: %v", plan.TransactionNotes)
	}
	// Git recognizes a negation after the initial UTF-8 BOM.
	before := "\ufeff!/generated.txt\n" + legacyGenerated + readFile(t, repo, gitExcludePath)
	writeFile(t, repo, gitExcludePath, before)
	plan = apply(repo)
	if readFile(t, repo, gitExcludePath) != before || len(plan.TransactionNotes) == 0 {
		t.Fatal("retired the legacy block in an exclude file with a negation")
	}
}

func TestRetainExclusionsWhenOwnedRewriteRemovesNegation(t *testing.T) {
	repo := t.TempDir()
	initGit(t, repo)
	gcTestGit(t, repo, "-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "seed")
	peer := filepath.Join(t.TempDir(), "peer")
	gcTestGit(t, repo, "worktree", "add", "-q", "--detach", peer)
	linked, err := legacyWorktreeLayout(t.Context(), peer)
	if err != nil {
		t.Fatal(err)
	}
	gcTestGit(t, repo, "worktree", "remove", peer)
	primary, err := legacyWorktreeLayout(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	staleBegin, staleEnd := ownedExcludeMarkers(linked.worktreeID, "")
	stale := string(staleBegin) + "\n/stale.txt\n" + string(staleEnd) + "\n"
	begin, end := ownedExcludeMarkers(primary.worktreeID, "")
	owner := encodeWorktreeOwner(primary.worktreeID, "", primary.exclusionRepositoryID())
	want := legacyGenerated + stale + string(begin) + "\n" + owner + "\n/generated.txt\n" + string(end) + "\n"
	before := strings.Replace(want, owner+"\n", owner+"\n!/user-local.txt\n", 1)
	writeFile(t, repo, gitExcludePath, before)

	intent := testIntent("generated.txt", "managed\n", OwnershipGenerated)
	plan, err := NewEngine().Run(repo, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, repo, gitExcludePath); got != want {
		t.Errorf("expected both stale blocks retained and the primary block rewritten, got %q", got)
	}
	for _, marker := range []string{excludeBegin, string(staleBegin)} {
		if !slices.ContainsFunc(plan.TransactionNotes, func(note TransactionNote) bool {
			return note.Code == "ambiguous_legacy_git_exclusion" && strings.Contains(note.Message, "'"+marker+"'")
		}) {
			t.Errorf("missing retention warning for %s: %v", marker, plan.TransactionNotes)
		}
	}
}
