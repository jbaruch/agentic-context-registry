package catalog

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var fixtureNow = time.Date(2026, 12, 24, 3, 17, 0, 0, time.UTC)

type fakeClock struct{ now time.Time }

func (clock *fakeClock) Now() time.Time { return clock.now }

func (clock *fakeClock) Sleep(_ context.Context, duration time.Duration) error {
	clock.now = clock.now.Add(duration)
	return nil
}

type file struct {
	path       string
	body       string
	executable bool
}

// fakeRepository is one repository's remote state on the synthetic GitHub.
type fakeRepository struct {
	id         int64
	fullName   string // what GitHub reports, which differs after a move
	private    bool
	visibility string
	files      map[string]string // default-branch files
	release    *fakeRelease      // latest stable release
	tagRefs    map[string]string // refs/tags/<tag> -> commit
	bareRefs   map[string]string // ambiguous /commits/<name> -> commit (a branch)
	archives   map[string][]byte
	assets     map[int64][]byte
	status     map[string]int // path suffix -> forced status
}

type fakeRelease struct {
	ID     int64
	Tag    string
	Assets []map[string]any
}

type recorded struct {
	host, path, authorization string
}

// fakeGitHub answers api.github.com, codeload and asset origins in process
// and records every request with its final outbound Authorization header.
type fakeGitHub struct {
	t            *testing.T
	clock        *fakeClock
	mu           sync.Mutex
	repositories map[string]*fakeRepository
	search       map[string][]searchHit
	total        map[string]int
	requests     []recorded
	core         quota
	codeSearch   quota
	otherPerCall int         // core quota other jobs spend per crawler call
	searchStatus map[int]int // forced status by search page
}

func newFakeGitHub(t *testing.T, clock *fakeClock) *fakeGitHub {
	return &fakeGitHub{
		t: t, clock: clock, repositories: map[string]*fakeRepository{},
		search: map[string][]searchHit{}, total: map[string]int{},
		core:       quota{Limit: 1000, Remaining: 1000, Reset: clock.now.Add(time.Hour).Unix()},
		codeSearch: quota{Limit: 10, Remaining: 10, Reset: clock.now.Add(time.Minute).Unix()},
	}
}

func (github *fakeGitHub) repository(fullName string, id int64) *fakeRepository {
	repository := &fakeRepository{
		id: id, fullName: fullName, visibility: "public", files: map[string]string{},
		tagRefs: map[string]string{}, bareRefs: map[string]string{}, archives: map[string][]byte{},
		assets: map[int64][]byte{}, status: map[string]int{},
	}
	github.repositories[fullName] = repository
	return repository
}

// publish makes version the latest release of a package rooted at each of
// roots ("" for the repository root, else a selector slug).
func (github *fakeGitHub) publish(repository *fakeRepository, version string, roots []string, extra ...file) string {
	commit := fixtureCommit(repository.fullName, version, fmt.Sprint(extra))
	var files []file
	for _, root := range roots {
		prefix := ""
		if root != "" {
			prefix = "plugins/" + root + "/"
		}
		files = append(files, packageFiles(prefix, repository.fullName, version)...)
		repository.files[prefix+"agent-plugin.yaml"] = "present"
	}
	files = append(files, extra...)
	repository.archives[commit] = archive(github.t, repository.fullName, commit, files)
	tag := "v" + version
	repository.release = &fakeRelease{ID: int64(len(version)*1000) + repository.id, Tag: tag}
	repository.tagRefs[tag] = commit
	return commit
}

func fixtureCommit(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(digest[:])[:40]
}

func manifestYAML(fullName, version, extra string) string {
	return "schemaVersion: 1\nname: " + fullName + "\nversion: " + version + "\n" + extra +
		"source:\n  repository: https://github.com/" + fullName + "\n" +
		"artifacts:\n  rules:\n    - id: guide\n      path: rules/guide.md\n      activation:\n        mode: always\n" +
		"  skills:\n    - id: helper\n      path: skills/helper\n"
}

func packageFiles(prefix, fullName, version string) []file {
	return []file{
		{path: prefix + "agent-plugin.yaml", body: manifestYAML(fullName, version, "description: Finds facts.\n")},
		{path: prefix + "rules/guide.md", body: "# Guide " + version + "\n"},
		{path: prefix + "skills/helper/SKILL.md", body: "---\nname: helper\ndescription: Helps.\n---\nRevision " + version + ".\n"},
	}
}

func archive(t *testing.T, fullName, commit string, files []file) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gz := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(gz)
	root := strings.ReplaceAll(fullName, "/", "-") + "-" + commit[:7]
	directories := map[string]bool{}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	addDirectory := func(name string) {
		if !directories[name] {
			directories[name] = true
			if err := writer.WriteHeader(&tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
				t.Fatal(err)
			}
		}
	}
	addDirectory(root)
	for _, entry := range files {
		parts := strings.Split(entry.path, "/")
		for index := 1; index < len(parts); index++ {
			addDirectory(root + "/" + strings.Join(parts[:index], "/"))
		}
		mode := int64(0o644)
		if entry.executable {
			mode = 0o755
		}
		if err := writer.WriteHeader(&tar.Header{Name: root + "/" + entry.path, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(entry.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(writer, entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func (github *fakeGitHub) addSearch(query string, total int, hits ...searchHit) {
	github.search[query] = append(github.search[query], hits...)
	github.total[query] = total
}

func hit(fullName string, id int64, filePath string, private bool) searchHit {
	var value searchHit
	value.Path = filePath
	value.Repository.ID = id
	value.Repository.FullName = fullName
	value.Repository.Private = &private
	return value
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
	redirect := func(location string) (*http.Response, error) {
		header.Set("Location", location)
		return respond(http.StatusFound, nil)
	}
	switch request.URL.Host {
	case "codeload.github.com":
		parts := strings.Split(request.URL.Path, "/")
		for _, repository := range github.repositories {
			if contents, ok := repository.archives[parts[len(parts)-1]]; ok {
				return respond(http.StatusOK, contents)
			}
		}
		return respond(http.StatusNotFound, nil)
	case "objects.githubusercontent.com":
		id, _ := strconv.ParseInt(path.Base(request.URL.Path), 10, 64)
		for _, repository := range github.repositories {
			if contents, ok := repository.assets[id]; ok {
				return respond(http.StatusOK, contents)
			}
		}
		return respond(http.StatusNotFound, nil)
	case "api.github.com":
	default:
		github.t.Errorf("request reached unexpected host %s", request.URL.Host)
		return nil, fmt.Errorf("unexpected host %s", request.URL.Host)
	}
	route := request.URL.Path
	switch {
	case route == "/rate_limit":
		return jsonResponse(map[string]any{"resources": map[string]any{"core": github.core, "code_search": github.codeSearch}})
	case route == "/search/code":
		github.codeSearch.Remaining--
		header.Set("X-RateLimit-Resource", "code_search")
		header.Set("X-RateLimit-Remaining", strconv.Itoa(github.codeSearch.Remaining))
		query := request.URL.Query().Get("q")
		page, _ := strconv.Atoi(request.URL.Query().Get("page"))
		if status := github.searchStatus[page]; status != 0 {
			return respond(status, []byte(`{"message":"forced"}`))
		}
		hits := github.search[query]
		start := min((page-1)*100, len(hits))
		return jsonResponse(searchPage{Total: github.total[query], Items: hits[start:min(start+100, len(hits))]})
	}
	github.core.Remaining -= 1 + github.otherPerCall
	header.Set("X-RateLimit-Resource", "core")
	header.Set("X-RateLimit-Remaining", strconv.Itoa(github.core.Remaining))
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
	for suffix, status := range repository.status {
		if rest == suffix {
			return respond(status, []byte(`{"message":"forced"}`))
		}
	}
	switch {
	case rest == "":
		return jsonResponse(map[string]any{"id": repository.id, "full_name": repository.fullName, "private": repository.private, "visibility": repository.visibility})
	case strings.HasPrefix(rest, "contents/"):
		name := strings.TrimPrefix(rest, "contents/")
		body, ok := repository.files[name]
		if !ok {
			return respond(http.StatusNotFound, nil)
		}
		return jsonResponse(contentsFile{Type: "file", Path: name, Size: len(body), Encoding: "base64", Content: base64.StdEncoding.EncodeToString([]byte(body))})
	case rest == "releases/latest":
		if repository.release == nil {
			return respond(http.StatusNotFound, nil)
		}
		return jsonResponse(map[string]any{"id": repository.release.ID, "tag_name": repository.release.Tag, "assets": repository.release.Assets})
	case strings.HasPrefix(rest, "commits/refs/tags/"):
		if commit, ok := repository.tagRefs[strings.TrimPrefix(rest, "commits/refs/tags/")]; ok {
			return jsonResponse(map[string]string{"sha": commit})
		}
		return respond(http.StatusNotFound, nil)
	case strings.HasPrefix(rest, "commits/tags/"):
		// GitHub refuses this spelling for annotated tags.
		return respond(http.StatusUnprocessableEntity, nil)
	case strings.HasPrefix(rest, "commits/"):
		if commit, ok := repository.bareRefs[strings.TrimPrefix(rest, "commits/")]; ok {
			return jsonResponse(map[string]string{"sha": commit})
		}
		return respond(http.StatusNotFound, nil)
	case strings.HasPrefix(rest, "tarball/"):
		commit := strings.TrimPrefix(rest, "tarball/")
		return redirect("https://codeload.github.com/" + parts[0] + "/" + parts[1] + "/legacy.tar.gz/" + commit)
	case strings.HasPrefix(rest, "releases/assets/"):
		return redirect("https://objects.githubusercontent.com/assets/" + path.Base(rest))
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

func (github *fakeGitHub) resetRequests() {
	github.mu.Lock()
	defer github.mu.Unlock()
	github.requests = nil
}

func testOptions(github *fakeGitHub, clock *fakeClock) Options {
	return Options{Token: func(context.Context) string { return "crawl-token" }, Transport: github, Clock: clock, Limits: DefaultLimits()}
}

func emptyCatalog() Catalog {
	return Catalog{SchemaVersion: SchemaVersion, GeneratedAt: "1970-01-01T00:00:00Z", Plugins: []Plugin{}}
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

func sources(value Catalog) []string { return rowSources(value.Plugins) }

func find(value Catalog, source string) (Plugin, bool) {
	for _, plugin := range value.Plugins {
		if plugin.Source == source {
			return plugin, true
		}
	}
	return Plugin{}, false
}

// listed returns the row a first pass admitted for a known repository.
func listed(t *testing.T, github *fakeGitHub, clock *fakeClock, fullName string, id int64) Catalog {
	t.Helper()
	github.addSearch(producerQuery, 1, hit(fullName, id, "agent-plugin.yaml", false))
	value, _ := refresh(t, emptyCatalog(), testOptions(github, clock))
	delete(github.search, producerQuery)
	if len(value.Plugins) != 1 {
		t.Fatalf("first pass listed %v", sources(value))
	}
	github.resetRequests()
	return value
}
