package producerconvert

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func nativeIgnorePathExists(t *testing.T, root, name string) bool {
	t.Helper()
	_, err := os.Lstat(filepath.Join(root, name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func TestManagedGitignoreNativeNestedLookup(t *testing.T) {
	const alias = ".agents/.GITIGNORE"
	for _, tc := range []struct {
		name, suffix, nested, blocker string
	}{
		{"pruned", "", "!generated.txt\n", "activate this nested ignore file"},
		{"active winner", "!/.agents/\n", "# nested\n/registry.lock\n", "line 2 excludes .agents/registry.lock"},
		{"one-mode winner", "!/.agents/\n", "/REGISTRY.LOCK\n", "effective core.ignoreCase is false"},
		{"safe active source", "!/.agents/\n/.agents/registry.lock\n", "/generated.txt\n!keep.txt\n", ""},
	} {
		for _, mode := range []string{"standalone", "false", "true"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				original := fixtureManagedGitignore + "\n" + tc.suffix
				root, opts := gitignoreProducer(t, original)
				put(t, root, alias, tc.nested, 0o644)
				put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
				put(t, root, ".agents/generated.txt", "synthetic generated\n", 0o644)
				put(t, root, ".agents/cache/output", "synthetic descendant\n", 0o644)
				put(t, root, ".agents/keep.txt", "synthetic retained\n", 0o644)
				native := nativeIgnorePathExists(t, root, agentsIgnoreFile)
				fold := mode
				if mode == "standalone" {
					fold = "true"
				}
				producerGit(t, root, "config", "core.ignoreCase", fold)
				producerGit(t, root, "add", "--all")
				staged := producerGit(t, root, "ls-files", "-z", "--", agentsDir)
				producerGit(t, root, "read-tree", "--empty")
				savedPath := os.Getenv("PATH")
				if mode == "standalone" {
					if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", root) // Standalone conversion needs no Git executable.
				}
				if native && tc.blocker != "" && !(tc.name == "one-mode winner" && mode == "false") {
					expectManagedIgnoreRefusal(t, root, opts, alias, tc.blocker)
					if read(t, root, alias) != tc.nested {
						t.Fatal("refusal changed nested ignore contents")
					}
					if mode != "standalone" && producerGit(t, root, "ls-files", "--stage") != "" {
						t.Fatal("refusal changed the index")
					}
					return
				}
				opts.DryRun = true
				preview, err := Convert(opts)
				if err != nil || preview.Wrote || read(t, root, ".gitignore") != original {
					t.Fatalf("preview: wrote=%t err=%v", preview.Wrote, err)
				}
				opts.DryRun = false
				applied, err := Convert(opts)
				if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
					t.Fatalf("apply: wrote=%t err=%v", applied.Wrote, err)
				}
				var ignoreChange Change
				for _, change := range preview.Changes {
					if change.Path == ".gitignore" {
						ignoreChange = change
					}
				}
				if ignoreChange.Before != original || ignoreChange.After != read(t, root, ".gitignore") ||
					ignoreChange.BeforeMode != 0o640 || ignoreChange.AfterMode != 0o640 {
					t.Fatalf("ignore preview did not preserve exact bytes and mode: %#v", ignoreChange)
				}
				if info, err := os.Stat(filepath.Join(root, ".gitignore")); err != nil || info.Mode().Perm() != 0o640 {
					t.Fatalf("applied ignore mode: %v, %v", info, err)
				}
				if mode == "standalone" {
					absent(t, root, ".git")
					t.Setenv("PATH", savedPath)
					producerGit(t, root, "init", "-q", "--template=")
					producerGit(t, root, "config", "core.ignoreCase", fold)
				}
				if producerGit(t, root, "ls-files", "--stage") != "" {
					t.Fatal("conversion changed the index")
				}
				producerGit(t, root, "add", "--all")
				got := producerGit(t, root, "ls-files", "-z", "--", agentsDir)
				const lockEntry = agentsLockFile + "\x00"
				if !strings.Contains(got, lockEntry) || strings.Replace(got, lockEntry, "", 1) != strings.Replace(staged, lockEntry, "", 1) {
					t.Fatalf("ordinary staging did not preserve non-lock paths: before=%q after=%q", staged, got)
				}
			})
		}
	}
}

func TestManagedGitignoreAuthoredLockWithoutTail(t *testing.T) {
	for _, tc := range []struct{ alias, rule string }{
		{".Agents/registry.lock", `/.\Agents/`},
		{".agents/REGISTRY.LOCK", "/.agents/REGISTRY.LOCK"},
	} {
		t.Run(tc.alias, func(t *testing.T) {
			original := fixtureManagedGitignore + "\n!/.agents/\n" + tc.rule + "\n!/.agents/registry.lock\n"
			root, opts := gitignoreProducer(t, original)
			// The unset Git default uses sensitive patterns on both filesystems.
			producerGit(t, root, "config", "core.ignoreCase", "true")
			producerGit(t, root, "config", "--unset", "core.ignoreCase")
			put(t, root, tc.alias, "synthetic alias\n", 0o644)
			native := nativeIgnorePathExists(t, root, agentsLockFile)
			if !native {
				put(t, root, agentsLockFile, "synthetic canonical\n", 0o644)
			}
			expectGitIgnore(t, root, agentsLockFile, false)
			expectGitIgnore(t, root, tc.alias, true)
			producerGit(t, root, "add", "--all")
			staged := producerGit(t, root, "ls-files", "-z", "--", agentsDir, ".Agents")
			if native {
				if staged != "" {
					t.Fatalf("ordinary staging must not substitute a lowercase query: %q", staged)
				}
				index := producerGit(t, root, "ls-files", "--stage")
				expectManagedIgnoreRefusal(t, root, opts, tc.alias, "restore the canonical path spelling")
				if got := producerGit(t, root, "ls-files", "--stage"); got != index {
					t.Fatalf("refusal changed the index: %q", got)
				}
				return
			}
			producerGit(t, root, "read-tree", "--empty")
			if report, err := Convert(opts); err != nil || !report.Wrote {
				t.Fatalf("distinct alias must not block: wrote=%t err=%v", report.Wrote, err)
			}
			if after := read(t, root, ".gitignore"); after != retainedFixtureRules("\n")+strings.TrimPrefix(original, fixtureManagedGitignore+"\n") {
				t.Fatalf("already admitted lock received a tail: %q", after)
			}
			producerGit(t, root, "add", "--all")
			if got := producerGit(t, root, "ls-files", "-z", "--", agentsDir, ".Agents"); got != staged || got != agentsLockFile+"\x00" {
				t.Fatalf("ordinary staging did not preserve the distinct alias: before=%q after=%q", staged, got)
			}
		})
	}
}

func TestManagedGitignoreNestedIndexFallbackIdentity(t *testing.T) {
	for _, tc := range []struct {
		name string
		skip bool
	}{
		{agentsIgnoreFile, true},
		{agentsIgnoreFile, false},
		{".agents/.GITIGNORE", true},
	} {
		for _, fold := range []string{"false", "true"} {
			t.Run(fmt.Sprintf("%s/skip=%t/fold=%s", tc.name, tc.skip, fold), func(t *testing.T) {
				root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n!/.agents/registry.lock\n")
				producerGit(t, root, "config", "core.ignoreCase", fold)
				put(t, root, tc.name, "/registry.lock\n", 0o644)
				producerGit(t, root, "add", "--all")
				if tc.skip {
					producerGit(t, root, "update-index", "--skip-worktree", "--", tc.name)
				}
				if err := os.Remove(filepath.Join(root, tc.name)); err != nil {
					t.Fatal(err)
				}
				put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
				ignored := tc.name == agentsIgnoreFile && tc.skip
				expectGitIgnore(t, root, agentsLockFile, ignored)
				index := producerGit(t, root, "ls-files", "--stage", "-t")
				if ignored {
					expectManagedIgnoreRefusal(t, root, opts, tc.name, "line 1 excludes .agents/registry.lock")
				} else if report, err := Convert(opts); err != nil || !report.Wrote {
					t.Fatalf("ineffective index entry blocked conversion: wrote=%t err=%v", report.Wrote, err)
				}
				if got := producerGit(t, root, "ls-files", "--stage", "-t"); got != index {
					t.Fatalf("conversion changed the index: %q", got)
				}
				producerGit(t, root, "add", "--all")
				staged := producerGit(t, root, "ls-files", "--", agentsLockFile)
				if ignored && staged != "" || !ignored && staged != agentsLockFile+"\n" {
					t.Fatalf("ordinary staging did not honor exact skip-worktree identity: %q", staged)
				}
			})
		}
	}
}

func TestStandaloneManagedGitignoreRevalidatesNativeNestedAlias(t *testing.T) {
	const alias = ".agents/.GITIGNORE"
	for _, phase := range []string{"validate", "commit"} {
		t.Run(phase, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
				t.Fatal(err)
			}
			put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			before := treeAt(t, root)
			report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == phase {
					put(t, root, alias, "!generated.txt\n", 0o600)
				}
				return nil
			}})
			if read(t, root, alias) != "!generated.txt\n" {
				t.Fatal("apply changed the newly introduced ignore file")
			}
			absent(t, root, transactionPath)
			if nativeIgnorePathExists(t, root, agentsIgnoreFile) {
				var refusal *Error
				if report.Wrote || !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != alias || !matches(before, treeAt(t, root)) {
					t.Fatalf("expected clean rollback for the newly effective alias: wrote=%t err=%v", report.Wrote, err)
				}
				absent(t, root, ReceiptPath)
			} else if err != nil || !report.Wrote {
				t.Fatalf("new distinct alias must not invalidate the preview: wrote=%t err=%v", report.Wrote, err)
			}
		})
	}
}

func TestManagedGitignoreRejectsUnsafeNestedLookup(t *testing.T) {
	for _, nested := range []string{agentsIgnoreFile, ".agents/.GITIGNORE"} {
		t.Run(nested, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n")
			put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
			if err := os.Symlink("does-not-exist", filepath.Join(root, nested)); err != nil {
				t.Fatal(err)
			}
			before := treeAt(t, root)
			opts.DryRun = true
			report, err := Convert(opts)
			if nativeIgnorePathExists(t, root, agentsIgnoreFile) {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "unsafe_path" || refusal.Path != nested {
					t.Fatalf("observed nested symlink must not be treated as absent: %v", err)
				}
			} else if err != nil {
				t.Fatalf("distinct symlink is not a source: %v", err)
			}
			if report.Wrote || !matches(before, treeAt(t, root)) || producerGit(t, root, "ls-files", "--stage") != "" {
				t.Fatal("dry-run changed the source or index")
			}
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
		})
	}
}
