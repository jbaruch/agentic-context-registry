package catalog

import (
	"context"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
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

func (a *api) get(ctx context.Context, path string, query url.Values, limit int64, target any) (http.Header, error) {
	location := apiOrigin + path
	if len(query) > 0 {
		location += "?" + query.Encode()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	request.Header.Set("User-Agent", "acr-catalog")
	request.Header.Set("Authorization", "Bearer "+a.token)
	response, err := a.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, &statusError{status: response.StatusCode}
	}
	contents, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(contents)) > limit {
		return nil, errors.New("GitHub response exceeds its size limit")
	}
	return response.Header, json.Unmarshal(contents, target)
}

// rateLimit reads the core and code search quotas for planning and, if the search window expires, reporting.
func (a *api) rateLimit(ctx context.Context) (core, search quota, err error) {
	var response struct {
		Resources struct {
			Core       *quota `json:"core"`
			CodeSearch *quota `json:"code_search"`
		} `json:"resources"`
	}
	header, err := a.get(ctx, "/rate_limit", nil, 1<<20, &response)
	if err != nil {
		return quota{}, quota{}, err
	}
	if response.Resources.Core == nil || response.Resources.CodeSearch == nil {
		return quota{}, quota{}, errors.New("GitHub rate_limit response is incomplete")
	}
	core, ok := readQuota(header, "core")
	if !ok {
		return quota{}, quota{}, errors.New("GitHub omitted valid core quota headers")
	}
	return core, *response.Resources.CodeSearch, nil
}

type repositoryInfo struct {
	ID         int64  `json:"id"`
	FullName   string `json:"full_name"`
	Private    *bool  `json:"private"`
	Visibility string `json:"visibility"`
	Stars      *int64 `json:"stargazers_count"`
}

func (a *api) repository(ctx context.Context, repository dependency.Repository) (repositoryInfo, error) {
	var info repositoryInfo
	_, err := a.get(ctx, "/repos/"+url.PathEscape(repository.Owner)+"/"+url.PathEscape(repository.Name), nil, 1<<20, &info)
	return info, err
}

type treeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
}

type repositoryTree struct {
	Truncated bool        `json:"truncated"`
	Tree      []treeEntry `json:"tree"`
}

func (a *api) repositoryTree(ctx context.Context, repository dependency.Repository, recursive bool) (repositoryTree, error) {
	endpoint := "/repos/" + url.PathEscape(repository.Owner) + "/" + url.PathEscape(repository.Name) + "/git/trees/HEAD"
	var query url.Values
	if recursive {
		query = url.Values{"recursive": {"1"}}
	}
	var tree repositoryTree
	_, err := a.get(ctx, endpoint, query, 4<<20, &tree)
	if status(err) == http.StatusNotFound {
		return repositoryTree{}, nil
	}
	if err == nil && tree.Tree == nil {
		err = errors.New("GitHub omitted the tree listing")
	}
	return tree, err
}

// regularFile checks the blob and its ancestors so a selector cannot traverse a gitlink.
func (tree repositoryTree) regularFile(filePath string) (bool, error) {
	prefix := ""
	for component := range strings.SplitSeq(filePath, "/") {
		prefix += component
		index := slices.IndexFunc(tree.Tree, func(entry treeEntry) bool { return entry.Path == prefix })
		if index < 0 {
			if slices.ContainsFunc(tree.Tree, func(entry treeEntry) bool { return entry.Path == "" }) {
				return false, errors.New("GitHub omitted a tree entry path")
			}
			if tree.Truncated {
				return false, errors.New("GitHub truncated the tree listing")
			}
			return false, nil
		}
		entry := tree.Tree[index]
		if entry.Mode == "" || entry.Type == "" {
			return false, errors.New("GitHub omitted tree entry metadata")
		}
		if prefix == filePath {
			return entry.Type == "blob" && (entry.Mode == "100644" || entry.Mode == "100755"), nil
		}
		if entry.Type != "tree" || entry.Mode != "040000" {
			return false, nil
		}
		prefix += "/"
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
	if _, err := a.get(ctx, endpoint, nil, int64(maxBytes)*2+(64<<10), &file); err != nil {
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
	Incomplete *bool       `json:"incomplete_results"`
	Items      []searchHit `json:"items"`
}

func (a *api) search(ctx context.Context, query string, page int) (searchPage, error) {
	const pageSize = 100
	values := url.Values{"q": {query}, "per_page": {fmt.Sprint(pageSize)}, "page": {fmt.Sprint(page)}}
	var fields map[string]json.RawMessage
	if _, err := a.get(ctx, "/search/code", values, 16<<20, &fields); err != nil {
		return searchPage{}, err
	}

	var result searchPage
	var total *int
	var items []json.RawMessage
	var pageErr error
	if err := json.Unmarshal(fields["total_count"], &total); err != nil || total == nil || *total < 0 {
		pageErr = errors.New("GitHub omitted a valid search count")
	} else {
		result.Total = *total
	}
	if err := json.Unmarshal(fields["incomplete_results"], &result.Incomplete); err != nil || result.Incomplete == nil {
		pageErr = errors.New("GitHub omitted a valid search completion status")
	}
	if err := json.Unmarshal(fields["items"], &items); err != nil || items == nil {
		return result, errors.New("GitHub omitted a valid search items array")
	}
	remaining := result.Total - (page-1)*pageSize
	if len(items) != min(pageSize, remaining) || (page > 1 && remaining == 0) {
		pageErr = errors.New("GitHub search count and page length disagree")
	}
	for _, raw := range items {
		var hit searchHit
		if err := jsonv2.Unmarshal(raw, &hit); err != nil || strings.TrimSpace(hit.Path) == "" ||
			strings.TrimSpace(hit.Repository.FullName) == "" || hit.Repository.ID <= 0 || hit.Repository.Private == nil {
			pageErr = errors.New("GitHub returned an invalid search hit")
			continue
		}
		result.Items = append(result.Items, hit)
	}
	return result, pageErr
}
