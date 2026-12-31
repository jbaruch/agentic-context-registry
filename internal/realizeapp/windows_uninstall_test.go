package realizeapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// A bare uninstall on Windows lists what is installed, as elsewhere.
func TestWindowsBareUninstallListsInstalledSources(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "agents.yaml"), []byte("schemaVersion: 2\nagents:\n  - codex\nfreshness: none\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewWindowsApplication(nil).Execute(context.Background(), cli.Invocation{Command: cli.CommandUninstall, ProjectDirectory: root})
	var refusal *cli.Error
	if !errors.As(err, &refusal) || refusal.ExitCode != cli.ExitUsage || !strings.Contains(refusal.Message, "No dependencies are installed.") {
		t.Fatalf("bare uninstall = %v", err)
	}
}
