package release

import (
	"strings"
	"testing"
)

func TestFormulaRefusesIncompleteOrUnstableMetadata(t *testing.T) {
	t.Parallel()

	if _, err := RenderFormula("1.2.3-rc.1", fixtureDigests()); err == nil {
		t.Fatal("RenderFormula() accepted a prerelease")
	}
	if _, err := RenderFormula("1.2.3", fixtureDigests()[:3]); err == nil || !strings.Contains(err.Error(), "linux/arm64") {
		t.Fatalf("RenderFormula() error = %v, want missing linux/arm64", err)
	}
}

func fixtureDigests() []ArchiveDigest {
	characters := []string{"a", "b", "c", "d"}
	targets := unixTargets()
	result := make([]ArchiveDigest, len(targets))
	for index, target := range targets {
		result[index] = ArchiveDigest{Target: target, SHA256: strings.Repeat(characters[index], 64)}
	}
	return result
}
