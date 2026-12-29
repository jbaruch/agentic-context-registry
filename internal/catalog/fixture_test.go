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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type file struct {
	path       string
	body       string
	executable bool
}

// fakeRepository is one repository's remote state on the synthetic GitHub.
type fakeRepository struct {
	missingPath bool
	missingTree bool
	id          int64
	stars       any
	fullName    string // what GitHub reports, which differs after a move
	private     bool
	visibility  string
	files       map[string]string // default-branch files
	links       map[string]string // symlink path -> in-repository target
	submodules  map[string]bool   // paths that are submodules
	truncated   bool              // tree listings are truncated and empty
	release     *fakeRelease      // latest stable release
	tagRefs     map[string]string // refs/tags/<tag> -> commit
	bareRefs    map[string]string // ambiguous /commits/<name> -> commit (a branch)
	archives    map[string][]byte
	assets      map[int64][]byte
	status      map[string]int // path suffix -> forced status; 403 is a secondary rate limit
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
	t                *testing.T
	mu               sync.Mutex
	repositories     map[string]*fakeRepository
	requests         []recorded
	core             quota
	codeSearch       quota
	outsidePerCall   int // core quota spent outside the pass per crawler call
	rateStatus       int // forced rate_limit status
	search           map[string][]searchHit
	total            map[string]int
	incompleteSearch bool
	searchStatus     map[int]int // forced status by search page
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	return &fakeGitHub{
		t: t, repositories: map[string]*fakeRepository{}, search: map[string][]searchHit{producerQuery: {}, consumerQuery: {}}, total: map[string]int{},
		core: quota{Remaining: 1000, Reset: fixtureNow.Add(time.Hour).Unix()}, codeSearch: quota{Remaining: 10, Reset: fixtureNow.Add(time.Minute).Unix()},
	}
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

// repository adds a public repository whose latest release 1.2.3 at the
// commit listedCatalog rows carry has a root package and one package for
// each given selector slug.
func (github *fakeGitHub) repository(fullName string, id int64, slugs ...string) *fakeRepository {
	repository := &fakeRepository{
		id: id, stars: 0, fullName: fullName, visibility: "public", files: map[string]string{},
		links: map[string]string{}, submodules: map[string]bool{},
		tagRefs: map[string]string{}, bareRefs: map[string]string{}, archives: map[string][]byte{},
		assets: map[int64][]byte{}, status: map[string]int{},
	}
	github.repositories[fullName] = repository
	github.release(repository, "1.2.3", strings.Repeat("a", 40), append([]string{""}, slugs...))
	return repository
}

// publish makes version the latest release of a package rooted at each of
// roots ("" for the repository root, else a selector slug).
func (github *fakeGitHub) publish(repository *fakeRepository, version string, roots []string, extra ...file) string {
	commit := fixtureCommit(repository.fullName, version, fmt.Sprint(extra))
	github.release(repository, version, commit, roots, extra...)
	return commit
}

func (github *fakeGitHub) release(repository *fakeRepository, version, commit string, roots []string, extra ...file) {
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
		if repository := github.repositories[parts[1]+"/"+parts[2]]; repository != nil && repository.archives[parts[len(parts)-1]] != nil {
			return respond(http.StatusOK, repository.archives[parts[len(parts)-1]])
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
	if route == "/rate_limit" {
		header = coreHeader(github.core.Remaining, github.core.Used, "X-RateLimit-Reset", strconv.FormatInt(github.core.Reset, 10))
		if github.rateStatus != 0 {
			return respond(github.rateStatus, nil)
		}
		return jsonResponse(map[string]any{"resources": map[string]any{"core": github.core, "code_search": github.codeSearch}})
	}
	if route == "/search/code" {
		github.codeSearch.Remaining--
		github.codeSearch.Used++
		header.Set("X-RateLimit-Used", strconv.Itoa(github.codeSearch.Used))
		header.Set("X-RateLimit-Reset", strconv.FormatInt(github.codeSearch.Reset, 10))
		header.Set("X-RateLimit-Resource", "code_search")
		header.Set("X-RateLimit-Remaining", strconv.Itoa(github.codeSearch.Remaining))
		query := request.URL.Query().Get("q")
		page, _ := strconv.Atoi(request.URL.Query().Get("page"))
		if status := github.searchStatus[page]; status != 0 {
			return respond(status, []byte(`{"message":"forced"}`))
		}
		hits := github.search[query]
		start := min((page-1)*100, len(hits))
		return jsonResponse(searchPage{Total: github.total[query], Incomplete: &github.incompleteSearch, Items: hits[start:min(start+100, len(hits))]})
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
	if status := repository.status[rest]; status == http.StatusForbidden {
		return respond(status, []byte(`{"message":"You have exceeded a secondary rate limit."}`))
	} else if status != 0 {
		return respond(status, []byte(`{"message":"forced"}`))
	}
	switch {
	case rest == "":
		info := map[string]any{"id": repository.id, "full_name": repository.fullName, "private": repository.private, "visibility": repository.visibility}
		if repository.stars != nil {
			info["stargazers_count"] = repository.stars
		}
		return jsonResponse(info)
	case strings.HasPrefix(rest, "contents/"):
		name := strings.TrimPrefix(rest, "contents/")
		body, ok := repository.files[name]
		if !ok {
			return respond(http.StatusNotFound, nil)
		}
		return jsonResponse(contentsFile{Type: "file", Path: name, Size: len(body), Encoding: "base64", Content: base64.StdEncoding.EncodeToString([]byte(body))})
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

// listedCatalog lists the given sources as fully verified at fixtureNow in
// a repository with the given ID.
func listedCatalog(id int64, sources ...string) Catalog {
	value := Catalog{SchemaVersion: SchemaVersion, GeneratedAt: formatUTC(fixtureNow), Plugins: []Plugin{}}
	for _, source := range sources {
		row := validRow(source)
		row.RepositoryID, row.CheckedAt = repositoryID(id), formatUTC(fixtureNow)
		value.Plugins = append(value.Plugins, row)
	}
	slices.SortFunc(value.Plugins, func(left, right Plugin) int { return strings.Compare(left.Source, right.Source) })
	return value
}

// listed returns the row a full verification listed for a known
// repository's latest release, with the request log cleared.
func listed(t *testing.T, github *fakeGitHub, clock *fakeClock, fullName string, id int64) Catalog {
	t.Helper()
	value, report := refresh(t, listedCatalog(id, "github:"+fullName), testOptions(github, clock))
	if len(value.Plugins) != 1 || report.Counts["verified"] != 1 {
		t.Fatalf("seed pass listed %v with %v", sources(value), report.Counts)
	}
	github.resetRequests()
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
