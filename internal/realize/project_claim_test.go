package realize

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestProjectClaimReleaseAllowsSuccessorWithDuplicatedDescriptor(t *testing.T) {
	project := t.TempDir()
	claim, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := claim.Close(); err != nil {
			t.Error(err)
		}
	})
	// A concurrent fork can temporarily keep a copy open until exec.
	copyFD, err := syscall.Dup(int(claim.directory.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(copyFD)
	t.Cleanup(func() {
		if err := syscall.Close(copyFD); err != nil {
			t.Error(err)
		}
	})
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
	successor, err := ClaimProject(project)
	if err != nil {
		t.Fatalf("released claim still barred a successor: %v", err)
	}
	if err := successor.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestProjectClaimRefusesReplacedDirectory(t *testing.T) {
	project := filepath.Join(t.TempDir(), "project")
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	claim, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := claim.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := os.Rename(project, project+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(project, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := claim.Recover(t.Context()); !errors.Is(err, errTransactionClaimChanged) {
		t.Fatalf("recovery accepted a replaced project: %v", err)
	}
	if _, err := NewEngine().ApplyClaimed(t.Context(), claim, testLedger(), Ledger{}, nil, nil, nil); !errors.Is(err, errTransactionClaimChanged) {
		t.Fatalf("apply accepted a replaced project: %v", err)
	}
	if entries, err := os.ReadDir(project); err != nil || len(entries) != 0 {
		t.Fatalf("refused calls left entries %v: %v", entries, err)
	}
}

func TestConvergedApplyRequiresSharedGitClaim(t *testing.T) {
	project := t.TempDir()
	initGit(t, project)
	root, err := OpenProjectRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	layout, err := requireGitLayout(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	var sibling gitExclusionClaim
	if err := sibling.lock(root, layout); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sibling.close(); err != nil {
			t.Error(err)
		}
	})
	claim, err := ClaimProject(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := claim.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := claim.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, err = NewEngine().ApplyClaimed(t.Context(), claim, testLedger(), Ledger{}, nil, nil, nil)
	var busy *TransactionBusyError
	if !errors.As(err, &busy) || busy.Path != gitExclusionMetadata {
		t.Fatalf("converged apply accepted a competing Git exclusion lock: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(project, ".agents")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused project created a journal claim: %v", err)
	}
}
