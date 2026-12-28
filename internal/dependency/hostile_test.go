package dependency

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

type recordingHoldPolicy struct {
	sources []string
	pin     *LockedDependency
}

func (policy *recordingHoldPolicy) Resolve(_ context.Context, _ string, declaration Declaration, _ *LockedDependency, _ Release) (HoldDecision, error) {
	policy.sources = append(policy.sources, declaration.Source)
	if policy.pin != nil && declaration.Source == policy.pin.Source {
		return HoldDecision{Pin: policy.pin, Notice: "Held known-good release."}, nil
	}
	return HoldDecision{}, nil
}

type keyedGitHub struct {
	latest        map[string]Release
	commits       map[string]map[string]string
	archives      map[string][]byte
	latestCalls   []string
	releaseCalls  []string
	resolveCalls  []string
	downloadCalls []string
}

func (github *keyedGitHub) LatestRelease(_ context.Context, repository Repository) (Release, error) {
	github.latestCalls = append(github.latestCalls, repository.String())
	release, exists := github.latest[repository.String()]
	if !exists {
		return Release{}, fmt.Errorf("no latest release for %s", repository.String())
	}
	return release, nil
}

func (github *keyedGitHub) ReleaseByTag(_ context.Context, repository Repository, tag string) (Release, error) {
	github.releaseCalls = append(github.releaseCalls, repository.String()+"@"+tag)
	return Release{}, fmt.Errorf("unexpected ReleaseByTag for %s@%s", repository.String(), tag)
}

func (github *keyedGitHub) ResolveCommit(_ context.Context, repository Repository, reference string) (string, error) {
	github.resolveCalls = append(github.resolveCalls, repository.String()+"@"+reference)
	refs := github.commits[repository.String()]
	commit, exists := refs[reference]
	if !exists {
		return "", fmt.Errorf("unexpected ResolveCommit for %s@%s", repository.String(), reference)
	}
	return commit, nil
}

func (github *keyedGitHub) DownloadArchive(_ context.Context, repository Repository, commit string) ([]byte, error) {
	github.downloadCalls = append(github.downloadCalls, repository.String()+"@"+commit)
	archive, exists := github.archives[commit]
	if !exists {
		return nil, fmt.Errorf("unexpected DownloadArchive for %s@%s", repository.String(), commit)
	}
	return archive, nil
}

func (github *keyedGitHub) DownloadReleaseAsset(_ context.Context, repository Repository, asset ReleaseAsset) ([]byte, error) {
	return nil, fmt.Errorf("unexpected DownloadReleaseAsset for %s asset %d", repository.String(), asset.ID)
}

func TestHostileHoldPolicyConsultedForUnlockedLatestOutsideRefreshSet(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	heldPinCommit := strings.Repeat("a", 40)
	heldLatestCommit := strings.Repeat("b", 40)
	otherCommit := strings.Repeat("c", 40)
	otherNewCommit := strings.Repeat("d", 40)
	heldSource := "github:owner/held"
	otherSource := "github:owner/other"
	heldPin := LockedDependency{
		Source: heldSource, Requested: "latest", Kind: ResolutionRelease,
		ReleaseID: 1, Tag: "v1.0.0", Commit: heldPinCommit, PackageVersion: "1.0.0",
		ContentHash: "sha256:" + strings.Repeat("a", 64),
	}
	state := State{
		Project: Project{SchemaVersion: CurrentSchemaVersion, Dependencies: []Declaration{
			{Source: heldSource, Requested: "latest"},
			{Source: otherSource, Requested: "latest"},
		}},
		Lock: Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{{
			Source: otherSource, Requested: "latest", Kind: ResolutionRelease,
			ReleaseID: 1, Tag: "v1.0.0", Commit: otherCommit, PackageVersion: "1.0.0",
			ContentHash: "sha256:" + strings.Repeat("c", 64),
		}}},
	}
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	remote := &keyedGitHub{
		latest: map[string]Release{
			heldSource:  {ID: 2, Tag: "v2.0.0"},
			otherSource: {ID: 2, Tag: "v2.0.0"},
		},
		commits: map[string]map[string]string{
			heldSource:  {"refs/tags/v2.0.0": heldLatestCommit},
			otherSource: {"refs/tags/v2.0.0": otherNewCommit},
		},
		archives: map[string][]byte{
			heldLatestCommit: repoArchive(t, "owner", "held", "2.0.0", "held-latest\n"),
			otherNewCommit:   repoArchive(t, "owner", "other", "2.0.0", "other-latest\n"),
		},
	}
	holds := &recordingHoldPolicy{pin: &heldPin}
	if _, err := NewServiceWithHoldPolicy(NewResolver(remote), holds).Install(context.Background(), root, otherSource, "latest", DowngradeUnset, false); err != nil {
		t.Fatal(err)
	}
	if !containsString(holds.sources, heldSource) {
		t.Fatalf("HoldPolicy sources = %#v, want %s consulted while installing a different latest", holds.sources, heldSource)
	}
	loaded, err := LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	index, exists := findLock(loaded.Lock.Dependencies, heldSource)
	if !exists {
		t.Fatal("held declaration has no lock after install of another source")
	}
	if loaded.Lock.Dependencies[index].Commit != heldPinCommit {
		t.Fatalf("unlocked latest bypassed HoldPolicy: lock = %#v, want pin commit %s", loaded.Lock.Dependencies[index], heldPinCommit)
	}
	if containsString(remote.downloadCalls, heldSource+"@"+heldLatestCommit) {
		t.Fatalf("held latest archive was downloaded: %#v", remote.downloadCalls)
	}
}

func repoArchive(t *testing.T, owner, repo, version, contents string) []byte {
	t.Helper()
	manifest := fmt.Sprintf("schemaVersion: 1\nname: %s/%s\nversion: %s\nsource:\n  repository: https://github.com/%s/%s\nartifacts:\n  rules:\n    - id: guidance\n      path: guidance.md\n      activation:\n        mode: always\n", owner, repo, version, owner, repo)
	return testArchive(t, owner+"-"+repo+"-commit", map[string]string{"agent-plugin.yaml": manifest, "guidance.md": contents})
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
