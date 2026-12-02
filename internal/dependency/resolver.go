package dependency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Resolver turns requested policies into immutable verified locks.
type Resolver struct {
	github        GitHub
	warningWriter io.Writer
	previewMu     sync.RWMutex
	vendorPreview map[string]MaterializedPackage
}

// NewResolver constructs a dependency resolver using the supplied GitHub API.
func NewResolver(github GitHub) *Resolver {
	return newResolver(github, os.Stderr)
}

func newResolver(github GitHub, warningWriter io.Writer) *Resolver {
	return &Resolver{github: github, warningWriter: warningWriter, vendorPreview: make(map[string]MaterializedPackage)}
}

// Resolve resolves and verifies one declaration. It is the composition of
// Candidate and ResolveAt for callers that do not already hold a candidate.
func (resolver *Resolver) Resolve(ctx context.Context, declaration Declaration) (LockedDependency, error) {
	release, err := resolver.Candidate(ctx, declaration)
	if err != nil {
		return LockedDependency{}, err
	}
	return resolver.ResolveAt(ctx, declaration, release)
}

// Candidate resolves only the release metadata a declaration selects, without
// downloading or verifying package content. A commit request selects no
// release and returns the zero Release, which ResolveAt ignores.
func (resolver *Resolver) Candidate(ctx context.Context, declaration Declaration) (Release, error) {
	repository, _, err := parseGitHubSource(declaration.Source)
	if err != nil {
		return Release{}, err
	}
	if err := validateRequested(declaration.Requested); err != nil {
		return Release{}, fmt.Errorf("invalid requested policy %s for %s: %w", cli.DiagnosticToken(declaration.Requested), cli.DiagnosticToken(declaration.Source), err)
	}
	switch {
	case declaration.Requested == "latest":
		return resolver.github.LatestRelease(ctx, repository)
	case isCommitRequest(declaration.Requested):
		return Release{}, nil
	default:
		return resolver.github.ReleaseByTag(ctx, repository, declaration.Requested)
	}
}

// ResolveAt resolves and verifies one declaration against an already-fetched
// candidate, so a caller that needed the candidate for its own decision pays
// for it once.
func (resolver *Resolver) ResolveAt(ctx context.Context, declaration Declaration, release Release) (LockedDependency, error) {
	repository, plugin, err := parseGitHubSource(declaration.Source)
	if err != nil {
		return LockedDependency{}, err
	}
	if err := validateRequested(declaration.Requested); err != nil {
		return LockedDependency{}, fmt.Errorf("invalid requested policy %s for %s: %w", cli.DiagnosticToken(declaration.Requested), cli.DiagnosticToken(declaration.Source), err)
	}
	if isCommitRequest(declaration.Requested) {
		commit, err := resolver.github.ResolveCommit(ctx, repository, declaration.Requested)
		if err != nil {
			return LockedDependency{}, err
		}
		locked := LockedDependency{Source: declaration.Source, Requested: declaration.Requested, Kind: ResolutionCommit, Commit: commit}
		return resolver.finishResolution(ctx, repository, plugin, locked)
	}
	if release.ID <= 0 || release.Tag == "" || release.Draft || release.Prerelease {
		return LockedDependency{}, fmt.Errorf("release candidate for %s is not stable; publish a stable GitHub Release and retry", declaration.Source)
	}
	commit, err := resolver.github.ResolveCommit(ctx, repository, release.Tag)
	if err != nil {
		return LockedDependency{}, err
	}
	locked := LockedDependency{
		Source: declaration.Source, Requested: declaration.Requested, Kind: ResolutionRelease,
		ReleaseID: release.ID, Tag: release.Tag, Commit: commit,
	}
	locked, err = resolver.finishResolution(ctx, repository, plugin, locked)
	if err != nil {
		return LockedDependency{}, err
	}
	if err := resolver.verifyReleaseMetadata(ctx, repository, plugin, release, locked); err != nil {
		return LockedDependency{}, err
	}
	return locked, nil
}

// LatestRelease resolves only the mutable stable release candidate.
func (resolver *Resolver) LatestRelease(ctx context.Context, source string) (Release, error) {
	repository, _, err := parseGitHubSource(source)
	if err != nil {
		return Release{}, err
	}
	return resolver.github.LatestRelease(ctx, repository)
}

func (resolver *Resolver) finishResolution(ctx context.Context, repository Repository, plugin string, locked LockedDependency) (LockedDependency, error) {
	archive, err := resolver.github.DownloadArchive(ctx, repository, locked.Commit)
	if err != nil {
		return LockedDependency{}, err
	}
	verified, err := verifyPackageArchive(archive, repository, plugin)
	if err != nil {
		return LockedDependency{}, err
	}
	if locked.Kind == ResolutionRelease && !TagMatchesVersion(locked.Tag, verified.Version) {
		return LockedDependency{}, fmt.Errorf("release tag %s does not match package version %s; publish matching agent-plugin.yaml metadata and retry", cli.DiagnosticToken(locked.Tag), cli.DiagnosticToken(verified.Version))
	}
	locked.PackageVersion = verified.Version
	locked.ContentHash = verified.ContentHash
	return locked, nil
}

func (resolver *Resolver) verifyReleaseMetadata(ctx context.Context, repository Repository, plugin string, release Release, locked LockedDependency) error {
	var metadataAsset *ReleaseAsset
	for index := range release.Assets {
		if release.Assets[index].Name == ReleaseMetadataAssetName {
			asset := release.Assets[index]
			metadataAsset = &asset
			break
		}
	}
	if metadataAsset == nil {
		return nil
	}
	contents, err := resolver.github.DownloadReleaseAsset(ctx, repository, *metadataAsset)
	if err != nil {
		// Release metadata is additive evidence. Repositories published before
		// this contract, and temporarily unavailable assets, retain the existing
		// source-tree installation path.
		return resolver.warnIgnoredReleaseMetadata(release.Tag, fmt.Sprintf("download failed: %v", err))
	}
	var metadata struct {
		MetadataVersion int    `json:"metadataVersion"`
		Commit          string `json:"commit"`
		ContentHash     string `json:"contentHash"`
	}
	if err := json.Unmarshal(contents, &metadata); err != nil {
		return resolver.warnIgnoredReleaseMetadata(release.Tag, fmt.Sprintf("malformed JSON: %v", diagnostic.OpaqueError(err)))
	}
	if metadata.MetadataVersion != 1 {
		return resolver.warnIgnoredReleaseMetadata(release.Tag, fmt.Sprintf("unsupported metadataVersion %d", metadata.MetadataVersion))
	}
	if metadata.Commit != locked.Commit {
		return fmt.Errorf("release metadata commit mismatch for %s tag %s: metadata records %s, resolved tag points to %s; do not use the package and restore the immutable tag", repository.String(), cli.DiagnosticToken(release.Tag), cli.DiagnosticToken(metadata.Commit), locked.Commit)
	}
	// The repository release asset describes the root package, not a selected plugin.
	if plugin == "" && metadata.ContentHash != locked.ContentHash {
		return fmt.Errorf("release metadata content hash mismatch for %s tag %s: metadata records %s, source tree verifies as %s; do not use the package and inspect the release", repository.String(), cli.DiagnosticToken(release.Tag), cli.DiagnosticToken(metadata.ContentHash), locked.ContentHash)
	}
	return nil
}

func (resolver *Resolver) warnIgnoredReleaseMetadata(tag, reason string) error {
	if _, err := fmt.Fprintf(resolver.warningWriter, "warning: ignored release metadata for tag %s: %s\n", cli.DiagnosticToken(tag), diagnostic.Escape(reason)); err != nil {
		return fmt.Errorf("write release metadata warning for tag %s: %w", cli.DiagnosticToken(tag), diagnostic.OpaqueError(err))
	}
	return nil
}

// VerifyLocked materializes an immutable locked commit without resolving a tag or
// release and verifies both its package version and canonical content hash.
func (resolver *Resolver) VerifyLocked(ctx context.Context, locked LockedDependency) error {
	_, cleanup, err := resolver.MaterializeLocked(ctx, locked)
	if err != nil {
		return err
	}
	return cleanup()
}

// MaterializedPackage is a verified immutable package retained in temporary
// storage for the duration of native rendering.
type MaterializedPackage struct {
	Root     string
	Manifest manifest.Manifest
}

// MaterializeLocked retrieves and verifies one lock without consulting
// mutable release metadata. The caller must invoke cleanup after rendering.
func (resolver *Resolver) MaterializeLocked(ctx context.Context, locked LockedDependency) (result MaterializedPackage, cleanup func() error, err error) {
	if locked.Kind == ResolutionLocal {
		return MaterializedPackage{}, nil, fmt.Errorf("local dependency %s requires its owning project root", locked.Source)
	}
	if locked.Kind == ResolutionVendor {
		return MaterializedPackage{}, nil, fmt.Errorf("vendored dependency %s requires a project root; realize it from the owning project", locked.Source)
	}
	repository, plugin, err := parseGitHubSource(locked.Source)
	if err != nil {
		return MaterializedPackage{}, nil, err
	}
	if len(locked.Commit) != 40 || !isCommitRequest(locked.Commit) {
		return MaterializedPackage{}, nil, fmt.Errorf("locked commit %q for %s is invalid; run 'acr install' to regenerate %s", locked.Commit, locked.Source, LockFilename)
	}
	cache, enabled := ctx.Value(archiveCacheContextKey{}).(*archiveCache)
	access, canCheck := resolver.github.(interface {
		ArchiveAccessible(context.Context, Repository, string) bool
	})
	useCache := enabled && canCheck && contentHashPattern.MatchString(locked.ContentHash)
	var key archiveKey
	var cacheErr error
	if useCache {
		defer func() {
			if cacheErr == nil {
				return
			}
			if bindingErr := realize.VerifyProjectRoot(cache.project); bindingErr != nil {
				err = bindingErr
			} else {
				cache.warnOnce.Do(func() {
					message := diagnostic.Escape(cacheErr.Error()) + "; check cache permissions or set ACR_STATE_HOME to a writable directory outside the project"
					if cli.ReportNotice(ctx, cli.Notice{Code: cli.CodeArchiveCacheUnavailable, Message: message}) {
						return
					}
					if _, writeErr := fmt.Fprintf(resolver.warningWriter, "warning: package archive cache: %s\n", message); writeErr != nil {
						err = errors.Join(err, fmt.Errorf("write package archive cache warning: %w", diagnostic.FilesystemCause(writeErr)))
					}
				})
			}
			if err != nil && cleanup != nil {
				err = errors.Join(err, cleanup())
				result, cleanup = MaterializedPackage{}, nil
			}
		}()
		key = lockedArchiveKey(locked)
		var archive []byte
		archive, cacheErr = cache.read(key)
		if cacheErr == nil && archive != nil && access.ArchiveAccessible(ctx, repository, locked.Commit) {
			if result, cleanup, err := materializeVerifiedLock(archive, repository, plugin, locked); err == nil {
				return result, cleanup, nil
			}
		}
	}
	archive, err := resolver.github.DownloadArchive(ctx, repository, locked.Commit)
	if err != nil {
		return MaterializedPackage{}, nil, err
	}
	result, cleanup, err = materializeVerifiedLock(archive, repository, plugin, locked)
	if err == nil && useCache && cacheErr == nil {
		cacheErr = cache.publish(key, archive)
	}
	return result, cleanup, err
}

func materializeVerifiedLock(archive []byte, repository Repository, plugin string, locked LockedDependency) (MaterializedPackage, func() error, error) {
	pkg, contentHash, remove, err := materializePackageArchive(archive, repository, plugin, cli.DiagnosticToken(locked.Source), "materialization")
	if err != nil {
		return MaterializedPackage{}, nil, err
	}
	if pkg.Manifest.Version != locked.PackageVersion {
		mismatch := fmt.Errorf("locked package version mismatch for %s: expected %s, downloaded %s; remove %s and run 'acr install'", locked.Source, cli.DiagnosticToken(locked.PackageVersion), cli.DiagnosticToken(pkg.Manifest.Version), LockFilename)
		return MaterializedPackage{}, nil, errors.Join(mismatch, remove())
	}
	if contentHash != locked.ContentHash {
		mismatch := fmt.Errorf("content hash mismatch for %s at %s: expected %s, downloaded %s; do not use the package and verify the repository contents", locked.Source, locked.Commit, cli.DiagnosticToken(locked.ContentHash), contentHash)
		return MaterializedPackage{}, nil, errors.Join(mismatch, remove())
	}
	return pkg, remove, nil
}

// MaterializeLockedAt materializes a lock in the context of its owning
// project. GitHub packages retain temporary cleanup; vendor packages return
// their persistent tree and a no-op cleanup.
func (resolver *Resolver) MaterializeLockedAt(ctx context.Context, projectDirectory string, locked LockedDependency) (MaterializedPackage, func() error, error) {
	if locked.Kind == ResolutionLocal {
		return materializeLocal(projectDirectory, locked)
	}
	if locked.Kind == ResolutionVendor {
		resolver.previewMu.RLock()
		preview, ok := resolver.vendorPreview[locked.Source]
		resolver.previewMu.RUnlock()
		if ok {
			if err := verifyLockedVendorTree(preview.Root, locked); err != nil {
				return MaterializedPackage{}, nil, err
			}
			return preview, func() error { return nil }, nil
		}
		return materializeVendor(projectDirectory, locked)
	}
	return resolver.MaterializeLocked(ctx, locked)
}

// RegisterVendorPreview supplies a verified source tree for one migration
// preview. ClearVendorPreviews must be called after the operation.
func (resolver *Resolver) RegisterVendorPreview(source, root string, value manifest.Manifest) error {
	if err := manifest.ValidateArtifactsAt(root, value); err != nil {
		return fmt.Errorf("validate vendor preview %s: %w", cli.DiagnosticToken(source), manifest.ConsumerError(err))
	}
	resolver.previewMu.Lock()
	defer resolver.previewMu.Unlock()
	resolver.vendorPreview[source] = MaterializedPackage{Root: root, Manifest: value}
	return nil
}

// ClearVendorPreviews removes operation-scoped migration materializations.
func (resolver *Resolver) ClearVendorPreviews() {
	resolver.previewMu.Lock()
	defer resolver.previewMu.Unlock()
	clear(resolver.vendorPreview)
}

// LatestCommit resolves only release metadata and commit identity. It does not
// download content or modify project state, which keeps outdated read-only.
func (resolver *Resolver) LatestCommit(ctx context.Context, source string) (Release, string, error) {
	repository, _, err := parseGitHubSource(source)
	if err != nil {
		return Release{}, "", err
	}
	release, err := resolver.github.LatestRelease(ctx, repository)
	if err != nil {
		return Release{}, "", err
	}
	commit, err := resolver.github.ResolveCommit(ctx, repository, release.Tag)
	if err != nil {
		return Release{}, "", err
	}
	return release, commit, nil
}

// TagMatchesVersion reports whether tag names version with at most one
// optional leading v. Publishers use the same rule as release resolution.
func TagMatchesVersion(tag, version string) bool {
	return strings.TrimPrefix(tag, "v") == version
}
