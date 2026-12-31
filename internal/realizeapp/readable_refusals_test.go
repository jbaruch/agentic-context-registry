package realizeapp

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func commitAll(t *testing.T, project string) {
	t.Helper()
	gitFixtureCommand(t, project, "add", "-A")
	gitFixtureCommand(t, project, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Fixture")
}

// A lost lock is restored from Git only when HEAD holds a lock that reads as
// valid for this project and pins the package; the printed command works as
// pasted from another directory.
func TestLostLockUninstallSuggestsGitRestoreOnlyWhenHeadHasAUsableLock(t *testing.T) {
	project, _, app := uninstallFixture(t, []string{"cursor"}, firstSource)
	realizeProject(t, app, project)
	gitFixtureCommand(t, project, "init", "-q")
	lockPath := filepath.Join(project, dependency.LockFilename)
	lock, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	restore := cli.GitCommand(project, "restore", "--source=HEAD", "--", dependency.LockFilename)
	lostLock := func() string {
		t.Helper()
		if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		_, diag, code := runCLI(t, app, "uninstall", "--project", project, firstSource)
		if code != cli.ExitConflict || strings.Contains(diag, "Older receipts") {
			t.Fatalf("exit %d: %s", code, diag)
		}
		return diag
	}
	rebuilt := func(diag string) {
		t.Helper()
		if strings.Contains(diag, "git ") || !strings.Contains(diag, "Rebuild the lock, then retry:\nacr install --project '"+project+"'\n") {
			t.Errorf("want the rebuild command only:\n%s", diag)
		}
	}

	// Nothing committed yet: Git has no lock to give back.
	rebuilt(lostLock())

	// A committed lock that no longer agrees with agents.yaml is not offered.
	stale := strings.Replace(string(lock), "requested: latest", "requested: v9.9.9", 1)
	if stale == string(lock) {
		t.Fatalf("fixture lock has no requested field:\n%s", lock)
	}
	for name, committed := range map[string]string{"stale": stale, "broken": "broken: ["} {
		if err := os.WriteFile(lockPath, []byte(committed), 0o644); err != nil {
			t.Fatal(err)
		}
		commitAll(t, project)
		diag := lostLock()
		if strings.Contains(diag, "restore") {
			t.Errorf("%s lock in HEAD was offered:\n%s", name, diag)
		}
		rebuilt(diag)
	}

	if err := os.WriteFile(lockPath, lock, 0o644); err != nil {
		t.Fatal(err)
	}
	commitAll(t, project)
	diag := lostLock()
	want := "The lock is committed in Git. Restore it, then retry:\n" + restore + "\nacr uninstall --project '" + project + "' -- " + firstSource + "\n"
	if !strings.HasSuffix(diag, want) || strings.Contains(diag, "Rebuild the lock") {
		t.Fatalf("want the restore command:\n%s\nin:\n%s", want, diag)
	}
	command := exec.Command("sh", "-c", restore)
	command.Dir = t.TempDir()
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("pasted restore failed: %v: %s", err, output)
	}
	if _, diag, code := runCLI(t, app, "uninstall", "--project", project, firstSource); code != 0 {
		t.Fatalf("uninstall after restore: %d %s", code, diag)
	}
}

// A lock-only uninstall says files remain and whether hooks can run, without
// a count that would differ from what the printed realize removes.
func TestLockOnlyUninstallNamesLeftoverFilesAndSaysIfHooksCanRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, []string, ...string) (string, *multiPackageLoader, *Application)
		hooks string
	}{
		{"hooks", uninstallFixtureWithHooks, "Registered hooks can still run."},
		{"no hooks", uninstallFixture, "None of them registers a hook."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _, app := tc.setup(t, []string{"cursor"}, firstSource)
			realizeProject(t, app, root)
			var generated []string
			for _, target := range projectLedger(t, root).Targets {
				generated = append(generated, target.Path)
			}
			stdout, stderr, code := runCLI(t, app, "uninstall", firstSource, "--lock-only", "--project", root)
			command := "acr realize --project '" + root + "'"
			want := "\nIts generated files are still on disk. " + tc.hooks + " To remove them, run\n" + command
			if code != 0 || !strings.Contains(stdout, want) || strings.ContainsAny(stdout, "`") {
				t.Fatalf("exit %d, want %q in:\n%s%s", code, want, stdout, stderr)
			}
			// The printed command removes everything the package left.
			stdout, stderr, code = runCLI(t, app, "realize", "--project", root)
			if code != 0 {
				t.Fatalf("printed realize: %d %s%s", code, stdout, stderr)
			}
			kept := map[string]bool{}
			for _, target := range projectLedger(t, root).Targets {
				kept[target.Path] = true
				if slices.ContainsFunc(target.Entries, func(entry realize.Entry) bool { return entry.Source == firstSource }) {
					t.Errorf("%s still holds the package's output", target.Path)
				}
			}
			for _, path := range generated {
				if _, err := os.Lstat(filepath.Join(root, path)); !kept[path] && !os.IsNotExist(err) {
					t.Errorf("%s survived the printed realize: %v", path, err)
				}
			}
		})
	}
}

func TestBlockedFilesRefusalStartsWithCountAndWhatWasWritten(t *testing.T) {
	files := adapter.BlockedOutputs{".agent/hooks.json": "is a directory (expected a regular file)", ".cursor/hooks.json": "differs from what ACR would write"}
	for _, tc := range []struct {
		paths         adapter.BlockedOutputs
		status, first string
	}{
		{files, "", "2 files are in the way."},
		{adapter.BlockedOutputs{".agent/hooks.json": "x"}, "Nothing was written.", "1 file is in the way. Nothing was written."},
		{files, "agents.yaml and .agents/registry.lock were written.", "2 files are in the way. agents.yaml and .agents/registry.lock were written."},
	} {
		failure := blockedFailure(tc.paths, tc.status, "acr install")
		lines := strings.Split(failure.Message, "\n")
		if lines[0] != tc.first || !strings.HasPrefix(lines[1], "- ") || !strings.HasSuffix(failure.Message, "Move the listed files elsewhere, then run\nacr install") {
			t.Errorf("message:\n%s", failure.Message)
		}
	}
}

// A lock rebuilt without realization pins the package but cannot say which
// generated files and hooks are its. Uninstall refuses while they are on disk.
func TestUninstallRefusesALockWithoutOwnershipWhileOutputsRemain(t *testing.T) {
	// A long selector compacts every native name to a digest.
	for _, source := range []string{firstSource, "github:example/team-plugins#" + strings.Repeat("p", 230)} {
		t.Run(strconv.Itoa(len(source)), func(t *testing.T) {
			project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, source)
			realizeProject(t, app, project)
			state, err := dependency.LoadState(project)
			if err != nil {
				t.Fatal(err)
			}
			state.Lock.Realization = nil
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(project, ".agents/.acr-applied.json")); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			_, diag, code := runCLI(t, app, "uninstall", "--project", project, source)
			if code != cli.ExitConflict || !strings.Contains(diag, "The lock records no generated files.") || !strings.Contains(diag, "Registered hooks can still run.") ||
				!strings.Contains(diag, "Rebuild the lock, then retry:\nacr install --project '"+project+"'\n") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatalf("exit %d, tree changed %t: %s", code, !reflect.DeepEqual(before, hashProjectTree(t, project)), diag)
			}
			// Only another checkout's files remain, so the same lock uninstalls normally.
			nested := filepath.Join(project, ".claude", "worktrees", "w")
			if err := os.MkdirAll(nested, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(nested, ".git"), []byte("gitdir: elsewhere\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(filepath.Join(project, ".cursor"), filepath.Join(nested, ".cursor")); err != nil {
				t.Fatal(err)
			}
			if _, diag, code := runCLI(t, app, "uninstall", "--project", project, source); code != 0 {
				t.Fatalf("uninstall without outputs: %d %s", code, diag)
			}
		})
	}
}
