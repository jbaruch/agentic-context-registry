package dependency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	skillsSH      skillsSHProvider
	warningWriter io.Writer
	previewMu     sync.RWMutex
	vendorPreview map[string]MaterializedPackage
}

// NewResolver constructs a dependency resolver using the supplied GitHub API.
func NewResolver(github GitHub) *Resolver {
	return newResolver(github, os.Stderr)
}

// NewResolverWithWarnings constructs a resolver whose package warnings go to
// warningWriter instead of standard error.
func NewResolverWithWarnings(github GitHub, warningWriter io.Writer) *Resolver {
	return newResolver(github, warningWriter)
}

func newResolver(github GitHub, warningWriter io.Writer) *Resolver {
	skillsSH, _ := github.(skillsSHProvider)
	return &Resolver{github: github, skillsSH: skillsSH, warningWriter: warningWriter, vendorPreview: make(map[string]MaterializedPackage)}
}

// Resolve selects and verifies one declaration through its source provider.
func (resolver *Resolver) Resolve(ctx context.Context, declaration Declaration) (LockedDependency, error) {
	locked, _, err := resolver.resolve(ctx, declaration)
	return locked, err
}

// The second result describes the verified manifest for first-install setup.
func (resolver *Resolver) resolve(ctx context.Context, declaration Declaration) (LockedDependency, cli.PackageContents, error) {
	candidate, err := resolver.candidate(ctx, declaration)
	if err != nil {
		return LockedDependency{}, cli.PackageContents{}, err
	}
	return resolver.resolveAt(ctx, declaration, candidate)
}

var errPublicSkillsUnavailable = errors.New("anonymous skills-sh provider unavailable in this build")

// skillsSHProvider is the anonymous provider join. The materializer verifies
// the selected tree at an exact commit and returns its canonical digest.
type skillsSHProvider interface {
	PublicDefaultCommit(context.Context, Repository) (string, error)
	MaterializePublicSkill(ctx context.Context, locked LockedDependency) (MaterializedPackage, string, func() error, error)
}

type resolutionCandidate struct {
	commit       string
	github       Release
	npm          npmVersion
	tesslVersion string
}

func (candidate resolutionCandidate) packageVersion() string {
	if candidate.tesslVersion != "" {
		return candidate.tesslVersion
	}
	return candidate.npm.Version
}

func (resolver *Resolver) candidate(ctx context.Context, declaration Declaration) (resolutionCandidate, error) {
	if strings.HasPrefix(declaration.Source, "tessl:") {
		if err := validateInstallSource(cli.RecoveryProject(ctx, ""), declaration.Source, declaration.Requested); err != nil {
			return resolutionCandidate{}, err
		}
		version := declaration.Requested
		if version == "latest" {
			var err error
			version, err = latestTesslVersion(ctx, declaration.Source)
			if err != nil {
				return resolutionCandidate{}, err
			}
		}
		return resolutionCandidate{tesslVersion: version}, nil
	}
	if strings.HasPrefix(declaration.Source, "skills-sh:") {
		if err := validateRequestedForScheme(SchemeSkillsSH, declaration.Requested); err != nil {
			return resolutionCandidate{}, err
		}
		repository, _, err := parsePublicSkill(declaration.Source)
		if err != nil {
			return resolutionCandidate{}, err
		}
		commit := declaration.Requested
		if commit == "latest" {
			if resolver.skillsSH == nil {
				return resolutionCandidate{}, errPublicSkillsUnavailable
			}
			commit, err = resolver.skillsSH.PublicDefaultCommit(ctx, repository)
			if err != nil {
				return resolutionCandidate{}, err
			}
			if !fullCommitPattern.MatchString(commit) {
				return resolutionCandidate{}, fmt.Errorf("invalid default-branch commit for %s", declaration.Source)
			}
		}
		return resolutionCandidate{commit: commit}, nil
	}
	if _, ok := npmPackageName(declaration.Source); ok {
		version, err := npmCandidate(ctx, declaration.Source, declaration.Requested)
		return resolutionCandidate{npm: version}, err
	}
	release, err := resolver.Candidate(ctx, declaration)
	return resolutionCandidate{github: release}, resolver.missingRepository(ctx, declaration.Source, err)
}

// Candidate selects only GitHub release metadata, as needed by Tessl
// migration. A commit pin returns the zero Release.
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

// RepositoryNotFoundError is a GitHub source whose repository the credentials
// in use cannot see: it does not exist, or it is private.
type RepositoryNotFoundError struct {
	Repository Repository
	Err        error
}

func (err *RepositoryNotFoundError) Error() string {
	return err.Repository.String() + " not found. Check the name, or run 'gh auth login' if it is private."
}

func (err *RepositoryNotFoundError) Unwrap() error { return err.Err }

// missingRepository tells a missing repository from a missing release, which
// GitHub both answers with 404. Any other failure, including one of the
// repository read itself, keeps the release lookup's error. Tessl migration
// runs its own check, so Candidate does not call this.
func (resolver *Resolver) missingRepository(ctx context.Context, source string, err error) error {
	probe, ok := resolver.github.(interface {
		RepositoryReadable(context.Context, Repository) (bool, error)
	})
	if !ok || !IsGitHubStatus(err, http.StatusNotFound) {
		return err
	}
	repository, _, parseErr := parseGitHubSource(source)
	if parseErr != nil {
		return err
	}
	if readable, probeErr := probe.RepositoryReadable(ctx, repository); probeErr != nil || readable {
		return err
	}
	return &RepositoryNotFoundError{Repository: repository, Err: err}
}

func (resolver *Resolver) resolveAt(ctx context.Context, declaration Declaration, candidate resolutionCandidate) (LockedDependency, cli.PackageContents, error) {
	if strings.HasPrefix(declaration.Source, "tessl:") {
		version := candidate.tesslVersion
		if declaration.Requested == "latest" && !isStableTesslVersion(version) || declaration.Requested != "latest" && declaration.Requested != version {
			return LockedDependency{}, cli.PackageContents{}, diagnostic.WithAdvice(fmt.Errorf("invalid Tessl version candidate for %s", declaration.Source), "resolve the declared version again")
		}
		pkg, digest, cleanup, err := materializeTessl(ctx, declaration.Source, version)
		if err != nil {
			return LockedDependency{}, cli.PackageContents{}, err
		}
		if err := releaseVerified(ctx, declaration.Source, digest, pkg, cleanup); err != nil {
			return LockedDependency{}, cli.PackageContents{}, err
		}
		return LockedDependency{
			Source: declaration.Source, Requested: declaration.Requested, Kind: ResolutionVersion,
			PackageVersion: version, ContentHash: digest,
		}, pkg.Manifest.Artifacts.LayoutContents(), nil
	}
	if strings.HasPrefix(declaration.Source, "skills-sh:") {
		if !fullCommitPattern.MatchString(candidate.commit) || declaration.Requested != "latest" && declaration.Requested != candidate.commit {
			return LockedDependency{}, cli.PackageContents{}, fmt.Errorf("invalid skills-sh commit candidate for %s", declaration.Source)
		}
		if resolver.skillsSH == nil {
			return LockedDependency{}, cli.PackageContents{}, errPublicSkillsUnavailable
		}
		locked := LockedDependency{Source: declaration.Source, Requested: declaration.Requested, Kind: ResolutionCommit, Commit: candidate.commit}
		pkg, digest, cleanup, err := resolver.skillsSH.MaterializePublicSkill(ctx, locked)
		if err != nil {
			return LockedDependency{}, cli.PackageContents{}, err
		}
		locked.ContentHash = digest
		if err := errors.Join(validateSkillsSHResolution(locked), releaseVerified(ctx, declaration.Source, digest, pkg, cleanup)); err != nil {
			return LockedDependency{}, cli.PackageContents{}, err
		}
		return locked, pkg.Manifest.Artifacts.LayoutContents(), nil
	}
	if name, ok := npmPackageName(declaration.Source); ok {
		version := candidate.npm
		if version.Name != name || !isNPMVersion(version.Version) || declaration.Requested != "latest" && declaration.Requested != version.Version {
			return LockedDependency{}, cli.PackageContents{}, diagnostic.WithAdvice(fmt.Errorf("invalid npm version candidate for %s", declaration.Source), "resolve the declared version again")
		}
		pkg, digest, cleanup, err := materializeNPM(ctx, declaration.Source, version)
		if err != nil {
			return LockedDependency{}, cli.PackageContents{}, err
		}
		if err := releaseVerified(ctx, declaration.Source, digest, pkg, cleanup); err != nil {
			return LockedDependency{}, cli.PackageContents{}, err
		}
		return LockedDependency{Source: declaration.Source, Requested: declaration.Requested, Kind: ResolutionVersion, PackageVersion: version.Version, ContentHash: digest}, pkg.Manifest.Artifacts.LayoutContents(), nil
	}
	return resolver.resolveGitHubAt(ctx, declaration, candidate.github)
}

// ResolveAt verifies one GitHub declaration using release metadata already
// fetched by the caller.
func (resolver *Resolver) ResolveAt(ctx context.Context, declaration Declaration, release Release) (LockedDependency, error) {
	locked, _, err := resolver.resolveGitHubAt(ctx, declaration, release)
	return locked, err
}

func (resolver *Resolver) resolveGitHubAt(ctx context.Context, declaration Declaration, release Release) (LockedDependency, cli.PackageContents, error) {
	repository, plugin, err := parseGitHubSource(declaration.Source)
	if err != nil {
		return LockedDependency{}, cli.PackageContents{}, err
	}
	if err := validateRequested(declaration.Requested); err != nil {
		return LockedDependency{}, cli.PackageContents{}, fmt.Errorf("invalid requested policy %s for %s: %w", cli.DiagnosticToken(declaration.Requested), cli.DiagnosticToken(declaration.Source), err)
	}
	if isCommitRequest(declaration.Requested) {
		commit, err := resolver.github.ResolveCommit(ctx, repository, declaration.Requested)
		if err != nil {
			return LockedDependency{}, cli.PackageContents{}, err
		}
		locked := LockedDependency{Source: declaration.Source, Requested: declaration.Requested, Kind: ResolutionCommit, Commit: commit}
		locked, verified, err := resolver.finishResolution(ctx, repository, plugin, locked)
		return locked, verified.Manifest.Artifacts.LayoutContents(), err
	}
	if release.ID <= 0 || release.Tag == "" || release.Draft || release.Prerelease {
		return LockedDependency{}, cli.PackageContents{}, diagnostic.WithAdvice(fmt.Errorf("release candidate for %s is not stable", declaration.Source), "publish a stable GitHub Release and retry")
	}
	commit, err := resolver.github.ResolveCommit(ctx, repository, "refs/tags/"+release.Tag)
	if err != nil {
		if declaration.Requested == "latest" {
			err = untaggedLatest(err, declaration.Source, release.Tag)
		}
		return LockedDependency{}, cli.PackageContents{}, &ResolutionError{Source: declaration.Source, LatestLookup: declaration.Requested == "latest", Err: err}
	}
	verified, err := resolver.VerifyReleaseAt(ctx, declaration, release, commit)
	return verified.Lock, verified.Manifest.Artifacts.LayoutContents(), err
}

// VerifiedRelease is a verified release lock with the manifest that verified it.
type VerifiedRelease struct {
	Lock             LockedDependency
	Manifest         manifest.Manifest
	ManifestFilename string
}

// VerifyReleaseAt verifies a stable release of one GitHub declaration at the
// commit the caller already resolved from its tag. It resolves no ref itself,
// so the caller decides how the tag is peeled.
func (resolver *Resolver) VerifyReleaseAt(ctx context.Context, declaration Declaration, release Release, commit string) (VerifiedRelease, error) {
	repository, plugin, err := parseGitHubSource(declaration.Source)
	if err != nil {
		return VerifiedRelease{}, err
	}
	if release.ID <= 0 || release.Tag == "" || release.Draft || release.Prerelease {
		return VerifiedRelease{}, diagnostic.WithAdvice(fmt.Errorf("release candidate for %s is not stable", declaration.Source), "publish a stable GitHub Release and retry")
	}
	locked := LockedDependency{
		Source: declaration.Source, Requested: declaration.Requested, Kind: ResolutionRelease,
		ReleaseID: release.ID, Tag: release.Tag, Commit: commit,
	}
	locked, verified, err := resolver.finishResolution(ctx, repository, plugin, locked)
	if err != nil {
		return VerifiedRelease{}, err
	}
	if err := resolver.verifyReleaseMetadata(ctx, repository, plugin, release, locked); err != nil {
		return VerifiedRelease{}, err
	}
	return VerifiedRelease{Lock: locked, Manifest: verified.Manifest, ManifestFilename: verified.ManifestFilename}, nil
}

func (resolver *Resolver) finishResolution(ctx context.Context, repository Repository, plugin string, locked LockedDependency) (LockedDependency, verifiedPackage, error) {
	archive, err := resolver.github.DownloadArchive(ctx, repository, locked.Commit)
	if err != nil {
		return LockedDependency{}, verifiedPackage{}, err
	}
	verified, err := verifyPackageArchive(ctx, archive, repository, plugin, locked, resolver.warningWriter)
	if err != nil {
		return LockedDependency{}, verifiedPackage{}, err
	}
	if locked.Kind == ResolutionRelease && !TagMatchesVersion(locked.Tag, verified.Version) {
		return LockedDependency{}, verifiedPackage{}, diagnostic.WithAdvice(fmt.Errorf("release tag %s does not match package version %s", cli.DiagnosticToken(locked.Tag), cli.DiagnosticToken(verified.Version)), fmt.Sprintf("publish matching %s metadata and retry", verified.ManifestFilename))
	}
	locked.PackageVersion = verified.Version
	locked.ContentHash = verified.ContentHash
	return locked, verified, nil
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
		return diagnostic.WithAdvice(fmt.Errorf("release metadata commit mismatch for %s tag %s: metadata records %s, resolved tag points to %s", repository.String(), cli.DiagnosticToken(release.Tag), cli.DiagnosticToken(metadata.Commit), locked.Commit), "do not use the package and restore the immutable tag")
	}
	// The repository release asset describes the root package, not a selected plugin.
	if plugin == "" && metadata.ContentHash != locked.ContentHash {
		return diagnostic.WithAdvice(fmt.Errorf("release metadata content hash mismatch for %s tag %s: metadata records %s, source tree verifies as %s", repository.String(), cli.DiagnosticToken(release.Tag), cli.DiagnosticToken(metadata.ContentHash), locked.ContentHash), "do not use the package and inspect the release")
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
	Root             string
	Manifest         manifest.Manifest
	manifestFilename string
}

// MaterializeLocked verifies one exact lock without selecting a candidate.
// The caller must invoke cleanup after rendering.
func (resolver *Resolver) MaterializeLocked(ctx context.Context, locked LockedDependency) (result MaterializedPackage, cleanup func() error, err error) {
	if strings.HasPrefix(locked.Source, "tessl:") {
		if err := validateTesslResolution(locked); err != nil {
			return MaterializedPackage{}, nil, err
		}
		pkg, digest, cleanup, err := materializeTessl(ctx, locked.Source, locked.PackageVersion)
		if err != nil {
			return MaterializedPackage{}, nil, err
		}
		if digest != locked.ContentHash {
			return MaterializedPackage{}, nil, errors.Join(tesslDrift(locked), cleanup())
		}
		return pkg, cleanup, nil
	}
	if strings.HasPrefix(locked.Source, "skills-sh:") {
		if err := validateSkillsSHResolution(locked); err != nil {
			return MaterializedPackage{}, nil, err
		}
		if resolver.skillsSH == nil {
			return MaterializedPackage{}, nil, errPublicSkillsUnavailable
		}
		pkg, digest, cleanup, err := resolver.skillsSH.MaterializePublicSkill(ctx, locked)
		if err != nil {
			return MaterializedPackage{}, nil, err
		}
		if digest != locked.ContentHash {
			return MaterializedPackage{}, nil, errors.Join(skillsSHDigestMismatch(locked), cleanup())
		}
		return pkg, cleanup, nil
	}
	if locked.Kind == ResolutionLocal {
		return MaterializedPackage{}, nil, fmt.Errorf("local dependency %s requires its owning project root", locked.Source)
	}
	if locked.Kind == ResolutionVendor {
		return MaterializedPackage{}, nil, diagnostic.WithAdvice(fmt.Errorf("vendored dependency %s requires a project root", locked.Source), "realize it from the owning project")
	}
	if _, ok := npmPackageName(locked.Source); ok {
		if err := validateNPMResolution(locked, locked.Requested); err != nil {
			return MaterializedPackage{}, nil, err
		}
		version, err := npmCandidate(ctx, locked.Source, locked.PackageVersion)
		if err != nil {
			return MaterializedPackage{}, nil, err
		}
		pkg, digest, cleanup, err := materializeNPM(ctx, locked.Source, version)
		if err != nil {
			return MaterializedPackage{}, nil, err
		}
		if digest != locked.ContentHash {
			return MaterializedPackage{}, nil, errors.Join(npmContentHashMismatch(locked.Source, locked.PackageVersion), cleanup())
		}
		return pkg, cleanup, nil
	}
	repository, plugin, err := parseGitHubSource(locked.Source)
	if err != nil {
		return MaterializedPackage{}, nil, err
	}
	if len(locked.Commit) != 40 || !isCommitRequest(locked.Commit) {
		return MaterializedPackage{}, nil, diagnostic.WithAdvice(fmt.Errorf("locked commit %q for %s is invalid", locked.Commit, locked.Source), fmt.Sprintf("run `%s` to regenerate %s", cli.ProjectCommand(cli.RecoveryProject(ctx, ""), "acr", "install"), LockFilename))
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
					const fix = "check cache permissions or set ACR_STATE_HOME to a writable directory outside the project"
					cause := diagnostic.Escape(cacheErr.Error())
					message := cause + "; " + fix
					if cli.ReportNotice(ctx, cli.Notice{Code: cli.CodeArchiveCacheUnavailable, Message: message, TextMessage: cause + "\n" + fix}) {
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
			if result, cleanup, err := materializeVerifiedLock(ctx, archive, repository, plugin, locked, resolver.warningWriter); err == nil {
				return result, cleanup, nil
			}
		}
	}
	archive, err := resolver.github.DownloadArchive(ctx, repository, locked.Commit)
	if err != nil {
		return MaterializedPackage{}, nil, err
	}
	result, cleanup, err = materializeVerifiedLock(ctx, archive, repository, plugin, locked, resolver.warningWriter)
	if err == nil && useCache && cacheErr == nil {
		cacheErr = cache.publish(key, archive)
	}
	return result, cleanup, err
}

func materializeVerifiedLock(ctx context.Context, archive []byte, repository Repository, plugin string, locked LockedDependency, warnings io.Writer) (MaterializedPackage, func() error, error) {
	pkg, contentHash, remove, err := materializePackageArchive(ctx, archive, repository, plugin, cli.DiagnosticToken(locked.Source), "materialization", locked, warnings)
	if err != nil {
		return MaterializedPackage{}, nil, err
	}
	if pkg.Manifest.Version != locked.PackageVersion {
		mismatch := diagnostic.WithAdvice(fmt.Errorf("locked package version mismatch for %s: expected %s, downloaded %s", locked.Source, cli.DiagnosticToken(locked.PackageVersion), cli.DiagnosticToken(pkg.Manifest.Version)), fmt.Sprintf("restore the reviewed %s or regenerate it with `%s`", LockFilename, cli.ProjectCommand(cli.RecoveryProject(ctx, ""), "acr", "install")))
		return MaterializedPackage{}, nil, errors.Join(mismatch, remove())
	}
	if contentHash != locked.ContentHash {
		mismatch := diagnostic.WithAdvice(fmt.Errorf("content hash mismatch for %s at %s: expected %s, downloaded %s", locked.Source, locked.Commit, cli.DiagnosticToken(locked.ContentHash), contentHash), "do not use the package and verify the repository contents")
		return MaterializedPackage{}, nil, errors.Join(mismatch, remove())
	}
	return pkg, remove, nil
}

// MaterializeLockedAt materializes a lock in the context of its owning
// project. Remote packages retain temporary cleanup; vendor packages return
// their persistent tree and a no-op cleanup.
func (resolver *Resolver) MaterializeLockedAt(ctx context.Context, projectDirectory string, locked LockedDependency) (MaterializedPackage, func() error, error) {
	if locked.Kind == ResolutionLocal {
		return materializeLocal(ctx, projectDirectory, locked)
	}
	if locked.Kind == ResolutionVendor {
		resolver.previewMu.RLock()
		preview, ok := resolver.vendorPreview[locked.Source]
		resolver.previewMu.RUnlock()
		var err error
		if ok {
			err = verifyLockedVendorTree(projectDirectory, preview.Root, locked)
		} else {
			preview, _, err = readVendor(projectDirectory, locked.Source, &locked)
		}
		if err != nil {
			return MaterializedPackage{}, nil, err
		}
		return preview, func() error { return nil }, nil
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

// latestIdentity consults metadata only, including the commit a GitHub
// release currently names. Registry versions need no GitHub identity.
func (resolver *Resolver) latestIdentity(ctx context.Context, source string) (resolutionCandidate, string, error) {
	candidate, err := resolver.candidate(ctx, Declaration{Source: source, Requested: "latest"})
	if err != nil {
		return resolutionCandidate{}, "", err
	}
	if candidate.commit != "" {
		return candidate, candidate.commit, nil
	}
	if candidate.packageVersion() != "" {
		return candidate, "", nil
	}
	repository, _, err := parseGitHubSource(source)
	if err != nil {
		return resolutionCandidate{}, "", err
	}
	commit, err := resolver.github.ResolveCommit(ctx, repository, "refs/tags/"+candidate.github.Tag)
	if err != nil {
		err = untaggedLatest(err, source, candidate.github.Tag)
	}
	return candidate, commit, err
}

// untaggedLatest replaces GitHub's 422 for a latest release whose tag does not
// exist (422 "No commit found"; any other 422 keeps its diagnostic). The user named no tag, so only the publisher can fix it.
func untaggedLatest(err error, source, tag string) error {
	var api *GitHubAPIError
	if !errors.As(err, &api) || api.StatusCode != http.StatusUnprocessableEntity || !strings.HasPrefix(api.Summary, "No commit found") {
		return err
	}
	return diagnostic.WithAdvice(&untaggedLatestError{display: fmt.Sprintf("latest release %s of %s has no matching tag", cli.DiagnosticToken(tag), cli.DiagnosticToken(source)), original: err}, "ask the publisher to re-tag the release or publish a new one")
}

// untaggedLatestError displays the publisher diagnostic while keeping the
// original GitHub error in its unwrap chain.
type untaggedLatestError struct {
	display  string
	original error
}

func (err *untaggedLatestError) Error() string { return err.display }
func (err *untaggedLatestError) Unwrap() error { return err.original }

func skillsSHDigestMismatch(lock LockedDependency) error {
	return diagnostic.WithAdvice(fmt.Errorf("content hash mismatch for %s at immutable commit %s", lock.Source, lock.Commit), "inspect the selected skill before retrying")
}

// TagMatchesVersion reports whether tag names version with at most one
// optional leading v. Publishers use the same rule as release resolution.
func TagMatchesVersion(tag, version string) bool {
	return strings.TrimPrefix(tag, "v") == version
}
