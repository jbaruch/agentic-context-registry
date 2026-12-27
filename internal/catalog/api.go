package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// api performs the crawler's own GitHub reads: rate limits, repository
// identity and default-branch tree entries. Errors carry only the status,
// never a response body.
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

func (a *api) get(ctx context.Context, path string, limit int64, target any) (http.Header, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, apiOrigin+path, nil)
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

// rateLimit reads the core quota once per pass, before any core call.
func (a *api) rateLimit(ctx context.Context) (quota, error) {
	var response struct {
		Resources struct {
			Core *quota `json:"core"`
		} `json:"resources"`
	}
	header, err := a.get(ctx, "/rate_limit", 1<<20, &response)
	if err != nil {
		return quota{}, err
	}
	if response.Resources.Core == nil {
		return quota{}, errors.New("GitHub rate_limit response has no core quota")
	}
	core, ok := readQuota(header, "core")
	if !ok {
		return quota{}, errors.New("GitHub omitted valid core quota headers")
	}
	return core, nil
}

type repositoryInfo struct {
	ID         int64  `json:"id"`
	FullName   string `json:"full_name"`
	Private    *bool  `json:"private"`
	Visibility string `json:"visibility"`
}

func (a *api) repository(ctx context.Context, repository dependency.Repository) (repositoryInfo, error) {
	var info repositoryInfo
	_, err := a.get(ctx, "/repos/"+url.PathEscape(repository.Owner)+"/"+url.PathEscape(repository.Name), 1<<20, &info)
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
	if recursive {
		endpoint += "?recursive=1"
	}
	var tree repositoryTree
	_, err := a.get(ctx, endpoint, 4<<20, &tree)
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
