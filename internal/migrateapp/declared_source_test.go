package migrateapp

import (
	"os"
	"path/filepath"
	"reflect"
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
	target := "github:example/orphan@v1.0.0"
	if local {
		target = "./package"
		// A local install records an authorization under the state home.
		t.Setenv("ACR_STATE_HOME", t.TempDir())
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
	// Finalize starts from an applied coexistence migration.
	if _, stderr, exit := runCLI(t, app, "migrate", "tessl", "--freshness", "install", "--non-interactive", "--project", root); exit != cli.ExitSuccess {
		t.Fatalf("coexistence migration: exit=%d stderr=%q", exit, stderr)
	}
	return app, root
}

func TestFinalizeMapsPackageToDeclaredSource(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		extra []string
	}{{name: "default"}, {name: "vendor-unmapped", extra: []string{"--vendor-unmapped"}}} {
		for _, dryRun := range []bool{true, false} {
			app, root := declaredSourceApp(t, false)
			args := append([]string{"migrate", "tessl", "--finalize", "--freshness", "install", "--non-interactive", "--project", root}, test.extra...)
			if dryRun {
				args = append(args, "--dry-run")
			}
			stdout, stderr, exit := runCLI(t, app, args...)
			const line = `Mapped "example/orphan" → "github:example/orphan" (declared in agents.yaml)`
			if exit != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, line) || strings.Contains(stdout, "tessl:example/orphan") || strings.Contains(stdout, "vendor:example/orphan") {
				t.Fatalf("%s dryRun=%t: exit=%d stdout=%q stderr=%q", test.name, dryRun, exit, stdout, stderr)
			}
			if !dryRun {
				state, err := dependency.LoadState(root)
				if err != nil {
					t.Fatal(err)
				}
				if len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != "github:example/orphan" || state.Project.Dependencies[0].Requested != "v1.0.0" {
					t.Fatalf("%s: declarations after apply = %#v", test.name, state.Project.Dependencies)
				}
			}
		}
	}
}

// A declared local row maps whole: its path survives the coexistence
// migration, and finalize stops on its missing-in-acr difference without touching it.
func TestFinalizeKeepsLocalDeclarationPath(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		app, root := declaredSourceApp(t, true)
		args := []string{"migrate", "tessl", "--finalize", "--freshness", "install", "--non-interactive", "--project", root}
		if dryRun {
			args = append(args, "--dry-run")
		}
		_, stderr, exit := runCLI(t, app, args...)
		const line = `Mapped "example/orphan" → "github:example/orphan" (declared in agents.yaml, path "package")`
		if exit != cli.ExitConflict || !strings.Contains(stderr, "blocked by 1 condition(s): effective-diff") || !strings.Contains(stderr, "missing-in-acr") || !strings.Contains(stderr, line) {
			t.Fatalf("dryRun=%t: exit=%d stderr=%q", dryRun, exit, stderr)
		}
		state, err := dependency.LoadState(root)
		if err != nil {
			t.Fatal(err)
		}
		deps := state.Project.Dependencies
		if len(deps) != 1 || deps[0].Source != "github:example/orphan" || deps[0].Requested != dependency.RequestedLocal || deps[0].Path != "./package" && deps[0].Path != "package" {
			t.Fatalf("dryRun=%t: declarations = %#v", dryRun, deps)
		}
	}
}

func TestRecoverDeclaredLocalDuringMigration(t *testing.T) {
	app, root := declaredSourceApp(t, true)
	lock := filepath.Join(root, dependency.LockFilename)
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	args := []string{"migrate", "tessl", "--project", root, "--non-interactive"}
	before := hashTreeWithModes(t, root)
	out, stderr, exit := runCLI(t, app, append(args, "--dry-run")...)
	if exit != 0 || !strings.Contains(out, "Would rebuild .agents/registry.lock") || !reflect.DeepEqual(before, hashTreeWithModes(t, root)) {
		t.Fatalf("preview: %d %s %s", exit, out, stderr)
	}
	out, stderr, exit = runCLI(t, app, args...)
	state, err := dependency.LoadState(root)
	if exit != 0 || err != nil || len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Requested != dependency.RequestedLocal || !strings.Contains(out, "Rebuilt .agents/registry.lock") {
		t.Fatalf("recovery: %d %s %s %v", exit, out, stderr, err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	_, stderr, exit = runCLI(t, app, args...)
	if exit == 0 || !strings.Contains(stderr, "acr install ./package") {
		t.Fatalf("copied declaration: %d %s", exit, stderr)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("unauthorized lock: %v", err)
	}
}
