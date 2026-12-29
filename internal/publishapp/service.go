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
	"strings"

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

func (service *Service) publish(ctx context.Context, root string, dryRun bool, retry diagnostic.CommandLine) (_ Result, failure error) {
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
	var changes []string
	defer func() {
		var refusal *publish.Error
		if !errors.As(failure, &refusal) {
			return
		}
		if len(changes) > 0 {
			state := strings.Join(changes, " ")
			refusal.Message = state + " " + refusal.Message
			refusal.TextMessage = state + "\n" + refusal.TextMessage
		}
		if !refusal.Actionable {
			inspect := releaseInspection(repository)
			refusal.Message += " " + inspect
			refusal.TextMessage += "\n" + inspect
			refusal.Actionable = true
		}
	}()
	if exists {
		if err := service.releases.DeleteRelease(ctx, repository, existing.ID); err != nil {
			return Result{}, mutationFailure(fmt.Sprintf("Deletion of draft #%d", existing.ID), err)
		}
		changes = append(changes, fmt.Sprintf("ACR deleted the previous draft #%d.", existing.ID))
	}
	draft, err := service.releases.CreateRelease(ctx, repository, prepared.Identity.Tag, prepared.Identity.Commit)
	if err != nil {
		var api *dependency.GitHubAPIError
		if errors.As(err, &api) && api.StatusCode == http.StatusUnprocessableEntity {
			return Result{}, service.rejectedDraft(ctx, repository, prepared, retry, api, exists)
		}
		changes = append(changes, "Nothing was published or uploaded.")
		return Result{}, mutationFailure(fmt.Sprintf("Draft creation for %s", prepared.Identity.Tag), err)
	}
	changes = append(changes, fmt.Sprintf("ACR created draft #%d.", draft.ID))
	for _, asset := range []publish.Asset{prepared.Assets.Archive, prepared.Assets.Metadata, prepared.Assets.Checksums} {
		uploaded, remoteBytes, err := service.releases.UploadAsset(ctx, repository, draft.ID, asset.Name, asset.ContentType, asset.Bytes)
		if uploaded.ID > 0 {
			changes = append(changes, fmt.Sprintf("Uploaded %q.", asset.Name))
		}
		if err != nil {
			if uploaded.ID <= 0 {
				return Result{}, mutationFailure(fmt.Sprintf("Upload of %q", asset.Name), err)
			}
			return Result{}, refusal(publish.CodeReleaseUpload, "Could not verify uploaded asset %q: %v\nrelease %s remains a draft", asset.Name, releaseDetail(err), prepared.Identity.Tag)
		}
		localDigest := sha256.Sum256(asset.Bytes)
		remoteDigest := sha256.Sum256(remoteBytes)
		if !bytes.Equal(localDigest[:], remoteDigest[:]) {
			return Result{}, refusal(publish.CodeReleaseUpload, "uploaded release asset %q has SHA-256 %s, expected %s\nrelease %s remains a draft", asset.Name, hex.EncodeToString(remoteDigest[:]), hex.EncodeToString(localDigest[:]), prepared.Identity.Tag)
		}
	}
	remoteCommit, pushed, err = service.releases.TagCommit(ctx, repository, prepared.Identity.Tag)
	if err != nil {
		return Result{}, refusal(publish.CodeReleaseUpload, "recheck pushed tag %q before publication: %v\nrelease remains a draft", prepared.Identity.Tag, releaseDetail(err))
	}
	if !pushed {
		return Result{}, refusal(publish.CodeTagNotPushed, "tag %s disappeared from GitHub before publication\nrelease remains a draft", prepared.Identity.Tag)
	}
	if remoteCommit != prepared.Identity.Commit {
		return Result{}, refusal(publish.CodeTagCommit, "pushed tag %s moved to %s before publication instead of local HEAD %s\nrelease remains a draft", prepared.Identity.Tag, remoteCommit, prepared.Identity.Commit)
	}
	published, err := service.releases.PublishRelease(ctx, repository, draft.ID)
	if err != nil {
		return Result{}, mutationFailure(fmt.Sprintf("Publication of draft #%d", draft.ID), err)
	}
	if published.ID != draft.ID || published.Draft || published.Prerelease {
		return Result{}, mutationFailure(fmt.Sprintf("Publication of draft #%d", draft.ID), errors.New("GitHub returned non-final release metadata"))
	}
	result.ReleaseID = published.ID
	result.ReleaseURL = published.HTMLURL
	return result, nil
}

func releaseInspection(repository dependency.Repository) string {
	return "Inspect the release at https://github.com/" + repository.FullName() + "/releases before making changes."
}

// GitHub and transport diagnostics put their recovery advice on a separate
// line. Only the publisher knows which writes have already taken effect.
func releaseDetail(err error) string {
	if text := diagnostic.AdviceText(err); text != "" {
		detail, _, _ := strings.Cut(text, "\n")
		return detail
	}
	return err.Error()
}

// A missing receipt cannot establish whether a write took effect. A client
// rejection (except a timeout) does establish that GitHub refused the request.
func mutationFailure(operation string, err error) *publish.Error {
	state := "may have been accepted"
	var api *dependency.GitHubAPIError
	if errors.As(err, &api) && api.StatusCode >= 400 && api.StatusCode < 500 && api.StatusCode != http.StatusRequestTimeout {
		state = "was rejected"
	}
	failure := refusal(publish.CodeReleaseUpload, "%s %s: %s", operation, state, releaseDetail(err))
	failure.Cause = err
	return failure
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

func (service *Service) rejectedDraft(ctx context.Context, repository dependency.Repository, prepared publish.Prepared, retry diagnostic.CommandLine, api *dependency.GitHubAPIError, replaced bool) *publish.Error {
	tag := prepared.Identity.Tag
	var tagErrors, details []string
	commitRejected := false
	if api.Summary != "" {
		details = append(details, diagnostic.Escape(api.Summary))
	}
	for _, field := range api.Validation {
		var value string
		switch field.Field {
		case "tag_name":
			if field.Code == "invalid" || field.Code == "custom" {
				tagErrors = append(tagErrors, field.Describe(tag))
				continue
			}
			value = tag
		case "name":
			value = tag
		case "target_commitish":
			commitRejected = true
			value = prepared.Identity.Commit
		}
		details = append(details, field.Describe(value))
	}
	details = append(tagErrors, details...)
	if len(details) == 0 {
		details = []string{diagnostic.Escape(releaseDetail(api))}
	}
	headline := fmt.Sprintf("GitHub rejected draft %s (422).", tag)
	state := "Nothing was published or uploaded."
	remoteDetail := diagnostic.BoundedText(strings.Join(details, "\n"))
	diagnosis := headline + " " + strings.ReplaceAll(remoteDetail, "\n", " ") + " " + state
	action := "Check the repository's release requirements and the pushed tag on GitHub."
	release, found, lookupErr := service.releases.LookupRelease(ctx, repository, tag)
	switch {
	case lookupErr != nil:
		action = fmt.Sprintf("Could not verify the release: %s. %s", releaseDetail(lookupErr), releaseInspection(repository))
	case found && !release.Draft:
		return existingRelease(prepared, release.HTMLURL, diagnosis)
	case found && release.HTMLURL != "":
		action = fmt.Sprintf("Inspect the draft at %s before making any changes.", release.HTMLURL)
	case found:
		action = "Inspect the draft now on GitHub before making any changes."
	case len(tagErrors) > 0:
		action = "If repository rules reject ACR’s version-tag format, ask the repository owner to allow the manifest version with or without a leading v. If only this tag is unavailable, choose a new version in agent-plugin.yaml, commit it and push its matching tag."
	case commitRejected:
		action = "Ask the repository owner which commits are allowed. If you need a different commit, choose a new version in agent-plugin.yaml, commit it and push its matching tag."
	}
	if replaced && lookupErr == nil && !found {
		action = releaseInspection(repository) + " " + action
	}
	failure := refusal(publish.CodeReleaseUpload, "%s\n%s", diagnosis, action)
	failure.TextMessage = diagnostic.Escape(headline) + "\n" + remoteDetail + "\n" + state + " " + diagnostic.Escape(action)
	failure.Actionable = true
	if lookupErr == nil && !found && (len(tagErrors) > 0 || commitRejected) {
		failure.Message += " After resolving the rejection, run " + string(retry)
		failure.TextMessage += "\nAfter resolving the rejection, run " + string(retry)
	}
	failure.Cause = api
	return failure
}

func existingRelease(prepared publish.Prepared, link, state string) *publish.Error {
	if link == "" {
		link = prepared.Manifest.Source.Repository + "/releases/tag/" + prepared.Identity.Tag
	}
	failure := refusal(publish.CodeReleaseExists, "Release %s already exists. %s\nVerify it at %s. To publish different content, choose a new version in agent-plugin.yaml and tag the new commit.", prepared.Identity.Tag, state, link)
	failure.Actionable = true
	return failure
}
