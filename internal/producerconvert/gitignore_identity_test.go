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

func TestStandaloneManagedGitignoreNativeRootAlias(t *testing.T) {
	const alias = ".GITIGNORE"
	const suffix = "/outside/*\r\n!/outside/keep.txt\r\n"
	original := strings.ReplaceAll(fixtureManagedGitignore, "\n", "\r\n") + "\r\n" + suffix
	root, opts := gitignoreProducer(t, original)
	if err := os.Remove(filepath.Join(root, ".gitignore")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
		t.Fatal(err)
	}
	put(t, root, alias, original, 0o640)
	native := nativeIgnorePathExists(t, root, ".gitignore")
	savedPath := os.Getenv("PATH")
	t.Setenv("PATH", root)
	if !native {
		handle, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		defer handle.Close()
		if name, indexOnly, err := rootGitignore(handle, treeAt(t, root)); err != nil || indexOnly || name != "" {
			t.Fatalf("distinct uppercase file is not the root ignore source: %q, %t, %v", name, indexOnly, err)
		}
		return
	}
	opts.DryRun = true
	preview, err := Convert(opts)
	if err != nil || preview.Wrote || read(t, root, alias) != original {
		t.Fatalf("preview: wrote=%t err=%v", preview.Wrote, err)
	}
	opts.DryRun = false
	applied, err := Convert(opts)
	if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
		t.Fatalf("apply: wrote=%t err=%v", applied.Wrote, err)
	}
	after := read(t, root, alias)
	if !strings.HasPrefix(after, retainedFixtureRules("\r\n")+suffix) {
		t.Fatalf("rewrite changed retained rules: %q", after)
	}
	if info, ok := treeAt(t, root)[alias]; !ok || info.Mode != 0o640 {
		t.Fatal("apply did not preserve authored spelling and mode")
	}
	absent(t, root, ".git")
	var found bool
	for _, change := range applied.Changes {
		if change.Path == alias && change.Before == original && change.After == after &&
			change.BeforeMode == 0o640 && change.AfterMode == 0o640 {
			found = true
		}
	}
	if !found {
		t.Fatal("preview did not report the exact alias, bytes and mode")
	}
	t.Setenv("PATH", savedPath)
	producerGit(t, root, "init", "-q", "--template=")
	put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
	put(t, root, ".agents/generated.txt", "synthetic generated\n", 0o644)
	put(t, root, "outside/no.txt", "synthetic excluded\n", 0o644)
	put(t, root, "outside/keep.txt", "synthetic kept\n", 0o644)
	for _, fold := range []string{"false", "true"} {
		producerGit(t, root, "config", "core.ignoreCase", fold)
		producerGit(t, root, "add", "--all")
		if got := producerGit(t, root, "ls-files", "-z", "--", agentsDir, alias, "outside"); got != alias+"\x00"+agentsLockFile+"\x00outside/keep.txt\x00" {
			t.Fatalf("ordinary staging with core.ignoreCase=%s: %q", fold, got)
		}
		producerGit(t, root, "read-tree", "--empty")
	}
}

func TestManagedGitignoreNativeNestedLookup(t *testing.T) {
	const alias = ".agents/.GITIGNORE"
	for _, tc := range []struct {
		name, suffix, nested, blocker string
	}{
		{"pruned", "", "!generated.txt\n", "activate this nested ignore file"},
		{"active winner", "!/.agents/\n", "# nested\n/registry.lock\n", "line 2 excludes .agents/registry.lock"},
		{"one-mode winner", "!/.agents/\n", "/REGISTRY.LOCK\n", "Reconcile the rule in this nested ignore source"},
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

func TestManagedGitignorePendingLockNativeParent(t *testing.T) {
	original := fixtureManagedGitignore + "\n/.Agents/\n!/.agents/\n!/.agents/registry.lock\n/.Agents/generated.txt\n"
	for _, git := range []bool{false, true} {
		t.Run(fmt.Sprintf("git=%t", git), func(t *testing.T) {
			root, opts := gitignoreProducer(t, original)
			producerGit(t, root, "config", "core.ignoreCase", "false")
			put(t, root, ".Agents/generated.txt", "synthetic generated\n", 0o644)
			native := nativeIgnorePathExists(t, root, agentsDir)
			if !git {
				if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
					t.Fatal(err)
				}
			}
			absent(t, root, agentsLockFile)
			if native {
				expectManagedIgnoreRefusal(t, root, opts, ".Agents/registry.lock", "restore the canonical path spelling")
			} else {
				expectManagedIgnoreApplyMatchesPreview(t, root, opts)
			}
			if !git {
				producerGit(t, root, "init", "-q", "--template=")
				producerGit(t, root, "config", "core.ignoreCase", "false")
			}
			put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
			producerGit(t, root, "add", "--all")
			want := agentsLockFile + "\n"
			if native {
				want = ""
			}
			if got := producerGit(t, root, "ls-files", "--", agentsDir, ".Agents"); got != want {
				t.Fatalf("ordinary staging: got %q, want %q", got, want)
			}
		})
	}
}

func TestManagedGitignoreNestedIndexFallbackIdentity(t *testing.T) {
	for _, tc := range []struct {
		name         string
		skip, pruned bool
	}{
		{agentsIgnoreFile, true, false},
		{agentsIgnoreFile, false, false},
		{".agents/.GITIGNORE", true, false},
		{agentsIgnoreFile, true, true},
		{agentsIgnoreFile, false, true},
		{".agents/.GITIGNORE", true, true},
	} {
		for _, fold := range []string{"false", "true"} {
			t.Run(fmt.Sprintf("%s/skip=%t/pruned=%t/fold=%s", tc.name, tc.skip, tc.pruned, fold), func(t *testing.T) {
				original, nested := fixtureManagedGitignore+"\n", "!/generated.txt\n"
				if !tc.pruned {
					original += "!/.agents/\n!/.agents/registry.lock\n"
					nested = "/registry.lock\n"
				}
				root, opts := gitignoreProducer(t, original)
				producerGit(t, root, "config", "core.ignoreCase", fold)
				put(t, root, tc.name, nested, 0o644)
				producerGit(t, root, "add", "-f", "--", tc.name)
				if tc.skip {
					producerGit(t, root, "update-index", "--skip-worktree", "--", tc.name)
				}
				if err := os.Remove(filepath.Join(root, tc.name)); err != nil {
					t.Fatal(err)
				}
				put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
				const generated = ".agents/generated.txt"
				if tc.pruned {
					put(t, root, generated, "synthetic output\n", 0o644)
				}
				effective := tc.name == agentsIgnoreFile && tc.skip
				expectGitIgnore(t, root, agentsLockFile, tc.pruned || effective)
				index := read(t, root, ".git/index")
				if effective {
					reason := "line 1 excludes .agents/registry.lock"
					if tc.pruned {
						reason = "activate this nested ignore file"
					}
					expectManagedIgnoreRefusal(t, root, opts, tc.name, reason)
				} else {
					expectManagedIgnoreApplyMatchesPreview(t, root, opts)
				}
				if read(t, root, ".git/index") != index {
					t.Fatal("conversion changed the index")
				}
				if tc.pruned && effective {
					// Demonstrate why an exact nested source cannot be reopened.
					put(t, root, ".gitignore", retainedFixtureRules("\n")+"!/.agents/\n/.agents/*\n!/.agents/registry.lock\n", 0o640)
				}
				producerGit(t, root, "add", "--all")
				want := ""
				if !effective || tc.pruned {
					want = agentsLockFile + "\n"
				}
				if tc.pruned && effective {
					want = generated + "\n" + want
				}
				if got := producerGit(t, root, "ls-files", "--", agentsLockFile, generated); got != want {
					t.Fatalf("ordinary staging: got %q, want %q", got, want)
				}
			})
		}
	}
}

func expectManagedIgnoreApplyMatchesPreview(t *testing.T, root string, opts Options) {
	t.Helper()
	before := treeAt(t, root)
	opts.DryRun = true
	preview, err := Convert(opts)
	if err != nil || preview.Wrote || !matches(before, treeAt(t, root)) {
		t.Fatalf("preview: wrote=%t err=%v", preview.Wrote, err)
	}
	opts.DryRun = false
	applied, err := Convert(opts)
	if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
		t.Fatalf("apply: wrote=%t err=%v", applied.Wrote, err)
	}
}

func TestManagedGitignoreEffectiveIndexSpelling(t *testing.T) {
	for _, tc := range []struct {
		name, tracked, flag      string
		deleted, folded, present bool
	}{
		{"retained descendant", ".Agents/deep/tracked.txt", "", false, true, false},
		{"deleted sibling", ".Agents/tracked.txt", "", true, true, false},
		{"missing skip-worktree", ".Agents/tracked.txt", "--skip-worktree", true, true, false},
		{"missing assume-unchanged", ".Agents/tracked.txt", "--assume-unchanged", true, true, false},
		{"pending lock alias", ".agents/REGISTRY.LOCK", "", true, true, false},
		{"materialized lock alias", ".agents/REGISTRY.LOCK", "", true, true, true},
		{"sensitive Git", ".Agents/tracked.txt", "", false, false, false},
	} {
		for _, tail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/tail=%t", tc.name, tail), func(t *testing.T) {
				const prefix = "# unrelated\n/outside/*\n!/outside/keep.txt\n"
				suffix := "!/.agents/\n!/.agents/registry.lock\n/.agents/generated.txt\n"
				if tail {
					suffix = ""
				}
				root, opts := gitignoreProducer(t, prefix+fixtureManagedGitignore+"\n"+suffix)
				put(t, root, tc.tracked, "synthetic tracked\n", 0o644)
				producerGit(t, root, "add", "-f", "--", tc.tracked)
				if tc.flag != "" {
					producerGit(t, root, "update-index", tc.flag, "--", tc.tracked)
				}
				if tc.deleted {
					if err := os.Remove(filepath.Join(root, tc.tracked)); err != nil {
						t.Fatal(err)
					}
				}
				if strings.HasPrefix(tc.tracked, ".Agents/") {
					if err := os.Rename(filepath.Join(root, ".Agents"), filepath.Join(root, "recase")); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(filepath.Join(root, "recase"), filepath.Join(root, agentsDir)); err != nil {
						t.Fatal(err)
					}
				}
				producerGit(t, root, "config", "core.ignoreCase", fmt.Sprint(tc.folded))
				nativeFold := nativeIgnorePathExists(t, root, ".Agents")
				put(t, root, ".agents/generated.txt", "synthetic generated\n", 0o644)
				put(t, root, "outside/no.txt", "synthetic excluded\n", 0o644)
				put(t, root, "outside/keep.txt", "synthetic kept\n", 0o644)
				index := read(t, root, ".git/index")
				absent(t, root, agentsLockFile)
				if tc.present {
					put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
				}
				want := agentsLockFile + "\x00"
				conflict := ""
				switch {
				case tc.tracked == ".agents/REGISTRY.LOCK":
					conflict = tc.tracked
					want = "" // Discovery sees a folded tracked path before deleting it.
					if nativeFold {
						want = conflict + "\x00"
					}
				case tc.folded && (tc.flag != "" || !tc.deleted && nativeFold):
					conflict = ".Agents/registry.lock"
					want = conflict + "\x00"
				}
				if conflict != "" {
					expectManagedIgnoreRefusal(t, root, opts, conflict, "restore the canonical path spelling")
				} else {
					expectManagedIgnoreApplyMatchesPreview(t, root, opts)
				}
				if read(t, root, ".git/index") != index {
					t.Fatal("conversion changed the index")
				}
				if conflict != "" && tail {
					// The hypothetical permitted rewrite would stage the wrong lock.
					put(t, root, ".gitignore", prefix+retainedFixtureRules("\n")+"!/.agents/\n/.agents/*\n!/.agents/registry.lock\n", 0o640)
				}
				put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
				producerGit(t, root, "add", "--all")
				const probes = "outside/keep.txt\x00"
				got := producerGit(t, root, "ls-files", "-z", "--", agentsLockFile, ".Agents/registry.lock", ".agents/REGISTRY.LOCK",
					".agents/generated.txt", "outside")
				if got != want+probes {
					t.Fatalf("ordinary staging: got %q, want %q", got, want+probes)
				}
			})
		}
	}
}

func TestManagedGitignoreCanonicalIndexedLockKeepsItsSpelling(t *testing.T) {
	original := fixtureManagedGitignore + "\n!/.agents/\n!/.agents/registry.lock\n"
	root, opts := gitignoreProducer(t, original)
	const alias = ".Agents/retained.txt"
	producerGit(t, root, "config", "core.ignoreCase", "false")
	put(t, root, alias, "synthetic tracked sibling\n", 0o644)
	producerGit(t, root, "add", "-f", "--", alias)
	if err := os.RemoveAll(filepath.Join(root, ".Agents")); err != nil {
		t.Fatal(err)
	}
	producerGit(t, root, "update-index", "--skip-worktree", "--", alias)
	put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
	producerGit(t, root, "add", "--", agentsLockFile)
	producerGit(t, root, "config", "core.ignoreCase", "true")
	index := read(t, root, ".git/index")
	expectManagedIgnoreApplyMatchesPreview(t, root, opts)
	if read(t, root, ".git/index") != index {
		t.Fatal("conversion changed the index")
	}
	producerGit(t, root, "add", "--all")
	if got := producerGit(t, root, "ls-files", "-z", "--", ".Agents", agentsDir); got != alias+"\x00"+agentsLockFile+"\x00" {
		t.Fatalf("ordinary staging changed an indexed canonical lock: %q", got)
	}
}

func TestManagedGitignoreRefusesUnsupportedEffectiveIndexSource(t *testing.T) {
	original := fixtureManagedGitignore + "\n!/.agents/\n"
	root, opts := gitignoreProducer(t, original)
	if err := os.Mkdir(filepath.Join(root, agentsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(root, agentsIgnoreFile)
	if err := os.Symlink("registry.lock", name); err != nil {
		t.Fatal(err)
	}
	producerGit(t, root, "add", "--", agentsIgnoreFile)
	producerGit(t, root, "update-index", "--skip-worktree", "--", agentsIgnoreFile)
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
	expectGitIgnore(t, root, agentsLockFile, true)
	before, index := treeAt(t, root), read(t, root, ".git/index")
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		var refusal *Error
		if report.Wrote || !errors.As(err, &refusal) || refusal.Code != "unsafe_path" || refusal.Path != agentsIgnoreFile {
			t.Fatalf("dry-run=%t: wanted effective-source refusal, got wrote=%t err=%v", dry, report.Wrote, err)
		}
		if !matches(before, treeAt(t, root)) || read(t, root, ".git/index") != index {
			t.Fatal("refusal changed the source or index")
		}
		absent(t, root, ReceiptPath)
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
