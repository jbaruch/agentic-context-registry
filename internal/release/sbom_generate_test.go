package release

import (
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const (
	// The generator is the release build's pinned cyclonedx-gomod. The suite
	// never installs it: an install reaches the module proxy and the checksum
	// database, and a dropped connection there reddened unrelated pull
	// requests (issue #129). The CI and release workflows provision it before
	// the suite runs, and the generation test consumes it from PATH.
	cyclonedxGomodPackage = "github.com/CycloneDX/cyclonedx-gomod/cmd/cyclonedx-gomod"
	cyclonedxGomodVersion = "v1.12.0"
	cyclonedxGomodPin     = cyclonedxGomodPackage + "@" + cyclonedxGomodVersion
	cyclonedxGomodBinary  = "cyclonedx-gomod"
	generatedModuleName   = "github.com/jbaruch/agentic-context-registry"
	generationTestVersion = "1.2.3"
)

func TestCycloneDXGomodRecordsPerTargetBuildConstraints(t *testing.T) {
	generator := requirePinnedCycloneDXGomod(t)
	moduleDir := cloneReleaseModule(t)
	documents := make(map[Target][]byte, len(Targets()))
	for _, target := range Targets() {
		raw := generateTargetSBOM(t, generator, moduleDir, target)
		if err := ValidateSBOM(raw, generationTestVersion, target); err == nil {
			t.Fatalf("raw %s SBOM passed before identity rewrite", target.SBOMName())
		}
		rewritten := rewriteSBOMIdentity(t, raw, generationTestVersion)
		if err := ValidateSBOM(rewritten, generationTestVersion, target); err != nil {
			t.Fatalf("ValidateSBOM(%s) generated document: %v", target.SBOMName(), err)
		}
		documents[target] = rewritten
	}
	for _, target := range Targets() {
		for _, other := range Targets() {
			if other == target {
				continue
			}
			if err := ValidateSBOM(documents[other], generationTestVersion, target); err == nil {
				t.Fatalf("generated %s document was accepted as %s", other.SBOMName(), target.SBOMName())
			}
		}
	}
}

// requirePinnedCycloneDXGomod fails the test with an installation instruction
// when the provisioned generator is missing or is not the pinned build, the
// way requireWorkflowTool does for jq. It never skips: a silent skip would
// look like a pass in the release workflow's tagged-source gate.
func requirePinnedCycloneDXGomod(t *testing.T) string {
	t.Helper()
	generator, err := pinnedCycloneDXGomod(exec.LookPath)
	if err != nil {
		t.Fatal(err)
	}
	return generator
}

// pinnedCycloneDXGomod resolves the generator through lookPath and holds it to
// the pin by the build information embedded in the binary, so the test runs
// against exactly the release the workflows install and nothing else that
// happens to be on PATH.
func pinnedCycloneDXGomod(lookPath func(string) (string, error)) (string, error) {
	generator, err := lookPath(cyclonedxGomodBinary)
	if err != nil {
		return "", fmt.Errorf("SBOM generation test requires %s: %w; install the pinned generator with `go install %s` and put it on PATH (CONTRIBUTING.md lists the prerequisites)", cyclonedxGomodBinary, err, cyclonedxGomodPin)
	}
	info, err := buildinfo.ReadFile(generator)
	if err != nil {
		return "", fmt.Errorf("SBOM generation test found %s but cannot read its Go build information: %w; install the pinned generator with `go install %s`", generator, err, cyclonedxGomodPin)
	}
	if info.Path != cyclonedxGomodPackage || info.Main.Version != cyclonedxGomodVersion {
		return "", fmt.Errorf("SBOM generation test found %s built from %s@%s, want %s; install the pinned generator with `go install %s`", generator, info.Path, info.Main.Version, cyclonedxGomodPin, cyclonedxGomodPin)
	}
	return generator, nil
}

func cloneReleaseModule(t *testing.T) string {
	t.Helper()
	root := filepath.Join("..", "..")
	dir := t.TempDir()
	command := exec.Command("git", "clone", "--local", "--no-hardlinks", ".", dir)
	command.Dir = root
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("clone module for SBOM generation: %v\n%s", err, output)
	}
	return dir
}

func generateTargetSBOM(t *testing.T, generator, moduleDir string, target Target) []byte {
	t.Helper()
	output := filepath.Join(t.TempDir(), target.SBOMName())
	command := exec.Command(generator, "app", "-json", "-licenses", "-noserial", "-notimestamp", "-main", "cmd/acr", "-output", output, ".")
	command.Dir = moduleDir
	command.Env = append(os.Environ(),
		"CGO_ENABLED=0",
		"GOOS="+target.GOOS,
		"GOARCH="+target.GOARCH,
	)
	if combined, err := command.CombinedOutput(); err != nil {
		t.Fatalf("cyclonedx-gomod app for %s/%s: %v\n%s", target.GOOS, target.GOARCH, err, combined)
	}
	contents, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

func rewriteSBOMIdentity(t *testing.T, contents []byte, version string) []byte {
	t.Helper()
	var document map[string]any
	if err := json.Unmarshal(contents, &document); err != nil {
		t.Fatalf("decode generated SBOM: %v", err)
	}
	name, err := componentName(document)
	if err != nil {
		t.Fatal(err)
	}
	if name != generatedModuleName {
		t.Fatalf("generated SBOM metadata.component.name = %q, want %s", name, generatedModuleName)
	}
	metadata, ok := document["metadata"].(map[string]any)
	if !ok {
		t.Fatal("generated SBOM has no metadata object")
	}
	component, ok := metadata["component"].(map[string]any)
	if !ok {
		t.Fatal("generated SBOM has no metadata.component object")
	}
	component["name"] = "acr"
	component["version"] = version
	rewritten, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("encode rewritten SBOM: %v", err)
	}
	return rewritten
}

func componentName(document map[string]any) (string, error) {
	metadata, ok := document["metadata"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("generated SBOM has no metadata object")
	}
	component, ok := metadata["component"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("generated SBOM has no metadata.component object")
	}
	name, ok := component["name"].(string)
	if !ok || name == "" {
		return "", fmt.Errorf("generated SBOM metadata.component.name is not a string")
	}
	return name, nil
}
