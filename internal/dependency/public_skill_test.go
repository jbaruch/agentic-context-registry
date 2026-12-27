package dependency

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const (
	skillSource = "skills-sh:example/collection#show-me"
	skillDir    = "plugins/tools/skills/show-me"
	skillDoc    = "---\nname: show-me\ndescription: Show the example\n---\nExample\n"
	skillCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	skillHash   = "sha256:6ae5f523784053bf0b209edf30f1530e758ca1734ee16662f03f1e48df6d7798"
)

func skillFiles() map[string]modeFile {
	return map[string]modeFile{
		skillDir + "/SKILL.md":           {skillDoc, 0o664},
		skillDir + "/agents/openai.yaml": {"display: Example\n", 0o644},
		skillDir + "/scripts/example":    {"example only\n", 0o711},
		"skills/other/SKILL.md":          {"---\nname: other\ndescription: Another example\n---\n", 0o644},
		"agent-plugin.yaml":              {"unrelated metadata\n", 0o644},
	}
}

func TestPublicSkillCapturedCommitAndReplay(t *testing.T) {
	t.Parallel()
	const api = "https://api.github.com/repos/example/collection"
	const download = "https://codeload.github.com/example/collection/legacy.tar.gz/" + skillCommit
	ctx := context.Background()
	files := skillFiles()
	archive := modeArchive(t, "first-wrapper", files)
	branchCommit := skillCommit
	transport := &recordingTransport{respond: func(req *http.Request) *http.Response {
		if req.URL.User != nil || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Fatal("public skill request carried credentials")
		}
		response := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}
		switch req.URL.String() {
		case api:
			response.Body = io.NopCloser(strings.NewReader(`{"private":false,"visibility":"public","default_branch":"course/main"}`))
		case api + "/git/ref/heads/course%2Fmain":
			response.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(`{"ref":"refs/heads/course/main","object":{"type":"commit","sha":"%s"}}`, branchCommit)))
		case api + "/tarball/" + skillCommit:
			response.StatusCode = http.StatusFound
			response.Header.Set("Location", download)
		case download:
			response.Body = io.NopCloser(bytes.NewReader(archive))
		default:
			t.Fatalf("unexpected public request %s", req.URL)
		}
		return response
	}}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"api.github.com", "codeload.github.com"} {
		jar.SetCookies(&url.URL{Scheme: "https", Host: host, Path: "/"}, []*http.Cookie{{Name: "example", Value: "fixture"}})
	}
	client := newGitHubClient("https://unused.invalid", &http.Client{Transport: transport, Jar: jar})
	client.tokenProvider = func(context.Context) string { t.Fatal("attempted credential discovery"); return "" }
	resolver := NewResolver(client)
	declaration := Declaration{Source: skillSource, Requested: "latest"}
	candidate, tip, err := resolver.latestIdentity(ctx, skillSource)
	if err != nil || tip != skillCommit || len(transport.requests) != 2 {
		t.Fatalf("latest = %q, %v, requests %v", tip, err, transport.requests)
	}
	branchCommit = strings.Repeat("b", 40)
	locked, contents, err := resolver.resolveAt(ctx, declaration, candidate)
	want := LockedDependency{Source: skillSource, Requested: "latest", Kind: ResolutionCommit, Commit: skillCommit, ContentHash: skillHash}
	if err != nil || !contents.Skills || !reflect.DeepEqual(locked, want) {
		t.Fatalf("resolveAt = %+v, contents=%+v, %v", locked, contents, err)
	}

	// A different wrapper, unrelated content and equivalent file modes replay identically.
	files["agent-plugin.yaml"] = modeFile{"different upstream manifest\n", 0o755}
	files[skillDir+"/scripts/example"] = modeFile{"example only\n", 0o755}
	order := slices.Sorted(maps.Keys(files))
	slices.Reverse(order)
	archive = orderedModeArchive(t, "second-wrapper", files, order)
	pkg, cleanup, err := resolver.MaterializeLocked(ctx, locked)
	if err != nil {
		t.Fatal(err)
	}
	wantManifest := manifest.Manifest{SchemaVersion: manifest.CurrentSchemaVersion, Name: skillSource, Artifacts: manifest.Artifacts{Skills: []manifest.SkillArtifact{{ID: "show-me", Path: skillDir}}}}
	if !reflect.DeepEqual(pkg.Manifest, wantManifest) {
		t.Fatalf("adapted manifest = %+v", pkg.Manifest)
	}
	for name, file := range files {
		path := filepath.Join(pkg.Root, filepath.FromSlash(name))
		if !strings.HasPrefix(name, skillDir+"/") {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("unselected %s: %v", name, err)
			}
			continue
		}
		body, err := os.ReadFile(path)
		if err != nil || string(body) != file.content {
			t.Fatalf("staged %s = %q, %v", name, body, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o644)
		if file.mode&0o111 != 0 {
			mode = 0o755
		}
		if info.Mode().Perm() != mode {
			t.Errorf("%s mode = %o, want %o", name, info.Mode().Perm(), mode)
		}
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pkg.Root); !os.IsNotExist(err) {
		t.Fatalf("staging remained after cleanup: %v", err)
	}
	pin, err := resolver.Resolve(ctx, Declaration{Source: skillSource, Requested: skillCommit})
	if err != nil || pin.Commit != skillCommit || pin.ContentHash != skillHash {
		t.Fatalf("pin = %+v, %v", pin, err)
	}
	files[skillDir+"/agents/openai.yaml"] = modeFile{"changed\n", 0o644}
	archive = modeArchive(t, "second-wrapper", files)
	pkg, cleanup, err = resolver.MaterializeLocked(ctx, locked)
	if err == nil || !strings.Contains(err.Error(), "content hash mismatch") || pkg.Root != "" || cleanup != nil {
		t.Fatalf("changed replay exposed a package: %+v, %v", pkg, err)
	}
	// Replay an unavailable tracked lock. Even though its policy is latest,
	// the only request is for the original commit.
	transport.respond = func(request *http.Request) *http.Response {
		return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: request}
	}
	if err := resolver.VerifyLocked(ctx, locked); !IsGitHubStatus(err, http.StatusNotFound) || !strings.Contains(err.Error(), skillCommit) {
		t.Fatalf("unavailable replay = %v", err)
	}
	wantRequests := []string{"GET " + api, "GET " + api + "/git/ref/heads/course/main"}
	for range 4 {
		wantRequests = append(wantRequests, "GET "+api+"/tarball/"+skillCommit, "GET "+download)
	}
	wantRequests = append(wantRequests, "GET "+api+"/tarball/"+skillCommit)
	if !reflect.DeepEqual(transport.requests, wantRequests) {
		t.Fatalf("requests = %v, want %v", transport.requests, wantRequests)
	}
}

func TestPublicSkillRefusals(t *testing.T) {
	const metadata = `{"private":false,"default_branch":"main"}`
	for _, tc := range []struct {
		name, requested, repo, ref, location string
		status, count                        int
	}{
		{name: "private repository", requested: "latest", repo: `{"private":true,"default_branch":"main"}`, count: 1},
		{name: "missing public metadata", requested: "latest", repo: `{"default_branch":"main"}`, count: 1},
		{name: "missing branch", requested: "latest", repo: `{"private":false}`, count: 1},
		{name: "unqualified response", requested: "latest", repo: metadata, ref: `{"ref":"refs/tags/main","object":{"type":"commit","sha":"` + skillCommit + `"}}`, count: 2},
		{name: "tag object", requested: "latest", repo: metadata, ref: `{"ref":"refs/heads/main","object":{"type":"tag","sha":"` + skillCommit + `"}}`, count: 2},
		{name: "short SHA", requested: "latest", repo: metadata, ref: `{"ref":"refs/heads/main","object":{"type":"commit","sha":"abcdef0"}}`, count: 2},
		{name: "metadata redirect", requested: "latest", location: "https://codeload.github.com/example", count: 1},
		{name: "archive third party", requested: skillCommit, location: "https://example.invalid/archive", count: 1},
		{name: "archive downgrade", requested: skillCommit, location: "http://codeload.github.com/example", count: 1},
		{name: "archive port", requested: skillCommit, location: "https://codeload.github.com:444/example", count: 1},
		{name: "archive userinfo", requested: skillCommit, location: "https://@codeload.github.com/example", count: 1},
		{name: "missing pinned commit", requested: skillCommit, status: http.StatusNotFound, count: 1},
		{name: "rate limit", requested: "latest", status: http.StatusTooManyRequests, count: 1},
		{name: "invalid pin", requested: "v1.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := &recordingTransport{respond: func(request *http.Request) *http.Response {
				if request.URL.Host != "api.github.com" {
					t.Fatalf("unexpected hop %s", request.URL)
				}
				response := &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: make(http.Header)}
				switch {
				case tc.location != "":
					response.StatusCode = http.StatusFound
					response.Header.Set("Location", tc.location)
				case tc.status != 0:
					response.StatusCode = tc.status
				case strings.Contains(request.URL.Path, "/git/ref/"):
					response.Body = io.NopCloser(strings.NewReader(tc.ref))
				default:
					response.Body = io.NopCloser(strings.NewReader(tc.repo))
				}
				return response
			}}
			client := NewGitHubClient(WithHTTPClient(&http.Client{Transport: transport}))
			client.tokenProvider = func(context.Context) string { t.Fatal("credential discovery"); return "" }
			_, err := NewResolver(client).Resolve(context.Background(), Declaration{Source: skillSource, Requested: tc.requested})
			if err == nil || len(transport.requests) != tc.count {
				t.Fatalf("error = %v, requests = %v", err, transport.requests)
			}
			if tc.status != 0 && (!IsGitHubStatus(err, tc.status) || !strings.Contains(err.Error(), "example/collection")) {
				t.Fatalf("public failure lost resource or status: %v", err)
			}
		})
	}
}
