package migrateapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
)

const cleanGitignoreTxn = ".acr-producer-transaction"

type cleanIgnoreRefusal struct {
	OK     bool
	Result producerconvert.Report
	Error  struct{ Code, Field, Message string }
}

func TestCleanNestedIgnoreGuidance(t *testing.T) {
	for _, source := range []string{"on disk", "index only", "standalone"} {
		for _, dry := range []bool{true, false} {
			for _, asJSON := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/dry=%t/json=%t", source, dry, asJSON), func(t *testing.T) {
					root, original, args := cleanIgnoreFixture(t)
					const nested = ".agents/.gitignore"
					rules := []byte("# keep unrelated rules\n/registry.lock\n!/other\n")
					writeFile(t, root, nested, rules, 0o640)
					if source == "index only" {
						runGitFixture(t, root, "add", "-f", "--", nested)
						runGitFixture(t, root, "update-index", "--skip-worktree", "--", nested)
						if err := os.Remove(filepath.Join(root, nested)); err != nil {
							t.Fatal(err)
						}
					}
					index := readCleanFixture(t, root, ".git/index")
					if source == "standalone" {
						if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
							t.Fatal(err)
						}
					}
					if dry {
						args = append(args, "--dry-run")
					}
					reply, stderr := runCleanIgnoreRefusal(t, args, asJSON)
					reason := stderr
					if asJSON {
						if reply.Error.Code != "unsupported_semantic_conversion" || reply.Result.DryRun != dry ||
							len(reply.Result.Blockers) != 1 || reply.Result.Blockers[0].Path != nested {
							t.Fatalf("unexpected refusal: %s", stderr)
						}
						reason = reply.Result.Blockers[0].Reason
					} else if !strings.Contains(stderr, nested+": line 2") {
						t.Fatalf("missing blocker path: %s", stderr)
					}
					mode := "with effective"
					if source == "standalone" {
						mode = "when tested with"
					}
					for _, want := range []string{"line 2 excludes .agents/registry.lock " + mode + " core.ignoreCase=false",
						"cannot be overridden from the root .gitignore", "rerun the dry-run"} {
						if !strings.Contains(reason, want) {
							t.Fatalf("missing %q: %s", want, reason)
						}
					}
					if source == "index only" {
						for _, want := range []string{"Git is using the index copy", "git show :.agents/.gitignore",
							"Materialize and reconcile this file without losing unrelated ignore rules"} {
							if !strings.Contains(reason, want) {
								t.Fatalf("missing %q: %s", want, reason)
							}
						}
						assertCleanFixtureAbsent(t, root, nested)
					} else {
						if !strings.Contains(reason, "Reconcile the rule in this nested ignore source, preserve unrelated ignore decisions") ||
							strings.Contains(reason, "git show") {
							t.Fatalf("unexpected on-disk guidance: %s", reason)
						}
						assertFileBytes(t, filepath.Join(root, nested), rules)
					}
					if source != "standalone" {
						assertFileBytes(t, filepath.Join(root, ".git/index"), index)
					}
					assertFileBytes(t, filepath.Join(root, ".gitignore"), original)
					assertCleanFixtureAbsent(t, root, "agent-plugin.yaml", producerconvert.ReceiptPath, cleanGitignoreTxn)
				})
			}
		}
	}
}

func TestCleanIgnoreRollbackGuidance(t *testing.T) {
	for _, incomplete := range []bool{false, true} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("incomplete=%t/json=%t", incomplete, asJSON), func(t *testing.T) {
				root, originalIgnore, args := cleanIgnoreFixture(t)
				const sourceManifest = ".tessl-plugin/plugin.json"
				originalManifest := readCleanFixture(t, root, sourceManifest)
				writeFile(t, root, sourceManifest, originalManifest, 0o750)
				writeFile(t, root, ".agents/registry.lock", []byte("inert\n"), 0o644)
				writeFile(t, root, ".git/info/exclude", []byte("!/.agents/registry.lock/\n"), 0o644)
				writeFile(t, root, ".git/global-ignore", []byte("/.agents/registry.lock\n"), 0o644)
				runGitFixture(t, root, "config", "core.excludesFile", ".git/global-ignore")
				index := readCleanFixture(t, root, ".git/index")

				git, err := exec.LookPath("git")
				if err != nil {
					t.Fatal(err)
				}
				shim := t.TempDir()
				// This query runs after the final snapshot when the receipt is
				// present. Only the local fixture changes at this boundary.
				writeFile(t, shim, "git", []byte(`#!/bin/bash
set -euo pipefail
if [[ -f .acr-producer-migration.json && "$*" == *" config --type=bool --get core.ignoreCase" ]]; then
  printf '%s\n' '!/.agents/registry.lock' > .git/info/exclude
  if [[ "$ACR_TEST_IGNORE_EDIT" == true ]]; then
    printf '%s\n' '# independent manifest edit' > .acr-producer-transaction/fixture-edit
    mv .acr-producer-transaction/fixture-edit agent-plugin.yaml
  fi
fi
exec "$ACR_TEST_IGNORE_GIT" "$@"
`), 0o700)
				t.Setenv("ACR_TEST_IGNORE_GIT", git)
				t.Setenv("ACR_TEST_IGNORE_EDIT", fmt.Sprint(incomplete))
				t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))

				reply, message := runCleanIgnoreRefusal(t, args, asJSON)
				if asJSON {
					if reply.Error.Code != "source_changed" || reply.Error.Field != ".gitignore" || reply.Result.DryRun {
						t.Fatalf("late refusal changed its contract: %+v", reply.Error)
					}
					message = reply.Error.Message
				}
				assertFileBytes(t, filepath.Join(root, ".git/index"), index)
				assertFileBytes(t, filepath.Join(root, ".gitignore"), originalIgnore)
				assertFileBytes(t, filepath.Join(root, sourceManifest), originalManifest)
				for name, mode := range map[string]os.FileMode{".gitignore": 0o640, sourceManifest: 0o750} {
					info, err := os.Stat(filepath.Join(root, name))
					if err != nil || info.Mode().Perm() != mode {
						t.Fatalf("%s mode after rollback: %v, %v", name, info, err)
					}
				}
				assertCleanFixtureAbsent(t, root, producerconvert.ReceiptPath)
				if !incomplete {
					wantPhrases := []string{"effective Git ignore decisions changed since planning; rerun the dry-run", "retry the command, then report the failure"}
					if !asJSON {
						wantPhrases = []string{"effective Git ignore decisions changed since planning", "rerun the dry-run", "Report persistent failures"}
					}
					for _, want := range wantPhrases {
						if !strings.Contains(message, want) {
							t.Fatalf("complete rollback lost %q: %s", want, message)
						}
					}
					assertCleanFixtureAbsent(t, root, "agent-plugin.yaml", cleanGitignoreTxn)
					return
				}
				backup := filepath.Join(root, cleanGitignoreTxn)
				for _, want := range []string{"Rollback incomplete", "agent-plugin.yaml", backup, "Preserve concurrent edits and verify recovery before retrying"} {
					if !strings.Contains(message, want) {
						t.Fatalf("incomplete rollback lost %q: %s", want, message)
					}
				}
				if strings.Contains(message, "rerun the dry-run") || strings.Contains(message, "retry the command") {
					t.Fatalf("unsafe retry guidance: %s", message)
				}
				assertFileBytes(t, filepath.Join(root, "agent-plugin.yaml"), []byte("# independent manifest edit\n"))
				files, err := filepath.Glob(filepath.Join(backup, "before-*"))
				if err != nil {
					t.Fatal(err)
				}
				saved := map[string]bool{}
				for _, name := range files {
					saved[string(readCleanFixture(t, backup, filepath.Base(name)))] = true
				}
				if !saved[string(originalIgnore)] || !saved[string(originalManifest)] {
					t.Fatalf("original before-images missing in %s", backup)
				}
			})
		}
	}
}

func cleanIgnoreFixture(t *testing.T) (string, []byte, []string) {
	t.Helper()
	root := seedPlugin(t)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	runGitFixture(t, root, "init", "-q", "--template=")
	runGitFixture(t, root, "config", "core.ignoreCase", "false")
	runGitFixture(t, root, "add", "--", "rules/always.md")
	original := append(readCleanFixture(t, "../producerconvert/testdata", "managed-gitignore"), "!/.agents/\n"...)
	writeFile(t, root, ".gitignore", original, 0o640)
	return root, original, []string{"migrate", "tessl-plugin", root, "--acr-only", "--repository", "https://github.com/destination/nebula"}
}

func runCleanIgnoreRefusal(t *testing.T, args []string, asJSON bool) (cleanIgnoreRefusal, string) {
	t.Helper()
	if asJSON {
		args = append(args, "--json")
	}
	stdout, stderr, status := runCLI(t, NewApplication(nil, "test"), args...)
	if stdout != "" || status != cli.ExitOperational {
		t.Fatalf("expected operational refusal: exit=%d stdout=%q stderr=%s", status, stdout, stderr)
	}
	var reply cleanIgnoreRefusal
	if asJSON {
		if err := json.Unmarshal([]byte(stderr), &reply); err != nil || reply.OK || reply.Result.ReportVersion != 1 || reply.Result.Wrote {
			t.Fatalf("invalid v1 refusal: %s (%v)", stderr, err)
		}
	}
	return reply, stderr
}

func readCleanFixture(t *testing.T, root, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertCleanFixtureAbsent(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s should be absent: %v", name, err)
		}
	}
}
