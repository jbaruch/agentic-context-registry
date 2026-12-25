package dependency

import (
	"context"
	"strings"
	"testing"
)

func TestVerifyReleaseAtReturnsVerifiedManifest(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("a", 40)
	remote := &fakeGitHub{archives: map[string][]byte{commit: packageArchive(t, "1.0.0", "guidance\n")}}
	declaration := Declaration{Source: "github:owner/plugin", Requested: "latest"}
	verified, err := NewResolver(remote).VerifyReleaseAt(context.Background(), declaration, Release{ID: 5, Tag: "v1.0.0"}, commit)
	if err != nil {
		t.Fatalf("VerifyReleaseAt() error = %v", err)
	}
	if verified.Manifest.Name != "owner/plugin" || verified.Manifest.Version != "1.0.0" {
		t.Fatalf("Manifest = %q %q, want owner/plugin 1.0.0", verified.Manifest.Name, verified.Manifest.Version)
	}
	if len(verified.Manifest.Artifacts.Rules) != 1 || verified.Manifest.Artifacts.Rules[0].ID != "guidance" {
		t.Fatalf("Manifest rules = %+v, want the declared guidance rule", verified.Manifest.Artifacts.Rules)
	}
	if verified.ManifestFilename != "agent-plugin.yaml" {
		t.Fatalf("ManifestFilename = %q, want agent-plugin.yaml", verified.ManifestFilename)
	}
	if verified.Lock.Commit != commit || verified.Lock.PackageVersion != "1.0.0" || verified.Lock.Tag != "v1.0.0" {
		t.Fatalf("Lock = %+v", verified.Lock)
	}
}

func TestVerifyReleaseAtRejectsNonStableRelease(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("b", 40)
	for name, release := range map[string]Release{
		"draft":      {ID: 5, Tag: "v1.0.0", Draft: true},
		"prerelease": {ID: 5, Tag: "v1.0.0", Prerelease: true},
		"no id":      {Tag: "v1.0.0"},
		"no tag":     {ID: 5},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			remote := &fakeGitHub{archives: map[string][]byte{commit: packageArchive(t, "1.0.0", "guidance\n")}}
			_, err := NewResolver(remote).VerifyReleaseAt(context.Background(), Declaration{Source: "github:owner/plugin", Requested: "latest"}, release, commit)
			if err == nil || !strings.Contains(err.Error(), "not stable") {
				t.Fatalf("VerifyReleaseAt() error = %v, want not stable", err)
			}
			if remote.downloadCalls != 0 {
				t.Fatalf("downloadCalls = %d, want 0", remote.downloadCalls)
			}
		})
	}
}
