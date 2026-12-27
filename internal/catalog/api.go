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

// api performs the crawler's own GitHub reads: repository identity and
// default-branch tree entries. Errors carry only the status, never a
// response body.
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
	entry, err := a.entry(ctx, repository, filePath)
	if status(err) == http.StatusUnprocessableEntity && path.Dir(filePath) != "." {
		parent, parentErr := a.entry(ctx, repository, path.Dir(filePath))
		if parentErr != nil {
			return false, parentErr
		}
		if parent.Mode == "100644" || parent.Mode == "100755" || parent.Mode == "120000" || parent.Mode == "160000" {
			return false, nil
		}
	}
	return entry.Type == "blob" && (entry.Mode == "100644" || entry.Mode == "100755"), err
}

func (a *api) entry(ctx context.Context, repository dependency.Repository, filePath string) (treeEntry, error) {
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
			return treeEntry{}, nil
		}
		return treeEntry{}, err
	}
	if tree.Tree == nil {
		return treeEntry{}, errors.New("GitHub omitted the tree listing")
	}
	for _, entry := range tree.Tree {
		if entry.Path == name {
			if entry.Mode == "" || entry.Type == "" {
				return treeEntry{}, errors.New("GitHub omitted tree entry metadata")
			}
			return entry, nil
		}
	}
	if tree.Truncated {
		return treeEntry{}, errors.New("GitHub truncated the tree listing")
	}
	return treeEntry{}, nil
}
