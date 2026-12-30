package dependency

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// ReleaseMetadataAssetName is the shared publisher-consumer evidence name.
const ReleaseMetadataAssetName = "acr-package.json"

// GitHubAPIError preserves the HTTP status needed for safe immutable-release
// race handling while retaining actionable diagnostics.
// RateLimited records a 429, or a 403 carrying GitHub's rate-limit headers or
// its documented secondary rate limit message.
type GitHubAPIError struct {
	Summary     string
	Validation  []GitHubFieldError
	text        string
	StatusCode  int
	Message     string
	RateLimited bool
	ResumeAfter string // Retry-After delay or absolute reset time reported by GitHub.
}

// GitHubFieldError describes a single rejected field or a message-only rejection.
type GitHubFieldError struct{ Field, Code, Message string }

// Describe includes the submitted value when the caller knows it.
func (field GitHubFieldError) Describe(value string) string {
	label := diagnostic.Escape(field.Field)
	if value != "" {
		label += fmt.Sprintf("=%q", value)
	}
	var parts []string
	for _, v := range []string{label, diagnostic.Escape(field.Code), diagnostic.Escape(field.Message)} {
		if v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, ": ")
}

func (err *GitHubAPIError) TextMessage() string { return err.text }
func (err *GitHubAPIError) Error() string       { return err.Message }

// IsGitHubStatus reports whether err came from GitHub with status.
func IsGitHubStatus(err error, status int) bool {
	var apiErr *GitHubAPIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == status
}

// LookupRelease returns any release for tag, including a draft or prerelease.
func (client *GitHubClient) LookupRelease(ctx context.Context, repository Repository, tag string) (Release, bool, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/releases/tags/%s", url.PathEscape(repository.Owner), url.PathEscape(repository.Name), url.PathEscape(tag))
	request, err := client.request(ctx, endpoint)
	if err != nil {
		return Release{}, false, err
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		return Release{}, false, diagnostic.WithAdvice(fmt.Errorf("look up release tag %q for %s: %w", tag, repository.String(), err), "check network access and retry")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return Release{}, false, nil
	}
	if response.StatusCode != http.StatusOK {
		return Release{}, false, client.responseError(response, repository)
	}
	var decoded releaseResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&decoded); err != nil {
		return Release{}, false, fmt.Errorf("decode release tag %q for %s: %w", tag, repository.String(), err)
	}
	release := decoded.release()
	if release.ID <= 0 || release.Tag != tag {
		return Release{}, false, diagnostic.WithAdvice(fmt.Errorf("GitHub returned invalid release metadata for tag %q", tag), "retry or report the repository response")
	}
	return release, true, nil
}

// TagCommit returns the peeled commit for a pushed tag. A missing ref returns
// exists=false without conflating it with another API failure.
func (client *GitHubClient) TagCommit(ctx context.Context, repository Repository, tag string) (commit string, exists bool, err error) {
	if _, exists, err := client.TagObject(ctx, repository, tag); err != nil || !exists {
		return "", exists, err
	}
	commit, err = client.ResolveCommit(ctx, repository, "refs/tags/"+tag)
	if err != nil {
		return "", false, err
	}
	return commit, true, nil
}

// TagObject returns the exact object SHA stored in the pushed tag ref. For an
// annotated tag this is the annotation object, before peeling to the commit.
func (client *GitHubClient) TagObject(ctx context.Context, repository Repository, tag string) (string, bool, error) {
	var reference struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	endpoint := fmt.Sprintf("/repos/%s/%s/git/ref/tags/%s", url.PathEscape(repository.Owner), url.PathEscape(repository.Name), url.PathEscape(tag))
	request, err := client.request(ctx, endpoint)
	if err != nil {
		return "", false, err
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		return "", false, diagnostic.WithAdvice(fmt.Errorf("look up pushed tag %q for %s: %w", tag, repository.String(), err), "check network access and retry")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	if response.StatusCode != http.StatusOK {
		return "", false, client.responseError(response, repository)
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&reference); err != nil {
		return "", false, fmt.Errorf("decode pushed tag %q for %s: %w", tag, repository.String(), err)
	}
	if reference.Object.SHA == "" {
		return "", false, diagnostic.WithAdvice(fmt.Errorf("GitHub returned an empty object for tag %q", tag), "retry or report the repository response")
	}
	return reference.Object.SHA, true, nil
}

// CreateRelease creates an unpublished draft for one immutable tag.
func (client *GitHubClient) CreateRelease(ctx context.Context, repository Repository, tag, commit string) (Release, error) {
	return client.CreateReleaseWithNotes(ctx, repository, tag, commit, "")
}

// CreateReleaseWithNotes includes the release notes in the initial draft.
func (client *GitHubClient) CreateReleaseWithNotes(ctx context.Context, repository Repository, tag, commit, notes string) (Release, error) {
	payload := struct {
		Body       string `json:"body,omitempty"`
		Tag        string `json:"tag_name"`
		Target     string `json:"target_commitish"`
		Name       string `json:"name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}{Tag: tag, Target: commit, Name: tag, Body: notes, Draft: true}
	var response releaseResponse
	endpoint := fmt.Sprintf("/repos/%s/%s/releases", url.PathEscape(repository.Owner), url.PathEscape(repository.Name))
	if err := client.sendJSON(ctx, http.MethodPost, endpoint, payload, http.StatusCreated, &response); err != nil {
		return Release{}, fmt.Errorf("create draft release %q for %s: %w", tag, repository.String(), err)
	}
	release := response.release()
	if release.ID <= 0 || !release.Draft || release.Tag != tag {
		return Release{}, diagnostic.WithAdvice(fmt.Errorf("GitHub returned invalid draft metadata for tag %q", tag), "inspect the draft before making changes")
	}
	return release, nil
}

// UploadAsset uploads one draft asset and downloads it again from GitHub so
// the publisher can compare remote bytes before making the release visible.
func (client *GitHubClient) UploadAsset(ctx context.Context, repository Repository, releaseID int64, name, contentType string, contents []byte) (ReleaseAsset, []byte, error) {
	endpoint := fmt.Sprintf("/repos/%s/%s/releases/%d/assets?name=%s", url.PathEscape(repository.Owner), url.PathEscape(repository.Name), releaseID, url.QueryEscape(name))
	requestURL := client.baseURL + endpoint
	if client.baseURL == "https://api.github.com" {
		requestURL = "https://uploads.github.com" + endpoint
	}
	request, err := client.newRequest(ctx, http.MethodPost, requestURL, bytes.NewReader(contents))
	if err != nil {
		return ReleaseAsset{}, nil, err
	}
	request.Header.Set("Content-Type", contentType)
	response, err := client.httpClient.Do(request)
	if err != nil {
		return ReleaseAsset{}, nil, diagnostic.WithAdvice(fmt.Errorf("upload release asset %q: %w", name, err), "check network access and retry")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		return ReleaseAsset{}, nil, client.responseError(response, repository)
	}
	var asset ReleaseAsset
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&asset); err != nil {
		return ReleaseAsset{}, nil, fmt.Errorf("decode uploaded release asset %q: %w", name, err)
	}
	if asset.ID <= 0 || asset.Name != name || asset.URL == "" {
		return ReleaseAsset{}, nil, diagnostic.WithAdvice(fmt.Errorf("GitHub returned invalid uploaded asset metadata for %q", name), "inspect the draft assets before making changes")
	}
	verified, err := client.DownloadReleaseAsset(ctx, repository, asset)
	if err != nil {
		return asset, nil, err
	}
	return asset, verified, nil
}

// DownloadReleaseAsset retrieves one release asset by its API URL.
func (client *GitHubClient) DownloadReleaseAsset(ctx context.Context, repository Repository, asset ReleaseAsset) ([]byte, error) {
	location, err := url.Parse(asset.URL)
	if err != nil {
		return nil, fmt.Errorf("parse uploaded asset URL for %q: %w", asset.Name, diagnostic.OpaqueError(err))
	}
	base, err := url.Parse(client.baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse GitHub API base URL: %w", diagnostic.OpaqueError(err))
	}
	if urlOrigin(location) != urlOrigin(base) {
		return nil, fmt.Errorf("refuse uploaded asset verification for untrusted origin %s", cli.DiagnosticToken(urlOrigin(location)))
	}
	request, err := client.newRequest(ctx, http.MethodGet, location.String(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/octet-stream")
	response, err := client.releaseAssetHTTPClient().Do(request)
	if err != nil {
		return nil, diagnostic.WithAdvice(fmt.Errorf("download uploaded release asset %q: %w", asset.Name, diagnostic.OpaqueError(err)), "retry while the release remains a draft")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, client.responseError(response, repository)
	}
	contents, err := io.ReadAll(io.LimitReader(response.Body, maxArchiveBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read uploaded release asset %q: %w", asset.Name, diagnostic.OpaqueError(err))
	}
	if len(contents) > maxArchiveBytes {
		return nil, diagnostic.WithAdvice(fmt.Errorf("uploaded release asset %q exceeds %d MiB", asset.Name, maxArchiveBytes>>20), "reduce package size and retry")
	}
	return contents, nil
}

// PublishRelease atomically exposes a fully verified draft.
func (client *GitHubClient) PublishRelease(ctx context.Context, repository Repository, releaseID int64) (Release, error) {
	var response releaseResponse
	endpoint := fmt.Sprintf("/repos/%s/%s/releases/%d", url.PathEscape(repository.Owner), url.PathEscape(repository.Name), releaseID)
	if err := client.sendJSON(ctx, http.MethodPatch, endpoint, struct {
		Draft bool `json:"draft"`
	}{Draft: false}, http.StatusOK, &response); err != nil {
		return Release{}, fmt.Errorf("publish draft release %d for %s: %w", releaseID, repository.String(), err)
	}
	return response.release(), nil
}

// DeleteRelease removes an ACR-owned stale draft before a clean retry.
func (client *GitHubClient) DeleteRelease(ctx context.Context, repository Repository, releaseID int64) error {
	endpoint := fmt.Sprintf("/repos/%s/%s/releases/%d", url.PathEscape(repository.Owner), url.PathEscape(repository.Name), releaseID)
	request, err := client.newRequest(ctx, http.MethodDelete, client.baseURL+endpoint, nil)
	if err != nil {
		return err
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		return fmt.Errorf("delete stale draft release %d for %s: %w", releaseID, repository.String(), err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return client.responseError(response, repository)
	}
	return nil
}

func (client *GitHubClient) sendJSON(ctx context.Context, method, endpoint string, payload any, wantStatus int, target any) error {
	contents, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode GitHub request: %w", err)
	}
	request, err := client.newRequest(ctx, method, client.baseURL+endpoint, bytes.NewReader(contents))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.httpClient.Do(request)
	if err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("request GitHub API: %w", err), "check network access and retry")
	}
	defer response.Body.Close()
	if response.StatusCode != wantStatus {
		return client.responseError(response, Repository{})
	}
	if target == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(target); err != nil {
		return fmt.Errorf("GitHub accepted the %s request (%d), but its response could not be decoded: %w", method, response.StatusCode, err)
	}
	return nil
}
