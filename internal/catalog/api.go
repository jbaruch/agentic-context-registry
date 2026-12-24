package catalog

import (
	"context"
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

func (a *api) get(ctx context.Context, path string, limit int64, target any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, apiOrigin+path, nil)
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

// rateLimit reads the core quota once per pass, before any core call.
func (a *api) rateLimit(ctx context.Context) (quota, error) {
	var response struct {
		Resources struct {
			Core *quota `json:"core"`
		} `json:"resources"`
	}
	if err := a.get(ctx, "/rate_limit", 1<<20, &response); err != nil {
		return quota{}, err
	}
	if response.Resources.Core == nil {
		return quota{}, errors.New("GitHub rate_limit response has no core quota")
	}
	return *response.Resources.Core, nil
}

type repositoryInfo struct {
	ID         int64  `json:"id"`
	FullName   string `json:"full_name"`
	Private    *bool  `json:"private"`
	Visibility string `json:"visibility"`
}

func (a *api) repository(ctx context.Context, repository dependency.Repository) (repositoryInfo, error) {
	var info repositoryInfo
	err := a.get(ctx, "/repos/"+url.PathEscape(repository.Owner)+"/"+url.PathEscape(repository.Name), 1<<20, &info)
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
	if err := a.get(ctx, endpoint, 4<<20, &tree); err != nil {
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
