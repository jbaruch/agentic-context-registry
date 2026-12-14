package realize

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func skipWhenPermissionsDoNotBind(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not bind the superuser")
	}
}

func TestApplyPlanRemovesFileWithoutPruningDirectories(t *testing.T) {
	const target = ".agent/a/b/file.md"
	const lock = ".agents/registry.lock"
	const content, beforeLock, afterLock = "generated\n", "previous ledger\n", "next ledger\n"
	plan := Plan{Operations: []Operation{{
		Kind: OperationRemove, Path: target, BeforeHash: contentHash([]byte(content)),
		remove: true, beforeExists: true, beforeMode: 0o640,
	}}}
	if project := os.Getenv("ACR_TEST_DROPPED_RECOVERY_PROJECT"); project != "" {
		transactionRenameHook = func(filename string) {
			if filename == lock {
				os.Exit(86)
			}
		}
		plan.Operations = append(plan.Operations, Operation{
			Kind: OperationUpdate, Path: lock, BeforeHash: contentHash([]byte(beforeLock)),
			AfterHash: contentHash([]byte(afterLock)), content: []byte(afterLock), Mode: 0o644,
			beforeExists: true, beforeMode: 0o600, stateFile: true,
		})
		if err := applyJournaledTestPlan(project, plan, nil); err != nil {
			t.Fatal(err)
		}
		t.Fatal("child did not reach the lock write")
	}
	for _, fixture := range []struct {
		name        string
		interrupted bool
		parentMode  os.FileMode
	}{
		{"commit under read-only ancestor", false, 0o555},
		{"recover under private ancestor", true, 0o700},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			if !fixture.interrupted {
				skipWhenPermissionsDoNotBind(t)
			}
			project := t.TempDir()
			parent := filepath.Join(project, ".agent", "a")
			writeFile(t, project, target, content)
			writeFile(t, project, lock, beforeLock)
			if err := os.Chmod(filepath.Join(project, target), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(project, lock), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(parent, fixture.parentMode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(parent, 0o755); err != nil {
					t.Error(err)
				}
			})
			if fixture.interrupted {
				command := exec.Command(os.Args[0], "-test.run=^TestApplyPlanRemovesFileWithoutPruningDirectories$")
				command.Env = append(os.Environ(), "ACR_TEST_DROPPED_RECOVERY_PROJECT="+project)
				output, err := command.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 86 {
					t.Fatalf("interrupted child = %v: %s", err, output)
				}
				if got := readFile(t, project, lock); got != afterLock {
					t.Fatalf("child did not apply the lock write: %q", got)
				}
			} else {
				finalized := false
				err := applyJournaledTestPlan(project, plan, func(Ledger) error { finalized = true; return nil })
				if err != nil || !finalized {
					t.Fatalf("apply error=%v, finalized=%t", err, finalized)
				}
			}
			if _, err := os.Stat(filepath.Join(project, target)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("apply did not remove the file: %v", err)
			}
			if fixture.interrupted {
				if err := RecoverTransactions(t.Context(), project); err != nil {
					t.Fatal(err)
				}
				for _, file := range []struct {
					path, contents string
					mode           os.FileMode
				}{{target, content, 0o640}, {lock, beforeLock, 0o600}} {
					info, err := os.Stat(filepath.Join(project, file.path))
					if err != nil || info.Mode().Perm() != file.mode || readFile(t, project, file.path) != file.contents {
						t.Fatalf("recovery lost bytes or mode of %s: %v, %v", file.path, info, err)
					}
				}
			}
			if info, err := os.Stat(parent); err != nil || info.Mode().Perm() != fixture.parentMode {
				t.Fatalf("ancestor mode = %v, %v; want %04o", info, err, fixture.parentMode)
			}
			if info, err := os.Stat(filepath.Dir(filepath.Join(project, target))); err != nil || !info.IsDir() {
				t.Fatalf("removal lost target directory: %v, %v", info, err)
			}
			if notes, err := inspectTransactions(project); err != nil || len(notes) != 0 {
				t.Fatalf("settled transaction left residue: %#v, %v", notes, err)
			}
		})
	}
}
