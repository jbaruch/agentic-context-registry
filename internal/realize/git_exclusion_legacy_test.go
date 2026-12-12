package realize

import (
	"errors"
	"os"
	"testing"
)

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
