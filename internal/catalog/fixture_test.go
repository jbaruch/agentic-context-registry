package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRepository is one repository's remote state on the synthetic GitHub.
type fakeRepository struct {
	id          int64
	fullName    string // what GitHub reports, which differs after a move
	private     bool
	visibility  string
	files       map[string]string // default-branch files
	links       map[string]string // symlink path -> in-repository target
	submodules  map[string]bool   // paths that are submodules
	missingPath bool
	missingTree bool
	truncated   bool           // tree listings are truncated and empty
	status      map[string]int // path suffix -> forced status
}

type recorded struct {
	host, path, authorization string
}

// fakeGitHub answers api.github.com in process and records every request
// with its final outbound Authorization header.
type fakeGitHub struct {
	t              *testing.T
	mu             sync.Mutex
	repositories   map[string]*fakeRepository
	requests       []recorded
	core           quota
	outsidePerCall int // core quota spent outside the pass per crawler call
	rateStatus     int // forced rate_limit status
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	return &fakeGitHub{t: t, repositories: map[string]*fakeRepository{}, core: quota{Remaining: 1000, Reset: fixtureNow.Add(time.Hour).Unix()}}
}

// repository adds a public repository with a root manifest and one for each
// given selector slug.
func (github *fakeGitHub) repository(fullName string, id int64, slugs ...string) *fakeRepository {
	repository := &fakeRepository{
		id: id, fullName: fullName, visibility: "public",
		files: map[string]string{"agent-plugin.yaml": "present"}, links: map[string]string{}, submodules: map[string]bool{},
		status: map[string]int{},
	}
	for _, slug := range slugs {
		repository.files["plugins/"+slug+"/agent-plugin.yaml"] = "present"
	}
	github.repositories[fullName] = repository
	return repository
}

func (github *fakeGitHub) RoundTrip(request *http.Request) (*http.Response, error) {
	github.mu.Lock()
	defer github.mu.Unlock()
	github.requests = append(github.requests, recorded{host: request.URL.Host, path: request.URL.Path, authorization: request.Header.Get("Authorization")})
	header := http.Header{}
	respond := func(status int, body []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: header, Body: io.NopCloser(bytes.NewReader(body)), Request: request}, nil
	}
	jsonResponse := func(value any) (*http.Response, error) {
		contents, err := json.Marshal(value)
		if err != nil {
			github.t.Fatal(err)
		}
		return respond(http.StatusOK, contents)
	}
	if request.URL.Host != "api.github.com" {
		github.t.Errorf("request reached unexpected host %s", request.URL.Host)
		return nil, fmt.Errorf("unexpected host %s", request.URL.Host)
	}
	route := request.URL.Path
	if route == "/rate_limit" {
		header = coreHeader(github.core.Remaining, github.core.Used, "X-RateLimit-Reset", strconv.FormatInt(github.core.Reset, 10))
		if github.rateStatus != 0 {
			return respond(github.rateStatus, nil)
		}
		return jsonResponse(map[string]any{"resources": map[string]any{"core": github.core}})
	}
	github.core.Remaining -= 1 + github.outsidePerCall
	github.core.Used += 1 + github.outsidePerCall
	header.Set("X-RateLimit-Resource", "core")
	header.Set("X-RateLimit-Remaining", strconv.Itoa(github.core.Remaining))
	header.Set("X-RateLimit-Used", strconv.Itoa(github.core.Used))
	header.Set("X-RateLimit-Reset", strconv.FormatInt(github.core.Reset, 10))
	parts := strings.SplitN(strings.TrimPrefix(route, "/repos/"), "/", 3)
	if len(parts) < 2 {
		return respond(http.StatusNotFound, nil)
	}
	repository := github.repositories[parts[0]+"/"+parts[1]]
	if repository == nil {
		return respond(http.StatusNotFound, []byte(`{"message":"Not Found"}`))
	}
	rest := ""
	if len(parts) == 3 {
		rest = parts[2]
	}
	if status := repository.status[rest]; status != 0 {
		return respond(status, []byte(`{"message":"forced"}`))
	}
	switch {
	case rest == "":
		return jsonResponse(map[string]any{"id": repository.id, "full_name": repository.fullName, "private": repository.private, "visibility": repository.visibility})
	case strings.HasPrefix(rest, "git/trees/HEAD"):
		directory := strings.TrimPrefix(strings.TrimPrefix(rest, "git/trees/HEAD"), ":")
		if repository.submodules[directory] {
			// A gitlink to an in-repository commit resolves to its root tree.
			directory = ""
		}
		if directory != "" {
			directory += "/"
		}
		if repository.missingPath {
			return jsonResponse(map[string]any{"tree": []map[string]string{{"type": "blob", "mode": "100644"}}})
		}
		if repository.missingTree {
			return jsonResponse(map[string]any{})
		}
		entries := []map[string]string{}
		recursive := request.URL.Query().Has("recursive")
		directories := map[string]bool{}
		add := func(name, mode, kind string) {
			entry, ok := strings.CutPrefix(name, directory)
			if !ok {
				return
			}
			for index := range entry {
				if entry[index] == '/' {
					parent := entry[:index]
					if !directories[parent] {
						entries = append(entries, map[string]string{"path": parent, "mode": "040000", "type": "tree"})
						directories[parent] = true
					}
					if !recursive {
						return
					}
				}
			}
			entries = append(entries, map[string]string{"path": entry, "mode": mode, "type": kind})
		}
		for name := range repository.files {
			if _, linked := repository.links[name]; !linked {
				add(name, "100644", "blob")
			}
		}
		for name := range repository.links {
			add(name, "120000", "blob")
		}
		for name := range repository.submodules {
			add(name, "160000", "commit")
		}
		if repository.truncated {
			return jsonResponse(map[string]any{"truncated": true, "tree": []any{}})
		}
		if len(entries) == 0 && directory != "" {
			return respond(http.StatusNotFound, nil)
		}
		return jsonResponse(map[string]any{"truncated": false, "tree": entries})
	}
	github.t.Errorf("unimplemented GitHub route %s", route)
	return respond(http.StatusNotFound, nil)
}

func (github *fakeGitHub) count(fragment string) int {
	github.mu.Lock()
	defer github.mu.Unlock()
	total := 0
	for _, request := range github.requests {
		if strings.Contains(request.host+request.path, fragment) {
			total++
		}
	}
	return total
}

func testOptions(github *fakeGitHub, clock *fakeClock) Options {
	return Options{Token: func(context.Context) string { return "crawl-token" }, Transport: github, Clock: clock, Limits: DefaultLimits()}
}

// listedCatalog lists the given sources as fully verified at fixtureNow in
// a repository with the given ID.
func listedCatalog(id int64, sources ...string) Catalog {
	value := Catalog{SchemaVersion: schemaVersion, GeneratedAt: formatUTC(fixtureNow), Plugins: []Plugin{}}
	for _, source := range sources {
		row := validRow(source)
		row.RepositoryID, row.CheckedAt = repositoryID(id), formatUTC(fixtureNow)
		value.Plugins = append(value.Plugins, row)
	}
	slices.SortFunc(value.Plugins, func(left, right Plugin) int { return strings.Compare(left.Source, right.Source) })
	return value
}

func refresh(t *testing.T, prior Catalog, options Options) (Catalog, Report) {
	t.Helper()
	next, report, err := Refresh(context.Background(), prior, options)
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	contents, err := Encode(next)
	if err != nil {
		t.Fatalf("Encode(refreshed) error = %v", err)
	}
	if _, err := Decode(bytes.NewReader(contents)); err != nil {
		t.Fatalf("Decode(refreshed) error = %v", err)
	}
	return next, report
}

func find(value Catalog, source string) (Plugin, bool) {
	for _, plugin := range value.Plugins {
		if plugin.Source == source {
			return plugin, true
		}
	}
	return Plugin{}, false
}
