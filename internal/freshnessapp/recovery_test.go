package freshnessapp

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/tarball"
)

type repairGitHub struct {
	heldGitHub
	archive []byte
}

func (g repairGitHub) ReleaseByTag(_ context.Context, _ dependency.Repository, tag string) (dependency.Release, error) {
	return dependency.Release{ID: 987, Tag: tag}, nil
}

func (g repairGitHub) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	return g.archive, nil
}

func TestHeldSessionRepairCommands(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	project := filepath.Join(t.TempDir(), "Owner's project")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	writeHeldFreshnessProject(t, project, "outdated", strings.Repeat("c", 40))
	state, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"codex"}
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	var archive tarball.Writer
	manifest := "schemaVersion: 1\nname: owner/plugin\nversion: 1.3.2\nsource:\n  repository: https://github.com/owner/plugin\nartifacts:\n  rules:\n  - id: guide\n    path: rule.md\n    activation:\n      mode: always\n"
	for path, body := range map[string]string{"agent-plugin.yaml": manifest, "rule.md": "A rule.\n"} {
		if err := archive.Add("plugin/"+path, 0644, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	data, _, err := archive.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	now := runnerNow
	app := NewApplication(&repairGitHub{heldGitHub{candidate: strings.Repeat("c", 40)}, data}, WithClock(func() time.Time { return now }))
	run := func(args ...string) (string, int) {
		var out bytes.Buffer
		code := cli.New(&out, &out, app, cli.Build{Version: "test"}).Run(t.Context(), args)
		return out.String(), code
	}
	for _, missingLocal := range []bool{false, true} {
		if missingLocal {
			state, err := dependency.LoadState(project)
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Tag != "v1.3.2" {
				t.Fatalf("install did not restore the held release: %+v", state.Lock)
			}
			local := t.TempDir()
			writeProjectFile(t, local, "agent-plugin.yaml", strings.ReplaceAll(manifest, "owner/plugin", "owner/local"))
			writeProjectFile(t, local, "rule.md", "Local rule.\n")
			if out, code := run("install", "file:"+local, "--project", project); code != 0 {
				t.Fatalf("install local: %s", out)
			}
			if err := os.Rename(local, filepath.Join(t.TempDir(), "moved")); err != nil {
				t.Fatal(err)
			}
			now = now.Add(25 * time.Hour)
		}
		message, status := run("freshness", "run", "--project", project)
		start := strings.Index(message, "acr install ")
		if status != 0 || start < 0 || strings.Contains(message, "acr update") || strings.Contains(message, "acr resume") {
			t.Fatalf("session repair: exit %d: %s", status, message)
		}
		command, _, _ := strings.Cut(message[start:], "\n")
		check, code := run("check", "--project", project)
		if code == 0 || !strings.Contains(check, command) {
			t.Errorf("check exit %d: %s; expected %s", code, check, command)
		}
		// Let the shell interpret the printed quoting, then dispatch those exact arguments.
		args, err := exec.Command("sh", "-c", "acr() { printf '%s\\0' \"$@\"; }; "+command).Output()
		if err != nil {
			t.Fatal(err)
		}
		out, code := run(strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00")...)
		if missingLocal {
			if code != 1 || !strings.Contains(out, "Restore the local directory") {
				t.Fatal(out)
			}
			continue
		}
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", command, code, out)
		}
		if out, code := run("check", "--project", project); code != 0 {
			t.Fatalf("check after repair: exit %d: %s", code, out)
		}
	}
}

func TestOfflineHeldProjectRecovery(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	for _, missing := range []string{"lock", "a-local", "z-local"} {
		t.Run(missing, func(t *testing.T) {
			project := t.TempDir()
			writeHeldFreshnessProject(t, project, "outdated", strings.Repeat("c", 40))
			state, err := dependency.LoadState(project)
			if err != nil {
				t.Fatal(err)
			}
			state.Project.Agents = []string{"codex"}
			if missing != "lock" {
				source := "github:owner/" + missing
				state.Project.Dependencies = append(state.Project.Dependencies, dependency.Declaration{Source: source, Requested: "local", Path: "absent"})
				state.Lock.Dependencies = append(state.Lock.Dependencies, dependency.LockedDependency{Source: source, Requested: "local", Kind: dependency.ResolutionLocal, Path: "absent", PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("a", 64)})
				state.Project.SchemaVersion = dependency.CurrentSchemaVersion
				state.Lock.SchemaVersion = dependency.CurrentSchemaVersion
			}
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			if missing == "lock" {
				if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
					t.Fatal(err)
				}
			}
			app := NewApplication(offlineGitHub{})
			out, stderr, code := runFreshnessCLI(t, app, project, "outdated", true)
			if code != 1 || !strings.Contains(out, `"ok":false`) || !strings.Contains(out, CodeOffline) {
				t.Errorf("freshness exit %d: %s %s", code, out, stderr)
			}
			if missing != "lock" {
				var output bytes.Buffer
				code := cli.New(&output, &output, app, cli.Build{Version: "test"}).Run(t.Context(), []string{"check", "--project", project})
				message := output.String()
				if code != 1 || !strings.Contains(message, "github:owner/plugin: unexpected DownloadArchive") ||
					!strings.Contains(message, "github:owner/"+missing) || !strings.Contains(message, `local directory "absent" is unavailable`) ||
					strings.Contains(message, "acr uninstall") || strings.Contains(message, "acr install") {
					t.Errorf("check exit %d: %s", code, output.String())
				}
				if missing == "a-local" {
					if err := os.Mkdir(filepath.Join(project, "absent"), 0700); err != nil {
						t.Fatal(err)
					}
					output.Reset()
					code = cli.New(&output, &output, app, cli.Build{Version: "test"}).Run(t.Context(), []string{"check", "--project", project, "--json"})
					if code != 1 || !strings.Contains(output.String(), `"code":"local_source_unauthorized"`) || !strings.Contains(output.String(), "github:owner/plugin: unexpected DownloadArchive") || !strings.Contains(output.String(), "file:absent") {
						t.Errorf("lost local refusal before offline package: exit %d: %s", code, output.String())
					}
				}
			}
		})
	}
}

// A refusal's recovery command stays on its own line at session start.
func TestConflictNoticeKeepsCommandOnItsOwnLine(t *testing.T) {
	refusal := cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict}.WithMessage("Nothing was written. Restore the lock, then run\n%s", "acr realize")
	notice := (&RunError{Code: CodeConflict, Err: refusal}).notice("/project", "install")
	if !strings.HasSuffix(notice.TextMessage, "\nacr realize") {
		t.Fatalf("notice text = %q", notice.TextMessage)
	}
}
