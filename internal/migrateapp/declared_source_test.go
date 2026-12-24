package migrateapp

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

func declaredSourceApp(t *testing.T, local bool) (*Application, string) {
	t.Helper()
	remote := &integrationGitHub{release: dependency.Release{ID: 7, Tag: "v1.0.0"}, commit: strings.Repeat("7", 40), archive: orphanPackageArchive(t)}
	app := &Application{service: newService(remote), fallback: dependency.NewApplication(remote)}
	root := writeUnmappedConsumer(t)
	target := "github:example/orphan"
	if local {
		target = "./package"
		for name, content := range map[string]string{
			"agent-plugin.yaml": "schemaVersion: 1\nname: example/orphan\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/orphan\nartifacts:\n  rules:\n    - id: always\n      path: rules/always.md\n      activation:\n        mode: always\n",
			"rules/always.md":   "Always.\n",
		} {
			writeFile(t, filepath.Join(root, "package"), name, []byte(content), 0o644)
		}
	}
	if _, stderr, exit := runCLI(t, app, "install", target, "--project", root, "--non-interactive"); exit != cli.ExitSuccess || (!local && stderr != "") {
		t.Fatalf("seed declaration: exit=%d stderr=%q", exit, stderr)
	}
	if local {
		return app, root
	}
	// Finalize starts from an applied coexistence migration.
	if _, stderr, exit := runCLI(t, app, "migrate", "tessl", "--freshness", "install", "--non-interactive", "--project", root); exit != cli.ExitSuccess {
		t.Fatalf("coexistence migration: exit=%d stderr=%q", exit, stderr)
	}
	return app, root
}

func TestFinalizeMapsPackageToDeclaredSource(t *testing.T) {
	t.Parallel()
	for _, dryRun := range []bool{true, false} {
		app, root := declaredSourceApp(t, false)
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

// A local row has no source to adopt: mapping it would drop its path and
// break the rebuilt declaration, so migrate and finalize must give the --map remedy.
func TestFinalizeLeavesLocalDeclarationUnmapped(t *testing.T) {
	t.Parallel()
	for _, dryRun := range []bool{true, false} {
		app, root := declaredSourceApp(t, true)
		args := []string{"migrate", "tessl", "--freshness", "install", "--non-interactive", "--project", root}
		if dryRun {
			args = append(args, "--dry-run")
		}
		_, stderr, exit := runCLI(t, app, args...)
		if exit == cli.ExitSuccess || strings.Contains(stderr, "migrate_failed") || !strings.Contains(stderr, "--map") {
			t.Fatalf("dryRun=%t: exit=%d stderr=%q, want the --map remedy", dryRun, exit, stderr)
		}
	}
}
