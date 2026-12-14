package publish

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestHostileArchivePreservesExecuteBit(t *testing.T) {
	t.Parallel()

	manifestBytes := []byte("schemaVersion: 1\nname: owner/plugin\nversion: 1.2.3\nsource:\n  repository: https://github.com/owner/plugin\nartifacts:\n  scripts:\n    - id: check\n      path: scripts/check.sh\n")
	script := []byte("#!/bin/sh\r\nexit 0\r\n")
	value := manifest.Manifest{
		SchemaVersion: 1, Name: "owner/plugin", Version: "1.2.3",
		Source:    manifest.Source{Repository: "https://github.com/owner/plugin"},
		Artifacts: manifest.Artifacts{Scripts: []manifest.ScriptArtifact{{ID: "check", Path: "scripts/check.sh"}}},
	}
	regular := []File{
		{Path: manifest.Filename, Mode: 0o644, Content: manifestBytes},
		{Path: "scripts/check.sh", Mode: 0o644, Content: script},
	}
	executable := []File{
		{Path: manifest.Filename, Mode: 0o644, Content: manifestBytes},
		{Path: "scripts/check.sh", Mode: 0o755, Content: script},
	}
	regularAssets, err := BuildReleaseAssets(value, Identity{Tag: "v1.2.3", Commit: strings.Repeat("a", 40)}, regular, []adapter.Descriptor{{ID: "fixture", Version: "1.0.0", Boundary: 1}}, "acr test")
	if err != nil {
		t.Fatal(err)
	}
	executableAssets, err := BuildReleaseAssets(value, Identity{Tag: "v1.2.3", Commit: strings.Repeat("a", 40)}, executable, []adapter.Descriptor{{ID: "fixture", Version: "1.0.0", Boundary: 1}}, "acr test")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(regularAssets.Archive.Bytes, executableAssets.Archive.Bytes) {
		t.Fatal("0644 and 0755 produced identical archives")
	}
	if regularAssets.Evidence.ContentHash == executableAssets.Evidence.ContentHash {
		t.Fatal("0644 and 0755 produced identical content hashes")
	}
	if tarFileMode(t, executableAssets.Archive.Bytes, "plugin-1.2.3/scripts/check.sh") != 0o755 {
		t.Fatal("executable entry lost the 0755 mode")
	}
	if tarFileMode(t, regularAssets.Archive.Bytes, "plugin-1.2.3/agent-plugin.yaml") != 0o644 {
		t.Fatal("rule-equivalent file lost the 0644 mode")
	}

	destination := t.TempDir()
	if err := dependency.ExtractPackageArchive(executableAssets.Archive.Bytes, destination); err != nil {
		t.Fatal(err)
	}
	extracted, err := manifest.Load(destination)
	if err != nil {
		t.Fatal(err)
	}
	contentHash, err := dependency.HashPackageFiles(destination, extracted)
	if err != nil {
		t.Fatal(err)
	}
	if contentHash != executableAssets.Evidence.ContentHash {
		t.Fatalf("consumer hash = %s, published %s", contentHash, executableAssets.Evidence.ContentHash)
	}
}

func writeHostileFile(t *testing.T, root, relative, content string) {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertManifestCode(t *testing.T, err error, want manifest.ErrorCode) {
	t.Helper()
	var validation *manifest.ValidationErrors
	if !errors.As(err, &validation) || !validation.Has(want) {
		t.Fatalf("error = %#v, want manifest code %s", err, want)
	}
}

func tarEntryNames(t *testing.T, archive []byte) []string {
	t.Helper()
	var names []string
	for _, header := range tarHeaders(t, archive) {
		names = append(names, header.Name)
	}
	return names
}

func tarFileContent(t *testing.T, archive []byte, name string) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tarReader := tar.NewReader(reader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			t.Fatalf("archive omitted %q", name)
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == name {
			content, err := io.ReadAll(tarReader)
			if err != nil {
				t.Fatal(err)
			}
			return content
		}
	}
}

func tarFileMode(t *testing.T, archive []byte, name string) int64 {
	t.Helper()
	return tarHeaderNamed(t, archive, name).Mode
}

func tarHeaderNamed(t *testing.T, archive []byte, name string) *tar.Header {
	t.Helper()
	for _, header := range tarHeaders(t, archive) {
		if header.Name == name {
			return header
		}
	}
	t.Fatalf("archive omitted %q", name)
	return nil
}

func tarHeaders(t *testing.T, archive []byte) []*tar.Header {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tarReader := tar.NewReader(reader)
	var headers []*tar.Header
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			return headers
		}
		if err != nil {
			t.Fatal(err)
		}
		copied := *header
		headers = append(headers, &copied)
	}
}
