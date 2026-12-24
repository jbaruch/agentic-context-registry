package dependency

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestAgentPluginsNativeManifestPrecedence(t *testing.T) {
	repository := Repository{Owner: "owner", Name: "plugin"}
	files := map[string]string{
		"agent-plugin.yaml": modeManifest,
		"rules/guidance.md": "# Guidance",
		"scripts/report.sh": "#!/bin/sh\n",
	}
	native, err := verifyPackageArchive(t.Context(), testArchive(t, "root", files), repository, "", LockedDependency{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	files["plugin.json"] = "not JSON"
	files["mcp.json"] = "{}"
	dual, err := verifyPackageArchive(t.Context(), testArchive(t, "root", files), repository, "", LockedDependency{}, nil)
	if err != nil || !reflect.DeepEqual(dual, native) {
		t.Fatalf("native-and-spec archive = %+v, %v, want %+v", dual, err, native)
	}
}

func TestAgentPluginsArchiveRefusesSpecialMCP(t *testing.T) {
	const document = `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"plugin","version":"1.2.3"}`
	var data bytes.Buffer
	compressed := gzip.NewWriter(&data)
	archive := tar.NewWriter(compressed)
	if err := archive.WriteHeader(&tar.Header{Name: "root/plugin.json", Typeflag: tar.TypeReg, Size: int64(len(document)), Mode: 0o644}); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write([]byte(document)); err != nil {
		t.Fatal(err)
	}
	if err := archive.WriteHeader(&tar.Header{Name: "root/mcp.json", Typeflag: tar.TypeSymlink, Linkname: "plugin.json"}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(archive.Close(), compressed.Close()); err != nil {
		t.Fatal(err)
	}
	_, err := verifyPackageArchive(t.Context(), data.Bytes(), Repository{Owner: "owner", Name: "plugin"}, "", LockedDependency{}, nil)
	if !errors.Is(err, manifest.ErrAgentPluginsMCP) {
		t.Fatalf("archive verification = %v, want MCP refusal", err)
	}
}

func TestPackageArchiveRejectsNativeManifestIdentityMismatch(t *testing.T) {
	repository := Repository{Owner: "other", Name: "plugin"}
	files := map[string]string{
		"agent-plugin.yaml": modeManifest,
		"rules/guidance.md": "# Guidance",
		"scripts/report.sh": "#!/bin/sh\n",
	}
	_, err := verifyPackageArchive(t.Context(), testArchive(t, "root", files), repository, "", LockedDependency{}, nil)
	if err == nil || !strings.Contains(err.Error(), "fix agent-plugin.yaml and publish a new release") {
		t.Fatalf("archive verification = %v, want identity mismatch with agent-plugin.yaml remediation", err)
	}
}
