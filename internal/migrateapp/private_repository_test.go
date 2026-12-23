package migrateapp

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/dependencytest"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// visibilityTransport answers the production GitHub client's repository GET
// from one fixed body and records the request. It refuses the call if a
// migration has already written its output.
type visibilityTransport struct {
	t         *testing.T
	root      string
	status    int
	body      string
	header    http.Header
	fail      bool
	noToken   bool
	requests  []string
	authed    bool
	untrusted bool
}

func (transport *visibilityTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.requests = append(transport.requests, request.Method+" "+request.URL.Scheme+"://"+request.URL.Host+request.URL.Path)
	switch request.Header.Get("Authorization") {
	case "Bearer fixture-token":
		transport.authed = true
	case "":
		if !transport.noToken {
			transport.untrusted = true
		}
	default:
		transport.untrusted = true
	}
	for _, name := range []string{manifest.Filename, ".acr-producer-transaction", ".acr-producer-migration.json"} {
		if _, err := os.Lstat(filepath.Join(transport.root, name)); !errors.Is(err, os.ErrNotExist) {
			transport.t.Errorf("provider called after %s existed", name)
		}
	}
	if transport.fail {
		return nil, errors.New("dial tcp: connection refused")
	}
	body := transport.body
	if body == "" {
		body = `{"message":"Not Found"}`
	}
	status := transport.status
	if status == 0 {
		status = http.StatusOK
	}
	header := http.Header{"Content-Type": []string{"application/json"}}
	for name, values := range transport.header {
		header[name] = values
	}
	return &http.Response{
		StatusCode: status, Status: http.StatusText(status), Request: request,
		Body:   io.NopCloser(strings.NewReader(body)),
		Header: header,
	}, nil
}

func writePrivatePackage(t *testing.T, private any, repository, name string) string {
	t.Helper()
	root := t.TempDir()
	plugin := map[string]any{
		"name":        name,
		"version":     "1.0.0",
		"description": "alpha plugin",
		"rules":       []string{"rules/always.md"},
	}
	if repository != "" {
		plugin["repository"] = repository
	}
	if private != nil {
		plugin["private"] = private
	}
	writeJSON(t, root, ".tessl-plugin/plugin.json", plugin)
	writeFile(t, root, "rules/always.md", []byte("---\nalwaysApply: true\n---\n# Always\n"), 0o644)
	return root
}

func TestPrivateMigrationUsesVerifiedDestinationVisibility(t *testing.T) {
	const (
		alpha       = "https://github.com/example/alpha"
		upstream    = "https://github.com/upstream/orbit"
		publicBody  = `{"id":7,"private":false,"visibility":"public"}`
		privateBody = `{"id":7,"private":true,"visibility":"private"}`
		internal    = `{"id":7,"private":true,"visibility":"internal"}`
		publicText  = "cannot be honored for public repository"
	)
	// The JSON message joins each guidance line with "; ".
	const (
		missing      = "no GitHub credential was found; set GH_TOKEN or GITHUB_TOKEN, run 'gh auth login', or configure Git HTTPS credentials for github.com, then retry"
		rejected     = "GitHub rejected the discovered credential; replace the expired or revoked token (GH_TOKEN and GITHUB_TOKEN take precedence over gh and Git credentials), then retry"
		rateLimited  = "GitHub rate-limited the request; wait for the limit to reset, then retry"
		inaccessible = "GitHub did not show the repository to the discovered credential; confirm the repository exists and the credential has read access to it, then retry"
		malformed    = "GitHub returned incomplete or contradictory repository metadata; retry, and report the response if it persists"
		unreachable  = "GitHub could not be reached or failed to answer; check network access and retry"
		unchecked    = "confirm the repository is private or internal on GitHub, then retry"
	)
	tests := []struct {
		name, repository, flag, target, nameField string
		private                                   any
		clean, dry                                bool
		status                                    int
		body                                      string
		header                                    http.Header
		fail, noToken                             bool
		noReader                                  bool
		wantRequest                               string
		wantOK                                    bool
		wantText                                  string
	}{
		{name: "default private", repository: alpha, nameField: "example/alpha", private: true, body: privateBody, wantRequest: "/repos/example/alpha", wantOK: true},
		{name: "default internal", repository: alpha, nameField: "example/alpha", private: true, body: internal, wantRequest: "/repos/example/alpha", wantOK: true},
		{name: "default dry-run private", repository: alpha, nameField: "example/alpha", private: true, dry: true, body: privateBody, wantRequest: "/repos/example/alpha", wantOK: true},
		{name: "default public", repository: alpha, nameField: "example/alpha", private: true, body: publicBody, wantRequest: "/repos/example/alpha", wantText: publicText},
		{name: "default inaccessible", repository: alpha, nameField: "example/alpha", private: true, status: http.StatusNotFound, wantRequest: "/repos/example/alpha", wantText: inaccessible},
		{name: "default forbidden", repository: alpha, nameField: "example/alpha", private: true, status: http.StatusForbidden, body: `{"message":"Resource not accessible"}`, wantRequest: "/repos/example/alpha", wantText: inaccessible},
		{name: "default no credential", repository: alpha, nameField: "example/alpha", private: true, status: http.StatusNotFound, noToken: true, wantRequest: "/repos/example/alpha", wantText: missing},
		{name: "default rejected credential", repository: alpha, nameField: "example/alpha", private: true, status: http.StatusUnauthorized, body: `{"message":"Bad credentials"}`, wantRequest: "/repos/example/alpha", wantText: rejected},
		{name: "default rate limited", repository: alpha, nameField: "example/alpha", private: true, status: http.StatusForbidden, header: http.Header{"X-Ratelimit-Remaining": {"0"}}, body: `{"message":"API rate limit exceeded"}`, wantRequest: "/repos/example/alpha", wantText: rateLimited},
		{name: "default secondary rate limited without headers", repository: alpha, nameField: "example/alpha", private: true, status: http.StatusForbidden, body: `{"message":"You have exceeded a secondary rate limit. Please wait a few minutes before you try again."}`, wantRequest: "/repos/example/alpha", wantText: rateLimited},
		{name: "default too many requests", repository: alpha, nameField: "example/alpha", private: true, status: http.StatusTooManyRequests, wantRequest: "/repos/example/alpha", wantText: rateLimited},
		{name: "default network", repository: alpha, nameField: "example/alpha", private: true, fail: true, wantRequest: "/repos/example/alpha", wantText: unreachable},
		{name: "default server error", repository: alpha, nameField: "example/alpha", private: true, status: http.StatusBadGateway, wantRequest: "/repos/example/alpha", wantText: unreachable},
		{name: "default incomplete", repository: alpha, nameField: "example/alpha", private: true, body: `{"id":7}`, wantRequest: "/repos/example/alpha", wantText: malformed},
		{name: "default undecodable", repository: alpha, nameField: "example/alpha", private: true, body: `<html>`, wantRequest: "/repos/example/alpha", wantText: malformed},
		{name: "default contradictory", repository: alpha, nameField: "example/alpha", private: true, body: `{"id":7,"private":true,"visibility":"public"}`, wantRequest: "/repos/example/alpha", wantText: malformed},
		{name: "default not private", repository: alpha, nameField: "example/alpha", private: false, body: publicBody, wantOK: true},
		{name: "flag fills omitted repository", nameField: "example/alpha", private: true, flag: alpha, body: privateBody, wantRequest: "/repos/example/alpha", wantOK: true},
		{name: "clean destination", repository: upstream, nameField: "upstream/orbit", private: true, clean: true, target: alpha, body: privateBody, wantRequest: "/repos/example/alpha", wantOK: true},
		{name: "clean internal", repository: upstream, nameField: "upstream/orbit", private: true, clean: true, target: alpha, body: internal, wantRequest: "/repos/example/alpha", wantOK: true},
		{name: "clean public", repository: upstream, nameField: "upstream/orbit", private: true, clean: true, target: alpha, body: publicBody, wantRequest: "/repos/example/alpha", wantText: publicText},
		{name: "clean inaccessible", repository: upstream, nameField: "upstream/orbit", private: true, clean: true, target: alpha, status: http.StatusNotFound, wantRequest: "/repos/example/alpha", wantText: inaccessible},
		{name: "no visibility reader", repository: alpha, nameField: "example/alpha", private: true, noReader: true, wantText: unchecked},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := writePrivatePackage(t, test.private, test.repository, test.nameField)
			before, err := os.ReadFile(filepath.Join(root, ".tessl-plugin", "plugin.json"))
			if err != nil {
				t.Fatal(err)
			}
			transport := &visibilityTransport{t: t, root: root, status: test.status, body: test.body, header: test.header, fail: test.fail, noToken: test.noToken}
			var app *Application
			if test.noReader {
				app = NewApplication(dependencytest.NewRemote(), "test")
			} else {
				app = NewApplication(dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: transport})), "test")
				token := "fixture-token"
				if test.noToken {
					token = ""
					isolateCredentialDiscovery(t)
				}
				t.Setenv("GH_TOKEN", token)
				t.Setenv("GITHUB_TOKEN", token)
			}
			args := []string{"migrate", "tessl-plugin", root, "--json"}
			if test.clean {
				args = append(args, "--acr-only", "--repository", test.target)
			} else if test.flag != "" {
				args = append(args, "--repository", test.flag)
			}
			if test.dry {
				args = append(args, "--dry-run")
			}
			stdout, stderr, exitCode := runCLI(t, app, args...)
			wantExit := cli.ExitOperational
			if test.wantOK {
				wantExit = cli.ExitSuccess
			}
			if exitCode != wantExit || (test.wantOK && stderr != "") || (!test.wantOK && stdout != "") {
				t.Fatalf("exit = %d stdout = %q stderr = %q", exitCode, stdout, stderr)
			}
			if test.wantText != "" && !strings.Contains(stderr, test.wantText) {
				t.Fatalf("stderr = %q, want %q", stderr, test.wantText)
			}
			if test.wantText != "" && test.wantText != publicText {
				for _, other := range []string{publicText, missing, rejected, rateLimited, inaccessible, malformed, unreachable, unchecked} {
					if other != test.wantText && strings.Contains(stderr, other) {
						t.Fatalf("stderr = %q also carries guidance %q", stderr, other)
					}
				}
				for _, upstream := range []string{"Bad credentials", "rate limit exceeded", "secondary rate limit", "Resource not accessible", "Not Found", "<html>", "fixture-token", "connection refused"} {
					if strings.Contains(stderr, upstream) {
						t.Fatalf("stderr = %q rendered upstream or sensitive text %q", stderr, upstream)
					}
				}
			}
			wantRequests := []string{}
			if test.wantRequest != "" {
				wantRequests = []string{"GET https://api.github.com" + test.wantRequest}
			}
			if strings.Join(transport.requests, "\n") != strings.Join(wantRequests, "\n") {
				t.Fatalf("requests = %v, want %v", transport.requests, wantRequests)
			}
			if test.wantRequest != "" && (transport.authed == test.noToken || transport.untrusted) {
				t.Fatal("visibility request did not present only the expected credential")
			}
			manifestPath := filepath.Join(root, manifest.Filename)
			pluginPath := filepath.Join(root, ".tessl-plugin", "plugin.json")
			if !test.wantOK || test.dry {
				if _, err := os.Lstat(manifestPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("refusal or dry-run wrote %s: %v", manifest.Filename, err)
				}
				if _, err := os.Lstat(filepath.Join(root, ".acr-producer-transaction")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("refusal left a producer transaction")
				}
				after, err := os.ReadFile(pluginPath)
				if err != nil || string(after) != string(before) {
					t.Fatal("refusal or dry-run rewrote the Tessl manifest")
				}
				return
			}
			if test.clean {
				if _, err := os.Lstat(pluginPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("clean conversion left the Tessl manifest")
				}
			} else {
				after, err := os.ReadFile(pluginPath)
				if err != nil || string(after) != string(before) {
					t.Fatal("conversion rewrote the Tessl manifest")
				}
			}
			written, err := os.ReadFile(manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(written), "private") {
				t.Fatalf("agent-plugin.yaml carried private intent into the manifest: %s", written)
			}
			converted, err := manifest.Load(root)
			if err != nil {
				t.Fatal(err)
			}
			if converted.Name != "example/alpha" || converted.Source.Repository != alpha {
				t.Fatalf("manifest name = %q repository = %q, want the verified destination %s", converted.Name, converted.Source.Repository, alpha)
			}
		})
	}
}

// isolateCredentialDiscovery leaves the gh and Git credential probes nothing to
// find, so a test cannot read the developer's real credential.
func isolateCredentialDiscovery(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// TestPrivateRefusalBoundsHostileRepositoryText keeps package-controlled
// control bytes and newlines out of the text diagnostic, before any request.
func TestPrivateRefusalBoundsHostileRepositoryText(t *testing.T) {
	for _, name := range []string{"example/al\u001b[31mpha", "example/alpha\nunmapped:\n  - none: forged line"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			repository := "https://github.com/" + name
			writeJSON(t, root, ".tessl-plugin/plugin.json", map[string]any{
				"name": name, "version": "1.0.0", "description": "alpha plugin",
				"repository": repository, "private": true, "rules": []string{"rules/always.md"},
			})
			writeFile(t, root, "rules/always.md", []byte("---\nalwaysApply: true\n---\n# Always\n"), 0o644)
			transport := &visibilityTransport{t: t, root: root}
			t.Setenv("GH_TOKEN", "fixture-token")
			t.Setenv("GITHUB_TOKEN", "fixture-token")
			app := NewApplication(dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: transport})), "test")

			stdout, stderr, exitCode := runCLI(t, app, "migrate", "tessl-plugin", root)
			if exitCode != cli.ExitOperational || stdout != "" {
				t.Fatalf("exit = %d stdout = %q stderr = %q", exitCode, stdout, stderr)
			}
			if strings.ContainsRune(stderr, 0x1b) || strings.Contains(stderr, "\n  - none: forged line") {
				t.Fatalf("hostile repository text reached the terminal raw: %q", stderr)
			}
			if !strings.Contains(stderr, "is not a valid lowercase GitHub owner/repository") {
				t.Fatalf("stderr = %q, want the invalid repository guidance", stderr)
			}
			if len(transport.requests) != 0 {
				t.Fatalf("requests = %v, want none for an invalid repository", transport.requests)
			}
			if _, err := os.Lstat(filepath.Join(root, manifest.Filename)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refusal wrote %s: %v", manifest.Filename, err)
			}
		})
	}
}
