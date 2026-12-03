package preserve

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

type countingDirectorySnapshot struct {
	adapter.DirectorySnapshot
	reads map[string]int
}

func (snapshot *countingDirectorySnapshot) ReadFile(path string) (adapter.ObservedFile, error) {
	snapshot.reads[path]++
	return snapshot.DirectorySnapshot.ReadFile(path)
}

type failingScanSnapshot struct {
	adapter.DirectorySnapshot
	file, directory string
	failure         error
	beforeReadDir   func(string)
}

func (snapshot failingScanSnapshot) ReadFile(name string) (adapter.ObservedFile, error) {
	if name == snapshot.file {
		return adapter.ObservedFile{}, snapshot.failure
	}
	return snapshot.DirectorySnapshot.ReadFile(name)
}

func (snapshot failingScanSnapshot) ReadDir(name string) ([]adapter.ObservedEntry, error) {
	if snapshot.beforeReadDir != nil {
		snapshot.beforeReadDir(name)
	}
	if name == snapshot.directory {
		return nil, snapshot.failure
	}
	return snapshot.DirectorySnapshot.ReadDir(name)
}

func TestIncludeScanAttributesVanishedSymlinkTargetDirectory(t *testing.T) {
	project := t.TempDir()
	writeGraphFile(t, project, "AGENTS.md", "# Native\n@alias/style.md\n")
	writeGraphFile(t, project, "notes/style.md", "# Notes\n")
	if err := os.Symlink("notes", filepath.Join(project, "alias")); err != nil {
		t.Fatal(err)
	}
	root, err := adapter.NewRootSnapshot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	moved := filepath.Join(t.TempDir(), "moved notes")
	files, roots, failures, err := indexSnapshotFiles(failingScanSnapshot{
		DirectorySnapshot: root,
		beforeReadDir: func(name string) {
			if name == "notes" {
				if err := os.Rename(filepath.Join(project, name), moved); err != nil {
					t.Fatal(err)
				}
			}
		},
	})
	if err != nil || len(failures) != 1 || !errors.Is(failures[0].err, fs.ErrNotExist) {
		t.Fatalf("index returned failures %v, error %v", failures, err)
	}
	graph, err := discoverIncludeGraph(root.RootPath(), root, files, roots, nil, failures, func(name string) ([]byte, error) {
		file, err := root.ReadFile(name)
		return file.Content, err
	})
	var structural *GraphError
	if graph != nil || !errors.Is(err, fs.ErrNotExist) || errors.As(err, &structural) {
		t.Fatalf("graph = %v, error = %v, want an operational missing-directory error", graph, err)
	}
	for _, want := range []string{`AGENTS.md:2: include "alias/style.md": read project directory "notes"`, "restore the missing path or correct or remove the import"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("diagnostic %q lacks %q", err, want)
		}
	}
	for _, forbidden := range []string{project, moved, "openat", "lstat"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Errorf("diagnostic exposed %q: %v", forbidden, err)
		}
	}
	if _, err := os.Stat(filepath.Join(moved, "style.md")); err != nil {
		t.Fatal(err)
	}
}

func TestIncludeResolutionAfterIndex(t *testing.T) {
	for _, test := range []struct {
		name, include, moved, component, guidance string
		cause                                     error
	}{
		{"directory lost search permission", "notes/style.md", "", "notes/style.md", "read permission and search (execute) permission", fs.ErrPermission},
		{"symlink referent moved", "alias.md", "notes/style.md", "notes/style.md", "restore the missing path or correct or remove the import", fs.ErrNotExist},
		{"symlink referent directory moved", "alias.md", "notes", "notes", "restore the missing path or correct or remove the import", fs.ErrNotExist},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.cause == fs.ErrPermission && os.Geteuid() == 0 {
				t.Skip("chmod permission denial requires a nonprivileged process")
			}
			project := t.TempDir()
			writeGraphFile(t, project, "AGENTS.md", "# Native\n@"+test.include+"\n")
			writeGraphFile(t, project, "notes/style.md", "# Style\n")
			if err := os.Symlink("notes/style.md", filepath.Join(project, "alias.md")); err != nil {
				t.Fatal(err)
			}
			root, err := adapter.NewRootSnapshot(project)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			files, roots, failures, err := indexSnapshotFiles(root)
			if err != nil || len(failures) != 0 {
				t.Fatalf("index failures = %v, error = %v", failures, err)
			}
			var restore func() error
			if test.moved == "" {
				dir := filepath.Join(project, "notes")
				if err := os.Chmod(dir, 0o600); err != nil {
					t.Fatal(err)
				}
				restore = func() error { return os.Chmod(dir, 0o755) }
			} else {
				old, moved := filepath.Join(project, test.moved), filepath.Join(t.TempDir(), "moved")
				if err := os.Rename(old, moved); err != nil {
					t.Fatal(err)
				}
				restore = func() error { return os.Rename(moved, old) }
			}
			graph, err := discoverIncludeGraph(root.RootPath(), root, files, roots, nil, failures, func(name string) ([]byte, error) {
				file, err := root.ReadFile(name)
				return file.Content, err
			})
			if err := restore(); err != nil {
				t.Fatal(err)
			}
			if graph != nil || !errors.Is(err, test.cause) {
				t.Fatalf("graph = %v, error = %v, want operational %v", graph, err, test.cause)
			}
			for _, want := range []string{"AGENTS.md:2:", test.include, test.component, test.guidance} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("diagnostic %q lacks %q", err, want)
				}
			}
			if strings.Contains(err.Error(), project) || strings.Contains(err.Error(), "lstat") {
				t.Errorf("diagnostic contains the native path or syscall: %v", err)
			}
			graph, err = DiscoverIncludeGraphSnapshot(root)
			if err != nil || len(graph.Diagnostics) != 0 || !graph.Reachable("AGENTS.md", "notes/style.md") {
				t.Fatalf("restored scan returned %v, %v", graph, err)
			}
		})
	}
}

func TestIncludeScanFilesystemErrors(t *testing.T) {
	const host = "/host/project"
	for _, test := range []struct {
		name, include, file, directory string
		cause                          error
		want                           []string
	}{
		{
			name: "included file disappeared after indexing", include: "notes.md", file: "notes.md", cause: fs.ErrNotExist,
			want: []string{`CLAUDE.md:2: read instruction file "notes.md"`, "restore the missing path or correct or remove the import"},
		},
		{
			name: "imported native root was queued first", include: "AGENTS.md", file: "AGENTS.md", cause: fs.ErrPermission,
			want: []string{`CLAUDE.md:2: read instruction file "AGENTS.md"`, "read permission and search (execute) permission"},
		},
		{
			name: "included directory disappeared during indexing", include: "notes/style.md", directory: "notes", cause: fs.ErrNotExist,
			want: []string{`CLAUDE.md:2: include "notes/style.md": read project directory "notes"`, "restore the missing path or correct or remove the import"},
		},
		{
			name: "unrelated directory cannot be searched", include: "notes.md", directory: "notes", cause: fs.ErrPermission,
			want: []string{`read project directory "notes"`, "read permission and search (execute) permission"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := adapter.NewFSSnapshot(fstest.MapFS{
				"AGENTS.md":      {Data: []byte("# Native\n")},
				"CLAUDE.md":      {Data: []byte("# Native\n@" + test.include + "\n")},
				"notes.md":       {Data: []byte("# Notes\n")},
				"notes/style.md": {Data: []byte("# Style\n")},
			})
			failedPath := test.file + test.directory
			native := &fs.PathError{Op: "openat", Path: host + "/" + failedPath, Err: test.cause}
			graph, err := DiscoverIncludeGraphSnapshot(failingScanSnapshot{
				DirectorySnapshot: base, file: test.file, directory: test.directory, failure: native,
			})
			var structural *GraphError
			if graph != nil || !errors.Is(err, native) || !errors.Is(err, test.cause) || errors.As(err, &structural) {
				t.Fatalf("graph = %v, error = %v, want operational failure wrapping %v", graph, err, test.cause)
			}
			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("diagnostic %q lacks %q", err, want)
				}
			}
			if strings.Contains(err.Error(), host) || strings.Contains(err.Error(), "openat") {
				t.Errorf("diagnostic exposed native path or syscall: %v", err)
			}
		})
	}
}

func TestDiscoverIncludeGraphReusesNestedInstructions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeGraphFile(t, root, "CLAUDE.md", "# Claude\n@AGENTS.md follow instructions\n")
	writeGraphFile(t, root, "AGENTS.md", "@.tessl/RULES.md follow rules\n")
	writeGraphFile(t, root, ".tessl/RULES.md", "# Rules\n")

	graph, err := DiscoverIncludeGraph(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.ValidateSelected([]string{"CLAUDE.md"}); err != nil {
		t.Fatal(err)
	}
	if !graph.Reachable("CLAUDE.md", ".tessl/RULES.md") {
		t.Fatal("nested rules file is not reachable")
	}
	if host, ok := graph.DeepestSharedHost([]string{"CLAUDE.md"}); !ok || host != ".tessl/RULES.md" {
		t.Fatalf("DeepestSharedHost() = %q, %t", host, ok)
	}
}

func TestDeepestSharedHostExcludesManifestEvidencedTesslPaths(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		included string
	}{
		"plugin tree":   {included: ".tessl/plugins/example/alpha/rules/always.md"},
		"native prefix": {included: "instructions/tessl__example__alpha.md"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeGraphFile(t, root, "tessl.json", "{}\n")
			writeGraphFile(t, root, "AGENTS.md", "@"+test.included+"\n")
			writeGraphFile(t, root, test.included, "# Tessl-owned\n")

			graph, err := DiscoverIncludeGraph(root)
			if err != nil {
				t.Fatal(err)
			}
			if host, ok := graph.DeepestSharedHost([]string{"AGENTS.md"}); !ok || host != "AGENTS.md" {
				t.Fatalf("DeepestSharedHost() = %q, %t, want AGENTS.md, true", host, ok)
			}
		})
	}
}

func TestDeepestSharedHostStopsWhereIncludesFanOut(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		files map[string]string
		roots []string
		want  string
	}{
		"root importing sibling files": {
			files: map[string]string{
				"CLAUDE.md":            "@docs/architecture.md\n@docs/conventions.md\n",
				"docs/architecture.md": "# Architecture\n",
				"docs/conventions.md":  "# Conventions\n",
			},
			roots: []string{"CLAUDE.md"},
			want:  "CLAUDE.md",
		},
		"chain ending in a fan-out": {
			files: map[string]string{
				"CLAUDE.md":           "@AGENTS.md\n",
				"AGENTS.md":           "@.tessl/RULES.md\n",
				".tessl/RULES.md":     "@plugins/a.md\n@plugins/b.md\n",
				".tessl/plugins/a.md": "# a\n",
				".tessl/plugins/b.md": "# b\n",
			},
			roots: []string{"CLAUDE.md"},
			want:  ".tessl/RULES.md",
		},
		"shared chain beside a sibling import": {
			files: map[string]string{
				"CLAUDE.md":           "@AGENTS.md\n@docs/claude-only.md\n",
				"AGENTS.md":           "@.tessl/RULES.md\n",
				".tessl/RULES.md":     "# Rules\n",
				"docs/claude-only.md": "# Claude only\n",
			},
			roots: []string{"AGENTS.md", "CLAUDE.md"},
			want:  ".tessl/RULES.md",
		},
		"Tessl-owned import is not a sibling": {
			files: map[string]string{
				"tessl.json": "{}\n",
				"AGENTS.md":  "@.tessl/plugins/example/alpha/rules/always.md\n@instructions/user-rules.md\n",
				".tessl/plugins/example/alpha/rules/always.md": "# Tessl-owned\n",
				"instructions/user-rules.md":                   "# User rules\n",
			},
			roots: []string{"AGENTS.md"},
			want:  "instructions/user-rules.md",
		},
		"two hostable imports beside a Tessl-owned one": {
			files: map[string]string{
				"tessl.json": "{}\n",
				"AGENTS.md":  "@.tessl/plugins/example/alpha/rules/always.md\n@docs/a.md\n@docs/b.md\n",
				".tessl/plugins/example/alpha/rules/always.md": "# Tessl-owned\n",
				"docs/a.md": "# a\n",
				"docs/b.md": "# b\n",
			},
			roots: []string{"AGENTS.md"},
			want:  "AGENTS.md",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for filename, content := range test.files {
				writeGraphFile(t, root, filename, content)
			}
			graph, err := DiscoverIncludeGraph(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := graph.ValidateSelected(test.roots); err != nil {
				t.Fatal(err)
			}
			if host, ok := graph.DeepestSharedHost(test.roots); !ok || host != test.want {
				t.Fatalf("DeepestSharedHost(%q) = %q, %t, want %q, true", test.roots, host, ok, test.want)
			}
		})
	}
}

func TestDiscoverIncludeGraphSnapshotReadsOnlyReachableFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeGraphFile(t, root, "CLAUDE.md", "@notes.txt\n")
	writeGraphFile(t, root, "notes.txt", "# Included non-Markdown target\n")
	writeGraphFile(t, root, "assets/unrelated.bin", "must not be opened\n")
	snapshot := &countingDirectorySnapshot{
		DirectorySnapshot: adapter.NewFSSnapshot(os.DirFS(root)),
		reads:             make(map[string]int),
	}

	graph, err := DiscoverIncludeGraphSnapshot(snapshot, "CLAUDE.md")
	if err != nil {
		t.Fatal(err)
	}
	if !graph.Reachable("CLAUDE.md", "notes.txt") {
		t.Fatal("non-Markdown include target is not reachable")
	}
	if snapshot.reads["CLAUDE.md"] != 1 || snapshot.reads["notes.txt"] != 1 {
		t.Fatalf("reachable reads = %#v, want CLAUDE.md and notes.txt once", snapshot.reads)
	}
	if snapshot.reads["assets/unrelated.bin"] != 0 || len(snapshot.reads) != 2 {
		t.Fatalf("unrelated file was opened: reads = %#v", snapshot.reads)
	}
}

func TestDiscoverIncludeGraphReportsAffectedFailures(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		files map[string]string
		code  string
	}{
		"duplicate": {
			files: map[string]string{"CLAUDE.md": "@AGENTS.md\n@AGENTS.md again\n", "AGENTS.md": "# agents\n"},
			code:  CodeDuplicateInclude,
		},
		"duplicate spellings": {
			files: map[string]string{"CLAUDE.md": "@./AGENTS.md\n@rules/../AGENTS.md\n", "AGENTS.md": "# agents\n", "rules/style.md": "# Style\n"},
			code:  CodeDuplicateInclude,
		},
		"cycle": {
			files: map[string]string{"CLAUDE.md": "@AGENTS.md\n", "AGENTS.md": "@CLAUDE.md\n"},
			code:  CodeIncludeCycle,
		},
		"cycle spellings": {
			files: map[string]string{"CLAUDE.md": "@./AGENTS.md\n", "AGENTS.md": "@rules/../CLAUDE.md\n", "rules/style.md": "# Style\n"},
			code:  CodeIncludeCycle,
		},
		"unresolved": {
			files: map[string]string{"CLAUDE.md": "@missing.md\n"},
			code:  CodeUnresolvedInclude,
		},
		"escaping parent": {
			files: map[string]string{"CLAUDE.md": "@../outside.md\n"},
			code:  CodeInvalidInclude,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for filename, content := range test.files {
				writeGraphFile(t, root, filename, content)
			}
			graph, err := DiscoverIncludeGraph(root)
			if err != nil {
				t.Fatal(err)
			}
			var graphErr *GraphError
			if err := graph.ValidateSelected([]string{"CLAUDE.md"}); !errors.As(err, &graphErr) {
				t.Fatalf("ValidateSelected() error = %v", err)
			}
			found := false
			for _, diagnostic := range graphErr.Diagnostics {
				if diagnostic.Code == test.code && len(diagnostic.Chain) != 0 {
					found = true
				}
			}
			if !found {
				t.Fatalf("diagnostics = %#v, want %s with chain", graphErr.Diagnostics, test.code)
			}
		})
	}
}

func TestDiscoverIncludeGraphResolvesParentIncludesInsideProject(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeGraphFile(t, root, ".claude/CLAUDE.md", "@../rules/style.md\n")
	writeGraphFile(t, root, "rules/style.md", "# Style\n")
	writeGraphFile(t, root, "nested/AGENTS.md", "@../../outside.md\n")

	graph, err := DiscoverIncludeGraph(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.ValidateSelected([]string{".claude/CLAUDE.md"}); err != nil {
		t.Fatalf("in-project parent include blocked its root: %v", err)
	}
	if !graph.Reachable(".claude/CLAUDE.md", "rules/style.md") {
		t.Fatal("parent include did not resolve against the importing file's directory")
	}
	var graphErr *GraphError
	if err := graph.ValidateSelected([]string{"nested/AGENTS.md"}); !errors.As(err, &graphErr) {
		t.Fatalf("escaping parent include: ValidateSelected() error = %v", err)
	}
	if len(graphErr.Diagnostics) != 1 || graphErr.Diagnostics[0].Code != CodeInvalidInclude ||
		!strings.Contains(graphErr.Diagnostics[0].Message, "escapes the project") {
		t.Fatalf("escaping parent include diagnostics = %#v", graphErr.Diagnostics)
	}
}

func TestDiscoverIncludeGraphIncludeSpellings(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, source, token, target, code, message string
	}{
		{name: "plain", token: "rules/style.md"},
		{name: "dot", token: "./rules/style.md"},
		{name: "parent component", token: "rules/../rules/style.md"},
		{name: "repeated separators", token: "rules//style.md"},
		{name: "absolute", token: "{root}/rules/style.md"},
		{name: "absolute parent component", token: "{root}/rules/../rules/style.md"},
		{name: "symlink parent escape", token: "bridge/../rules/style.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "absolute symlink parent escape", token: "{root}/bridge/../rules/style.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "symlink parent missing escape", token: "bridge/../rules/missing.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "symlink parent missing directory escape", token: "bridge/../new/rules.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "in-project symlink parent", token: "inside-bridge/../rules/style.md", target: "nested/rules/style.md"},
		{name: "absolute in-project symlink parent", token: "{root}/inside-bridge/../rules/style.md", target: "nested/rules/style.md"},
		{name: "leave and reenter", token: "../project/rules/style.md"},
		{name: "nested parent", source: ".claude/CLAUDE.md", token: "../rules/style.md"},
		{name: "nested dot", source: ".claude/CLAUDE.md", token: "../rules/./style.md"},
		{name: "nested leading dot", source: ".claude/CLAUDE.md", token: "./../rules/style.md"},
		{name: "nested repeated separators", source: ".claude/CLAUDE.md", token: "..//rules/style.md"},
		{name: "nested absolute", source: ".claude/CLAUDE.md", token: "{root}/rules/style.md"},
		{name: "parent escape", token: "../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "dot escape", token: "./../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "parent component escape", token: "rules/../../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "repeated separators escape", token: "rules//../../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "nested escape", source: ".claude/CLAUDE.md", token: "../../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "nested dot escape", source: ".claude/CLAUDE.md", token: "../.././outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "nested leading dot escape", source: ".claude/CLAUDE.md", token: "./../../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "absolute escape", token: "{root}/../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "absolute prefix escape", token: "{root}-sibling/style.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "bare parent escape", token: "..", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "symlink file", token: "./link.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "symlink directory", token: "linked//style.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "symlink chain", token: "chain.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "absolute symlink file", token: "{root}/link.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "absolute symlink directory", token: "{root}/linked/style.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "in-project symlink", token: "inside-link.md"},
		{name: "missing", token: "./rules/missing.md", code: CodeUnresolvedInclude, message: `include "rules/missing.md" does not resolve to a regular file`},
		{name: "missing directory", token: "new/rules.md", code: CodeUnresolvedInclude, message: `include "new/rules.md" does not resolve to a regular file`},
		{name: "absolute missing parent traversal", token: "{root}/new/../rules/style.md", code: CodeUnresolvedInclude, message: "include does not resolve to a regular file"},
		{name: "relative missing parent traversal", token: "new/../rules/style.md", code: CodeUnresolvedInclude, message: "include does not resolve to a regular file"},
		{name: "double leading separator missing traversal", token: "/{root}/new/../rules/style.md", code: CodeUnresolvedInclude, message: "include does not resolve to a regular file"},
		{name: "double leading separator escape", token: "/{root}/../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "absolute leading dot missing traversal", token: "/.{root}/new/../rules/style.md", code: CodeUnresolvedInclude, message: "include does not resolve to a regular file"},
		{name: "absolute leading dot", token: "/.{root}/rules/style.md"},
		{name: "double leading separator", token: "/{root}/rules/style.md"},
		{name: "absolute NUL", token: "{root}/rules/\x00style.md", code: CodeInvalidInclude, message: "include path is empty or contains NUL"},
		{name: "canonical missing traversal", token: "{canonical}/new/../rules/style.md", code: CodeUnresolvedInclude, message: "include does not resolve to a regular file"},
		{name: "canonical escape", token: "{canonical}/../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "canonical symlink escape", token: "{canonical}/bridge/../rules/style.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "canonical dangling symlink", token: "{canonical}/dangling", code: CodeInvalidInclude, message: "cannot resolve include path; check path components, symlinks, and access permissions"},
		{name: "aliased missing traversal", token: "{alias}/new/../rules/style.md", code: CodeUnresolvedInclude, message: "include does not resolve to a regular file"},
		{name: "aliased escape", token: "{alias}/../outside.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "aliased symlink escape", token: "{alias}/bridge/../rules/style.md", code: CodeInvalidInclude, message: "include path escapes the project"},
		{name: "aliased dangling symlink", token: "{alias}/dangling", code: CodeInvalidInclude, message: "cannot resolve include path; check path components, symlinks, and access permissions"},
		{name: "two missing directories", token: "new/nested/rules.md", code: CodeUnresolvedInclude, message: `include "new/nested/rules.md" does not resolve to a regular file`},
		{name: "missing directory inside symlink", token: "inside-bridge/new/rules.md", code: CodeUnresolvedInclude, message: `include "nested/child/new/rules.md" does not resolve to a regular file`},
		{name: "dangling symlink", token: "dangling", code: CodeInvalidInclude, message: "cannot resolve include path; check path components, symlinks, and access permissions"},
		{name: "dangling symlink directory", token: "dangling/new/rules.md", code: CodeInvalidInclude, message: "cannot resolve include path; check path components, symlinks, and access permissions"},
		{name: "directory", token: ".", code: CodeUnresolvedInclude, message: `include "." does not resolve to a regular file`},
		{name: "NUL", token: "rules/\x00style.md", code: CodeInvalidInclude, message: "include path is empty or contains NUL"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			root := filepath.Join(parent, "project")
			source := test.source
			if source == "" {
				source = "CLAUDE.md"
			}
			canonicalParent, err := filepath.EvalSymlinks(parent)
			if err != nil {
				t.Fatal(err)
			}
			canonicalRoot := filepath.Join(canonicalParent, "project")
			aliasParent := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(canonicalParent, aliasParent); err != nil {
				t.Fatal(err)
			}
			aliasRoot := filepath.Join(aliasParent, "project")
			if strings.Contains(test.token, "{canonical}") {
				root = aliasRoot
			}
			token := strings.NewReplacer("{root}", filepath.ToSlash(root), "{canonical}", filepath.ToSlash(canonicalRoot), "{alias}", filepath.ToSlash(aliasRoot)).Replace(test.token)
			writeGraphFile(t, root, source, "@"+token+"\n")
			writeGraphFile(t, root, "rules/style.md", "# Style\n")
			writeGraphFile(t, root, "nested/child/placeholder.md", "# Nested\n")
			writeGraphFile(t, root, "nested/rules/style.md", "# Real style\n")
			writeGraphFile(t, parent, "outside.md", "# Outside\n")
			writeGraphFile(t, parent, "project-sibling/style.md", "# Outside\n")
			writeGraphFile(t, parent, "outside/nested/placeholder.md", "# Nested\n")
			writeGraphFile(t, parent, "outside/rules/style.md", "# Outside style\n")
			for name, target := range map[string]string{
				"bridge":         "../outside/nested",
				"link.md":        "../outside.md",
				"linked":         "../project-sibling",
				"chain.md":       "link.md",
				"inside-link.md": "rules/style.md",
				"inside-bridge":  "nested/child",
				"dangling":       "new",
			} {
				if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
			workingDir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			relativeRoot, err := filepath.Rel(workingDir, root)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := adapter.NewRootSnapshot(relativeRoot)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := snapshot.Close(); err != nil {
					t.Error(err)
				}
			})
			for _, discovery := range []string{"disk", "snapshot", "selected snapshot"} {
				t.Run(discovery, func(t *testing.T) {
					var graph *IncludeGraph
					var err error
					switch discovery {
					case "disk":
						graph, err = DiscoverIncludeGraph(root)
					case "snapshot":
						graph, err = DiscoverIncludeGraphSnapshot(snapshot)
					case "selected snapshot":
						graph, err = DiscoverSelectedIncludeGraph(snapshot, []string{source})
					}
					if err != nil {
						t.Fatal(err)
					}
					err = graph.ValidateSelected([]string{source})
					if test.code == "" {
						target := test.target
						if target == "" {
							target = "rules/style.md"
						}
						if err != nil || len(graph.Diagnostics) != 0 || !graph.Reachable(source, target) {
							t.Fatalf("include %q: error = %v, graph = %#v", token, err, graph)
						}
						if host, ok := graph.DeepestSharedHost([]string{source}); !ok || host != target {
							t.Fatalf("include %q: host = %q, %t, want %q", token, host, ok, target)
						}
						if len(graph.Edges) != 1 || graph.Edges[0] != (IncludeEdge{From: source, To: target, Line: 1}) {
							t.Fatalf("include %q: edges = %#v", token, graph.Edges)
						}
						return
					}
					var graphErr *GraphError
					if !errors.As(err, &graphErr) || len(graphErr.Diagnostics) != 1 {
						t.Fatalf("include %q: error = %v, want one %s diagnostic", token, err, test.code)
					}
					diagnostic := graphErr.Diagnostics[0]
					if diagnostic.Code != test.code || diagnostic.Path != source || diagnostic.Line != 1 || diagnostic.Message != test.message {
						t.Fatalf("include %q: diagnostic = %#v, want %s: %s", token, diagnostic, test.code, test.message)
					}
					if test.code == CodeInvalidInclude || test.message == "include does not resolve to a regular file" {
						if len(graph.Edges) != 0 {
							t.Fatalf("failed normalization created edges: %#v", graph.Edges)
						}
						if host, ok := graph.DeepestSharedHost([]string{source}); !ok || host != source {
							t.Fatalf("failed normalization host = %q, %t, want %q", host, ok, source)
						}
					}
					encoded, err := json.Marshal(graphErr)
					if err != nil {
						t.Fatal(err)
					}
					for _, output := range []string{graphErr.Error(), string(encoded)} {
						for _, prefix := range []string{parent, canonicalParent, aliasParent} {
							if strings.Contains(output, filepath.ToSlash(prefix)) {
								t.Fatalf("include %q: diagnostic exposes absolute prefix: %s", token, output)
							}
						}
					}
				})
			}
		})
	}
}

func TestNormalizeIncludePathFailureReasons(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeGraphFile(t, root, "rules/style.md", "# Style\n")
	for _, test := range []struct {
		name, root, token, reason string
		files                     map[string]projectFile
		unresolved                bool
	}{
		{name: "empty", root: root, reason: "include path is empty or contains NUL"},
		{name: "NUL", root: root, token: root + "/rules/\x00style.md", reason: "include path is empty or contains NUL"},
		{name: "rootless absolute", token: root + "/rules/style.md", reason: "absolute include path requires a filesystem project root"},
		{name: "rootless symlink", token: "bridge/../rules/style.md", files: map[string]projectFile{"bridge": {mode: fs.ModeSymlink}}, reason: "include path traverses a symlink without a filesystem project root"},
		{name: "missing traversal", root: root, token: "new/../rules/style.md", reason: "include does not resolve to a regular file", unresolved: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			target, err := normalizeIncludePath(test.root, "CLAUDE.md", test.token, test.files, nil)
			if target != "" || err == nil || err.Error() != test.reason {
				t.Fatalf("normalizeIncludePath() = %q, %v, want empty target and %q", target, err, test.reason)
			}
			if errors.Is(err, errUnresolvedInclude) != test.unresolved {
				t.Fatalf("errors.Is(err, errUnresolvedInclude) = %t, want %t", errors.Is(err, errUnresolvedInclude), test.unresolved)
			}
			if strings.Contains(err.Error(), filepath.ToSlash(root)) {
				t.Fatalf("normalization error exposes project root: %v", err)
			}
		})
	}
}

func TestDiscoverIncludeGraphUnrootedSnapshotRejectsSymlinkParentEscape(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	root := filepath.Join(parent, "project")
	writeGraphFile(t, root, "CLAUDE.md", "@bridge/../rules/style.md\n")
	writeGraphFile(t, root, "rules/style.md", "# Local decoy\n")
	writeGraphFile(t, parent, "outside/nested/placeholder.md", "# Nested\n")
	writeGraphFile(t, parent, "outside/rules/style.md", "# Outside\n")
	if err := os.Symlink("../outside/nested", filepath.Join(root, "bridge")); err != nil {
		t.Fatal(err)
	}
	snapshot := adapter.NewFSSnapshot(os.DirFS(root))
	for _, selected := range []bool{false, true} {
		var graph *IncludeGraph
		var err error
		if selected {
			graph, err = DiscoverSelectedIncludeGraph(snapshot, []string{"CLAUDE.md"})
		} else {
			graph, err = DiscoverIncludeGraphSnapshot(snapshot)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := graph.ValidateSelected([]string{"CLAUDE.md"}); err == nil {
			t.Errorf("selected=%t: accepted an outside-resolving include", selected)
		}
		if graph.Reachable("CLAUDE.md", "rules/style.md") {
			t.Errorf("selected=%t: selected the local decoy", selected)
		}
	}
}

func TestDiscoverIncludeGraphRejectsMissingParentTraversal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, token, target string
		symlink             bool
	}{
		{name: "existing regular file", token: "new/../rules/style.md", target: "rules/style.md"},
		{name: "pending symlinked host", token: "missing/../.claude/CLAUDE.md", target: ".claude/CLAUDE.md", symlink: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			root := filepath.Join(parent, "project")
			writeGraphFile(t, root, "CLAUDE.md", "@"+test.token+"\n")
			if test.symlink {
				writeGraphFile(t, parent, "outside/claude/CLAUDE.md", "# Outside\n")
				if err := os.Symlink("../outside/claude", filepath.Join(root, ".claude")); err != nil {
					t.Fatal(err)
				}
			} else {
				writeGraphFile(t, root, test.target, "# Style\n")
			}
			// Keep the raw spelling: Join would erase the missing parent.
			if _, err := os.ReadFile(root + "/" + test.token); !os.IsNotExist(err) {
				t.Fatalf("raw include error = %v, want ENOENT", err)
			}
			snapshot, err := adapter.NewRootSnapshot(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := snapshot.Close(); err != nil {
					t.Error(err)
				}
			})
			for _, discovery := range []string{"disk", "snapshot", "selected snapshot"} {
				t.Run(discovery, func(t *testing.T) {
					var graph *IncludeGraph
					var err error
					switch discovery {
					case "disk":
						graph, err = DiscoverIncludeGraph(root)
					case "snapshot":
						graph, err = DiscoverIncludeGraphSnapshot(snapshot)
					case "selected snapshot":
						graph, err = DiscoverSelectedIncludeGraph(snapshot, []string{"CLAUDE.md", test.target})
					}
					if err != nil {
						t.Fatal(err)
					}
					if len(graph.Edges) != 0 || graph.Reachable("CLAUDE.md", test.target) {
						t.Fatalf("unresolved include created edges: %#v", graph.Edges)
					}
					var graphErr *GraphError
					err = graph.ValidateSelected([]string{"CLAUDE.md"})
					if !errors.As(err, &graphErr) || len(graphErr.Diagnostics) != 1 {
						t.Fatalf("include %q: error = %v, want one unresolved diagnostic", test.token, err)
					}
					diagnostic := graphErr.Diagnostics[0]
					if diagnostic.Code != CodeUnresolvedInclude || diagnostic.Path != "CLAUDE.md" || diagnostic.Line != 1 ||
						diagnostic.Message != "include does not resolve to a regular file" {
						t.Fatalf("include %q: unexpected diagnostic = %#v", test.token, diagnostic)
					}
					if host, ok := graph.DeepestSharedHost([]string{"CLAUDE.md"}); ok && host == test.target {
						t.Fatalf("unresolved include selected collapsed host %q", host)
					}
				})
			}
		})
	}
}

func TestDiscoverSelectedIncludeGraphMissingHost(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, token, target string
		refuse              bool
	}{
		{name: "dot", token: "./AGENTS.md"},
		{name: "parent", token: "rules/../AGENTS.md"},
		{name: "absolute", token: "{root}/AGENTS.md"},
		{name: "missing directory", token: "new/AGENTS.md", target: "new/AGENTS.md"},
		{name: "two missing directories", token: "new/nested/AGENTS.md", target: "new/nested/AGENTS.md"},
		{name: "symlink escape", token: "bridge/../AGENTS.md", refuse: true},
		{name: "absolute symlink escape", token: "{root}/bridge/../AGENTS.md", refuse: true},
		{name: "dangling symlink", token: "dangling.md", refuse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			root := filepath.Join(parent, "project")
			token := strings.ReplaceAll(test.token, "{root}", filepath.ToSlash(root))
			target := test.target
			if target == "" {
				target = "AGENTS.md"
			}
			writeGraphFile(t, root, "CLAUDE.md", "@"+token+"\n")
			writeGraphFile(t, root, "rules/style.md", "# Style\n")
			writeGraphFile(t, parent, "outside/nested/placeholder.md", "# Outside\n")
			for name, target := range map[string]string{
				"bridge":      "../outside/nested",
				"dangling.md": "../outside/AGENTS.md",
			} {
				if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
			snapshot, err := adapter.NewRootSnapshot(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := snapshot.Close(); err != nil {
					t.Error(err)
				}
			})
			graph, err := DiscoverSelectedIncludeGraph(snapshot, []string{"CLAUDE.md", target, "dangling.md"})
			if err != nil {
				t.Fatal(err)
			}
			err = graph.ValidateSelected([]string{"CLAUDE.md"})
			if test.refuse {
				var graphErr *GraphError
				if !errors.As(err, &graphErr) || len(graphErr.Diagnostics) != 1 || graphErr.Diagnostics[0].Code != CodeInvalidInclude {
					t.Fatalf("unsafe missing host accepted: %v", err)
				}
			} else if err != nil || !graph.Reachable("CLAUDE.md", target) {
				t.Fatalf("missing selected host: reachable = %t, error = %v", graph.Reachable("CLAUDE.md", target), err)
			}
		})
	}
}

func TestDiscoverIncludeGraphRejectsTransitiveDuplicatePath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeGraphFile(t, root, "CLAUDE.md", "@one.md\n@two.md\n")
	writeGraphFile(t, root, "one.md", "@leaf.md\n")
	writeGraphFile(t, root, "two.md", "@leaf.md\n")
	writeGraphFile(t, root, "leaf.md", "# leaf\n")
	graph, err := DiscoverIncludeGraph(root)
	if err != nil {
		t.Fatal(err)
	}
	var graphErr *GraphError
	if err := graph.ValidateSelected([]string{"CLAUDE.md"}); !errors.As(err, &graphErr) {
		t.Fatalf("ValidateSelected() error = %v", err)
	}
	found := false
	for _, diagnostic := range graphErr.Diagnostics {
		if diagnostic.Code == CodeDuplicateInclude && strings.Contains(diagnostic.Message, "more than one include path") {
			found = true
		}
	}
	if !found {
		t.Fatalf("diagnostics = %#v", graphErr.Diagnostics)
	}
}

func TestDiscoverIncludeGraphLeavesUntouchedFailureAsWarning(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeGraphFile(t, root, "CLAUDE.md", "@nested/good.md\n")
	writeGraphFile(t, root, "nested/good.md", "# good\n")
	writeGraphFile(t, root, "other/AGENTS.md", "@missing.md\n")

	graph, err := DiscoverIncludeGraph(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.ValidateSelected([]string{"CLAUDE.md"}); err != nil {
		t.Fatalf("unrelated component blocked selected root: %v", err)
	}
	if len(graph.Diagnostics) != 1 || graph.Diagnostics[0].Code != CodeUnresolvedInclude {
		t.Fatalf("Diagnostics = %#v", graph.Diagnostics)
	}
}

func TestVendoredInstructionFileIsNotAnIncludeRoot(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeGraphFile(t, root, "CLAUDE.md", "# Project instructions\n")
	writeGraphFile(t, root, ".agents/vendor/example/orphan/AGENTS.md", "@missing.md\n")

	filesystemGraph, err := DiscoverIncludeGraph(root)
	if err != nil {
		t.Fatal(err)
	}
	snapshotGraph, err := DiscoverIncludeGraphSnapshot(adapter.NewFSSnapshot(os.DirFS(root)))
	if err != nil {
		t.Fatal(err)
	}
	for name, graph := range map[string]*IncludeGraph{"filesystem": filesystemGraph, "snapshot": snapshotGraph} {
		if len(graph.Roots) != 1 || graph.Roots[0] != "CLAUDE.md" || len(graph.Diagnostics) != 0 {
			t.Fatalf("%s graph = %#v, want vendored instructions excluded", name, graph)
		}
	}
}

func TestDiscoverIncludeGraphIgnoresFencesAndManagedBlocks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	managed := compileMissingMarkdown(t, testMarkdownInsertion("rule-a", "@also-missing.md\n"))
	content := append([]byte("```md\n@missing.md\n```\n"), managed.Candidate.Content...)
	content = append(content, []byte("@AGENTS.md\n")...)
	writeGraphFile(t, root, "CLAUDE.md", string(content))
	writeGraphFile(t, root, "AGENTS.md", "# agents\n")
	graph, err := DiscoverIncludeGraph(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(graph.Diagnostics) != 0 || !graph.Reachable("CLAUDE.md", "AGENTS.md") {
		t.Fatalf("graph = %#v", graph)
	}
}

func TestDiscoverIncludeGraphDoesNotToggleOnMarkerDocumentation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeGraphFile(t, root, "CLAUDE.md", "<!-- acr:begin this is documentation, not a marker -->\n@AGENTS.md\n")
	writeGraphFile(t, root, "AGENTS.md", "# agents\n")
	graph, err := DiscoverIncludeGraph(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(graph.Diagnostics) != 0 || !graph.Reachable("CLAUDE.md", "AGENTS.md") {
		t.Fatalf("marker documentation changed graph state: %#v", graph)
	}
}

func writeGraphFile(t *testing.T, root, filename, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(filename))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
