package migrateapp

import (
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

func declaredSourceApp(t *testing.T, requested string) (*Application, string) {
	t.Helper()
	remote := &integrationGitHub{release: dependency.Release{ID: 7, Tag: "v1.0.0"}, commit: strings.Repeat("7", 40), archive: orphanPackageArchive(t)}
	app := &Application{service: newService(remote), fallback: dependency.NewApplication(remote)}
	root := writeUnmappedConsumer(t)
	target := "github:example/orphan"
	if requested != "" {
		target += "@" + requested
	}
	if _, stderr, exit := runCLI(t, app, "install", target, "--project", root, "--non-interactive"); exit != cli.ExitSuccess || stderr != "" {
		t.Fatalf("seed declaration: exit=%d stderr=%q", exit, stderr)
	}
	// Finalize starts from an applied coexistence migration.
	setup := []string{"migrate", "tessl", "--freshness", "install", "--non-interactive", "--project", root}
	if requested != "" {
		setup = append(setup, "--map", "example/orphan="+target)
	}
	if _, stderr, exit := runCLI(t, app, setup...); exit != cli.ExitSuccess {
		t.Fatalf("coexistence migration: exit=%d stderr=%q", exit, stderr)
	}
	return app, root
}

func TestFinalizeMapsPackageToDeclaredSource(t *testing.T) {
	t.Parallel()
	for _, dryRun := range []bool{true, false} {
		app, root := declaredSourceApp(t, "")
		args := []string{"migrate", "tessl", "--finalize", "--freshness", "install", "--non-interactive", "--json", "--project", root}
		if dryRun {
			args = append(args, "--dry-run")
		}
		stdout, stderr, exit := runCLI(t, app, args...)
		if exit != cli.ExitSuccess || stderr != "" {
			t.Fatalf("dryRun=%t: exit=%d stdout=%q stderr=%q", dryRun, exit, stdout, stderr)
		}
		if !strings.Contains(stdout, `"source":"github:example/orphan"`) || strings.Contains(stdout, "tessl:example/orphan") {
			t.Fatalf("dryRun=%t: plan does not map to the declared source: %s", dryRun, stdout)
		}
		if !dryRun {
			state, err := dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != "github:example/orphan" {
				t.Fatalf("declarations after apply = %#v", state.Project.Dependencies)
			}
		}
	}
}

func TestFinalizeExplicitMapBeatsDeclaredSource(t *testing.T) {
	t.Parallel()
	app, root := declaredSourceApp(t, "v1.0.0")
	args := []string{"migrate", "tessl", "--finalize", "--dry-run", "--freshness", "install", "--non-interactive", "--json", "--project", root}
	if _, _, exit := runCLI(t, app, args...); exit != cli.ExitConflict {
		t.Fatalf("pin mismatch without a map: exit=%d, want conflict", exit)
	}
	stdout, stderr, exit := runCLI(t, app, append(args, "--map", "example/orphan=github:example/orphan@v1.0.0")...)
	if exit != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, `"origin":"cli"`) {
		t.Fatalf("explicit map: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
	}
}

func TestFinalizeDeclaredSourcePinMismatchSuggestsExactMap(t *testing.T) {
	t.Parallel()
	app, root := declaredSourceApp(t, "v1.0.0")
	args := []string{"migrate", "tessl", "--finalize", "--dry-run", "--freshness", "install", "--non-interactive", "--project", root}
	_, stderr, exit := runCLI(t, app, args...)
	if exit != cli.ExitConflict || !strings.Contains(stderr, "--map example/orphan=github:example/orphan@v1.0.0") {
		t.Fatalf("exit=%d stderr=%q", exit, stderr)
	}
}
