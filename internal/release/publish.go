package release

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const (
	// CodeReleaseExists means an immutable visible version already exists.
	CodeReleaseExists = "release_already_exists"
	// CodeTagCommit means the release tag does not identify the approved object and commit.
	CodeTagCommit = "tag_commit_mismatch"
	// CodeTagNotPushed means GitHub has no matching release tag.
	CodeTagNotPushed = "tag_not_pushed"
	// CodeForeignDraft means a same-tag draft contains unrecognized state.
	CodeForeignDraft = "foreign_draft_release"
	// CodeReleaseUpload means draft creation, upload, or publication failed.
	CodeReleaseUpload = "release_upload_failed"
)

var fullSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Error is a stable CLI-release refusal with a machine-readable code.
type Error struct {
	text    string
	Code    string
	Message string
	Cause   error
}

func (e *Error) TextMessage() string { return e.text }

func (err *Error) Error() string { return err.Message }

// Unwrap exposes the underlying GitHub or validation failure.
func (err *Error) Unwrap() error { return err.Cause }

// Remote is the GitHub release boundary used by guard and publish operations.
type Remote interface {
	LookupRelease(context.Context, dependency.Repository, string) (dependency.Release, bool, error)
	TagObject(context.Context, dependency.Repository, string) (string, bool, error)
	CreateReleaseWithNotes(context.Context, dependency.Repository, string, string, string) (dependency.Release, error)
	UploadAsset(context.Context, dependency.Repository, int64, string, string, []byte) (dependency.ReleaseAsset, []byte, error)
	PublishRelease(context.Context, dependency.Repository, int64) (dependency.Release, error)
	DeleteRelease(context.Context, dependency.Repository, int64) error
}

// GuardResult records the immutable identity approved before any build starts.
type GuardResult struct {
	Tag          string `json:"tag"`
	Version      string `json:"version"`
	Commit       string `json:"commit"`
	TagObjectSHA string `json:"tagObjectSha"`
	StaleDraftID int64  `json:"staleDraftId,omitempty"`
}

// PublishResult identifies the newly visible release.
type PublishResult struct {
	Tag        string   `json:"tag"`
	Version    string   `json:"version"`
	Commit     string   `json:"commit"`
	Assets     []string `json:"assets"`
	ReleaseID  int64    `json:"releaseId"`
	ReleaseURL string   `json:"releaseUrl"`
}

// Guard compares the pushed tag to the object whose annotation and commit were
// checked by RequireTagReleaseNotes. It also refuses an existing visible release.
func Guard(ctx context.Context, remote Remote, repository dependency.Repository, tag, commit, tagObjectSHA string) (GuardResult, error) {
	version, err := releaseVersion(tag)
	if err != nil {
		return GuardResult{}, err
	}
	if !fullSHAPattern.MatchString(commit) {
		return GuardResult{}, refusal(CodeTagCommit, "release commit %q is not a full lowercase Git SHA\nuse github.sha from the tag workflow", commit)
	}
	if !fullSHAPattern.MatchString(tagObjectSHA) || tagObjectSHA == commit {
		return GuardResult{}, refusal(CodeTagCommit, "release tag %s requires the full Git SHA of the approved annotated tag object. Use the tag object from the release guard", tag)
	}
	remoteObjectSHA, exists, err := remote.TagObject(ctx, repository, tag)
	if err != nil {
		return GuardResult{}, refusalWith(err, CodeReleaseUpload, "probe pushed tag %q: %v", tag, err)
	}
	if !exists {
		return GuardResult{}, refusal(CodeTagNotPushed, "tag %s is not pushed to GitHub\npush an immutable tag and retry", tag)
	}
	if remoteObjectSHA != tagObjectSHA {
		return GuardResult{}, refusal(CodeTagCommit, "pushed tag %s has object %s instead of approved tag object %s. Restore the tag or publish a new version", tag, remoteObjectSHA, tagObjectSHA)
	}
	existing, exists, err := remote.LookupRelease(ctx, repository, tag)
	if err != nil {
		return GuardResult{}, refusalWith(err, CodeReleaseUpload, "probe existing release %q: %v", tag, err)
	}
	result := GuardResult{Tag: tag, Version: version, Commit: commit, TagObjectSHA: tagObjectSHA}
	if !exists {
		return result, nil
	}
	if !existing.Draft {
		return GuardResult{}, refusal(CodeReleaseExists, "release %s already exists and was not overwritten\ncreate and push a new semantic version tag", tag)
	}
	if existing.Target != commit {
		return GuardResult{}, refusal(CodeForeignDraft, "draft release %s targets %q instead of workflow commit %s and was not changed\ninspect or remove it manually before retrying", tag, existing.Target, commit)
	}
	if reason := foreignDraftReason(existing.Assets); reason != "" {
		return GuardResult{}, refusal(CodeForeignDraft, "draft release %s %s and was not changed\ninspect or remove it manually before retrying", tag, reason)
	}
	result.StaleDraftID = existing.ID
	return result, nil
}

// Publish validates, uploads, re-reads, and exposes exactly one complete
// CLI release for the tag object approved by the workflow guard. A tag object
// mismatch after uploads leaves the release as a draft.
func Publish(ctx context.Context, remote Remote, repository dependency.Repository, tag, commit, tagObjectSHA, notes string, assets []Asset) (PublishResult, error) {
	version, err := releaseVersion(tag)
	if err != nil {
		return PublishResult{}, err
	}
	ordered, err := validateCompleteAssets(version, assets)
	if err != nil {
		return PublishResult{}, err
	}
	guarded, err := Guard(ctx, remote, repository, tag, commit, tagObjectSHA)
	if err != nil {
		return PublishResult{}, err
	}
	if guarded.StaleDraftID != 0 {
		if err := remote.DeleteRelease(ctx, repository, guarded.StaleDraftID); err != nil {
			return PublishResult{}, refusalWith(err, CodeReleaseUpload, "delete stale acr draft release %s: %v", tag, err)
		}
	}
	draft, err := remote.CreateReleaseWithNotes(ctx, repository, tag, commit, notes)
	if err != nil {
		if dependency.IsGitHubStatus(err, http.StatusUnprocessableEntity) {
			return PublishResult{}, refusalWith(err, CodeReleaseExists, "release %s already exists and was not overwritten\ncreate and push a new semantic version tag", tag)
		}
		return PublishResult{}, refusalWith(err, CodeReleaseUpload, "create draft release %s: %v", tag, err)
	}
	for _, asset := range ordered {
		_, remoteBytes, err := remote.UploadAsset(ctx, repository, draft.ID, asset.Name, asset.ContentType, asset.Bytes)
		if err != nil {
			return PublishResult{}, refusalWith(err, CodeReleaseUpload, "upload release asset %q: %v\nrelease %s remains a draft", asset.Name, err, tag)
		}
		if !bytes.Equal(remoteBytes, asset.Bytes) {
			return PublishResult{}, refusal(CodeReleaseUpload, "uploaded release asset %q differs from the prepared bytes\nrelease %s remains a draft", asset.Name, tag)
		}
	}
	remoteObjectSHA, exists, err := remote.TagObject(ctx, repository, tag)
	if err != nil {
		return PublishResult{}, refusalWith(err, CodeReleaseUpload, "recheck pushed tag %q before publication: %v\nrelease remains a draft", tag, err)
	}
	if !exists {
		return PublishResult{}, refusal(CodeTagNotPushed, "tag %s disappeared before publication\nrelease remains a draft", tag)
	}
	if remoteObjectSHA != tagObjectSHA {
		return PublishResult{}, refusal(CodeTagCommit, "pushed tag %s changed to object %s before publication. Expected approved tag object %s. Restore the tag or publish a new version. Release remains a draft", tag, remoteObjectSHA, tagObjectSHA)
	}
	published, err := remote.PublishRelease(ctx, repository, draft.ID)
	if err != nil {
		return PublishResult{}, refusalWith(err, CodeReleaseUpload, "publish verified draft release %s: %v\nretry while it remains a draft", tag, err)
	}
	if published.ID != draft.ID || published.Draft || published.Prerelease || published.Tag != tag {
		return PublishResult{}, refusal(CodeReleaseUpload, "GitHub returned non-final metadata for release %s\ninspect the release before retrying", tag)
	}
	names := make([]string, len(ordered))
	for index, asset := range ordered {
		names[index] = asset.Name
	}
	return PublishResult{
		Tag: tag, Version: version, Commit: commit, Assets: names,
		ReleaseID: published.ID, ReleaseURL: published.HTMLURL,
	}, nil
}

// ExpectedAssetNames returns the complete visible release set in upload order.
func ExpectedAssetNames() []string {
	names := []string{ChecksumsAssetName, SignatureAssetName}
	for _, target := range Targets() {
		names = append(names, target.Name(), target.SBOMName())
	}
	sort.Strings(names)
	return names
}

func validateCompleteAssets(version string, assets []Asset) ([]Asset, error) {
	expectedNames := ExpectedAssetNames()
	expected := make(map[string]struct{}, len(expectedNames))
	for _, name := range expectedNames {
		expected[name] = struct{}{}
	}
	byName := make(map[string]Asset, len(assets))
	for _, asset := range assets {
		if _, ok := expected[asset.Name]; !ok {
			return nil, refusal(CodeReleaseUpload, "release asset %q is outside the %d-asset acr CLI contract\nremove it and retry", asset.Name, len(expectedNames))
		}
		if _, duplicate := byName[asset.Name]; duplicate {
			return nil, refusal(CodeReleaseUpload, "release asset %q appears more than once\nprovide each asset exactly once", asset.Name)
		}
		if len(asset.Bytes) == 0 {
			return nil, refusal(CodeReleaseUpload, "release asset %q is empty\nregenerate it and retry", asset.Name)
		}
		byName[asset.Name] = asset
	}
	for _, name := range expectedNames {
		if _, exists := byName[name]; !exists {
			return nil, refusal(CodeReleaseUpload, "release asset %q is missing\nproduce all %d CLI assets before publishing", name, len(expectedNames))
		}
	}
	archives := make([]Asset, 0, len(Targets()))
	for _, target := range Targets() {
		archives = append(archives, byName[target.Name()])
		if _, err := VerifyArchiveChecksum(target.Name(), byName[target.Name()].Bytes, byName[ChecksumsAssetName].Bytes); err != nil {
			return nil, refusalWith(err, CodeReleaseUpload, "%v", err)
		}
		if err := ValidateSBOM(byName[target.SBOMName()].Bytes, version, target); err != nil {
			return nil, refusalWith(err, CodeReleaseUpload, "%v", err)
		}
	}
	if !bytes.Equal(Checksums(archives), byName[ChecksumsAssetName].Bytes) {
		return nil, refusal(CodeReleaseUpload, "checksums.txt is not the canonical sorted digest manifest for the release archives\nregenerate it and retry")
	}
	if !json.Valid(byName[SignatureAssetName].Bytes) {
		return nil, refusal(CodeReleaseUpload, "%s is not JSON\nregenerate the keyless signature bundle and retry", SignatureAssetName)
	}
	ordered := make([]Asset, len(expectedNames))
	for index, name := range expectedNames {
		asset := byName[name]
		asset.ContentType = contentType(name)
		ordered[index] = asset
	}
	return ordered, nil
}

func contentType(name string) string {
	switch {
	case name == ChecksumsAssetName:
		return "text/plain; charset=utf-8"
	case name == SignatureAssetName || strings.HasSuffix(name, ".cdx.json"):
		return "application/json"
	case name == windowsArchiveName:
		return "application/zip"
	default:
		return "application/gzip"
	}
}

func foreignDraftReason(assets []dependency.ReleaseAsset) string {
	allowed := make(map[string]struct{}, len(ExpectedAssetNames()))
	for _, name := range ExpectedAssetNames() {
		allowed[name] = struct{}{}
	}
	seen := make(map[string]struct{}, len(assets))
	for _, asset := range assets {
		if _, ok := allowed[asset.Name]; !ok {
			return fmt.Sprintf("contains foreign asset %q", asset.Name)
		}
		if _, duplicate := seen[asset.Name]; duplicate {
			return fmt.Sprintf("contains duplicate asset %q", asset.Name)
		}
		seen[asset.Name] = struct{}{}
	}
	return ""
}

func releaseVersion(tag string) (string, error) {
	if !strings.HasPrefix(tag, "v") {
		return "", refusal(CodeTagCommit, "release tag %q is not canonical vMAJOR.MINOR.PATCH\npush a stable v-prefixed semantic version tag", tag)
	}
	version := strings.TrimPrefix(tag, "v")
	if !releaseVersionPattern.MatchString(version) || !dependency.TagMatchesVersion(tag, version) {
		return "", refusal(CodeTagCommit, "release tag %q is not canonical vMAJOR.MINOR.PATCH\npush a stable semantic version tag", tag)
	}
	return version, nil
}

func refusal(code, format string, args ...any) *Error {
	return &Error{Code: code, text: diagnostic.Textf(format, args...), Message: diagnostic.Messagef(false, format, args...)}
}

func refusalWith(cause error, code, format string, args ...any) *Error {
	return &Error{Code: code, text: diagnostic.Textf(format, args...), Message: diagnostic.Messagef(false, format, args...), Cause: cause}
}

// IsCode reports whether err carries one stable release refusal code.
func IsCode(err error, code string) bool {
	var releaseErr *Error
	return errors.As(err, &releaseErr) && releaseErr.Code == code
}
