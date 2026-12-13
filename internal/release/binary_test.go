package release

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

func TestReleaseBinaryIsReproducible(t *testing.T) {
	t.Parallel()

	root := filepath.Join("..", "..")
	output := t.TempDir()
	first := filepath.Join(output, "acr-first")
	second := filepath.Join(output, "acr-second")
	const version = "1.2.3"
	const commit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ldflags := "-s -w -X main.version=" + version + " -X main.commit=" + commit
	for _, path := range []string{first, second} {
		command := exec.Command("go", "build", "-trimpath", "-ldflags", ldflags, "-o", path, "./cmd/acr")
		command.Dir = root
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("build stamped acr: %v\n%s", err, output)
		}
	}
	firstBytes, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	secondBytes, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatal("two release builds from the same source and flags produced different bytes")
	}

	unstamped := filepath.Join(output, "acr-unstamped")
	command := exec.Command("go", "build", "-o", unstamped, "./cmd/acr")
	command.Dir = root
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build unstamped acr: %v\n%s", err, output)
	}

	stampedVersion := runVersionJSON(t, first)
	if !dependency.TagMatchesVersion("v"+version, stampedVersion.Version) || !dependency.TagMatchesVersion(version, stampedVersion.Version) || stampedVersion.Commit != commit {
		t.Fatalf("stamped version = %#v", stampedVersion)
	}
	if dependency.TagMatchesVersion("v1.2.4", stampedVersion.Version) {
		t.Fatal("TagMatchesVersion accepted a version that does not match the tag")
	}
	unstampedVersion := runVersionJSON(t, unstamped)
	if unstampedVersion.Version == version || unstampedVersion.Commit == commit || dependency.TagMatchesVersion("v"+version, unstampedVersion.Version) {
		t.Fatalf("unstamped version = %#v, collided with the release stamp", unstampedVersion)
	}
}
