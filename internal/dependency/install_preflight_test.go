package dependency

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestInstallReportsRefusalAndPackageCleanupFailure(t *testing.T) {
	const cleanupFailure = "permission denied removing temporary package"
	check := func(ctx context.Context, _ *os.Root, _ *Project, _ []adapter.Package, _ cli.Command, _ []byte) error {
		preflight := ctx.Value(installPreflightKey{}).(*installPreflight)
		preflight.cleanups = append(preflight.cleanups, func() error { return errors.New(cleanupFailure) })
		return cli.NewActionableError(cli.Error{Code: "realization_failed", ExitCode: cli.ExitOperational,
			Message: "agent selection refused", TextMessage: "Agent selection refused. Run acr init."})
	}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			project := t.TempDir()
			if err := os.WriteFile(filepath.Join(project, ProjectFilename), []byte("schemaVersion: 1\nagents: [codex]\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			runner := cli.New(&stdout, &stderr, NewApplicationWithPreflight(nil, check), cli.Build{})
			args := []string{"install", "--project", project}
			if format == "json" {
				args = append(args, "--json")
			}
			if code := runner.Run(t.Context(), args); code != cli.ExitOperational {
				t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
			}
			if format == "json" {
				var envelope struct {
					Error struct{ Code, Message string }
				}
				if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil {
					t.Fatal(err)
				}
				if envelope.Error.Code != "realization_failed" || !strings.Contains(envelope.Error.Message, "agent selection refused") || !strings.Contains(envelope.Error.Message, cleanupFailure) {
					t.Fatalf("incomplete refusal: %s", stderr.String())
				}
			} else if !strings.Contains(stderr.String(), "Agent selection refused. Run acr init.") || !strings.Contains(stderr.String(), cleanupFailure) {
				t.Fatalf("incomplete refusal: %s", stderr.String())
			}
		})
	}
}
