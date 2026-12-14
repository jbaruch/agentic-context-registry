package publishapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
)

func TestValidateSurfacesGitFailuresInsteadOfWalkingEverything(t *testing.T) {
	root, _ := ignoredFilesRepository(t)
	config, err := os.OpenFile(filepath.Join(root, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := config.WriteString("[core\n"); err != nil {
		t.Fatal(err)
	}
	if err := config.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = validatePackage(context.Background(), root)
	var failure *cli.Error
	if err == nil || !errors.As(err, &failure) || failure.Code != publish.CodeGitAccess {
		t.Fatalf("validate error = %v, want git_access_failed from the Git failure", err)
	}
}
