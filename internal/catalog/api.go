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
	"path"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// api performs the crawler's own GitHub reads: rate limits, search,
// repository identity, default-branch tree entries and consumer files'
// Contents. Errors carry only the status, never a response body.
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

// rateLimit reads the core and code search quotas once per pass, before any
// other call.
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

type treeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
}

// regularFile reports whether filePath is a regular file on the default
// branch, from its tree entry's mode. The Contents API cannot tell: it serves
// a symlink to a regular file as type "file" with the target's content.
func (a *api) regularFile(ctx context.Context, repository dependency.Repository, filePath string) (bool, error) {
	directory, name := path.Split(filePath)
	treeish := "HEAD"
	if directory != "" {
		treeish += ":" + strings.TrimSuffix(directory, "/")
	}
	segments := strings.Split(treeish, "/")
	for index, segment := range segments {
		segments[index] = url.PathEscape(segment)
	}
	var tree struct {
		Truncated bool        `json:"truncated"`
		Tree      []treeEntry `json:"tree"`
	}
	endpoint := "/repos/" + url.PathEscape(repository.Owner) + "/" + url.PathEscape(repository.Name) + "/git/trees/" + strings.Join(segments, "/")
	if err := a.get(ctx, endpoint, nil, 4<<20, &tree); err != nil {
		if status(err) == http.StatusNotFound {
			return false, nil
		}
		return false, err
	}
	for _, entry := range tree.Tree {
		if entry.Path == name {
			return entry.Type == "blob" && (entry.Mode == "100644" || entry.Mode == "100755"), nil
		}
	}
	if tree.Truncated {
		return false, errors.New("GitHub truncated the tree listing")
	}
	return false, nil
}

type contentsFile struct {
	Type     string `json:"type"`
	Path     string `json:"path"`
	Size     int    `json:"size"`
	Encoding string `json:"encoding"`
	Content  string `json:"content"`
}

// file reads one consumer file's contents on the default branch, at most
// maxBytes. A directory or submodule at the path is absent.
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
