// Package release assembles and validates the immutable acr CLI release assets.
package release

import (
	"archive/zip"
	"bytes"
	"fmt"
	"sort"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/tarball"
)

const (
	windowsArchiveName = "acr-windows-amd64.zip"
	// ChecksumsAssetName is the sha256sum-compatible archive manifest.
	ChecksumsAssetName = "checksums.txt"
	// SignatureAssetName is the keyless cosign bundle for the checksum manifest.
	SignatureAssetName = "checksums.txt.sigstore.json"
)

// Target identifies one supported release platform.
type Target struct {
	GOOS   string
	GOARCH string
}

// Name returns the stable archive asset name for the target.
func (target Target) Name() string {
	if target == (Target{GOOS: "windows", GOARCH: "amd64"}) {
		return windowsArchiveName
	}
	return "acr-" + target.GOOS + "-" + target.GOARCH + ".tar.gz"
}

// SBOMName returns the stable CycloneDX asset name for the target.
func (target Target) SBOMName() string {
	return "acr-" + target.GOOS + "-" + target.GOARCH + ".cdx.json"
}

// Targets returns the release packaging targets in asset-name order.
func Targets() []Target {
	return append(unixTargets(), Target{GOOS: "windows", GOARCH: "amd64"})
}

func unixTargets() []Target {
	return []Target{
		{GOOS: "darwin", GOARCH: "amd64"},
		{GOOS: "darwin", GOARCH: "arm64"},
		{GOOS: "linux", GOARCH: "amd64"},
		{GOOS: "linux", GOARCH: "arm64"},
	}
}

// Binary is one compiled acr executable awaiting packaging.
type Binary struct {
	Target Target
	Bytes  []byte
}

// Asset is one GitHub release upload.
type Asset struct {
	Name        string
	ContentType string
	Bytes       []byte
}

// Bundle contains all deterministic assets produced from compiled binaries.
type Bundle struct {
	Archives  []Asset
	Checksums Asset
}

// Pack creates the normalized archives and their checksum manifest.
func Pack(binaries []Binary, license []byte) (Bundle, error) {
	if len(license) == 0 {
		return Bundle{}, fmt.Errorf("pack acr release: LICENSE is empty; package the repository license and retry")
	}
	expected := make(map[Target]struct{}, len(Targets()))
	for _, target := range Targets() {
		expected[target] = struct{}{}
	}
	seen := make(map[Target]struct{}, len(binaries))
	archives := make([]Asset, 0, len(binaries))
	for _, binary := range binaries {
		if _, supported := expected[binary.Target]; !supported {
			return Bundle{}, fmt.Errorf("pack acr release: target %s/%s is outside the macOS/Linux amd64/arm64 and Windows amd64 release set", binary.Target.GOOS, binary.Target.GOARCH)
		}
		if _, duplicate := seen[binary.Target]; duplicate {
			return Bundle{}, fmt.Errorf("pack acr release: target %s/%s appears more than once", binary.Target.GOOS, binary.Target.GOARCH)
		}
		if len(binary.Bytes) == 0 {
			return Bundle{}, fmt.Errorf("pack acr release: binary for %s/%s is empty; rebuild the target and retry", binary.Target.GOOS, binary.Target.GOARCH)
		}
		seen[binary.Target] = struct{}{}
		name := binary.Target.Name()
		var archive []byte
		var err error
		if name == windowsArchiveName {
			archive, err = packWindowsArchive(binary.Bytes, license)
		} else {
			archive, err = packArchive(binary.Bytes, license)
		}
		if err != nil {
			return Bundle{}, fmt.Errorf("pack acr release target %s/%s: %w", binary.Target.GOOS, binary.Target.GOARCH, err)
		}
		archives = append(archives, Asset{Name: name, ContentType: contentType(name), Bytes: archive})
	}
	for _, target := range Targets() {
		if _, exists := seen[target]; !exists {
			return Bundle{}, fmt.Errorf("pack acr release: missing binary for %s/%s; build all release targets before publishing", target.GOOS, target.GOARCH)
		}
	}
	sort.Slice(archives, func(left, right int) bool { return archives[left].Name < archives[right].Name })
	checksums := Checksums(archives)
	return Bundle{
		Archives:  archives,
		Checksums: Asset{Name: ChecksumsAssetName, ContentType: "text/plain; charset=utf-8", Bytes: checksums},
	}, nil
}

func packArchive(binary, license []byte) ([]byte, error) {
	var writer tarball.Writer
	if err := writer.Add("acr", 0o755, binary); err != nil {
		return nil, err
	}
	if err := writer.Add("LICENSE", 0o644, license); err != nil {
		return nil, err
	}
	compressed, _, err := writer.Bytes()
	return compressed, err
}

func packWindowsArchive(binary, license []byte) ([]byte, error) {
	var output bytes.Buffer
	writer := zip.NewWriter(&output)
	// Use the earliest valid DOS ZIP date rather than an unset timestamp.
	modified := time.Date(1980, time.January, 1, 0, 0, 0, 0, time.UTC)
	for _, entry := range []struct {
		name string
		data []byte
	}{{"LICENSE", license}, {"acr.exe", binary}} {
		file, err := writer.CreateHeader(&zip.FileHeader{Name: entry.name, Method: zip.Deflate, Modified: modified})
		if err != nil {
			return nil, fmt.Errorf("create ZIP entry %s: %w", entry.name, err)
		}
		if _, err := file.Write(entry.data); err != nil {
			return nil, fmt.Errorf("write ZIP entry %s: %w", entry.name, err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("finish ZIP archive: %w", err)
	}
	return output.Bytes(), nil
}
