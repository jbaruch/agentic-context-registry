// Package dependencytest provides deterministic GitHub doubles for tests that
// exercise the complete application stack.
package dependencytest

import (
	"context"
	"fmt"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// Remote is an in-memory dependency.Remote. Map keys use canonical source
// strings, optionally followed by @tag or @commit where the method needs one.
//
// Latest, Releases, Commits and Archives are seeds a test writes before running
// a command. Publication writes to Existing, which takes precedence over
// the seeds when looking up a release by tag.
type Remote struct {
	Latest     map[string]dependency.Release
	Releases   map[string]dependency.Release
	Commits    map[string]string
	Archives   map[string][]byte
	Assets     map[int64][]byte
	Existing   map[string]dependency.Release
	TagCommits map[string]string

	// Publication IDs start above the IDs used by the test fixtures.
	releaseID int64
	assetID   int64
}

// NewRemote returns an initialized fake remote.
func NewRemote() *Remote {
	return &Remote{
		Latest:     map[string]dependency.Release{},
		Releases:   map[string]dependency.Release{},
		Commits:    map[string]string{},
		Archives:   map[string][]byte{},
		Assets:     map[int64][]byte{},
		Existing:   map[string]dependency.Release{},
		TagCommits: map[string]string{},
		releaseID:  1000,
		assetID:    2000,
	}
}

// copyRelease detaches a stored release from its caller. Sharing the Assets
// backing array would let a caller that appends to or edits the returned slice
// corrupt the live index.
func copyRelease(release dependency.Release) dependency.Release {
	release.Assets = append([]dependency.ReleaseAsset(nil), release.Assets...)
	return release
}

// find returns the key and release for one release ID, live index first and
// seeds after, so a publication method reaches a release however it got here.
// The caller writes the mutated release back into Existing, which promotes a
// seeded release into the live index the first time anything changes it.
func (remote *Remote) find(releaseID int64) (string, dependency.Release, bool) {
	for _, index := range []map[string]dependency.Release{remote.Existing, remote.Releases} {
		keys := make([]string, 0, len(index))
		for key := range index {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			if index[key].ID == releaseID {
				return key, index[key], true
			}
		}
	}
	sources := make([]string, 0, len(remote.Latest))
	for source := range remote.Latest {
		sources = append(sources, source)
	}
	sort.Strings(sources)
	for _, source := range sources {
		if release := remote.Latest[source]; release.ID == releaseID {
			return source + "@" + release.Tag, release, true
		}
	}
	return "", dependency.Release{}, false
}

// resolve looks up a release by source and tag, with the live index taking
// precedence over the seeds.
func (remote *Remote) resolve(source, tag string) (dependency.Release, bool) {
	key := source + "@" + tag
	if release, ok := remote.Existing[key]; ok {
		return release, true
	}
	if release, ok := remote.Releases[key]; ok {
		return release, true
	}
	if release, ok := remote.Latest[source]; ok && release.Tag == tag {
		return release, true
	}
	return dependency.Release{}, false
}

// consumable reports the release a consumer can resolve for one tag: present,
// not a draft, not a prerelease, and carrying the tag it was asked for.
func (remote *Remote) consumable(source, tag string) (dependency.Release, bool) {
	release, ok := remote.resolve(source, tag)
	if !ok || release.Draft || release.Prerelease || release.Tag != tag {
		return dependency.Release{}, false
	}
	return copyRelease(release), true
}

// newestPublished returns the newest consumable release the live index holds
// for one source. It is what lets a release published through this double
// become the latest one without a second seed.
func (remote *Remote) newestPublished(source string) (dependency.Release, bool) {
	newest := dependency.Release{}
	found := false
	for key, release := range remote.Existing {
		if release.Draft || release.Prerelease || key != source+"@"+release.Tag {
			continue
		}
		if !found || release.ID >= newest.ID {
			newest, found = release, true
		}
	}
	return newest, found
}

// LatestRelease answers from the newest release this double actually holds: a
// release published through it wins over an older Latest seed. The seed
// answers when nothing newer was published.
func (remote *Remote) LatestRelease(_ context.Context, repository dependency.Repository) (dependency.Release, error) {
	source := repository.String()
	seeded, hasSeed := remote.Latest[source]
	published, hasPublished := remote.newestPublished(source)
	switch {
	case hasPublished && (!hasSeed || published.ID >= seeded.ID):
		return copyRelease(published), nil
	case hasSeed:
		return copyRelease(seeded), nil
	}
	return dependency.Release{}, fmt.Errorf("no stable release for %s", source)
}

func (remote *Remote) ReleaseByTag(_ context.Context, repository dependency.Repository, tag string) (dependency.Release, error) {
	if release, ok := remote.consumable(repository.String(), tag); ok {
		return release, nil
	}
	return dependency.Release{}, fmt.Errorf("release %s@%s not found", repository.String(), tag)
}

func (remote *Remote) ResolveCommit(_ context.Context, repository dependency.Repository, reference string) (string, error) {
	commit, ok := remote.Commits[repository.String()+"@"+reference]
	if !ok {
		return "", fmt.Errorf("commit %s@%s not found", repository.String(), reference)
	}
	return commit, nil
}

func (remote *Remote) DownloadArchive(_ context.Context, repository dependency.Repository, commit string) ([]byte, error) {
	archive, ok := remote.Archives[repository.String()+"@"+commit]
	if !ok {
		return nil, fmt.Errorf("archive %s@%s not found", repository.String(), commit)
	}
	return append([]byte(nil), archive...), nil
}

func (remote *Remote) DownloadReleaseAsset(_ context.Context, _ dependency.Repository, asset dependency.ReleaseAsset) ([]byte, error) {
	contents, ok := remote.Assets[asset.ID]
	if !ok {
		return nil, fmt.Errorf("release asset %d not found", asset.ID)
	}
	return append([]byte(nil), contents...), nil
}

// LookupRelease is the publisher's own preflight. It reads the same view a
// consumer reads, so a release one of them can see is a release both can see.
func (remote *Remote) LookupRelease(_ context.Context, repository dependency.Repository, tag string) (dependency.Release, bool, error) {
	release, ok := remote.resolve(repository.String(), tag)
	if !ok {
		return dependency.Release{}, false, nil
	}
	return copyRelease(release), true, nil
}

func (remote *Remote) TagCommit(_ context.Context, repository dependency.Repository, tag string) (string, bool, error) {
	commit, ok := remote.TagCommits[repository.String()+"@"+tag]
	return commit, ok, nil
}

func (remote *Remote) CreateRelease(_ context.Context, repository dependency.Repository, tag, commit string) (dependency.Release, error) {
	key := repository.String() + "@" + tag
	if _, exists := remote.resolve(repository.String(), tag); exists {
		return dependency.Release{}, fmt.Errorf("release %s already exists", key)
	}
	remote.releaseID++
	release := dependency.Release{ID: remote.releaseID, Tag: tag, Target: commit, Draft: true}
	remote.Existing[key] = release
	return copyRelease(release), nil
}

func (remote *Remote) UploadAsset(_ context.Context, _ dependency.Repository, releaseID int64, name, _ string, contents []byte) (dependency.ReleaseAsset, []byte, error) {
	key, release, ok := remote.find(releaseID)
	if !ok {
		return dependency.ReleaseAsset{}, nil, fmt.Errorf("release %d not found", releaseID)
	}
	for _, existing := range release.Assets {
		if existing.Name == name {
			return dependency.ReleaseAsset{}, nil, fmt.Errorf("release %d already has an asset named %q", releaseID, name)
		}
	}
	remote.assetID++
	asset := dependency.ReleaseAsset{
		ID:   remote.assetID,
		Name: name,
		URL:  fmt.Sprintf("https://api.github.com/repos/%s/releases/assets/%d", key, remote.assetID),
	}
	remote.Assets[asset.ID] = append([]byte(nil), contents...)
	release.Assets = append(append([]dependency.ReleaseAsset(nil), release.Assets...), asset)
	remote.Existing[key] = release
	return asset, append([]byte(nil), contents...), nil
}

func (remote *Remote) PublishRelease(_ context.Context, _ dependency.Repository, releaseID int64) (dependency.Release, error) {
	key, release, ok := remote.find(releaseID)
	if !ok {
		return dependency.Release{}, fmt.Errorf("draft release %d not found", releaseID)
	}
	release.Draft = false
	remote.Existing[key] = release
	return copyRelease(release), nil
}

func (remote *Remote) DeleteRelease(_ context.Context, _ dependency.Repository, releaseID int64) error {
	key, _, ok := remote.find(releaseID)
	if !ok {
		return fmt.Errorf("release %d not found", releaseID)
	}
	delete(remote.Existing, key)
	return nil
}
