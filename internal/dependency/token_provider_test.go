package dependency

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestExplicitTokenProviderFailsClosed(t *testing.T) {
	// Failing gh and git stubs lead PATH: a provider that fell back to
	// discovery would run one and leave a trace entry.
	trace := credentialFixture(t, fakeCommandShell(t), "printf 'ambient-gh\\n'\nexit 1\n", "printf 'ambient-git\\n'\nexit 1\n")
	t.Setenv("GH_TOKEN", "ambient-gh")
	t.Setenv("GITHUB_TOKEN", "ambient-github")
	defer assertProbeTrace(t, trace, "")
	for name, provider := range map[string]func(context.Context) string{
		"nil":   nil,
		"empty": func(context.Context) string { return "  " },
	} {
		t.Run(name, func(t *testing.T) {
			transport := &recordingTransport{respond: func(*http.Request) *http.Response {
				t.Error("request reached the network")
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}
			}}
			client := NewGitHubClient(WithHTTPClient(&http.Client{Transport: transport}), WithTokenProvider(provider))
			_, err := client.LatestRelease(context.Background(), Repository{Owner: "owner", Name: "plugin"})
			if err == nil || !strings.Contains(err.Error(), "configure the explicit read-only GitHub token provider") {
				t.Fatalf("LatestRelease() error = %v, want fail-closed advice", err)
			}
			if len(transport.requests) != 0 {
				t.Fatalf("requests = %v", transport.requests)
			}
		})
	}
	var authorization string
	transport := &recordingTransport{respond: func(request *http.Request) *http.Response {
		authorization = request.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":1,"tag_name":"v1.0.0"}`))}
	}}
	client := NewGitHubClient(WithHTTPClient(&http.Client{Transport: transport}), WithTokenProvider(func(context.Context) string { return "explicit" }))
	if _, err := client.LatestRelease(context.Background(), Repository{Owner: "owner", Name: "plugin"}); err != nil || authorization != "Bearer explicit" {
		t.Fatalf("LatestRelease() error = %v, Authorization = %q", err, authorization)
	}
}
