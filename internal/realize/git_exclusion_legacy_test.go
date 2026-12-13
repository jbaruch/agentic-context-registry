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

func TestLegacyJournalPublishIgnoresUnreadableAncestorGit(t *testing.T) {
	skipWhenPermissionsDoNotBind(t)
	outer := t.TempDir()
	initGit(t, outer)
	nested := filepath.Join(outer, "nested")
	initGit(t, nested)
	makeGitDirectorySearchOnly(t, filepath.Join(outer, ".git"))
	project, err := os.OpenRoot(nested)
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	if err := CommitSelectedInstall(t.Context(), project, false, selectedInstallTestEdits(t, project)); err != nil {
		t.Fatalf("ancestor Git metadata blocked local journal publication: %v", err)
	}
}

func TestLegacyRetirementRechecksWorktreesBeforeWrite(t *testing.T) {
	t.Run("added", func(t *testing.T) { testRegistrationChange(t, false) })
	t.Run("replaced", func(t *testing.T) { testRegistrationChange(t, true) })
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
		before += string(begin) + "\n/generated.txt\n" + string(end) + "\n"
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

func TestLegacyRetirementProbeDefersOwnedEdit(t *testing.T) {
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
	_, after, _, _, err := state.planExcludeRewrite(t.Context(), probe.root, gitExcludeName, []string{"generated.txt"}, &probe)
	if err != nil || !strings.Contains(string(after), legacyGenerated) || !strings.Contains(string(after), worktreeExcludeBegin) {
		t.Fatalf("probe should propose only the owned edit: %q, %v", after, err)
	}
}

func TestLegacyRetirementPreservesEditDuringRelist(t *testing.T) {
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

func TestLegacyScanChecksDistinctGitCaseVariant(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	layout, err := legacyWorktreeLayout(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	variant := filepath.Join(dir, ".GIT")
	err = os.Mkdir(variant, 0o755)
	alias := errors.Is(err, os.ErrExist)
	if err != nil && !alias {
		t.Fatal(err)
	}
	writeFile(t, variant, "nested/.agents", "unverifiable")
	if err := inspectWorktreeJournals(t.Context(), dir, layout); (err == nil) != alias {
		t.Fatalf(".GIT aliases metadata = %t, scan error = %v", alias, err)
	}
}

func TestLegacyRetirementDefersUnreadablePeerMetadata(t *testing.T) {
	skipWhenPermissionsDoNotBind(t)
	main := t.TempDir()
	initGit(t, main)
	if out, err := exec.Command("git", "-C", main, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "--allow-empty", "-qm", "Seed").CombinedOutput(); err != nil {
		t.Fatalf("seed: %v: %s", err, out)
	}
	peer := filepath.Join(t.TempDir(), "peer")
	if out, err := exec.Command("git", "-C", main, "worktree", "add", "--detach", peer).CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v: %s", err, out)
	}
	marker := filepath.Join(main, ".git")
	makeGitDirectorySearchOnly(t, marker)
	layout, err := legacyWorktreeLayout(t.Context(), main)
	if err != nil {
		t.Fatalf("Git must still be able to verify the peer: %v", err)
	}
	begin, end := ownedExcludeMarkers(layout.worktreeID, "")
	before := legacyGenerated + string(begin) + "\n/generated.txt\n" + string(end) + "\n"
	writeFile(t, main, gitExcludePath, before)

	intent := testIntent("generated.txt", "managed\n", OwnershipGenerated)
	plan, err := NewEngine().Run(peer, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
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

func TestLegacyScanChecksNestedMetadataNames(t *testing.T) {
	for _, name := range []string{"fixtures/.git/example", "fixtures/.AGENTS/.acr-transactions/example"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			initGit(t, dir)
			layout, err := legacyWorktreeLayout(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, dir, name+"/.agents", "unverifiable")
			if err := inspectWorktreeJournals(t.Context(), dir, layout); err == nil {
				t.Fatal("missed nested project")
			}
		})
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

func TestLegacyScanStopsAtJournalEntry(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	layout, err := legacyWorktreeLayout(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "nested/"+transactionDirectory+"/pending/manifest.json", "invalid JSON")
	if err := inspectWorktreeJournals(t.Context(), dir, layout); err == nil || err.Error() != "pending worktree journal" {
		t.Fatalf("expected deferral before manifest decoding, got %v", err)
	}
}

func TestLegacyRetirementDefersOmittedRegistration(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	writeFile(t, dir, gitExcludePath, legacyGenerated)
	// Without a readable gitdir backlink Git silently omits this slot.
	writeFile(t, dir, ".git/worktrees/peer/HEAD", "ref: refs/heads/peer\n")
	intent := testIntent("generated.txt", "managed\n", OwnershipGenerated)
	plan, err := NewEngine().Run(dir, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if after := readFile(t, dir, gitExcludePath); !strings.HasPrefix(after, legacyGenerated) || !strings.Contains(after, worktreeExcludeBegin) {
		t.Fatalf("expected legacy and owned blocks, got %q", after)
	}
	if !slices.ContainsFunc(plan.TransactionNotes, func(note TransactionNote) bool {
		return note.Code == "ambiguous_legacy_git_exclusion"
	}) {
		t.Fatalf("missing legacy exclusion notice: %v", plan.TransactionNotes)
	}
}
