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
	project, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	layout, err := discoverGitLayout(t.Context(), project)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := lockLegacyExclusion(project, layout, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	err = CommitSelectedInstall(t.Context(), project, false, selectedInstallTestEdits(t, project))
	var busy *TransactionBusyError
	if !errors.As(err, &busy) || busy.Path != legacyExclusionClaimLabel {
		t.Fatalf("install during retirement = %v, want retirement guard contention", err)
	}
}

func TestLegacyRetirementRechecksWorktreesBeforeWrite(t *testing.T) {
	dir := t.TempDir()
	initGit(t, dir)
	if out, err := exec.Command("git", "-C", dir, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "--allow-empty", "-qm", "Seed").CombinedOutput(); err != nil {
		t.Fatalf("seed: %v: %s", err, out)
	}
	writeFile(t, dir, gitExcludePath, legacyGenerated)
	original := transactionID
	t.Cleanup(func() { transactionID = original })
	transactionID = func() (string, error) {
		if out, err := exec.Command("git", "-C", dir, "worktree", "add", "--detach", filepath.Join(t.TempDir(), "peer")).CombinedOutput(); err != nil {
			t.Fatalf("add worktree: %v: %s", err, out)
		}
		return "registration-change", nil
	}
	intent := testIntent("generated.txt", "managed\n", OwnershipGenerated)
	_, err := NewEngine().Run(dir, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "worktree registrations changed") || readFile(t, dir, gitExcludePath) != legacyGenerated {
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
	_, after, _, _, err := state.planExcludeRewrite(t.Context(), project, probe.root, gitExcludeName, []string{"generated.txt"}, &probe)
	if err != nil || !strings.Contains(string(after), legacyGenerated) || !strings.Contains(string(after), worktreeExcludeBegin) {
		t.Fatalf("probe should propose only the owned edit: %q, %v", after, err)
	}
}
