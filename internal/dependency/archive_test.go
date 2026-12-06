package dependency

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
)

func TestVerifyPackageArchiveIsDeterministic(t *testing.T) {
	t.Parallel()

	repository := Repository{Owner: "owner", Name: "plugin"}
	files := map[string]string{
		"agent-plugin.yaml": "schemaVersion: 1\nname: owner/plugin\nversion: 1.2.3\nsource:\n  repository: https://github.com/owner/plugin\nartifacts:\n  rules:\n    - id: guidance\n      path: rules/guidance.md\n      activation:\n        mode: always\n",
		"rules/guidance.md": "Use deterministic tests.\n",
		"README.md":         "not published\n",
	}
	first, err := verifyPackageArchive(testArchive(t, "owner-plugin-a", files), repository, "")
	if err != nil {
		t.Fatalf("verifyPackageArchive(first) error = %v", err)
	}
	second, err := verifyPackageArchive(testArchive(t, "different-root", files), repository, "")
	if err != nil {
		t.Fatalf("verifyPackageArchive(second) error = %v", err)
	}
	const publisherHash = "sha256:9ad9979f91a1f15f020e7a47af71f1f4900f8424a3d49dca68f65f603060c351"
	if first != second || first.ContentHash != publisherHash || first.Version != "1.2.3" {
		t.Fatalf("verified packages = %#v, %#v, want equal deterministic hashes", first, second)
	}
}

func TestVerifyPackageArchiveRejectsMalformedAndMismatchedContent(t *testing.T) {
	t.Parallel()

	repository := Repository{Owner: "owner", Name: "plugin"}
	tests := []struct {
		name    string
		archive []byte
		want    string
	}{
		{name: "not gzip", archive: []byte("invalid"), want: "valid GitHub tarball"},
		{
			name: "identity mismatch",
			archive: testArchive(t, "root", map[string]string{
				"agent-plugin.yaml": "schemaVersion: 1\nname: other/plugin\nversion: 1.0.0\nsource:\n  repository: https://github.com/other/plugin\nartifacts:\n  rules:\n    - id: guidance\n      path: guidance.md\n      activation:\n        mode: always\n",
				"guidance.md":       "content\n",
			}),
			want: `downloaded package identity "other/plugin" does not match github:owner/plugin; fix agent-plugin.yaml and publish a new release`,
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := verifyPackageArchive(test.archive, repository, "")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("verifyPackageArchive() error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestPackageTemporaryStorageDiagnostics(t *testing.T) {
	const source = "github:owner/plugin"
	ctx := context.Background()
	commit := strings.Repeat("a", 40)
	resolver := NewResolver(&fakeGitHub{
		commits:  map[string]string{commit: commit},
		archives: map[string][]byte{commit: packageArchive(t, "1.0.0", "Use deterministic tests.\n")},
	})
	locked, err := resolver.Resolve(ctx, Declaration{Source: source, Requested: commit})
	if err != nil {
		t.Fatalf("resolve ordinary package fixture: %v", err)
	}
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	_, verifyErr := resolver.Resolve(ctx, Declaration{Source: source, Requested: commit})
	_, _, materializeErr := resolver.MaterializeLocked(ctx, locked)
	for _, check := range []struct {
		purpose string
		err     error
	}{
		{"verification", verifyErr},
		{"materialization", materializeErr},
	} {
		want := "create package " + check.purpose + " directory: "
		if check.err == nil || !strings.HasPrefix(check.err.Error(), want) || !strings.HasSuffix(check.err.Error(), "; verify temporary storage is writable and retry") {
			t.Errorf("temporary storage diagnostic = %v, want prefix %q and retry guidance", check.err, want)
		}
	}
}

func TestArchivePathRejectsTraversalAndMultipleRoots(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"../escape", "/absolute", "root/../../escape", `root\windows`, "root/C:/escape"} {
		if _, _, err := archivePath(name, ""); err == nil {
			t.Errorf("archivePath(%q) succeeded, want traversal rejection", name)
		}
	}
	if _, _, err := archivePath("second/file", "first"); err == nil || !strings.Contains(err.Error(), "multiple roots") {
		t.Fatalf("archivePath(multiple roots) error = %v", err)
	}
}

func testArchive(t *testing.T, root string, files map[string]string) []byte {
	t.Helper()
	var result bytes.Buffer
	gzipWriter := gzip.NewWriter(&result)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: root + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatal(err)
	}
	paths := make([]string, 0, len(files))
	for name := range files {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	for _, name := range paths {
		contents := files[name]
		header := &tar.Header{Name: fmt.Sprintf("%s/%s", root, name), Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(contents))}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write([]byte(contents)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return result.Bytes()
}

func TestPackageArchiveUsesNativeComponentPolicyBeforeStaging(t *testing.T) {
	for _, name := range []string{"rules/notes.md", "rules/NUL.md", "rules/draft./notes.md", "rules/draft /notes.md"} {
		t.Run(name, func(t *testing.T) {
			destination := t.TempDir()
			err := extractPackageArchive(testArchive(t, "root", map[string]string{name: "notes"}), destination, SchemeGitHub, "", nil)
			if runtime.GOOS != "windows" || name == "rules/notes.md" {
				if err != nil {
					t.Fatalf("extract package entry %q: %v", name, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "unsafe Windows path") {
				t.Fatalf("expected unsafe Windows path error, got %v", err)
			}
			entries, err := os.ReadDir(destination)
			if err != nil || len(entries) != 0 {
				t.Fatalf("expected empty staging directory, got %v, %v", entries, err)
			}
		})
	}
}
