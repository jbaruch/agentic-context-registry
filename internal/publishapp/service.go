package publishapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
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
	in := cli.Invocation{Command: cli.CommandPublish, PublicationPath: root, DryRun: dryRun}
	return service.publish(ctx, root, in)
}

func (service *Service) publish(ctx context.Context, root string, invocation cli.Invocation) (Result, error) {
	prepared, err := service.preparer.Prepare(ctx, root)
	if err != nil {
		return Result{}, err
	}
	repository, err := dependency.ParseSource("github:" + prepared.Manifest.Name)
	if err != nil {
		return Result{}, err
	}
	assets := prepared.Assets
	result := Result{
		DryRun: invocation.DryRun, Tag: prepared.Identity.Tag, Commit: prepared.Identity.Commit,
		ContentHash: assets.Evidence.ContentHash,
		Assets:      []string{assets.Archive.Name, assets.Metadata.Name, assets.Checksums.Name},
	}
	slices.Sort(result.Assets)
	existing, exists, err := service.releases.LookupRelease(ctx, repository, prepared.Identity.Tag)
	if err != nil {
		return Result{}, refusal(publish.CodeReleaseUpload, "probe existing release %q: %v", prepared.Identity.Tag, err)
	}
	if exists {
		if !existing.Draft {
			return Result{}, existingRelease(invocation, prepared, existing.HTMLURL, "Nothing was uploaded.")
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
	if invocation.DryRun {
		return result, nil
	}
	var changes []string
	inspect := "Inspect the release at https://github.com/" + repository.FullName() + "/releases before making changes."
	fail := func(code, operation string, cause error, write bool) (Result, error) {
		api, httpError := errors.AsType[*dependency.GitHubAPIError](cause)
		if write {
			if httpError && api.StatusCode >= 400 && api.StatusCode < 500 && api.StatusCode != http.StatusRequestTimeout {
				operation += " was rejected"
			} else {
				operation += " may have been accepted"
			}
		}
		action := inspect
		switch {
		case httpError:
			summary := api.Summary
			if summary == "" {
				summary = http.StatusText(api.StatusCode)
			}
			switch {
			case api.RateLimited:
				summary = "GitHub rate limit"
				action = strings.TrimSpace(action + " " + diagnostic.Escape(api.Summary))
				if api.ResumeAfter != "" {
					action += " Continue after " + api.ResumeAfter + "."
				}
			case api.StatusCode == http.StatusUnprocessableEntity && len(api.Validation) > 0:
				var fields []string
				for _, field := range api.Validation {
					fields = append(fields, field.Describe(""))
				}
				summary += ": " + diagnostic.BoundedText(strings.Join(fields, "; "))
			case api.StatusCode == 401 || api.StatusCode == 403 || api.StatusCode == 404:
				action += " If GH_TOKEN or GITHUB_TOKEN is set, replace it with a token that has release write access, or unset the overriding tokens. For CLI credentials, run 'gh auth login' with an account that has write access to this repository's releases."
			}
			operation += strings.TrimSpace(fmt.Sprintf(": HTTP %d %s", api.StatusCode, summary))
		case cause != nil:
			detail := cause
			if advised, ok := errors.AsType[*diagnostic.AdviceError](cause); ok {
				detail = advised.Diagnosis
			}
			operation += ": " + detail.Error()
		}
		lines := append([]string{diagnostic.Escape(operation)}, changes...)
		lines = append(lines, action)
		return Result{}, &publish.Error{Code: code, Cause: cause, Actionable: true, Message: strings.Join(lines, " "), TextMessage: strings.Join(lines, "\n")}
	}
	if exists {
		if err := service.releases.DeleteRelease(ctx, repository, existing.ID); err != nil {
			changes = append(changes, "Nothing was published or uploaded.")
			return fail(publish.CodeReleaseUpload, fmt.Sprintf("Deletion of draft #%d", existing.ID), err, true)
		}
		changes = append(changes, fmt.Sprintf("ACR deleted the previous draft #%d.", existing.ID))
	}
	draft, err := service.releases.CreateRelease(ctx, repository, prepared.Identity.Tag, prepared.Identity.Commit)
	if err != nil {
		changes = append(changes, "Nothing was published or uploaded.")
		if api, ok := errors.AsType[*dependency.GitHubAPIError](err); ok && api.StatusCode == http.StatusUnprocessableEntity {
			diagnosis, remedy := draftRejection(prepared.Identity, api, invocation.AuthorCommand())
			tag := prepared.Identity.Tag
			release, found, lookupErr := service.releases.LookupRelease(ctx, repository, tag)
			if lookupErr != nil {
				return fail(publish.CodeReleaseUpload, strings.ReplaceAll(diagnosis, "\n", " ")+". Could not verify the release", lookupErr, false)
			}
			state := strings.Join(changes, " ")
			if found && !release.Draft {
				return Result{}, existingRelease(invocation, prepared, release.HTMLURL, strings.ReplaceAll(diagnosis, "\n", " ")+" "+state)
			}
			action := inspect
			if !found {
				action += " " + remedy
			} else if release.HTMLURL != "" {
				action = fmt.Sprintf("Inspect the draft at %s before making any changes.", diagnostic.Escape(release.HTMLURL))
			}
			message := diagnosis + "\n" + state + "\n" + action
			return Result{}, &publish.Error{Code: publish.CodeReleaseUpload, Cause: api, Actionable: true, Message: strings.ReplaceAll(diagnosis, "\n", " ") + " " + state + " " + action, TextMessage: message}
		}
		return fail(publish.CodeReleaseUpload, fmt.Sprintf("Draft creation for %s", prepared.Identity.Tag), err, true)
	}
	changes = append(changes, fmt.Sprintf("ACR created draft #%d.", draft.ID))
	for _, asset := range []publish.Asset{assets.Archive, assets.Metadata, assets.Checksums} {
		uploaded, remoteBytes, err := service.releases.UploadAsset(ctx, repository, draft.ID, asset.Name, asset.ContentType, asset.Bytes)
		if uploaded.ID > 0 {
			changes = append(changes, fmt.Sprintf("Uploaded %q.", asset.Name))
		}
		if err != nil {
			if uploaded.ID <= 0 {
				return fail(publish.CodeReleaseUpload, fmt.Sprintf("Upload of %q", asset.Name), err, true)
			}
			return fail(publish.CodeReleaseUpload, fmt.Sprintf("Could not verify uploaded asset %q", asset.Name), err, false)
		}
		localDigest := sha256.Sum256(asset.Bytes)
		remoteDigest := sha256.Sum256(remoteBytes)
		if localDigest != remoteDigest {
			return fail(publish.CodeReleaseUpload, fmt.Sprintf("uploaded release asset %q has SHA-256 %x, expected %x", asset.Name, remoteDigest, localDigest), nil, false)
		}
	}
	remoteCommit, pushed, err = service.releases.TagCommit(ctx, repository, prepared.Identity.Tag)
	if err != nil {
		return fail(publish.CodeReleaseUpload, fmt.Sprintf("recheck pushed tag %q before publication", prepared.Identity.Tag), err, false)
	}
	if !pushed {
		return fail(publish.CodeTagNotPushed, fmt.Sprintf("tag %s disappeared from GitHub before publication", prepared.Identity.Tag), nil, false)
	}
	if remoteCommit != prepared.Identity.Commit {
		return fail(publish.CodeTagCommit, fmt.Sprintf("pushed tag %s moved to %s before publication instead of local HEAD %s", prepared.Identity.Tag, remoteCommit, prepared.Identity.Commit), nil, false)
	}
	published, err := service.releases.PublishRelease(ctx, repository, draft.ID)
	if err != nil {
		return fail(publish.CodeReleaseUpload, fmt.Sprintf("Publication of draft #%d", draft.ID), err, true)
	}
	if published.ID != draft.ID || published.Draft || published.Prerelease {
		return fail(publish.CodeReleaseUpload, fmt.Sprintf("Publication of draft #%d", draft.ID), errors.New("GitHub returned non-final release metadata"), true)
	}
	result.ReleaseID = published.ID
	result.ReleaseURL = published.HTMLURL
	return result, nil
}

func draftMetadataAsset(assets []dependency.ReleaseAsset, allowed []string) (dependency.ReleaseAsset, string) {
	seen := make(map[string]struct{}, len(assets))
	var metadata dependency.ReleaseAsset
	for _, asset := range assets {
		if !slices.Contains(allowed, asset.Name) {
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

func draftRejection(identity publish.Identity, api *dependency.GitHubAPIError, retry diagnostic.CommandLine) (string, string) {
	tag := identity.Tag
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
			value = identity.Commit
		}
		details = append(details, field.Describe(value))
	}
	details = append(tagErrors, details...)
	headline := fmt.Sprintf("GitHub rejected draft %s (422).", tag)
	remoteDetail := diagnostic.BoundedText(strings.Join(details, "\n"))
	action := "Check the repository's release requirements and the pushed tag on GitHub."
	switch {
	case len(tagErrors) > 0:
		action = "If repository rules reject ACR’s version-tag format, ask the repository owner to allow the manifest version with or without a leading v. If only this tag is unavailable, choose a new version in agent-plugin.yaml, commit it and push its matching tag."
	case commitRejected:
		action = "Ask the repository owner which commits are allowed. If you need a different commit, choose a new version in agent-plugin.yaml, commit it and push its matching tag."
	}
	if len(tagErrors) > 0 || commitRejected {
		action += " After resolving the rejection, run " + string(retry)
	}
	return strings.TrimSpace(headline + "\n" + remoteDetail), action
}

func existingRelease(invocation cli.Invocation, prepared publish.Prepared, link, state string) *publish.Error {
	if link == "" {
		link = prepared.Manifest.Source.Repository + "/releases/tag/" + prepared.Identity.Tag
	}
	invocation.DryRun = true
	failure := refusal(publish.CodeReleaseExists, "Release %s already exists. %s\nVerify it at %s. To publish different content, choose a new version in agent-plugin.yaml, commit it, tag the new commit and push the tag before running %s", prepared.Identity.Tag, state, link, invocation.AuthorCommand())
	failure.Actionable = true
	return failure
}
