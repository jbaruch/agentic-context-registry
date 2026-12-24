package catalog

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// api performs the crawler's own GitHub reads: rate limits, search,
// repository identity and default-branch Contents. Errors carry only the
// status, never a response body.
type api struct {
	client *http.Client
	token  string
}

type statusError struct{ status int }

func (err *statusError) Error() string { return fmt.Sprintf("GitHub API returned %d", err.status) }

func status(err error) int {
	var failed *statusError
	if errors.As(err, &failed) {
		return failed.status
	}
	return 0
}

func (a *api) get(ctx context.Context, path string, query url.Values, limit int64, target any) error {
	location := apiOrigin + path
	if len(query) > 0 {
		location += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("User-Agent", "acr-catalog")
	request.Header.Set("Authorization", "Bearer "+a.token)
	response, err := a.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		return &statusError{status: response.StatusCode}
	}
	contents, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(contents)) > limit {
		return errors.New("GitHub response exceeds its size limit")
	}
	return json.Unmarshal(contents, target)
}

func (a *api) rateLimit(ctx context.Context) (core, search quota, err error) {
	var response struct {
		Resources struct {
			Core       *quota `json:"core"`
			CodeSearch *quota `json:"code_search"`
		} `json:"resources"`
	}
	if err := a.get(ctx, "/rate_limit", nil, 1<<20, &response); err != nil {
		return quota{}, quota{}, err
	}
	if response.Resources.Core == nil || response.Resources.CodeSearch == nil {
		return quota{}, quota{}, errors.New("GitHub rate_limit response is incomplete")
	}
	return *response.Resources.Core, *response.Resources.CodeSearch, nil
}

type repositoryInfo struct {
	ID         int64  `json:"id"`
	FullName   string `json:"full_name"`
	Private    *bool  `json:"private"`
	Visibility string `json:"visibility"`
}

func (a *api) repository(ctx context.Context, repository dependency.Repository) (repositoryInfo, error) {
	var info repositoryInfo
	err := a.get(ctx, "/repos/"+url.PathEscape(repository.Owner)+"/"+url.PathEscape(repository.Name), nil, 1<<20, &info)
	return info, err
}

type contentsFile struct {
	Type     string `json:"type"`
	Path     string `json:"path"`
	Size     int    `json:"size"`
	Encoding string `json:"encoding"`
	Content  string `json:"content"`
}

// file reads one regular file on the default branch. A directory, link or
// submodule at the path is not a file.
func (a *api) file(ctx context.Context, repository dependency.Repository, filePath string, maxBytes int) ([]byte, bool, error) {
	segments := strings.Split(filePath, "/")
	for index, segment := range segments {
		segments[index] = url.PathEscape(segment)
	}
	var file contentsFile
	endpoint := "/repos/" + url.PathEscape(repository.Owner) + "/" + url.PathEscape(repository.Name) + "/contents/" + strings.Join(segments, "/")
	if err := a.get(ctx, endpoint, nil, int64(maxBytes)*2+(64<<10), &file); err != nil {
		if status(err) == http.StatusNotFound {
			return nil, false, nil
		}
		return nil, false, err
	}
	if file.Type != "file" || file.Path != filePath {
		return nil, false, nil
	}
	if file.Size > maxBytes || file.Encoding != "base64" {
		return nil, true, errors.New("file is too large or not inline")
	}
	contents, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
	if err != nil || len(contents) != file.Size {
		return nil, true, errors.New("file content is malformed")
	}
	return contents, true, nil
}

type searchHit struct {
	Path       string `json:"path"`
	Repository struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
		Private  *bool  `json:"private"`
	} `json:"repository"`
}

type searchPage struct {
	Total      int         `json:"total_count"`
	Incomplete bool        `json:"incomplete_results"`
	Items      []searchHit `json:"items"`
}

func (a *api) search(ctx context.Context, query string, page int) (searchPage, error) {
	var result searchPage
	values := url.Values{"q": {query}, "per_page": {"100"}, "page": {fmt.Sprint(page)}}
	err := a.get(ctx, "/search/code", values, 16<<20, &result)
	return result, err
}
