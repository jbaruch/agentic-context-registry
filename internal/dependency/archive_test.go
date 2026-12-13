package dependency

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strings"
	"testing"
)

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
