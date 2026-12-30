package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/catalog"
)

var fixtureNow = time.Date(2025, 12, 24, 3, 17, 0, 0, time.UTC)

// fakeClock starts at fixtureNow and advances only when paced.
type fakeClock struct{ now time.Time }

func (clock *fakeClock) Now() time.Time { return clock.now }

func (clock *fakeClock) Sleep(_ context.Context, duration time.Duration) error {
	clock.now = clock.now.Add(duration)
	return nil
}

const fresh = `{"schema_version":1,"source":"github:owner/fresh","repository_id":"42","stars":0,"version":"1.0.0","tag":"v1.0.0","commit":"` +
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `","checked_at":"2025-12-23T03:17:00Z","skills":[],"rules":[],"scripts":[],"hooks":[]}`

// publicGitHub answers a full quota that resets an hour after fixtureNow,
// empty code search, and every repository as public with ID 42, a root manifest and latest
// release v1.0.0 at the commit the fresh row lists, except owner/stale, which
// has no release. It records each request with its Authorization header.
type publicGitHub struct{ requests []string }

func (github *publicGitHub) RoundTrip(request *http.Request) (*http.Response, error) {
	github.requests = append(github.requests, request.URL.Path+" "+request.Header.Get("Authorization"))
	reset := strconv.FormatInt(fixtureNow.Add(time.Hour).Unix(), 10)
	header := http.Header{"X-Ratelimit-Resource": {"core"}, "X-Ratelimit-Remaining": {"999"}, "X-Ratelimit-Used": {"1"}, "X-Ratelimit-Reset": {reset}}
	parts := strings.Split(strings.TrimPrefix(request.URL.Path, "/repos/"), "/")
	status, body := http.StatusOK, ""
	switch {
	case strings.HasSuffix(request.URL.Path, "/releases/latest") && parts[1] == "stale":
		status = http.StatusNotFound
	case strings.HasSuffix(request.URL.Path, "/releases/latest"):
		body = `{"id":1,"tag_name":"v1.0.0"}`
	case strings.HasSuffix(request.URL.Path, "/commits/refs/tags/v1.0.0"):
		body = `{"sha":"` + strings.Repeat("a", 40) + `"}`
	case request.URL.Path == "/rate_limit":
		body = `{"resources":{"core":{"remaining":1000,"used":0,"reset":` + reset + `},"code_search":{"remaining":10,"used":0,"reset":` + reset + `}}}`
	case request.URL.Path == "/search/code":
		header = http.Header{"X-Ratelimit-Resource": {"code_search"}, "X-Ratelimit-Remaining": {"9"}, "X-Ratelimit-Used": {"1"}, "X-Ratelimit-Reset": {strconv.FormatInt(fixtureNow.Add(30*time.Second).Unix(), 10)}}
		body = `{"total_count":0,"incomplete_results":false,"items":[]}`
	case len(parts) == 2:
		body = `{"id":42,"full_name":"` + parts[0] + "/" + parts[1] + `","private":false,"visibility":"public","stargazers_count":17}`
	default:
		body = `{"truncated":false,"tree":[{"path":"agent-plugin.yaml","mode":"100644","type":"blob"}]}`
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

func writePrior(t *testing.T, directory, contents string) string {
	t.Helper()
	path := filepath.Join(directory, "prior.json")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunRechecksThePriorCatalog(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-gh")
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_TOKEN", "ghs_job")
	t.Setenv(tokenVariable, "ghs_fixture")
	github := &publicGitHub{}
	directory := t.TempDir()
	stale := strings.NewReplacer("owner/fresh", "owner/stale", "2025-12-23", "2025-12-17").Replace(fresh)
	prior := writePrior(t, directory, `{"schema_version":1,"generated_at":"2025-12-23T03:17:00Z","partial":false,"plugins":[`+fresh+","+stale+"]}\n")
	out := filepath.Join(directory, "catalog.json")
	var stdout, stderr bytes.Buffer

	if exit := run(context.Background(), []string{"-prior", prior, "-out", out}, &fakeClock{now: fixtureNow}, github, &stdout, &stderr); exit != 0 {
		t.Fatalf("exit = %d, stderr = %s", exit, &stderr)
	}

	if !strings.Contains(stderr.String(), "Wrote 1 entry") || !strings.Contains(stderr.String(), out) || !strings.Contains(stderr.String(), "Checked 2 of 2") {
		t.Errorf("summary: %s", &stderr)
	}
	file, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	value, err := catalog.Decode(file)
	if err != nil || value.GeneratedAt != "2025-12-24T03:17:00Z" || len(value.Plugins) != 1 || value.Plugins[0].Source != "github:owner/fresh" || value.Plugins[0].Stars != 17 {
		t.Fatalf("catalog = %#v, %v", value, err)
	}
	for _, line := range []string{"partial=false\n", "confirmed=2\n", "unchanged=1\n", "removed.no_release=1\n", "published=1\n", "requests.core=7\n", "requests.rate_limit=2\n", "core.affordable=400\n", "core.used=1\n", "core.run_out=none\n", "code_search.run_out=unavailable\n"} {
		if !strings.Contains(stdout.String(), line) {
			t.Fatalf("report = %q, want line %q", &stdout, line)
		}
	}
	for _, request := range github.requests {
		if !strings.HasSuffix(request, " Bearer ghs_fixture") {
			t.Fatalf("request used another credential: %s", request)
		}
	}
}

func TestRunRefusesUnavailablePrior(t *testing.T) {
	t.Setenv(tokenVariable, "github_pat_fixture")
	github := &publicGitHub{}
	directory := t.TempDir()
	out := filepath.Join(directory, "catalog.json")
	for name, path := range map[string]string{
		"spaces":      writePrior(t, t.TempDir(), "{\"schema_version\": 1,\"generated_at\":\"2025-12-24T03:17:00Z\",\"partial\":false,\"plugins\":[]}\n"),
		"missing":     filepath.Join(directory, "missing.json"),
		"corrupt":     writePrior(t, t.TempDir(), "{"),
		"unsupported": writePrior(t, t.TempDir(), `{"schema_version":2,"generated_at":"2025-12-24T03:17:00Z","partial":false,"plugins":[]}`+"\n"),
	} {
		var stdout, stderr bytes.Buffer
		if exit := run(context.Background(), []string{"-prior", path, "-out", out}, &fakeClock{now: fixtureNow}, github, &stdout, &stderr); exit != 1 {
			t.Fatalf("%s: exit = %d", name, exit)
		}
		if !strings.Contains(stderr.String(), "Nothing was written") || !strings.Contains(stderr.String(), path) || (name == "spaces" && (!strings.Contains(stderr.String(), "generated catalog.json") || !strings.Contains(stderr.String(), "acr-catalog -prior"))) || stdout.Len() != 0 {
			t.Fatalf("%s: stderr = %q, stdout = %q", name, &stderr, &stdout)
		}
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) || len(github.requests) != 0 {
		t.Fatalf("an unavailable prior still crawled or wrote: %v %v", err, github.requests)
	}
}

func TestRunRefusesSharedOrUnsupportedCredentials(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-gh")
	t.Setenv("GITHUB_ACTIONS", "true")
	for _, tc := range []struct{ name, token, job string }{
		{"ambient only", "", "ghs_job"},
		{"job token copied", "ghs_job", "ghs_job"},
		{"job token unavailable for comparison", "ghs_job", ""},
		{"classic token", "ghp_fixture", "ghs_job"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GITHUB_TOKEN", tc.job)
			t.Setenv(tokenVariable, tc.token)
			github := &publicGitHub{}
			directory := t.TempDir()
			prior := writePrior(t, directory, `{"schema_version":1,"generated_at":"2025-12-23T03:17:00Z","partial":false,"plugins":[]}`+"\n")
			out := filepath.Join(directory, "catalog.json")
			var stdout, stderr bytes.Buffer
			exit := run(context.Background(), []string{"-prior", prior, "-out", out}, &fakeClock{now: fixtureNow}, github, &stdout, &stderr)
			if exit != 1 || stdout.Len() != 0 || len(github.requests) != 0 || !strings.Contains(stderr.String(), "dedicated GitHub App installation") {
				t.Fatalf("exit=%d stdout=%q stderr=%q requests=%d", exit, &stdout, &stderr, len(github.requests))
			}
			if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("catalog written with unusable credential: %v", err)
			}
		})
	}
}

func TestRunReportsOutputFailures(t *testing.T) {
	t.Setenv(tokenVariable, "github_pat_fixture")
	github := &publicGitHub{}
	directory := t.TempDir()
	prior := writePrior(t, directory, `{"schema_version":1,"generated_at":"2025-12-23T03:17:00Z","partial":false,"plugins":[]}`+"\n")
	var stdout, stderr bytes.Buffer
	out := filepath.Join(directory, "absent dir\t", "author's\nlist.json")
	noncanonical := directory + "/./prior's copy\n.json"
	if err := os.WriteFile(noncanonical, []byte(`{"schema_version": 1,"generated_at":"2025-12-23T03:17:00Z","partial":false,"plugins":[]}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"-prior", prior, "-out", out},
		{"-bootstrap", "-out", out},
		{"-out", out, "-prior=" + noncanonical},
	} {
		stderr.Reset()
		exit := run(t.Context(), args, &fakeClock{now: fixtureNow}, &publicGitHub{}, &stdout, &stderr)
		_, command, ok := strings.Cut(stderr.String(), "run acr-catalog ")
		if exit != 1 || !ok || strings.Contains(stderr.String(), ".catalog-") {
			t.Fatalf("exit=%d, stderr=%q", exit, &stderr)
		}
		parsed, err := exec.Command("sh", "-c", `printf '%s\0' `+command).Output()
		if err != nil || string(parsed) != strings.Join(args, "\x00")+"\x00" {
			t.Errorf("shell parsed %q, want %q: %v", parsed, args, err)
		}
	}

	stderr.Reset()
	if exit := run(context.Background(), []string{"-prior", prior, "-out", filepath.Join(directory, "catalog.json")}, &fakeClock{now: fixtureNow}, github, failingWriter{}, &stderr); exit != 1 ||
		!strings.Contains(stderr.String(), "write report") {
		t.Fatalf("broken stdout: exit = %d, stderr = %q", exit, &stderr)
	}
}

func TestRunHelp(t *testing.T) {
	var out, diag bytes.Buffer
	if code := run(context.Background(), []string{"--help"}, nil, nil, &out, &diag); code != 0 || !strings.Contains(diag.String(), "acr-catalog (-prior FILE | -bootstrap) -out FILE") || !strings.Contains(diag.String(), "read-only token for public repositories") || !strings.Contains(diag.String(), "acr-catalog -prior catalog.json -out next.json") || !strings.Contains(diag.String(), "skipped") {
		t.Fatalf("help returned %d, %q", code, &diag)
	}
}

func TestRunBootstrapsOnlyWhenAsked(t *testing.T) {
	t.Setenv(tokenVariable, "github_pat_fixture")
	github := &publicGitHub{}
	directory := t.TempDir()
	out := filepath.Join(directory, "catalog.json")
	var stdout, stderr bytes.Buffer

	if exit := run(context.Background(), []string{"-bootstrap", "-out", out}, &fakeClock{now: fixtureNow}, github, &stdout, &stderr); exit != 0 {
		t.Fatalf("exit = %d, stderr = %s", exit, &stderr)
	}

	file, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if value, err := catalog.Decode(file); err != nil || len(value.Plugins) != 0 || value.GeneratedAt != "2025-12-24T03:17:00Z" {
		t.Fatalf("bootstrap catalog = %#v, %v", value, err)
	}
	if !strings.Contains(stdout.String(), "partial=false\n") || !strings.Contains(stdout.String(), "requests.search=2\n") {
		t.Fatalf("report = %s", &stdout)
	}
}

func TestRunRejectsIncompleteUsage(t *testing.T) {
	for name, args := range map[string][]string{
		"ambiguous start":       {"-prior", "prior.json", "-bootstrap", "-out", "catalog.json"},
		"bootstrap without out": {"-bootstrap"},
		"parse":                 {"-unknown"},
		"missing prior":         {"-out", "catalog.json"},
		"check and refresh":     {"-check", "prior.json", "-bootstrap", "-out", "catalog.json"},
		"empty check path":      {"-check", "", "-bootstrap", "-out", "catalog.json"},
		"missing out":           {"-prior", "prior.json"},
		"extra argument":        {"-prior", "prior.json", "-out", "catalog.json", "extra"},
	} {
		t.Run(name, func(t *testing.T) {
			github := &publicGitHub{}
			var stdout, stderr bytes.Buffer
			if exit := run(context.Background(), args, &fakeClock{now: fixtureNow}, github, &stdout, &stderr); exit != 2 || stderr.Len() == 0 || stdout.Len() != 0 || len(github.requests) != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q requests=%v", exit, &stdout, &stderr, github.requests)
			}
		})
	}
}

func TestMainExitStatus(t *testing.T) {
	if args, child := os.LookupEnv("ACR_TEST_CATALOG_ARGS"); child {
		os.Args = append([]string{"acr-catalog"}, strings.Split(args, "\n")...)
		synctest.Test(t, func(t *testing.T) { main() }) // Process clock starts in 2000.
		return
	}
	dir := t.TempDir()
	prior := writePrior(t, dir, `{"schema_version":1,"generated_at":"2025-12-24T03:17:00Z","partial":true,"plugins":[]}`+"\n")
	out := filepath.Join(dir, "catalog.json")
	for _, tc := range []struct {
		args       []string
		status     int
		diagnostic string
	}{
		{[]string{"-unknown"}, 2, "flag"},
		{[]string{"-prior", prior, "-out", out}, 1, "clock"},
	} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMainExitStatus$")
		cmd.Env = append(os.Environ(), "ACR_TEST_CATALOG_ARGS="+strings.Join(tc.args, "\n"))
		output, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != tc.status || !strings.Contains(string(output), tc.diagnostic) || strings.Contains(string(output), "retry") {
			t.Fatalf("args=%v err=%v output=%s", tc.args, err, output)
		}
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clock failure published output: %v", err)
	}
}

func TestWriteAtomicReplacesFile(t *testing.T) {
	dir := t.TempDir()
	target := writePrior(t, dir, "old")
	link := filepath.Join(dir, "old.json")
	if err := os.Link(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(target, []byte("new")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{target: "new", link: "old"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("read %s = %q, %v", path, got, err)
		}
	}
}

func TestWriteAtomicCleansUpFailedRename(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "destination")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(target, []byte("new")); err == nil {
		t.Fatal("replaced destination directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "destination" {
		t.Fatalf("after failed rename: %v, %v", entries, err)
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("stdout closed") }

func TestFuturePriorExplainsClockBeforeCrawl(t *testing.T) {
	directory := t.TempDir()
	prior := writePrior(t, directory, `{"schema_version":1,"generated_at":"2025-12-24T03:17:00Z","partial":false,"plugins":[]}`+"\n")
	out := filepath.Join(directory, "next.json")
	github := &publicGitHub{}
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"-prior", prior, "-out", out}, &fakeClock{now: fixtureNow.Add(-time.Hour)}, github, &stdout, &stderr)
	if code != 1 || len(github.requests) != 0 || !strings.Contains(stderr.String(), out) || !strings.Contains(stderr.String(), "generated_at") || strings.Contains(strings.ReplaceAll(strings.ReplaceAll(stderr.String(), prior, ""), out, ""), "live") {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
}

type offlineTransport struct{}

func (offlineTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("offline")
}

func TestBootstrapRefreshFailureNamesOnlyDestination(t *testing.T) {
	t.Setenv(tokenVariable, "github_pat_fixture")
	output := filepath.Join(t.TempDir(), "next.json")
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"-bootstrap", "-out", output}, &fakeClock{now: fixtureNow}, offlineTransport{}, &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), output) || !strings.Contains(stderr.String(), "rate limit") || strings.Contains(stderr.String(), "\"\"") {
		t.Fatalf("exit=%d %s", code, &stderr)
	}
}
