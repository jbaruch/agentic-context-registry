package migrateapp

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/lockpolicy"
	"github.com/jbaruch/agentic-context-registry/internal/publishapp"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
	"github.com/jbaruch/agentic-context-registry/internal/setupapp"
	"go.yaml.in/yaml/v4"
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
			path := filepath.Join(root, dependency.ProjectFilename)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			authored := append([]byte("# maintained by the owner\ntrack_realized: false\n"), original...)
			writeFile(t, root, dependency.ProjectFilename, authored, 0o644)
			args := append([]string{"migrate", "tessl", "--finalize", "--freshness", "install", "--non-interactive", "--project", root}, test.extra...)
			if dryRun {
				args = append(args, "--dry-run")
			}
			stdout, stderr, exit := runCLI(t, app, args...)
			const line = `Mapped "example/orphan" → "github:example/orphan" (declared in agents.yaml)`
			if exit != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, line) || strings.Contains(stdout, "tessl:example/orphan") || strings.Contains(stdout, "vendor:example/orphan") {
				t.Fatalf("%s dryRun=%t: exit=%d stdout=%q stderr=%q", test.name, dryRun, exit, stdout, stderr)
			}
			assertFileBytes(t, path, authored)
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

func TestMissingLocalLockProtectsEdits(t *testing.T) {
	app, root := declaredSourceApp(t, true)
	path := filepath.Join(root, "CLAUDE.md")
	content, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(content), "Always.") {
		t.Fatalf("managed rule: %s %v", content, err)
	}
	writeFile(t, root, "CLAUDE.md", []byte(strings.Replace(string(content), "Always.", "Handwritten edit.", 1)), 0644)
	if err := os.Remove(filepath.Join(root, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	before := hashTreeWithModes(t, root)
	for _, mode := range []string{"preview", "apply"} {
		args := []string{"migrate", "tessl", "--project", root, "--non-interactive"}
		if mode == "preview" {
			args = append(args, "--dry-run")
		}
		_, stderr, exit := runCLI(t, app, args...)
		if exit != cli.ExitConflict || !strings.Contains(stderr, "CLAUDE.md") || !reflect.DeepEqual(before, hashTreeWithModes(t, root)) {
			t.Fatalf("edited rule %s: %d %s", mode, exit, stderr)
		}
	}
	// Without a receipt, the proposed managed bytes are the remaining proof.
	if err := os.Remove(filepath.Join(root, ".agents", ".acr-applied.json")); err != nil {
		t.Fatal(err)
	}
	before = hashTreeWithModes(t, root)
	_, diag, code := runCLI(t, app, "migrate", "tessl", "--project", root, "--non-interactive")
	if code != cli.ExitConflict || !strings.Contains(diag, "CLAUDE.md") || !reflect.DeepEqual(before, hashTreeWithModes(t, root)) {
		t.Fatalf("edited rule without receipt: %d %s", code, diag)
	}
	writeFile(t, root, "CLAUDE.md", content, 0644)
	before = hashTreeWithModes(t, root)
	args := []string{"migrate", "tessl", "--project", root, "--non-interactive"}
	out, stderr, exit := runCLI(t, app, append(args, "--dry-run")...)
	if exit != 0 || !strings.Contains(out, "Would rebuild .agents/registry.lock") || !reflect.DeepEqual(before, hashTreeWithModes(t, root)) {
		t.Fatalf("preview: %d %s %s", exit, out, stderr)
	}
	out, stderr, exit = runCLI(t, app, args...)
	state, err := dependency.LoadState(root)
	if exit != 0 || err != nil || len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Requested != dependency.RequestedLocal || !strings.Contains(out, "Rebuilt .agents/registry.lock") {
		t.Fatalf("authorized recovery: %d %s %s %v", exit, out, stderr, err)
	}
	if err := os.Remove(filepath.Join(root, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	before = hashTreeWithModes(t, root)
	t.Chdir(root)
	_, stderr, exit = runCLI(t, app, "migrate", "tessl", "--non-interactive")
	requireCommandLine(t, stderr, "migrate", "tessl", "--non-interactive")
	if exit != cli.ExitOperational || !strings.Contains(stderr, "\nacr install file:package --lock-only --project '"+root+"'\nacr install --project '"+root+"'\n") || !reflect.DeepEqual(before, hashTreeWithModes(t, root)) {
		t.Fatalf("copied declaration: %d %s", exit, stderr)
	}
	app.fallback = realizeapp.NewApplication(vendorPanicRemote{})
	for line := range strings.SplitSeq(stderr, "\n") {
		if !strings.HasPrefix(line, "acr install ") && !strings.HasPrefix(line, "acr migrate ") {
			continue
		}
		t.Chdir(t.TempDir())
		argv, err := exec.Command("sh", "-c", `acr() { printf '%s\0' "$@"; }`+"\n"+line).Output()
		if err != nil {
			t.Fatal(err)
		}
		if _, diag, code := runCLI(t, app, strings.Split(strings.TrimSuffix(string(argv), "\x00"), "\x00")...); code != 0 {
			t.Fatalf("%s exited %d: %s", line, code, diag)
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != string(content) {
		t.Fatalf("recovery changed %s: %v", path, err)
	}
}

func TestCopiedLocalSchemaGuidance(t *testing.T) {
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, dependency.ProjectFilename, "schemaVersion: 2\ndependencies:\n  - source: github:example/orphan\n    requested: local\n    path: package\n")
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	before := hashTreeWithModes(t, root)
	app := lockpolicy.NewApplication(&Application{service: newService(vendorPanicRemote{})})
	_, stderr, exit := runCLI(t, app, "migrate", "tessl", "--project", root, "--non-interactive")
	if exit != cli.ExitOperational || !strings.Contains(stderr, "acr install file:package") || !reflect.DeepEqual(before, hashTreeWithModes(t, root)) {
		t.Fatalf("unauthorized copy: %d %s", exit, stderr)
	}
}

func TestCopiedProjectSchema(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"install", []string{"install"}},
		{"authorize", []string{"install", "file:package"}},
		{"update", []string{"update", "--json"}},
		{"init", []string{"init", "--agent", "claude-code", "--freshness", "install", "--non-interactive"}},
		{"migrate", []string{"migrate", "tessl", "--freshness", "install", "--non-interactive"}},
		{"uninstall", []string{"uninstall", "github:example/unused", "--lock-only"}},
		{"list", []string{"list"}},
		{"check", []string{"check"}},
		{"outdated", []string{"outdated"}},
		{"validate", []string{"validate", "package"}},
		{"dry", []string{"update", "--dry-run"}},
		{"preview", []string{"migrate", "tessl", "--freshness", "install", "--non-interactive", "--dry-run"}},
		{"future", []string{"install"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed, root := declaredSourceApp(t, true)
			seed.fallback = publishapp.NewApplication(nil, "test")
			app := lockpolicy.NewApplication(setupapp.NewApplication(seed, setupapp.NewTerminalPrompter(strings.NewReader(""), io.Discard, false), setup.Host{}))
			path := filepath.Join(root, dependency.ProjectFilename)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := "# copied declaration\r\n" + strings.ReplaceAll(strings.Replace(string(data), "schemaVersion: 5", "schemaVersion:   5  # keep 2", 1), "\n", "\r\n")
			before := strings.Replace(want, "schemaVersion:   5", "schemaVersion:   2", 1)
			if tc.name == "uninstall" {
				before += "    - source: github:example/unused\r\n      requested: latest\r\n"
			}
			if tc.name == "authorize" {
				if err := os.Remove(filepath.Join(root, dependency.LockFilename)); err != nil {
					t.Fatal(err)
				}
				t.Setenv("ACR_STATE_HOME", t.TempDir())
			}
			if tc.name == "future" {
				before = strings.Replace(before, "schemaVersion:   2", "schemaVersion:   999", 1)
			}
			if before == want {
				t.Fatalf("missing local fixture: %s", want)
			}
			writeProjectFile(t, root, dependency.ProjectFilename, before)
			tree := hashTreeWithModes(t, root)
			out, diag, exit := runCLI(t, app, append(tc.args, "--project", root)...)
			switch tc.name {
			case "list", "check", "outdated", "validate", "dry", "preview", "future":
				hint := "acr install"
				if tc.name == "future" {
					hint = "unsupported agents.yaml schemaVersion 999"
				}
				if !strings.Contains(out+diag, hint) || !reflect.DeepEqual(tree, hashTreeWithModes(t, root)) || tc.name == "future" && exit == 0 {
					t.Fatalf("preview or refusal: %d %s %s", exit, out, diag)
				}
			default:
				got, err := os.ReadFile(path)
				if tc.name == "uninstall" && err == nil {
					// Removing a declaration rewrites agents.yaml canonically, as on main.
					var project dependency.Project
					if yaml.Unmarshal(got, &project) == nil && project.SchemaVersion == 5 && len(project.Dependencies) == 1 && project.Dependencies[0].Source == "github:example/orphan" {
						want = string(got)
					}
				}
				if err != nil || exit != 0 || string(got) != want || strings.Count(diag, "schema_upgraded: Upgraded agents.yaml schemaVersion from 2 to 5.") != 1 {
					t.Fatalf("exit=%d stdout=%s stderr=%s err=%v\ngot %q\nwant %q", exit, out, diag, err, got, want)
				}
				if tc.name == "update" {
					var response struct {
						OK     bool `json:"ok"`
						Result struct {
							Changed bool         `json:"changed"`
							Notices []cli.Notice `json:"notices"`
						} `json:"result"`
					}
					if err := json.Unmarshal([]byte(out), &response); err != nil || !response.OK || !response.Result.Changed || !slices.ContainsFunc(response.Result.Notices, func(n cli.Notice) bool { return n.Code == "schema_upgraded" }) {
						t.Fatalf("invalid JSON response: %s", out)
					}
				}
			}
		})
	}
}
