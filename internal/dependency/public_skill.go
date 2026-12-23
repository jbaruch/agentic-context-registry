package dependency

import (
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
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

func parsePublicSkill(source string) (Repository, string, error) {
	parts := packageref.SkillsSHSource.FindStringSubmatch(source)
	if parts == nil {
		return Repository{}, "", &SourceSchemeError{Source: source}
	}
	return Repository{Owner: parts[1], Name: parts[2]}, parts[3], nil
}

// PublicDefaultCommit captures the exact head once, including for branches
// containing slashes or sharing a name with a tag.
func (client *GitHubClient) PublicDefaultCommit(ctx context.Context, repository Repository) (string, error) {
	body, err := client.publicGet(ctx, repository, "", false)
	if err != nil {
		return "", err
	}
	var metadata struct {
		Private    *bool  `json:"private"`
		Visibility string `json:"visibility"`
		Branch     string `json:"default_branch"`
	}
	if json.Unmarshal(body, &metadata) != nil || metadata.Private == nil || *metadata.Private ||
		(metadata.Visibility != "" && metadata.Visibility != "public") || strings.TrimSpace(metadata.Branch) == "" {
		return "", diagnostic.WithAdvice(fmt.Errorf("cannot identify a public default branch for %s", repository.String()), "check the repository visibility and default branch")
	}
	for component := range strings.SplitSeq(metadata.Branch, "/") {
		if component == "" || component == "." || component == ".." {
			return "", diagnostic.WithAdvice(fmt.Errorf("invalid default branch for %s", repository.String()), "check the public repository metadata")
		}
	}
	body, err = client.publicGet(ctx, repository, "/git/ref/heads/"+url.PathEscape(metadata.Branch), false)
	if err != nil {
		return "", err
	}
	var ref struct {
		Ref    string `json:"ref"`
		Object struct {
			Type string
			SHA  string
		} `json:"object"`
	}
	if json.Unmarshal(body, &ref) != nil || ref.Ref != "refs/heads/"+metadata.Branch ||
		ref.Object.Type != "commit" || !fullCommitPattern.MatchString(ref.Object.SHA) {
		return "", diagnostic.WithAdvice(fmt.Errorf("public GitHub ref for %s did not identify the exact default-branch commit", repository.String()), "verify the branch and retry")
	}
	return ref.Object.SHA, nil
}

func (client *GitHubClient) publicGet(ctx context.Context, repository Repository, suffix string, archive bool) ([]byte, error) {
	if _, err := ParseSource(repository.String()); err != nil {
		return nil, err
	}
	resource := "/repos/" + url.PathEscape(repository.Owner) + "/" + url.PathEscape(repository.Name) + suffix
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com"+resource, nil)
	if err != nil {
		return nil, fmt.Errorf("build anonymous GitHub request: %w", diagnostic.OpaqueError(err))
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("User-Agent", "acr")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	limit := int64(4 << 20)
	var redirects map[string]struct{}
	if archive {
		limit = maxArchiveBytes
		redirects = client.trustedArchiveOrigins
	}
	// Reuse the transport and timeout. No cookie jar, credential discovery,
	// or caller redirect hook participates in these anonymous requests.
	anonymous := http.Client{
		Transport: client.httpClient.Transport,
		Timeout:   client.httpClient.Timeout,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if next.URL.User != nil {
				return errors.New("refuse anonymous GitHub redirect with URL credentials")
			}
			return checkGitHubRedirect(next, via, "public skill", redirects)
		},
	}
	response, err := anonymous.Do(request)
	if err != nil {
		return nil, &RemoteError{Err: fmt.Errorf("request public GitHub resource %s: %w", cli.DiagnosticToken(resource), diagnostic.OpaqueError(err))}
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		failure := diagnostic.WithAdvice(fmt.Errorf("public GitHub resource %s unavailable (HTTP %d)", cli.DiagnosticToken(resource), response.StatusCode), "check public access and retry")
		api := &GitHubAPIError{StatusCode: response.StatusCode, Message: failure.Error(), text: diagnostic.AdviceText(failure), RateLimited: gitHubRateLimited(response, "")}
		return nil, &RemoteError{StatusCode: response.StatusCode, Err: api}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read public GitHub resource %s: %w", cli.DiagnosticToken(resource), diagnostic.OpaqueError(err))
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("public GitHub resource %s exceeds %d MiB", cli.DiagnosticToken(resource), limit>>20)
	}
	return body, nil
}

// MaterializePublicSkill verifies the selected tree from an anonymous, commit-pinned archive.
func (client *GitHubClient) MaterializePublicSkill(ctx context.Context, locked LockedDependency) (MaterializedPackage, string, func() error, error) {
	repository, slug, err := parsePublicSkill(locked.Source)
	if err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	if locked.Kind != ResolutionCommit || !fullCommitPattern.MatchString(locked.Commit) ||
		(locked.Requested != "latest" && locked.Requested != locked.Commit) ||
		locked.ReleaseID != 0 || locked.Tag != "" || locked.PackageVersion != "" || locked.Path != "" || locked.Hold != nil {
		return MaterializedPackage{}, "", nil, diagnostic.WithAdvice(fmt.Errorf("invalid public skill commit for %s", locked.Source), "verify its requested policy and commit")
	}
	archive, err := client.publicGet(ctx, repository, "/tarball/"+locked.Commit, true)
	if err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	pkg, hash, cleanup, err := materializeSkillArchive(archive, locked.Source, slug)
	if err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("verify %s at %s: %w", cli.DiagnosticToken(locked.Source), locked.Commit, err)
	}
	return pkg, hash, cleanup, nil
}
