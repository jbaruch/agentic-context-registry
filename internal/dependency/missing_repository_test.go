package dependency

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// notFoundGitHub answers every release lookup 404 and the repository read
// with readable and probe.
type notFoundGitHub struct {
	GitHub
	readable bool
	probe    error
}

func (notFoundGitHub) LatestRelease(context.Context, Repository) (Release, error) {
	return Release{}, &RemoteError{StatusCode: http.StatusNotFound, Err: &GitHubAPIError{StatusCode: http.StatusNotFound, Message: "release not found"}}
}

func (github notFoundGitHub) RepositoryReadable(context.Context, Repository) (bool, error) {
	return github.readable, github.probe
}

// Only a repository GitHub does not show is named missing. A repository
// without a release, or a repository read that fails for another reason such
// as a rate limit, keeps the release lookup's error.
func TestCandidateNamesOnlyAMissingRepository(t *testing.T) {
	limited := &RemoteError{StatusCode: http.StatusForbidden, Err: &GitHubAPIError{StatusCode: http.StatusForbidden, RateLimited: true, Message: "rate limited"}}
	for _, test := range []struct {
		name    string
		github  notFoundGitHub
		missing bool
	}{
		{"missing", notFoundGitHub{}, true},
		{"no release", notFoundGitHub{readable: true}, false},
		{"rate limited", notFoundGitHub{probe: limited}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewResolver(test.github).Candidate(t.Context(), Declaration{Source: "github:example/alhpa", Requested: "latest"})
			var missing *RepositoryNotFoundError
			if errors.As(err, &missing) != test.missing || !IsGitHubStatus(err, http.StatusNotFound) {
				t.Fatalf("error %v, want missing repository %t with the release lookup kept", err, test.missing)
			}
			if test.missing && missing.Error() != "github:example/alhpa not found. Check the name, or run 'gh auth login' if it is private." {
				t.Fatalf("message %q", missing.Error())
			}
		})
	}
}
