package migrateapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// releaselessGitHub is the production GitHub client's transport for these
// tests: it answers api.github.com by path from a fixed table and records
// every request with its Authorization header, so a test asserts the exact
// probe sequence the shipped client sends and that it stays authenticated.
type releaselessGitHub struct {
	statuses map[string]int
	bodies   map[string]string
	failPath string
	requests []string
	auth     map[string]bool
}

func (transport *releaselessGitHub) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.requests = append(transport.requests, request.Method+" "+request.URL.Scheme+"://"+request.URL.Host+request.URL.Path)
	if transport.auth == nil {
		transport.auth = map[string]bool{}
	}
	transport.auth[request.Header.Get("Authorization")] = true
	if request.URL.Path == transport.failPath {
		return nil, errors.New("dial tcp: connection refused")
	}
	status, ok := transport.statuses[request.URL.Path]
	if !ok {
		status = http.StatusTeapot
	}
	body := transport.bodies[request.URL.Path]
	if body == "" {
		body = `{"message":"fixture"}`
	}
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Request: request,
		Body:   io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}},
	}, nil
}

// productionMigrateApplication wires the shipped GitHub client, with only its
// transport replaced, into the shipped application. Credential discovery
// reads the environment first, so the fixture token keeps the run off the
// gh and git credential helpers.
func productionMigrateApplication(t *testing.T, transport *releaselessGitHub) *Application {
	t.Helper()
	t.Setenv("GH_TOKEN", "fixture-token")
	return NewApplication(dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: transport})), "test")
}

// seedMappedConsumer selects reviewed freshness so the Tessl version decides
// whether a tagless --map takes the pinned or the latest resolution path.
func seedMappedConsumer(t *testing.T, tesslVersion string) string {
	t.Helper()
	root := seedConsumer(t)
	selectReviewedMigrationPolicy(t, root)
	writeJSON(t, root, "tessl.json", map[string]any{
		"name": "consumer", "mode": "vendored",
		"dependencies": map[string]any{"example/alpha": map[string]string{"version": tesslVersion}},
	})
	return root
}

const (
	alphaPlainTag = "/repos/example/alpha/releases/tags/1.0.0"
	alphaVTag     = "/repos/example/alpha/releases/tags/v1.0.0"
	alphaLatest   = "/repos/example/alpha/releases/latest"
	alphaRepo     = "/repos/example/alpha"
	alphaReadable = `{"id":7,"full_name":"example/alpha"}`
	alphaStable   = `{"id":42,"tag_name":"v2.0.0","draft":false,"prerelease":false}`
	notPublished  = "has no published stable release"
	inspectFailed = "release availability could not be inspected"
)

func TestMigrateClassifiesAReleaselessMappedSource(t *testing.T) {
	const retry = "; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists"
	const selection = `select an available release tag, then repeat the original migration with a --map value for this Tessl package using the same original FROM and SOURCE values and that tag`
	const authentication = "verify the repository source; if it is private, authenticate with gh auth login, then repeat the original migration with the same options"
	const publication = "In the producer repository, run 'acr migrate tessl-plugin --project '.'' and publish a stable release with 'acr publish --project '.''. Then repeat the original consumer migration with its project and mapping options."
	const unpublished = "github:example/alpha has no published stable release: the repository is readable with the credentials in use, but GitHub reports no non-draft, non-prerelease release"
	const denied = "GitHub access denied: \"fixture\"; replace or unset GH_TOKEN and GITHUB_TOKEN if set, or run 'gh auth login' or configure Git HTTPS credentials, then retry"
	const prefix = "review\u202e"
	longTag := prefix + strings.Repeat("x", 512)
	longTagPath := "/repos/example/alpha/releases/tags/" + longTag
	longPrefixedPath := "/repos/example/alpha/releases/tags/v" + longTag
	shownTag := `"review\u202e` + strings.Repeat("x", 128-len(prefix)) + `...[truncated]"`
	shownPrefixed := `"vreview\u202e` + strings.Repeat("x", 127-len(prefix)) + `...[truncated]"`
	tests := []struct {
		name, version, mapping            string
		statuses                          map[string]int
		bodies                            map[string]string
		wantCode, wantMessage, wantRemedy string
		wantRequests                      []string
	}{
		{name: "pinned unpublished", version: longTag, mapping: "",
			statuses: map[string]int{longTagPath: 404, longPrefixedPath: 404, alphaLatest: 404, alphaRepo: 200}, bodies: map[string]string{alphaRepo: alphaReadable},
			wantCode: cli.CodeSourceNotPublished, wantMessage: "\"github:example/alpha\" has no published stable release: the repository is readable with the credentials in use, but GitHub reports no non-draft, non-prerelease release, so Tessl version " + shownTag + " (tags " + shownTag + " and " + shownPrefixed + ") cannot resolve; In the producer repository, run 'acr migrate tessl-plugin --project '.'' and publish a stable release with 'acr publish --project '.''. Then repeat the original consumer migration with its project and mapping options.", wantRemedy: publication,
			wantRequests: []string{longTagPath, longPrefixedPath, alphaLatest, alphaRepo}},
		{name: "pinned other stable", version: "1.0.0", mapping: "",
			statuses: map[string]int{alphaPlainTag: 404, alphaVTag: 404, alphaLatest: 200}, bodies: map[string]string{alphaLatest: alphaStable},
			wantCode: cli.CodeTesslVersionUnavailable, wantMessage: "neither \"1.0.0\" nor \"v1.0.0\" is a release tag for \"github:example/alpha\"; select an available release tag, then repeat the original migration with a --map value for this Tessl package using the same original FROM and SOURCE values and that tag", wantRemedy: selection,
			wantRequests: []string{alphaPlainTag, alphaVTag, alphaLatest}},
		{name: "pinned missing or private", version: "1.0.0", mapping: "",
			statuses: map[string]int{alphaPlainTag: 404, alphaVTag: 404, alphaLatest: 404, alphaRepo: 404},
			wantCode: cli.CodeTesslVersionUnavailable, wantMessage: "neither \"1.0.0\" nor \"v1.0.0\" is a release tag for \"github:example/alpha\"; verify the repository source; if it is private, authenticate with gh auth login, then repeat the original migration with the same options", wantRemedy: authentication,
			wantRequests: []string{alphaPlainTag, alphaVTag, alphaLatest, alphaRepo}},
		{name: "latest unpublished", version: "latest", mapping: "",
			statuses: map[string]int{alphaLatest: 404, alphaRepo: 200}, bodies: map[string]string{alphaRepo: alphaReadable},
			wantCode: cli.CodeSourceNotPublished, wantMessage: "\"github:example/alpha\" has no published stable release: the repository is readable with the credentials in use, but GitHub reports no non-draft, non-prerelease release; In the producer repository, run 'acr migrate tessl-plugin --project '.'' and publish a stable release with 'acr publish --project '.''. Then repeat the original consumer migration with its project and mapping options.", wantRemedy: publication,
			wantRequests: []string{alphaLatest, alphaRepo}},
		{name: "latest missing or private", version: "latest", mapping: "",
			statuses: map[string]int{alphaLatest: 404, alphaRepo: 404},
			wantCode: "migrate_failed", wantMessage: "resolve requested \"latest\" for \"github:example/alpha\": resolve latest release for \"github:example/alpha\": requested GitHub resource was not found or is inaccessible; verify the source or run 'gh auth login' for private repositories; verify the repository source; if it is private, authenticate with gh auth login, then repeat the original migration with the same options", wantRemedy: authentication,
			wantRequests: []string{alphaLatest, alphaRepo}},
		{name: "explicit unpublished", version: "1.0.0", mapping: "example/alpha=github:example/alpha@" + longTag,
			statuses: map[string]int{longTagPath: 404, alphaLatest: 404, alphaRepo: 200}, bodies: map[string]string{alphaRepo: alphaReadable},
			wantCode: cli.CodeSourceNotPublished, wantMessage: "\"github:example/alpha\" has no published stable release: the repository is readable with the credentials in use, but GitHub reports no non-draft, non-prerelease release, so requested tag " + shownTag + " cannot resolve; In the producer repository, run 'acr migrate tessl-plugin --project '.'' and publish a stable release with 'acr publish --project '.''. Then repeat the original consumer migration with its project and mapping options.", wantRemedy: publication,
			wantRequests: []string{longTagPath, alphaLatest, alphaRepo}},
		{name: "pinned inspection 403", version: "1.0.0", mapping: "",
			statuses: map[string]int{alphaPlainTag: 404, alphaVTag: 404, alphaLatest: 403},
			wantCode: cli.CodeTesslVersionUnavailable, wantMessage: "neither \"1.0.0\" nor \"v1.0.0\" is a release tag for \"github:example/alpha\"; release availability could not be inspected for \"github:example/alpha\": inspect releases for \"github:example/alpha\": GitHub access denied: \"fixture\"; replace or unset GH_TOKEN and GITHUB_TOKEN if set, or run 'gh auth login' or configure Git HTTPS credentials, then retry; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists", wantRemedy: "",
			wantRequests: []string{alphaPlainTag, alphaVTag, alphaLatest}},
		{name: "latest repository inspection 500", version: "latest", mapping: "",
			statuses: map[string]int{alphaLatest: 404, alphaRepo: 500},
			wantCode: "migrate_failed", wantMessage: "resolve requested \"latest\" for \"github:example/alpha\": resolve latest release for \"github:example/alpha\": requested GitHub resource was not found or is inaccessible; verify the source or run 'gh auth login' for private repositories; release availability could not be inspected for \"github:example/alpha\": inspect repository \"github:example/alpha\": GitHub API returned \"Internal Server Error\": \"fixture\"; retry the request; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists", wantRemedy: "",
			wantRequests: []string{alphaLatest, alphaRepo}},
		{name: "latest lookup 401", version: "latest", mapping: "",
			statuses: map[string]int{alphaLatest: 401},
			wantCode: "migrate_failed", wantMessage: "resolve requested \"latest\" for \"github:example/alpha\": resolve latest release for \"github:example/alpha\": GitHub access denied: \"fixture\"; replace or unset GH_TOKEN and GITHUB_TOKEN if set, or run 'gh auth login' or configure Git HTTPS credentials, then retry; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists", wantRemedy: "",
			wantRequests: []string{alphaLatest}},
		{name: "explicit mapped upstream stable", version: "1.0.0", mapping: "example/alpha=github:upstream/orbit@v1.0.0",
			statuses: map[string]int{"/repos/upstream/orbit/releases/tags/v1.0.0": 404, "/repos/upstream/orbit/releases/latest": 200}, bodies: map[string]string{"/repos/upstream/orbit/releases/latest": alphaStable},
			wantCode: "migrate_failed", wantMessage: "resolve requested \"v1.0.0\" for \"github:upstream/orbit\": resolve release tag \"v1.0.0\" for \"github:upstream/orbit\": requested GitHub resource was not found or is inaccessible; verify the source or run 'gh auth login' for private repositories; select an available release tag, then repeat the original migration with a --map value for this Tessl package using the same original FROM and SOURCE values and that tag",
			wantRemedy: "select an available release tag, then repeat the original migration with a --map value for this Tessl package using the same original FROM and SOURCE values and that tag", wantRequests: []string{"/repos/upstream/orbit/releases/tags/v1.0.0", "/repos/upstream/orbit/releases/latest"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mapping := test.mapping
			if mapping == "" {
				mapping = "example/alpha=github:example/alpha"
			}
			transport := &releaselessGitHub{statuses: test.statuses, bodies: test.bodies}
			application := productionMigrateApplication(t, transport)
			root := seedMappedConsumer(t, test.version)
			before := hashTreeWithModes(t, root)
			stdout, stderr, exit := runCLI(t, application, "migrate", "tessl", "--project", root, "--map", mapping, "--json")
			var envelope struct {
				OK    bool                                   `json:"ok"`
				Error struct{ Code, Message, Remedy string } `json:"error"`
			}
			if err := json.Unmarshal([]byte(stderr), &envelope); exit != cli.ExitOperational || stdout != "" || err != nil {
				t.Fatalf("exit=%d stdout=%q stderr=%q decode=%v", exit, stdout, stderr, err)
			}
			if envelope.OK || envelope.Error.Code != test.wantCode || envelope.Error.Message != test.wantMessage || envelope.Error.Remedy != test.wantRemedy {
				t.Fatalf("refusal=%+v, want %s with message %q and remedy %q", envelope, test.wantCode, test.wantMessage, test.wantRemedy)
			}
			wantRequests := make([]string, 0, len(test.wantRequests))
			for _, path := range test.wantRequests {
				wantRequests = append(wantRequests, "GET https://api.github.com"+path)
			}
			if !slices.Equal(transport.requests, wantRequests) {
				t.Errorf("requests=%v want=%v", transport.requests, wantRequests)
			}
			if len(transport.auth) != 1 || !transport.auth["Bearer fixture-token"] {
				t.Error("release probes did not use the fixture Authorization header")
			}
			if !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatal("refusal changed project paths, bytes or modes")
			}
		})
	}
}

// Clients without inspection capability must not invent availability evidence.
func TestReleaseFailureWithoutProber(t *testing.T) {
	for _, test := range []struct {
		name, version, mapping, code, diagnostic string
		requests                                 []string
	}{
		{name: "pinned", version: "1.0.0", mapping: "example/alpha=github:example/alpha", code: "tessl_version_unavailable", diagnostic: "neither \"1.0.0\" nor \"v1.0.0\" is a release tag for \"github:example/alpha\"", requests: []string{alphaPlainTag, alphaVTag}},
		{name: "explicit", version: "1.0.0", mapping: "example/alpha=github:example/alpha@v1.0.0", code: "migrate_failed", diagnostic: "resolve requested \"v1.0.0\" for \"github:example/alpha\": resolve release tag \"v1.0.0\" for \"github:example/alpha\": requested GitHub resource was not found or is inaccessible; verify the source or run 'gh auth login' for private repositories", requests: []string{alphaVTag}},
		{name: "latest", version: "latest", mapping: "example/alpha=github:example/alpha", code: "migrate_failed", diagnostic: "resolve requested \"latest\" for \"github:example/alpha\": resolve latest release for \"github:example/alpha\": requested GitHub resource was not found or is inaccessible; verify the source or run 'gh auth login' for private repositories", requests: []string{alphaLatest}},
	} {
		for _, dryRun := range []bool{false, true} {
			for _, jsonOutput := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s dry=%t json=%t", test.name, dryRun, jsonOutput), func(t *testing.T) {
					root := seedMappedConsumer(t, test.version)
					before := hashTreeWithModes(t, root)
					message := test.diagnostic + "; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists"
					args := []string{"migrate", "tessl", "--project", root, "--map", test.mapping}
					if dryRun {
						args = append(args, "--dry-run")
					}
					want := opaqueDiagnostic(strings.Replace(message, "; verify the source", "\nverify the source", 1), "")
					if jsonOutput {
						args = append(args, "--json")
						want = fmt.Sprintf("{\"ok\":false,\"command\":\"migrate\",\"error\":{\"code\":%q,\"message\":%q}}\n", test.code, message)
					}
					transport := &releaselessGitHub{statuses: map[string]int{alphaPlainTag: 404, alphaVTag: 404, alphaLatest: 404}}
					app := productionMigrateApplication(t, transport)
					// Keep the real client's lookups, exposing only the required API.
					app.service = newService(struct{ dependency.GitHub }{app.service.github})
					stdout, stderr, exit := runCLI(t, app, args...)
					if exit != cli.ExitOperational || stdout != "" || stderr != want {
						t.Fatalf("exit=%d stdout=%q stderr=%q want=%q", exit, stdout, stderr, want)
					}
					var wantRequests []string
					for _, path := range test.requests {
						wantRequests = append(wantRequests, "GET https://api.github.com"+path)
					}
					if strings.Join(transport.requests, "\n") != strings.Join(wantRequests, "\n") {
						t.Fatalf("requests=%v want=%v", transport.requests, wantRequests)
					}
					if !mapsEqual(before, hashTreeWithModes(t, root)) {
						t.Fatal("refusal changed project")
					}
				})
			}
		}
	}
}
