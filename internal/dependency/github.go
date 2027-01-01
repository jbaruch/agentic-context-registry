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
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

const maxArchiveBytes = 100 << 20

var (
	sourcePattern       = regexp.MustCompile(`^github:` + packageref.GitHubRepositoryPattern + `$`)
	vendorSourcePattern = regexp.MustCompile(`^vendor:([a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?)/([a-z0-9](?:[a-z0-9._-]*[a-z0-9])?)$`)
	pluginSlugPattern   = regexp.MustCompile(`^` + packageref.GitHubPluginSlugPattern + `$`)
	commitPattern       = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)
	fullCommitPattern   = packageref.FullCommit
	contentHashPattern  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Scheme identifies the transport encoded in a dependency source.
type Scheme string

const (
	SchemeGitHub   Scheme = "github"
	SchemeVendor   Scheme = "vendor"
	SchemeNPM      Scheme = "npm"
	SchemeSkillsSH Scheme = "skills-sh"
	SchemeTessl    Scheme = "tessl"
)

// Repository is a parsed canonical github:owner/name source.
type Repository struct {
	Owner string
	Name  string
}

// String returns the canonical dependency source.
func (repository Repository) String() string {
	return "github:" + repository.Owner + "/" + repository.Name
}

// FullName returns owner/name for GitHub APIs and package identity checks.
func (repository Repository) FullName() string {
	return repository.Owner + "/" + repository.Name
}

// ParseSource validates and parses a canonical github: source without a selector.
func ParseSource(source string) (Repository, error) {
	matches := sourcePattern.FindStringSubmatch(source)
	if matches == nil {
		return Repository{}, &invalidSourceError{source: source}
	}
	return Repository{Owner: matches[1], Name: matches[2]}, nil
}

// parseGitHubSource separates the repository used by GitHub APIs from the
// optional package selector used by dependency resolution.
func parseGitHubSource(source string) (Repository, string, error) {
	bare, plugin, selected := strings.Cut(source, "#")
	repository, err := ParseSource(bare)
	if err != nil || (selected && !pluginSlugPattern.MatchString(plugin)) {
		return Repository{}, "", &invalidSourceError{source: source}
	}
	return repository, plugin, nil
}

// invalidSourceError lets the install CLI add path guidance without changing
// source validation or diagnostics for other commands and dependency consumers.
type invalidSourceError struct {
	source string
}

func (err *invalidSourceError) Error() string {
	return err.message("; ")
}
func (err *invalidSourceError) TextMessage() string { return err.message("\n") }

func (err *invalidSourceError) message(separator string) string {
	return "invalid source " + cli.DiagnosticToken(err.source) + separator + "use github:owner/repository with lowercase canonical names"
}

func (err *invalidSourceError) InvalidSource() string {
	return err.source
}

// VendorIdentity is a canonical Tessl workspace/package identity.
type VendorIdentity struct {
	Workspace string
	Package   string
}

// String returns the canonical vendored dependency source.
func (identity VendorIdentity) String() string {
	return "vendor:" + identity.Workspace + "/" + identity.Package
}

// FullName returns the Tessl workspace/package identity.
func (identity VendorIdentity) FullName() string {
	return identity.Workspace + "/" + identity.Package
}

// SourceSchemeError is the refusal SourceScheme returns when the scheme is
// unsupported or its identity is not canonical.
// The diagnostic text is stable. Whether the failure is usage depends on the
// caller: an argument the operator typed is usage, and a source read from
// stored state or an installed plugin manifest is an operational failure.
type SourceSchemeError struct {
	Source string
}

func (err *SourceSchemeError) Error() string       { return err.message("; ") }
func (err *SourceSchemeError) TextMessage() string { return err.message("\n") }
func (err *SourceSchemeError) message(separator string) string {
	if scheme, _, found := strings.Cut(err.Source, ":"); found && scheme != "github" && scheme != "vendor" {
		if scheme == "skills-sh" {
			return fmt.Sprintf("invalid skills-sh source %s"+separator+"use skills-sh:owner/repository#slug with lowercase canonical names", cli.DiagnosticToken(err.Source))
		}
		if scheme == "npm" {
			return fmt.Sprintf("invalid npm source %s"+separator+"use npm:scope/package with lowercase canonical names", cli.DiagnosticToken(err.Source))
		}
		if scheme == "tessl" {
			return fmt.Sprintf("invalid Tessl source %s"+separator+"use tessl:workspace/package with lowercase canonical names", cli.DiagnosticToken(err.Source))
		}
		return fmt.Sprintf("unsupported source scheme %s"+separator+"use github:owner/repository, npm:scope/package, skills-sh:owner/repository#slug, tessl:workspace/package, or vendor:workspace/package", cli.DiagnosticToken(scheme))
	}
	return fmt.Sprintf("invalid source %s"+separator+"use github:owner/repository or vendor:workspace/package with lowercase canonical names", cli.DiagnosticToken(err.Source))
}

// SourceScheme validates a dependency source and reports its scheme without
// widening ParseSource beyond GitHub API callers.
func SourceScheme(source string) (Scheme, error) {
	if _, _, err := parseGitHubSource(source); err == nil {
		return SchemeGitHub, nil
	}
	if packageref.SkillsSHSource.MatchString(source) {
		return SchemeSkillsSH, nil
	}
	if packageref.TesslSource.MatchString(source) {
		return SchemeTessl, nil
	}
	if vendorSourcePattern.MatchString(source) {
		return SchemeVendor, nil
	}
	if _, ok := npmPackageName(source); ok {
		return SchemeNPM, nil
	}
	return "", &SourceSchemeError{Source: source}
}

func remoteSourceScheme(source string) (Scheme, error) {
	scheme, err := SourceScheme(source)
	if err != nil {
		if prefix, _, found := strings.Cut(source, ":"); found && prefix != "github" && prefix != "vendor" {
			return "", &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Message: err.Error(), Cause: err}
		}
		return "", &invalidSourceError{source: source}
	}
	return scheme, nil
}

// ParseVendorSource validates and parses a canonical vendored source.
func ParseVendorSource(source string) (VendorIdentity, error) {
	matches := vendorSourcePattern.FindStringSubmatch(source)
	if matches == nil {
		return VendorIdentity{}, diagnostic.WithAdvice(fmt.Errorf("invalid vendor source %q", source), "use vendor:workspace/package with lowercase canonical names")
	}
	return VendorIdentity{Workspace: matches[1], Package: matches[2]}, nil
}

// Release is the stable GitHub release metadata needed for a lock.
type Release struct {
	ID         int64
	Tag        string
	Draft      bool
	Prerelease bool
	Target     string
	HTMLURL    string
	Assets     []ReleaseAsset
}

// ReleaseAsset is one GitHub Release asset returned by the API.
type ReleaseAsset struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
}

// GitHub accesses release, commit, and archive data without exposing auth.
type GitHub interface {
	LatestRelease(context.Context, Repository) (Release, error)
	ReleaseByTag(context.Context, Repository, string) (Release, error)
	ResolveCommit(context.Context, Repository, string) (string, error)
	DownloadArchive(context.Context, Repository, string) ([]byte, error)
	DownloadReleaseAsset(context.Context, Repository, ReleaseAsset) ([]byte, error)
}

// Remote is the complete GitHub surface used by the shipped application.
// It combines dependency resolution with immutable release publication so the
// command entry point can accept one in-process test double.
type Remote interface {
	GitHub
	LookupRelease(context.Context, Repository, string) (Release, bool, error)
	TagCommit(context.Context, Repository, string) (string, bool, error)
	CreateRelease(context.Context, Repository, string, string) (Release, error)
	UploadAsset(context.Context, Repository, int64, string, string, []byte) (ReleaseAsset, []byte, error)
	PublishRelease(context.Context, Repository, int64) (Release, error)
	DeleteRelease(context.Context, Repository, int64) error
}

// RemoteError preserves whether a GitHub failure had an HTTP status. A zero
// status identifies DNS, connection, timeout, and other transport failures.
type RemoteError struct {
	StatusCode int
	Err        error
}

func (err *RemoteError) Error() string { return err.Err.Error() }

func (err *RemoteError) Unwrap() error { return err.Err }

// GitHubClient uses the GitHub REST API and reuses environment, gh CLI, or Git
// credentials. An empty token remains valid for public repositories.
type GitHubClient struct {
	baseURL                    string
	httpClient                 *http.Client
	trustedArchiveOrigins      map[string]struct{}
	trustedReleaseAssetOrigins map[string]struct{}
	token                      string
	tokenOnce                  sync.Once
	tokenProvider              func(context.Context) string
	requireToken               bool
}

// ClientOption adjusts one construction detail of the production GitHub
// client. Every option leaves the production API host, upload host, and
// trusted redirect origins in place, so an acceptance test can route those
// hostnames at the transport while the client still builds, authenticates,
// and validates exactly the requests it builds in production.
type ClientOption func(*GitHubClient)

// WithHTTPClient replaces the HTTP client the GitHub client sends through. A
// nil client is ignored so a caller cannot accidentally disable transport
// timeouts.
func WithHTTPClient(httpClient *http.Client) ClientOption {
	return func(client *GitHubClient) {
		if httpClient != nil {
			client.httpClient = httpClient
		}
	}
}

// WithTokenProvider replaces credential discovery with provider and makes
// every authenticated request fail before networking when it supplies no
// token. Ambient environment, gh and Git credentials are never consulted.
func WithTokenProvider(provider func(context.Context) string) ClientOption {
	return func(client *GitHubClient) {
		client.requireToken = true
		client.tokenProvider = func(ctx context.Context) string {
			if provider == nil {
				return ""
			}
			return strings.TrimSpace(provider(ctx))
		}
	}
}

// NewGitHubClient constructs the production GitHub client. Without options it
// is the client the shipped binary uses.
func NewGitHubClient(options ...ClientOption) *GitHubClient {
	client := newGitHubClient("https://api.github.com", &http.Client{Timeout: 2 * time.Minute})
	for _, option := range options {
		// A nil option is ignored rather than fatal: options are variadic and
		// a caller assembling them conditionally should not have to filter.
		if option != nil {
			option(client)
		}
	}
	return client
}

func newGitHubClient(baseURL string, httpClient *http.Client) *GitHubClient {
	return &GitHubClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: httpClient,
		trustedArchiveOrigins: map[string]struct{}{
			"https://codeload.github.com": {},
		},
		trustedReleaseAssetOrigins: map[string]struct{}{
			"https://objects.githubusercontent.com":        {},
			"https://release-assets.githubusercontent.com": {},
		},
		tokenProvider: discoverGitHubToken,
	}
}

// LatestRelease returns GitHub's newest non-draft, non-prerelease release.
func (client *GitHubClient) LatestRelease(ctx context.Context, repository Repository) (Release, error) {
	var response releaseResponse
	endpoint := fmt.Sprintf("/repos/%s/%s/releases/latest", url.PathEscape(repository.Owner), url.PathEscape(repository.Name))
	if err := client.getJSON(ctx, endpoint, &response); err != nil {
		return Release{}, fmt.Errorf("resolve latest release for %s: %w", cli.DiagnosticToken(repository.String()), err)
	}
	release := response.release()
	if release.ID <= 0 || release.Draft || release.Prerelease || release.Tag == "" {
		return Release{}, diagnostic.WithAdvice(fmt.Errorf("GitHub returned a non-stable latest release for %s", cli.DiagnosticToken(repository.String())), "publish a non-draft, non-prerelease release and retry")
	}
	return release, nil
}

// ReleaseByTag returns an exact stable GitHub release.
func (client *GitHubClient) ReleaseByTag(ctx context.Context, repository Repository, tag string) (Release, error) {
	var response releaseResponse
	endpoint := fmt.Sprintf("/repos/%s/%s/releases/tags/%s", url.PathEscape(repository.Owner), url.PathEscape(repository.Name), url.PathEscape(tag))
	if err := client.getJSON(ctx, endpoint, &response); err != nil {
		return Release{}, fmt.Errorf("resolve release tag %s for %s: %w", cli.DiagnosticToken(tag), cli.DiagnosticToken(repository.String()), err)
	}
	release := response.release()
	if release.ID <= 0 {
		return Release{}, diagnostic.WithAdvice(fmt.Errorf("GitHub returned an invalid release ID for tag %s", cli.DiagnosticToken(tag)), "retry or report the repository response")
	}
	if release.Draft || release.Prerelease {
		return Release{}, diagnostic.WithAdvice(fmt.Errorf("release tag %s for %s is a draft or prerelease", cli.DiagnosticToken(tag), cli.DiagnosticToken(repository.String())), "choose a stable release tag")
	}
	if release.Tag != tag {
		return Release{}, diagnostic.WithAdvice(fmt.Errorf("GitHub returned tag %s for requested tag %s", cli.DiagnosticToken(release.Tag), cli.DiagnosticToken(tag)), "retry with the canonical release tag")
	}
	return release, nil
}

// ReleaseAvailability is GitHub's own answer to why a release lookup found
// nothing. GitHub reports a missing repository, a private repository the
// credentials cannot read, and a readable repository with no stable release
// with the same 404, so the lookup alone cannot separate a producer that has
// not published from a source that is unreachable.
type ReleaseAvailability struct {
	// Accessible reports that the repository answered with the credentials in
	// use: either its newest stable release resolved or the repository
	// resource itself returned 200.
	Accessible bool
	// Stable reports that GitHub returned a newest non-draft, non-prerelease
	// release. A repository holding only drafts or prereleases reports false.
	Stable bool
}

// InspectReleaseAvailability asks GitHub for the repository's newest stable
// release and, when there is none, whether the repository is readable at all.
// A 200 carrying a release with a positive ID and a tag, or a 200 on the
// repository, proves the repository readable; a 200 whose body is not such a
// release is an inspection error and never evidence, the same identity
// contract LatestRelease applies. A 404 on the repository is GitHub's
// deliberate missing-or-private answer and stays ambiguous. Any other failure
// is returned as an error so a caller falls back to the lookup error it
// already holds instead of claiming producer state on partial evidence. A
// caller whose own lookup was the newest stable release asks
// RepositoryReadable directly rather than repeating that request.
func (client *GitHubClient) InspectReleaseAvailability(ctx context.Context, repository Repository) (ReleaseAvailability, error) {
	var latest releaseResponse
	endpoint := fmt.Sprintf("/repos/%s/%s/releases/latest", url.PathEscape(repository.Owner), url.PathEscape(repository.Name))
	err := client.getJSON(ctx, endpoint, &latest)
	if err == nil {
		release := latest.release()
		if release.ID <= 0 || release.Tag == "" {
			return ReleaseAvailability{}, diagnostic.WithAdvice(fmt.Errorf("GitHub returned an invalid latest release for %s", cli.DiagnosticToken(repository.String())), "retry or report the repository response")
		}
		return ReleaseAvailability{Accessible: true, Stable: !release.Draft && !release.Prerelease}, nil
	}
	if !IsGitHubStatus(err, http.StatusNotFound) {
		return ReleaseAvailability{}, fmt.Errorf("inspect releases for %s: %w", cli.DiagnosticToken(repository.String()), err)
	}
	readable, err := client.RepositoryReadable(ctx, repository)
	if err != nil {
		return ReleaseAvailability{}, err
	}
	return ReleaseAvailability{Accessible: readable}, nil
}

// RepositoryReadable reports whether GitHub shows the repository to the
// credentials in use. A missing repository and a private one the credentials
// cannot read both answer 404, so false means missing or private and never
// which; any other failure is returned as an error.
func (client *GitHubClient) RepositoryReadable(ctx context.Context, repository Repository) (bool, error) {
	var resource struct {
		ID int64 `json:"id"`
	}
	endpoint := fmt.Sprintf("/repos/%s/%s", url.PathEscape(repository.Owner), url.PathEscape(repository.Name))
	switch err := client.getJSON(ctx, endpoint, &resource); {
	case err == nil && resource.ID > 0:
		return true, nil
	case err == nil:
		return false, diagnostic.WithAdvice(fmt.Errorf("GitHub returned an invalid repository for %s", cli.DiagnosticToken(repository.String())), "retry or report the repository response")
	case IsGitHubStatus(err, http.StatusNotFound):
		return false, nil
	default:
		return false, fmt.Errorf("inspect repository %s: %w", cli.DiagnosticToken(repository.String()), err)
	}
}

// RepositoryVisibility is the visibility GitHub reported for one repository.
// Private is the boolean field and Visibility is the visibility string.
// Callers may treat only an explicit private or internal value as nonpublic.
type RepositoryVisibility struct {
	Private    bool
	Visibility string
}

// VisibilityFailure is the trusted category of a failed visibility read, so a
// caller can choose fixed guidance without displaying the upstream response.
type VisibilityFailure int

const (
	VisibilityMalformed VisibilityFailure = iota
	VisibilityUnreachable
	VisibilityRateLimited
	VisibilityCredentialMissing
	VisibilityCredentialRejected
	VisibilityInaccessible
)

// VisibilityError carries the category of a failed RepositoryVisibility read.
type VisibilityError struct {
	Failure VisibilityFailure
	Err     error
}

func (err *VisibilityError) Error() string { return err.Err.Error() }

func (err *VisibilityError) Unwrap() error { return err.Err }

// RepositoryVisibility reads GET /repos/{owner}/{repo} through the same client
// as RepositoryReadable, including its credential discovery. A 404, an
// incomplete body, or any other failure is returned as a *VisibilityError so
// the caller cannot treat it as public or private.
func (client *GitHubClient) RepositoryVisibility(ctx context.Context, repository Repository) (RepositoryVisibility, error) {
	var resource struct {
		ID         int64  `json:"id"`
		Private    *bool  `json:"private"`
		Visibility string `json:"visibility"`
	}
	endpoint := fmt.Sprintf("/repos/%s/%s", url.PathEscape(repository.Owner), url.PathEscape(repository.Name))
	if err := client.getJSON(ctx, endpoint, &resource); err != nil {
		return RepositoryVisibility{}, &VisibilityError{
			Failure: client.visibilityFailure(err),
			Err:     fmt.Errorf("read visibility of %s: %w", cli.DiagnosticToken(repository.String()), err),
		}
	}
	if resource.ID <= 0 || resource.Private == nil || resource.Visibility == "" {
		return RepositoryVisibility{}, &VisibilityError{
			Failure: VisibilityMalformed,
			Err:     diagnostic.WithAdvice(fmt.Errorf("GitHub returned an invalid repository for %s", cli.DiagnosticToken(repository.String())), "retry or report the repository response"),
		}
	}
	return RepositoryVisibility{Private: *resource.Private, Visibility: resource.Visibility}, nil
}

// visibilityFailure classifies a getJSON error. Only a RemoteError proves the
// request was built, so only then is the discovered token read.
func (client *GitHubClient) visibilityFailure(err error) VisibilityFailure {
	var remote *RemoteError
	if !errors.As(err, &remote) {
		return VisibilityMalformed
	}
	var api *GitHubAPIError
	switch status := remote.StatusCode; {
	case status == 0 || status >= http.StatusInternalServerError:
		return VisibilityUnreachable
	case errors.As(err, &api) && api.RateLimited:
		return VisibilityRateLimited
	case client.token == "" && (status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound):
		return VisibilityCredentialMissing
	case status == http.StatusUnauthorized:
		return VisibilityCredentialRejected
	default:
		return VisibilityInaccessible
	}
}

// ResolveCommit resolves a tag, abbreviated SHA, or full SHA to a full commit.
func (client *GitHubClient) ResolveCommit(ctx context.Context, repository Repository, reference string) (string, error) {
	var response struct {
		SHA string `json:"sha"`
	}
	endpoint := fmt.Sprintf("/repos/%s/%s/commits/%s", url.PathEscape(repository.Owner), url.PathEscape(repository.Name), url.PathEscape(reference))
	if err := client.getJSON(ctx, endpoint, &response); err != nil {
		return "", fmt.Errorf("resolve commit %s for %s: %w", cli.DiagnosticToken(reference), repository.String(), err)
	}
	if len(response.SHA) != 40 || !commitPattern.MatchString(response.SHA) {
		return "", diagnostic.WithAdvice(fmt.Errorf("GitHub returned invalid commit %s for %s", cli.DiagnosticToken(response.SHA), repository.String()), "retry or report the repository response")
	}
	return strings.ToLower(response.SHA), nil
}

// DownloadArchive downloads one immutable commit archive with a fixed limit.
func (client *GitHubClient) DownloadArchive(ctx context.Context, repository Repository, commit string) ([]byte, error) {
	request, err := client.archiveRequest(ctx, repository, commit)
	if err != nil {
		return nil, err
	}
	response, err := client.archiveHTTPClient().Do(request)
	if err != nil {
		return nil, &RemoteError{Err: diagnostic.WithAdvice(fmt.Errorf("download %s at %s: %w", repository.String(), commit, diagnostic.OpaqueError(err)), "check network access and retry")}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, client.responseError(response, repository)
	}
	contents, err := io.ReadAll(io.LimitReader(response.Body, maxArchiveBytes+1))
	if err != nil {
		return nil, &RemoteError{Err: diagnostic.WithAdvice(fmt.Errorf("read archive for %s at %s: %w", repository.String(), commit, diagnostic.OpaqueError(err)), "retry the download")}
	}
	if len(contents) > maxArchiveBytes {
		return nil, diagnostic.WithAdvice(fmt.Errorf("archive for %s exceeds %d MiB", repository.String(), maxArchiveBytes>>20), "reduce package size and retry")
	}
	return contents, nil
}

func (client *GitHubClient) archiveRequest(ctx context.Context, repository Repository, commit string) (*http.Request, error) {
	return client.request(ctx, fmt.Sprintf("/repos/%s/%s/tarball/%s", url.PathEscape(repository.Owner), url.PathEscape(repository.Name), url.PathEscape(commit)))
}

// ArchiveAccessible checks the authenticated commit archive endpoint without
// following its redirect or reading the payload. Anything other than its
// trusted archive redirect leaves the normal download to report the result.
func (client *GitHubClient) ArchiveAccessible(ctx context.Context, repository Repository, commit string) bool {
	request, err := client.archiveRequest(ctx, repository, commit)
	if err != nil {
		return false
	}
	check := client.archiveHTTPClient()
	validateRedirect := check.CheckRedirect
	accessible := false
	check.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		_, trusted := client.trustedArchiveOrigins[urlOrigin(next.URL)]
		accessible = trusted && next.Response.StatusCode == http.StatusFound && validateRedirect(next, via) == nil
		return http.ErrUseLastResponse
	}
	response, err := check.Do(request)
	if err != nil {
		return false
	}
	return response.Body.Close() == nil && accessible
}

func (client *GitHubClient) archiveHTTPClient() *http.Client {
	return client.redirectHTTPClient("archive", client.trustedArchiveOrigins)
}

func (client *GitHubClient) releaseAssetHTTPClient() *http.Client {
	return client.redirectHTTPClient("release asset", client.trustedReleaseAssetOrigins)
}

func (client *GitHubClient) redirectHTTPClient(resource string, trustedOrigins map[string]struct{}) *http.Client {
	downloadClient := *client.httpClient
	configuredRedirect := downloadClient.CheckRedirect
	downloadClient.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if err := checkGitHubRedirect(request, via, resource, trustedOrigins); err != nil {
			return err
		}
		if configuredRedirect != nil {
			if err := configuredRedirect(request, via); err != nil {
				if err == http.ErrUseLastResponse {
					return err
				}
				return diagnostic.OpaqueError(err)
			}
		}
		// GitHub's download URLs carry their own access. A renamed repository
		// redirects within the API first, and that request still needs the token.
		if urlOrigin(request.URL) != urlOrigin(via[0].URL) {
			request.Header.Del("Authorization")
		}
		return nil
	}
	return &downloadClient
}

func checkGitHubRedirect(request *http.Request, via []*http.Request, resource string, trustedOrigins map[string]struct{}) error {
	if len(via) == 0 {
		return fmt.Errorf("refuse GitHub %s redirect without an originating request", resource)
	}
	if len(via) >= 10 {
		return fmt.Errorf("stop after 10 GitHub %s redirects", resource)
	}
	origin := urlOrigin(request.URL)
	previousOrigin := urlOrigin(via[len(via)-1].URL)
	if origin != previousOrigin {
		if _, trusted := trustedOrigins[origin]; !trusted {
			return fmt.Errorf("refuse GitHub %s redirect from %s to untrusted origin %s", resource, previousOrigin, origin)
		}
	}
	return nil
}

func urlOrigin(location *url.URL) string {
	return strings.ToLower(location.Scheme) + "://" + strings.ToLower(location.Host)
}

type releaseResponse struct {
	ID         int64          `json:"id"`
	Tag        string         `json:"tag_name"`
	Draft      bool           `json:"draft"`
	Prerelease bool           `json:"prerelease"`
	Target     string         `json:"target_commitish"`
	HTMLURL    string         `json:"html_url"`
	Assets     []ReleaseAsset `json:"assets"`
}

func (response releaseResponse) release() Release {
	return Release{
		ID: response.ID, Tag: response.Tag, Draft: response.Draft, Prerelease: response.Prerelease,
		Target: response.Target, HTMLURL: response.HTMLURL, Assets: append([]ReleaseAsset(nil), response.Assets...),
	}
}

func (client *GitHubClient) getJSON(ctx context.Context, endpoint string, target any) error {
	request, err := client.request(ctx, endpoint)
	if err != nil {
		return err
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		return &RemoteError{Err: diagnostic.WithAdvice(fmt.Errorf("request GitHub API: %w", diagnostic.OpaqueError(err)), "check network access and retry")}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return client.responseError(response, Repository{})
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 4<<20))
	if err := decoder.Decode(target); err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("decode GitHub response: %w", diagnostic.OpaqueError(err)), "retry or report the malformed response")
	}
	return nil
}

func (client *GitHubClient) request(ctx context.Context, endpoint string) (*http.Request, error) {
	return client.newRequest(ctx, http.MethodGet, client.baseURL+endpoint, nil)
}

func (client *GitHubClient) newRequest(ctx context.Context, method, requestURL string, body io.Reader) (*http.Request, error) {
	request, err := http.NewRequestWithContext(ctx, method, requestURL, body)
	if err != nil {
		return nil, fmt.Errorf("create GitHub request: %w", diagnostic.OpaqueError(err))
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("User-Agent", "acr")
	client.tokenOnce.Do(func() {
		// Credential discovery has its own bounded command timeouts. Detach it
		// from a single request so cancellation cannot permanently cache an
		// unauthenticated client for later requests.
		client.token = client.tokenProvider(context.WithoutCancel(ctx))
	})
	if client.requireToken && client.token == "" {
		return nil, diagnostic.WithAdvice(errors.New("create GitHub request: the explicit token provider supplied no token"), "configure the explicit read-only GitHub token provider and retry")
	}
	if client.token != "" {
		request.Header.Set("Authorization", "Bearer "+client.token)
	}
	return request, nil
}

func (client *GitHubClient) responseError(response *http.Response, repository Repository) error {
	contents, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	var payload struct {
		Message string            `json:"message"`
		Errors  []json.RawMessage `json:"errors"`
	}
	if readErr == nil {
		_ = json.Unmarshal(contents, &payload)
	}
	message := strings.TrimSpace(payload.Message)
	if message == "" && readErr == nil {
		message = strings.TrimSpace(strings.ToValidUTF8(string(contents), "�"))
	}
	if message == "" {
		message = response.Status
	}
	message = cli.DiagnosticToken(message)
	var validation []GitHubFieldError
	if response.StatusCode == http.StatusUnprocessableEntity {
		var details []string
		if payload.Message != "" {
			details = append(details, diagnostic.Escape(payload.Message))
		}
		for _, entry := range payload.Errors {
			var field GitHubFieldError
			if err := json.Unmarshal(entry, &field); err != nil {
				if err := json.Unmarshal(entry, &field.Message); err != nil {
					continue
				}
			}
			if detail := field.Describe(""); detail != "" {
				validation = append(validation, field)
				details = append(details, detail)
			}
		}
		if len(details) > 0 {
			message = diagnostic.BoundedText(strings.Join(details, "; "))
		}
	}
	var advice string
	switch response.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		message = fmt.Sprintf("GitHub access denied: %s", message)
		advice = "replace or unset GH_TOKEN and GITHUB_TOKEN if set, or run 'gh auth login' or configure Git HTTPS credentials, then retry"
	case http.StatusNotFound:
		target := "requested GitHub resource"
		if repository.Owner != "" {
			target = cli.DiagnosticToken(repository.String())
		}
		message = fmt.Sprintf("%s was not found or is inaccessible", target)
		advice = "verify the source or run 'gh auth login' for private repositories"
	default:
		message = fmt.Sprintf("GitHub API returned %s: %s", cli.DiagnosticToken(response.Status), message)
		switch {
		case response.StatusCode == http.StatusUnprocessableEntity && strings.HasPrefix(payload.Message, "No commit found"):
			// The commits endpoint answers 422 for a tag or commit that does not exist.
			advice = "verify the tag or commit exists in the repository"
		case response.StatusCode >= http.StatusInternalServerError:
			advice = "retry the request"
		case response.StatusCode >= http.StatusBadRequest:
			advice = "the request will not succeed unchanged"
		}
	}
	text := ""
	if advice != "" {
		text = diagnostic.Escape(message) + "\n" + advice
		message += "; " + advice
	}
	api := &GitHubAPIError{text: text, StatusCode: response.StatusCode, Message: message, RateLimited: gitHubRateLimited(response, payload.Message)}
	if api.RateLimited {
		delay := response.Header.Get("Retry-After")
		if seconds, err := strconv.ParseUint(delay, 10, 64); err == nil {
			api.ResumeAfter = fmt.Sprintf("%d seconds", seconds)
		} else if at, err := http.ParseTime(delay); err == nil {
			api.ResumeAfter = at.UTC().Format(time.RFC3339)
		} else if reset, err := strconv.ParseInt(response.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && response.Header.Get("X-RateLimit-Remaining") == "0" {
			api.ResumeAfter = time.Unix(reset, 0).UTC().Format(time.RFC3339)
		}
	}
	api.Summary = diagnostic.BoundedText(payload.Message)
	api.Validation = validation
	return &RemoteError{StatusCode: response.StatusCode, Err: api}
}

func gitHubRateLimited(response *http.Response, message string) bool {
	// GitHub documents that a secondary rate limit may answer 403 without
	// rate-limit headers, identifying itself only by its error message.
	return response.StatusCode == http.StatusTooManyRequests ||
		(response.StatusCode == http.StatusForbidden && (response.Header.Get("X-RateLimit-Remaining") == "0" || response.Header.Get("Retry-After") != "" ||
			strings.Contains(strings.ToLower(message), "secondary rate limit")))
}

func discoverGitHubToken(ctx context.Context) string {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if token := strings.TrimSpace(os.Getenv(name)); token != "" {
			return token
		}
	}
	if token := commandToken(ctx, "gh", []string{"auth", "token"}, nil); token != "" {
		return token
	}
	input := []byte("protocol=https\nhost=github.com\n\n")
	return commandToken(ctx, "git", []string{"credential", "fill"}, input)
}

// defaultCredentialProbeTimeout bounds one credential probe in the shipped
// binary, so a helper that hangs cannot stall dependency resolution.
const defaultCredentialProbeTimeout = 5 * time.Second

// credentialProbeTimeout is the bound credentialProbeContext applies. It is a
// variable so a test can decide the probe's deadline instead of racing it:
// zero leaves the probe unbounded, and a negative value expires the deadline
// before the command starts. The shipped binary never assigns it, so the
// production probe is always bounded by defaultCredentialProbeTimeout.
var credentialProbeTimeout = defaultCredentialProbeTimeout

// credentialProbeDeadline lets tests expire a running probe after observing
// subprocess startup. Production uses the standard deadline timer unchanged.
var credentialProbeDeadline = context.WithDeadline

// credentialProbeContext derives the context one credential probe runs under.
// The instant the deadline is measured from is a parameter rather than a read
// of the clock inside, so the bound can be asserted exactly against a fixed
// instant instead of against whatever time.Now() answered during the test.
func credentialProbeContext(ctx context.Context, now time.Time) (context.Context, context.CancelFunc) {
	if credentialProbeTimeout == 0 {
		return context.WithCancel(ctx)
	}
	return credentialProbeDeadline(ctx, now.Add(credentialProbeTimeout))
}

func commandToken(ctx context.Context, name string, args []string, input []byte) string {
	commandContext, cancel := credentialProbeContext(ctx, time.Now())
	defer cancel()
	command := exec.CommandContext(commandContext, name, args...)
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if input != nil {
		command.Stdin = bytes.NewReader(input)
	}
	output, err := command.Output()
	if err != nil {
		return ""
	}
	if name == "git" {
		for _, line := range strings.Split(string(output), "\n") {
			if value, found := strings.CutPrefix(line, "password="); found {
				return strings.TrimSpace(value)
			}
		}
		return ""
	}
	return strings.TrimSpace(string(output))
}

func isCommitRequest(requested string) bool {
	return commitPattern.MatchString(requested)
}

func validateRequested(requested string) error {
	if requested == RequestedLocal {
		return diagnostic.WithAdvice(errors.New("local is reserved for path installs"), "supply the local directory as an install operand, for example ./my-plugin")
	}
	if requested == "latest" || isCommitRequest(requested) {
		return nil
	}
	if requested == "" || strings.TrimSpace(requested) != requested || strings.ContainsAny(requested, "~^:?*@[\\") || strings.Contains(requested, "..") || strings.HasPrefix(requested, ".") || strings.HasSuffix(requested, ".") || strings.HasPrefix(requested, "/") || strings.HasSuffix(requested, "/") {
		return errors.New("requested version must be latest, a stable release tag, or a 7-40 character commit SHA")
	}
	return nil
}
