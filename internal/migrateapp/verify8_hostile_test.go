package migrateapp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// TestVerify8VendorIdempotentSecondApply holds the whole project tree, not just
// the report flag, across a repeated --vendor-unmapped run. The existing
// coverage asserts only that the second report says it did not write; this
// asserts that nothing on disk moved, that the recorded content hash is the
// same value rather than merely a recomputed one, and that the second pass
// reached no resolver (vendorPanicRemote panics if it does).
func TestVerify8VendorIdempotentSecondApply(t *testing.T) {
	t.Parallel()
	root := writeUnmappedConsumer(t)
	service := newService(vendorPanicRemote{})
	first, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Wrote || len(first.Vendored) != 1 {
		t.Fatalf("first vendor apply did not write: %#v", first)
	}
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Lock.Dependencies) != 1 {
		t.Fatalf("vendor locks = %#v, want one", state.Lock.Dependencies)
	}
	locked := state.Lock.Dependencies[0]
	if locked.Source != "vendor:example/orphan" || locked.Requested != "vendored" || locked.Kind != dependency.ResolutionVendor || locked.Commit != "" {
		t.Fatalf("vendor lock = %#v", locked)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents/vendor/example/orphan/rules/always.md")); err != nil {
		t.Fatal(err)
	}
	firstHash := locked.ContentHash
	if firstHash == "" {
		t.Fatal("vendor lock recorded no content hash")
	}
	sealed := hashTreeWithModes(t, root)

	second, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.Wrote {
		t.Fatalf("second vendor apply wrote: %#v", second)
	}
	if after := hashTreeWithModes(t, root); !mapsEqual(sealed, after) {
		t.Fatalf("second vendor apply changed the project: before=%v after=%v", sealed, after)
	}
	reloaded, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Lock.Dependencies[0].ContentHash != firstHash {
		t.Fatalf("content hash moved across identical applies: %q -> %q", firstHash, reloaded.Lock.Dependencies[0].ContentHash)
	}

	// A third pass after a realization proves the vendored tree is a stable
	// realization input rather than something migration keeps rewriting.
	if _, err := service.realizer.Run(context.Background(), root, nil, realize.ModeCheck); err != nil {
		t.Fatalf("check between applies: %v", err)
	}
	third, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true})
	if err != nil {
		t.Fatal(err)
	}
	if third.Wrote {
		t.Fatalf("third vendor apply wrote: %#v", third)
	}
	if after := hashTreeWithModes(t, root); !mapsEqual(sealed, after) {
		t.Fatal("the third vendor apply changed the project")
	}
}

// TestVerify8VendorHashIgnoresDirectoryWriteOrder builds the same logical
// package twice, writing its files in opposite order in each tree, and requires
// one content hash. Readdir order is filesystem-dependent, so an implementation
// that hashed entries in walk order rather than in sorted POSIX order would
// produce a lock value that differs between machines.
func TestVerify8VendorHashIgnoresDirectoryWriteOrder(t *testing.T) {
	t.Parallel()
	names := []string{"a.md", "m.md", "z.md", "nested/b.md", "nested/y.md"}
	build := func(order []string) string {
		root := t.TempDir()
		for _, name := range order {
			filename := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filename, []byte("body of "+name+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	reversed := make([]string, len(names))
	for index, name := range names {
		reversed[len(names)-1-index] = name
	}
	forward, err := dependency.HashVendorTree(build(names))
	if err != nil {
		t.Fatal(err)
	}
	backward, err := dependency.HashVendorTree(build(reversed))
	if err != nil {
		t.Fatal(err)
	}
	if forward != backward {
		t.Fatalf("write order changed the vendor hash: %q != %q", forward, backward)
	}
}

// TestVerify8VendorHashIsModeSensitive pins the execute bit as load-bearing: a
// hook script vendored 0755 and one vendored 0644 are different packages, and a
// hash that dropped the mode record would let a chmod pass re-realization
// unnoticed.
func TestVerify8VendorHashIsModeSensitive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	script := filepath.Join(root, "hooks", "check.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte("#!/bin/bash\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	executable, err := dependency.HashVendorTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(script, 0o644); err != nil {
		t.Fatal(err)
	}
	plain, err := dependency.HashVendorTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if executable == plain {
		t.Fatalf("dropping the execute bit did not change the vendor hash: %q", executable)
	}
}

// TestVerify8FinalizeSplicesOnlyTheTesslGitignoreBlock is the one removal shape
// the AC row names that no test held: the Tessl-generated block leaves
// .gitignore while every user line around it stays byte-identical, and the
// splice is reported as one managed-span removal rather than a file delete.
func TestVerify8FinalizeSplicesOnlyTheTesslGitignoreBlock(t *testing.T) {
	const block = "# === Tessl-generated artifacts (managed by tessl) ===\n.tessl/cache/\n# === end Tessl-generated artifacts ===\n"
	const prefix = "# user policy\n/build/\n"
	for _, tc := range []struct{ name, before, want string }{
		{name: "embedded LF", before: prefix + "\n" + block + "\n*.tmp\n", want: prefix + "\n*.tmp\n"},
		{name: "embedded CRLF", before: strings.ReplaceAll(prefix+"\n"+block+"\n*.tmp\n", "\n", "\r\n"),
			want: strings.ReplaceAll(prefix+"\n*.tmp\n", "\n", "\r\n")},
		{name: "at EOF", before: prefix + block, want: prefix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, ".gitignore", tc.before)
			coexist(t, root)
			gitCommitFixture(t, root)
			report, err := finalize(t, root, false)
			if err != nil {
				t.Fatal(err)
			}
			if removal, found := removedPaths(report)[".gitignore"]; !found || removal.Operation != "splice" || removal.ID != "tessl-gitignore" {
				t.Fatalf("gitignore removal = %+v, want a tessl-gitignore splice", removal)
			}
			if got := readProjectFile(t, root, ".gitignore"); got != tc.want {
				t.Fatalf(".gitignore after finalization = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestVerify8LossyRuleProseBlocksFinalizationEndToEnd closes the one
// equivalence sub-case the plan names that only the predicate unit test covers.
// TestFinalizationReadyPredicate calls finalizationReady directly, so it proves
// the conjunct but not the row's Expected column: exit 4 through the CLI, the
// blocked code on stderr, and a project that did not move.
//
// The lossy input is an applyTo: whose prose half has no v1 field. The rule
// still migrates, so nothing else blocks; only the recorded loss should.
func TestVerify8LossyRuleProseBlocksFinalizationEndToEnd(t *testing.T) {
	root := writeUnmappedConsumer(t)
	rule := []byte("---\nalwaysApply: false\napplyTo: internal/**/*.go — Go source only\ndescription: prose with no v1 home\n---\n\nHandle errors.\n")
	if err := os.WriteFile(filepath.Join(root, ".tessl/plugins/example/orphan/rules/always.md"), rule, 0o644); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: newService(vendorPanicRemote{}), fallback: cli.UnavailableApplication{}}
	if stdout, stderr, exitCode := runCLI(t, application,
		"migrate", "tessl", "--project", root, "--vendor-unmapped", "--non-interactive", "--json"); exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("vendor exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	gitCommitFixture(t, root)
	sealed := hashTreeWithModes(t, root)

	stdout, stderr, exitCode := runCLI(t, application,
		"migrate", "tessl", "--project", root, "--finalize", "--non-interactive", "--json")
	if exitCode != cli.ExitConflict {
		t.Fatalf("lossy finalize exit = %d, stdout = %q, stderr = %q, want %d", exitCode, stdout, stderr, cli.ExitConflict)
	}
	if stdout != "" || !strings.Contains(stderr, `"code":"finalization_blocked"`) {
		t.Fatalf("lossy refusal stdout = %q, stderr = %q", stdout, stderr)
	}
	if after := hashTreeWithModes(t, root); !mapsEqual(sealed, after) {
		t.Fatalf("the blocked finalization changed the project: before=%v after=%v", sealed, after)
	}
}

func TestMapPreservesUnjournaledVendorTree(t *testing.T) {
	root := writeUnmappedConsumer(t)
	if _, err := newService(vendorPanicRemote{}).Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	vendorRoot := filepath.Join(root, ".agents/vendor/example/orphan")
	saved := map[string][]byte{}
	if err := filepath.WalkDir(vendorRoot, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		content, readErr := os.ReadFile(name)
		if readErr != nil {
			return readErr
		}
		saved[name] = content
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(saved) == 0 {
		t.Fatal("the vendor fixture staged no files")
	}

	remote := &integrationGitHub{release: dependency.Release{ID: 7, Tag: "v1.0.0"}, commit: strings.Repeat("7", 40), archive: orphanPackageArchive(t)}
	mappings, err := migrate.ParseInlineMappings([]string{"example/orphan=github:example/orphan@latest"})
	if err != nil {
		t.Fatal(err)
	}
	service := newService(remote)
	if _, err := service.Migrate(context.Background(), root, Options{CLIMappings: mappings}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(vendorRoot); !os.IsNotExist(err) {
		t.Fatalf("the committed supersede left the vendor tree behind: %v", err)
	}

	// Recreate the tree after successful cleanup. No lock or journal claims
	// this new tree, so a later invocation must not remove it.
	for name, content := range saved {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := service.realizer.Run(context.Background(), root, nil, realize.ModeCheck); err != nil {
		t.Fatalf("an orphaned vendor tree broke check: %v", err)
	}
	report, err := service.Migrate(context.Background(), root, Options{CLIMappings: mappings})
	if err != nil {
		t.Fatalf("an orphaned vendor tree broke a later migration: %v", err)
	}
	if report.Wrote {
		t.Fatalf("a converged migration wrote because of an orphaned vendor tree: %#v", report)
	}
	for name, want := range saved {
		if got, err := os.ReadFile(name); err != nil || string(got) != string(want) {
			t.Fatalf("unclaimed vendor file %q changed: %v", name, err)
		}
	}
}
