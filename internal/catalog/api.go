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

// api performs the crawler's own GitHub reads: rate limits, repository
// identity and default-branch Contents. Errors carry only the status, never a response
// body.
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
	if err := a.get(ctx, endpoint, int64(maxBytes)*2+(64<<10), &file); err != nil {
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
