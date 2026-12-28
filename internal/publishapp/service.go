package publishapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
)

type preparer interface {
	Prepare(context.Context, string) (publish.Prepared, error)
}

// Service runs publication stages P1-P7 while keeping all GitHub writes after
// validation, realization, and immutability probes.
type Service struct {
	preparer preparer
	releases releases
}

// NewService constructs publication operations.
func NewService(preparer preparer, releases releases) *Service {
	return &Service{preparer: preparer, releases: releases}
}

// Result describes a dry-run plan or completed immutable release.
type Result struct {
	DryRun      bool     `json:"dryRun"`
	Tag         string   `json:"tag"`
	Commit      string   `json:"commit"`
	ContentHash string   `json:"contentHash"`
	Assets      []string `json:"assets"`
	ReleaseID   int64    `json:"releaseId,omitempty"`
	ReleaseURL  string   `json:"releaseUrl,omitempty"`
}

// Publish validates and gates a package, probes immutable remote state, and
// uploads through a draft that becomes visible only after byte verification.
func (service *Service) Publish(ctx context.Context, root string, dryRun bool) (Result, error) {
	prepared, err := service.preparer.Prepare(ctx, root)
	if err != nil {
		return Result{}, err
	}
	repository, err := dependency.ParseSource("github:" + prepared.Manifest.Name)
	if err != nil {
		return Result{}, err
	}
	result := publicationResult(prepared, dryRun)
	existing, exists, err := service.releases.LookupRelease(ctx, repository, prepared.Identity.Tag)
	if err != nil {
		return Result{}, refusal(publish.CodeReleaseUpload, "probe existing release %q: %v", prepared.Identity.Tag, err)
	}
	if exists {
		if !existing.Draft {
			return Result{}, existingRelease(prepared, existing.HTMLURL, "Nothing was uploaded.")
		}
		metadataAsset, reason := draftMetadataAsset(existing.Assets, result.Assets)
		if reason != "" {
			return Result{}, refusal(publish.CodeForeignDraft, "draft release %s %s and was not changed\ninspect or remove the draft manually before retrying", prepared.Identity.Tag, reason)
		}
		metadata, err := service.releases.DownloadReleaseAsset(ctx, repository, metadataAsset)
		if err != nil {
			return Result{}, refusal(publish.CodeForeignDraft, "draft release %s ownership metadata could not be verified: %v\ninspect or remove the draft manually before retrying", prepared.Identity.Tag, err)
		}
		if !bytes.Equal(metadata, prepared.Assets.Metadata.Bytes) {
			return Result{}, refusal(publish.CodeForeignDraft, "draft release %s ownership metadata does not match the prepared package and was not changed\ninspect or remove the draft manually before retrying", prepared.Identity.Tag)
		}
	}
	remoteCommit, pushed, err := service.releases.TagCommit(ctx, repository, prepared.Identity.Tag)
	if err != nil {
		return Result{}, refusal(publish.CodeReleaseUpload, "probe pushed tag %q: %v", prepared.Identity.Tag, err)
	}
	if !pushed {
		return Result{}, refusal(publish.CodeTagNotPushed, "tag %s is not pushed to GitHub\npush the tag and retry", prepared.Identity.Tag)
	}
	if remoteCommit != prepared.Identity.Commit {
		return Result{}, refusal(publish.CodeTagCommit, "pushed tag %s resolves to %s instead of local HEAD %s\nrestore the tag or publish a new version", prepared.Identity.Tag, remoteCommit, prepared.Identity.Commit)
	}
	if dryRun {
		return result, nil
	}
	if exists {
		if err := service.releases.DeleteRelease(ctx, repository, existing.ID); err != nil {
			return Result{}, refusal(publish.CodeReleaseUpload, "delete stale ACR draft release %s: %v", prepared.Identity.Tag, err)
		}
	}
	draft, err := service.releases.CreateRelease(ctx, repository, prepared.Identity.Tag, prepared.Identity.Commit)
	if err != nil {
		var api *dependency.GitHubAPIError
		if errors.As(err, &api) && api.StatusCode == http.StatusUnprocessableEntity {
			return Result{}, service.rejectedDraft(ctx, repository, prepared, existing, api)
		}
		return Result{}, refusal(publish.CodeReleaseUpload, "create draft release %s: %v", prepared.Identity.Tag, err)
	}
	for _, asset := range []publish.Asset{prepared.Assets.Archive, prepared.Assets.Metadata, prepared.Assets.Checksums} {
		_, remoteBytes, err := service.releases.UploadAsset(ctx, repository, draft.ID, asset.Name, asset.ContentType, asset.Bytes)
		if err != nil {
			return Result{}, refusal(publish.CodeReleaseUpload, "upload release asset %q: %v\nrelease %s remains a draft", asset.Name, err, prepared.Identity.Tag)
		}
		localDigest := sha256.Sum256(asset.Bytes)
		remoteDigest := sha256.Sum256(remoteBytes)
		if !bytes.Equal(localDigest[:], remoteDigest[:]) {
			return Result{}, refusal(publish.CodeReleaseUpload, "uploaded release asset %q has SHA-256 %s, expected %s\nrelease %s remains a draft", asset.Name, hex.EncodeToString(remoteDigest[:]), hex.EncodeToString(localDigest[:]), prepared.Identity.Tag)
		}
	}
	remoteCommit, pushed, err = service.releases.TagCommit(ctx, repository, prepared.Identity.Tag)
	if err != nil {
		return Result{}, refusal(publish.CodeReleaseUpload, "recheck pushed tag %q before publication: %v\nrelease remains a draft", prepared.Identity.Tag, err)
	}
	if !pushed {
		return Result{}, refusal(publish.CodeTagNotPushed, "tag %s disappeared from GitHub before publication\nrelease remains a draft", prepared.Identity.Tag)
	}
	if remoteCommit != prepared.Identity.Commit {
		return Result{}, refusal(publish.CodeTagCommit, "pushed tag %s moved to %s before publication instead of local HEAD %s\nrelease remains a draft", prepared.Identity.Tag, remoteCommit, prepared.Identity.Commit)
	}
	published, err := service.releases.PublishRelease(ctx, repository, draft.ID)
	if err != nil {
		return Result{}, refusal(publish.CodeReleaseUpload, "publish verified draft release %s: %v\nretry while it remains a draft", prepared.Identity.Tag, err)
	}
	if published.ID != draft.ID || published.Draft || published.Prerelease {
		return Result{}, refusal(publish.CodeReleaseUpload, "GitHub returned non-final metadata for release %s\ninspect the release before retrying", prepared.Identity.Tag)
	}
	result.ReleaseID = published.ID
	result.ReleaseURL = published.HTMLURL
	return result, nil
}

func publicationResult(prepared publish.Prepared, dryRun bool) Result {
	assets := []string{prepared.Assets.Archive.Name, prepared.Assets.Metadata.Name, prepared.Assets.Checksums.Name}
	sort.Strings(assets)
	return Result{
		DryRun: dryRun, Tag: prepared.Identity.Tag, Commit: prepared.Identity.Commit,
		ContentHash: prepared.Assets.Evidence.ContentHash, Assets: assets,
	}
}

func draftMetadataAsset(assets []dependency.ReleaseAsset, allowed []string) (dependency.ReleaseAsset, string) {
	set := make(map[string]struct{}, len(allowed))
	for _, name := range allowed {
		set[name] = struct{}{}
	}
	seen := make(map[string]struct{}, len(assets))
	var metadata dependency.ReleaseAsset
	for _, asset := range assets {
		if _, ok := set[asset.Name]; !ok {
			return dependency.ReleaseAsset{}, fmt.Sprintf("contains foreign asset %q", asset.Name)
		}
		if _, ok := seen[asset.Name]; ok {
			return dependency.ReleaseAsset{}, fmt.Sprintf("contains duplicate asset %q", asset.Name)
		}
		seen[asset.Name] = struct{}{}
		if asset.Name == publish.MetadataAssetName {
			metadata = asset
		}
	}
	if metadata.Name == "" {
		return dependency.ReleaseAsset{}, fmt.Sprintf("has no %s ownership marker", publish.MetadataAssetName)
	}
	return metadata, ""
}

func refusal(code, format string, args ...any) *publish.Error {
	return &publish.Error{Code: code, Message: diagnostic.Messagef(false, format, args...), TextMessage: diagnostic.Textf(format, args...)}
}

func (service *Service) rejectedDraft(ctx context.Context, repository dependency.Repository, prepared publish.Prepared, previous dependency.Release, api *dependency.GitHubAPIError) *publish.Error {
	tag := prepared.Identity.Tag
	state := "Nothing was published or uploaded."
	if previous.Draft {
		state = fmt.Sprintf("ACR deleted the previous draft #%d. %s", previous.ID, state)
	}
	reason := api.Message
	action := "Check the repository's release requirements and the pushed tag on GitHub."
	if api.Field != "" {
		reason = diagnostic.Token(api.Field)
		switch api.Field {
		case "tag_name", "name":
			reason = fmt.Sprintf("%s=%q", api.Field, tag)
			if api.Code == "invalid" {
				action = "Check GitHub's tag rules. For a new tag, update version in agent-plugin.yaml, commit the change and push the matching tag before running acr publish."
			}
		case "target_commitish":
			reason = fmt.Sprintf("target_commitish=%q", prepared.Identity.Commit)
		}
		if api.Code != "" {
			reason += " (" + diagnostic.Token(api.Code) + ")"
		}
	}
	diagnosis := fmt.Sprintf("GitHub rejected draft %s (422): %s. %s", tag, reason, state)
	release, found, lookupErr := service.releases.LookupRelease(ctx, repository, tag)
	if lookupErr != nil {
		action = fmt.Sprintf("Could not verify the release: %v. Check the repository's releases on GitHub.", lookupErr)
	} else if found && !release.Draft {
		return existingRelease(prepared, release.HTMLURL, diagnosis)
	} else if found {
		action = "Inspect the draft now on GitHub before making any changes."
	}
	failure := refusal(publish.CodeReleaseUpload, "%s\n%s", diagnosis, action)
	failure.Cause = api
	return failure
}

func existingRelease(prepared publish.Prepared, link, state string) *publish.Error {
	if link == "" {
		link = prepared.Manifest.Source.Repository + "/releases/tag/" + prepared.Identity.Tag
	}
	return refusal(publish.CodeReleaseExists, "Release %s already exists. %s\nVerify it at %s. To publish different content, choose a new version in agent-plugin.yaml and tag the new commit.", prepared.Identity.Tag, state, link)
}
