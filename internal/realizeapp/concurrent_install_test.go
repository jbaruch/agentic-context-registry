package realizeapp

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/buildinfo"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// An install that stops because another process changed the project names the
// files it wrote and does not claim that the package is installed.
func TestConcurrentChangeDoesNotReportInstalled(t *testing.T) {
	t.Parallel()
	source, err := filepath.Abs("../../examples/complete")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	settings := []byte("schemaVersion: 2\nagents:\n  - codex\nfreshness: none\n")
	if err := os.WriteFile(filepath.Join(root, "agents.yaml"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	app := NewApplication(nil)
	inner := app.fallback
	app.fallback = cli.ApplicationFunc(func(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
		result, err := inner.Execute(ctx, invocation)
		if err == nil {
			state, loadErr := dependency.LoadState(root)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			state, _, err = dependency.PruneDependency(state, "github:example/complete-plugin")
			if err == nil {
				err = dependency.WriteState(root, state)
			}
		}
		return result, err
	})
	var stdout, stderr bytes.Buffer
	exit := cli.New(&stdout, &stderr, app, buildinfo.Build{}).Run(context.Background(), []string{"install", "file:" + source, "--project", root, "--non-interactive"})
	if exit == 0 || !strings.Contains(stderr.String(), "changed while realization was preparing") || !strings.Contains(stderr.String(), "\nDependency state updated in ") || strings.Contains(stderr.String(), "Installed") {
		t.Fatalf("exit %d: %s%s", exit, &stdout, &stderr)
	}
}
