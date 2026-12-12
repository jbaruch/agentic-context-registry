package realize

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const legacyGenerated = excludeBegin + "\n/generated.txt\n" + excludeEnd + "\n"

func TestLegacyRetirementBlocksSelectedInstall(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	var claim gitExclusionClaim
	if err := claim.guardWorktree(dir, true); err != nil {
		t.Fatal(err)
	}
	defer claim.close()
	nested := filepath.Join(dir, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", dir)
	project, err := os.OpenRoot(nested)
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	err = CommitSelectedInstall(t.Context(), project, false, selectedInstallTestEdits(t, project))
	var busy *TransactionBusyError
	if !errors.As(err, &busy) || busy.Path != legacyExclusionClaimLabel {
		t.Fatalf("install during retirement = %v, want retirement guard contention", err)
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

func TestLegacyGuardPhysicalPaths(t *testing.T) {
	outer := t.TempDir()
	dir := filepath.Join(outer, "checkout")
	initGit(t, dir)
	alias := filepath.Join(outer, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	var claim gitExclusionClaim
	defer claim.close()
	if err := claim.guardWorktree(alias, true); err != nil {
		t.Fatal(err)
	}
	project, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	if err := claim.guardJournal(project); err != nil {
		t.Errorf("reusing guard through alias: %v", err)
	}
	if err := os.Symlink(dir, filepath.Join(outer, ".git")); err != nil {
		t.Fatal(err)
	}
	var publisher gitExclusionClaim
	defer publisher.close()
	if err := publisher.guardWorktree(outer, false); err != nil {
		t.Errorf("unrelated outer symlink blocked publication: %v", err)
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

func TestLegacyRetirementReportsUnavailableGuard(t *testing.T) {
	skipWhenPermissionsDoNotBind(t)
	dir := t.TempDir()
	initGit(t, dir)
	writeFile(t, dir, gitExcludePath, legacyGenerated)
	marker := filepath.Join(dir, ".git")
	if err := os.Chmod(marker, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(marker, 0o755); err != nil {
			t.Error(err)
		}
	})
	layout, err := legacyWorktreeLayout(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	claim := gitExclusionClaim{}
	defer claim.close()
	state := gitContext{layout: layout}
	after, _, _, err := state.rewriteExclude([]byte(legacyGenerated), []string{"generated.txt"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = state.retireLegacyExclude(t.Context(), &claim, after, 0)
	var unavailable *TransactionLockUnavailableError
	if !errors.As(err, &unavailable) || readFile(t, dir, gitExcludePath) != legacyGenerated {
		t.Fatalf("expected unavailable guard and no exclusion edit, got %v", err)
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
