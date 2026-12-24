package catalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRefreshDiscoversProducersAndConsumerDependencies(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	multi := github.repository("owner/multi", 10)
	github.publish(multi, "1.0.0", []string{"", "alpha", "beta"})
	multi.files["plugins/x/y/agent-plugin.yaml"] = "present"
	app := github.repository("user/app", 20)
	app.files["agents.yaml"] = "schemaVersion: 2\ndependencies:\n" +
		"  - source: github:dep/one\n    requested: v0.9.0\n" +
		"  - source: github:dep/one\n    requested: latest\n" +
		"  - source: github:secret/private\n    requested: latest\n" +
		"  - source: vendor:team/kit\n    requested: local\n" +
		"  - source: github:owner/multi#alpha\n    requested: latest\n"
	github.publish(github.repository("dep/one", 30), "2.0.0", []string{""})
	secret := github.repository("secret/private", 40)
	secret.private, secret.visibility = true, "private"
	github.publish(secret, "1.0.0", []string{""})
	github.addSearch(producerQuery, 7,
		hit("owner/multi", 10, "agent-plugin.yaml", false),
		hit("owner/multi", 10, "plugins/alpha/agent-plugin.yaml", false),
		hit("owner/multi", 10, "plugins/beta/agent-plugin.yaml", false),
		hit("owner/multi", 10, "plugins/x/y/agent-plugin.yaml", false),
		hit("owner/multi", 10, "docs/agent-plugin.yaml", false),
		hit("owner/multi", 10, "agent-plugin.yaml", false),
		hit("hidden/repo", 50, "agent-plugin.yaml", true),
	)
	github.addSearch(consumerQuery, 1, hit("user/app", 20, "agents.yaml", false))

	value, report := refresh(t, emptyCatalog(), testOptions(github, clock))

	want := []string{"github:dep/one", "github:owner/multi", "github:owner/multi#alpha", "github:owner/multi#beta"}
	if !slices.Equal(sources(value), want) || value.Partial {
		t.Fatalf("sources = %v partial=%t, want %v complete", sources(value), value.Partial, want)
	}
	root, _ := find(value, "github:owner/multi")
	if root.RepositoryID != "10" || root.Version != "1.0.0" || root.Tag != "v1.0.0" || root.CheckedAt != formatUTC(fixtureNow) ||
		root.Description != "Finds facts." || !slices.Equal(root.Skills, []string{"helper"}) || !slices.Equal(root.Rules, []string{"guide"}) {
		t.Fatalf("root row = %#v", root)
	}
	if got := github.count("owner/multi/legacy.tar.gz"); got != 1 {
		t.Fatalf("selectors of one repository downloaded its archive %d times, want 1", got)
	}
	if github.count("secret/private/contents") != 0 || github.count("secret/private/tarball") != 0 || github.count("hidden/repo") != 0 {
		t.Fatalf("crawler read private repository content: %v", github.requests)
	}
	for _, request := range github.requests {
		bearer := request.authorization == "Bearer crawl-token"
		if request.host == "api.github.com" != bearer {
			t.Fatalf("request to %s%s carried Authorization %q", request.host, request.path, request.authorization)
		}
	}
	for key := range report.Counts {
		for _, leaked := range []string{"secret", "private", "app", "crawl-token"} {
			if strings.Contains(key, leaked) {
				t.Fatalf("report key %q leaks %q", key, leaked)
			}
		}
	}
}

func TestRefreshResolvesTheTagNotASameNamedBranch(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	repository := github.repository("owner/plugin", 10)
	commit := github.publish(repository, "1.0.0", []string{""})
	branch := fixtureCommit("branch")
	repository.bareRefs["v1.0.0"] = branch
	repository.archives[branch] = archive(t, "owner/plugin", branch, packageFiles("", "owner/plugin", "1.0.0"))

	value := listed(t, github, clock, "owner/plugin", 10)

	if value.Plugins[0].Commit != commit {
		t.Fatalf("listed commit %s, want annotated tag commit %s", value.Plugins[0].Commit, commit)
	}
}

func TestRefreshSchedulesFullChecks(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	repository := github.repository("owner/plugin", 10)
	github.publish(repository, "1.0.0", []string{""})
	first := listed(t, github, clock, "owner/plugin", 10)

	clock.now = fixtureNow.Add(fullCheckEvery - time.Hour)
	unchanged, report := refresh(t, first, testOptions(github, clock))
	if github.count("legacy.tar.gz") != 0 || unchanged.Plugins[0].CheckedAt != first.Plugins[0].CheckedAt || report.Counts["unchanged"] != 1 {
		t.Fatalf("light check downloaded or advanced checked_at: %#v, %v", unchanged.Plugins[0], report.Counts)
	}

	clock.now = fixtureNow.Add(fullCheckEvery)
	start := clock.now
	due, _ := refresh(t, unchanged, testOptions(github, clock))
	if github.count("legacy.tar.gz") != 1 || due.Plugins[0].CheckedAt != formatUTC(start) {
		t.Fatalf("due row was not fully verified: %#v", due.Plugins[0])
	}

	github.resetRequests()
	clock.now = start.Add(time.Hour)
	start = clock.now
	commit := github.publish(repository, "1.1.0", []string{""})
	changed, _ := refresh(t, due, testOptions(github, clock))
	if row := changed.Plugins[0]; github.count("legacy.tar.gz") != 1 || row.Commit != commit || row.Version != "1.1.0" || row.CheckedAt != formatUTC(start) {
		t.Fatalf("changed release was not verified immediately: %#v", row)
	}
}

func TestRefreshTransitions(t *testing.T) {
	for _, test := range []struct {
		name    string
		change  func(*fakeGitHub, *fakeRepository)
		advance time.Duration
		want    func(Catalog) bool
		partial bool
	}{
		{"move", func(_ *fakeGitHub, r *fakeRepository) { r.fullName = "owner/renamed" }, time.Hour, empty, false},
		{"reuse", func(_ *fakeGitHub, r *fakeRepository) { r.id = 99 }, time.Hour, func(value Catalog) bool {
			return len(value.Plugins) == 1 && value.Plugins[0].RepositoryID == "99" && value.Plugins[0].CheckedAt == formatUTC(fixtureNow.Add(time.Hour))
		}, false},
		{"withdrawal", func(_ *fakeGitHub, r *fakeRepository) { delete(r.files, "agent-plugin.yaml") }, time.Hour, empty, false},
		{"nonpublic", func(_ *fakeGitHub, r *fakeRepository) { r.private, r.visibility = true, "private" }, time.Hour, empty, false},
		{"missing", func(g *fakeGitHub, _ *fakeRepository) { delete(g.repositories, "owner/plugin") }, time.Hour, empty, false},
		{"release removed", func(_ *fakeGitHub, r *fakeRepository) { r.release = nil }, time.Hour, empty, false},
		{"tag removed", func(_ *fakeGitHub, r *fakeRepository) { clear(r.tagRefs) }, time.Hour, empty, false},
		{"transient failure", func(_ *fakeGitHub, r *fakeRepository) { r.status["releases/latest"] = http.StatusBadGateway }, time.Hour, func(value Catalog) bool {
			return len(value.Plugins) == 1 && value.Plugins[0].CheckedAt == formatUTC(fixtureNow)
		}, true},
		{"expiry", func(_ *fakeGitHub, r *fakeRepository) { r.status["releases/latest"] = http.StatusBadGateway }, expireAfter, empty, true},
		{"invalid new release", func(g *fakeGitHub, r *fakeRepository) {
			commit := g.publish(r, "2.0.0", []string{""})
			r.archives[commit] = archive(g.t, "owner/plugin", commit, []file{{path: "agent-plugin.yaml", body: manifestYAML("owner/plugin", "2.0.0", "")}})
		}, time.Hour, empty, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			github := newFakeGitHub(t, clock)
			repository := github.repository("owner/plugin", 10)
			github.publish(repository, "1.0.0", []string{""})
			first := listed(t, github, clock, "owner/plugin", 10)
			test.change(github, repository)
			clock.now = fixtureNow.Add(test.advance)

			value, _ := refresh(t, first, testOptions(github, clock))

			if !test.want(value) || value.Partial != test.partial {
				t.Fatalf("after %s: %#v", test.name, value)
			}
		})
	}
}

func empty(value Catalog) bool { return len(value.Plugins) == 0 }

func TestRefreshMissingRepositoryNeedsTwoNotFound(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	github.publish(github.repository("owner/plugin", 10), "1.0.0", []string{""})
	first := listed(t, github, clock, "owner/plugin", 10)
	delete(github.repositories, "owner/plugin")

	refresh(t, first, testOptions(github, clock))

	if got := github.count("api.github.com/repos/owner/plugin"); got != 2 {
		t.Fatalf("missing repository identity read %d times, want 2", got)
	}
}

func TestRefreshProgressesAcrossPartialPasses(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	github.publish(github.repository("owner/one", 10), "1.0.0", []string{""})
	github.publish(github.repository("owner/two", 20), "1.0.0", []string{""})
	github.addSearch(producerQuery, 2, hit("owner/one", 10, "agent-plugin.yaml", false), hit("owner/two", 20, "agent-plugin.yaml", false))
	prior, _ := refresh(t, emptyCatalog(), testOptions(github, clock))
	delete(github.search, producerQuery)
	options := testOptions(github, clock)
	options.Limits.KnownSources = 1

	checked := map[string]bool{}
	for day := 1; day <= 2; day++ {
		github.resetRequests()
		clock.now = fixtureNow.Add(time.Duration(day) * 24 * time.Hour)
		next, report := refresh(t, prior, options)
		if !next.Partial || report.Counts["skipped"] != 1 || !slices.Equal(sources(next), sources(prior)) {
			t.Fatalf("day %d: partial=%t counts=%v sources=%v", day, next.Partial, report.Counts, sources(next))
		}
		for _, name := range []string{"owner/one", "owner/two"} {
			if github.count("api.github.com/repos/"+name+"/releases/latest") > 0 {
				checked[name] = true
			}
		}
		prior = next
	}
	if len(checked) != 2 {
		t.Fatalf("daily rotation checked only %v", checked)
	}
}

func TestRefreshStopsAtTheByteCap(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	filler := strings.Builder{}
	seed := sha256.Sum256([]byte("filler"))
	for filler.Len() < 200_000 {
		seed = sha256.Sum256(seed[:])
		filler.WriteString(hex.EncodeToString(seed[:]))
	}
	padding := file{path: "assets/padding.txt", body: filler.String()}
	github.publish(github.repository("owner/one", 10), "1.0.0", []string{""}, padding)
	github.publish(github.repository("owner/two", 20), "1.0.0", []string{""}, padding)
	github.addSearch(producerQuery, 2, hit("owner/one", 10, "agent-plugin.yaml", false), hit("owner/two", 20, "agent-plugin.yaml", false))
	options := testOptions(github, clock)
	options.Limits.Bytes = 150_000

	value, report := refresh(t, emptyCatalog(), options)

	if !slices.Equal(sources(value), []string{"github:owner/one"}) || !value.Partial || !slices.Contains(report.Alerts, "fetching stopped: download byte cap") {
		t.Fatalf("byte cap: sources=%v partial=%t alerts=%v", sources(value), value.Partial, report.Alerts)
	}
	if github.count("owner/two/legacy.tar.gz") > 1 {
		t.Fatal("crawler kept downloading after the byte cap")
	}
}

func TestRefreshExcludesInvalidPackagesAndNeverRunsHooks(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	sentinel := filepath.Join(t.TempDir(), "hook-ran")
	hooked := github.repository("owner/hooked", 10)
	github.publish(hooked, "1.0.0", []string{""})
	commit := hooked.tagRefs["v1.0.0"]
	hooked.archives[commit] = archive(t, "owner/hooked", commit, []file{
		{path: "agent-plugin.yaml", body: "schemaVersion: 2\nname: owner/hooked\nversion: 1.0.0\nos: [linux, darwin]\ndescription: |\n  Runs <script>alert(1)</script>\n  at start.\n" +
			"source:\n  repository: https://github.com/owner/hooked\nartifacts:\n  hooks:\n    - id: start\n      event: session-start\n      path: hooks/start.sh\n"},
		{path: "hooks/start.sh", body: "#!/bin/sh\ntouch '" + sentinel + "'\n", executable: true},
	})
	broken := github.repository("owner/broken", 20)
	commit = github.publish(broken, "1.0.0", []string{""})
	broken.archives[commit] = archive(t, "owner/broken", commit, []file{{path: "agent-plugin.yaml", body: manifestYAML("owner/broken", "1.0.0", "")}})
	github.addSearch(producerQuery, 2, hit("owner/hooked", 10, "agent-plugin.yaml", false), hit("owner/broken", 20, "agent-plugin.yaml", false))

	value, report := refresh(t, emptyCatalog(), testOptions(github, clock))

	row, ok := find(value, "github:owner/hooked")
	if !ok || len(value.Plugins) != 1 || !slices.Equal(row.Hooks, [][2]string{{"start", "session-start"}}) || !slices.Equal(row.OS, []string{"darwin", "linux"}) ||
		row.Description != "Runs <script>alert(1)</script> at start." || report.Counts["rejected.invalid"] != 1 {
		t.Fatalf("catalog = %#v, counts %v", value, report.Counts)
	}
	// Markup stays data: the website renders descriptions as text.
	contents, err := Encode(value)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := Decode(bytes.NewReader(contents)); err != nil || !reflect.DeepEqual(decoded, value) {
		t.Fatalf("catalog did not round-trip: %s %v", contents, err)
	}
	if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook sentinel exists: %v", err)
	}
}

func TestRefreshRebuildsReleaseAssetEndpoint(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	repository := github.repository("owner/plugin", 10)
	github.publish(repository, "1.0.0", []string{""})
	repository.release.Assets = []map[string]any{{"id": 7, "name": "acr-package.json", "url": "https://api.github.com/repos/evil/other/releases/assets/1"}}
	repository.assets[7] = []byte(`{"metadataVersion":2}`)

	github.addSearch(producerQuery, 1, hit("owner/plugin", 10, "agent-plugin.yaml", false))

	_, report := refresh(t, emptyCatalog(), testOptions(github, clock))

	if github.count("evil/other") != 0 || github.count("api.github.com/repos/owner/plugin/releases/assets/7") != 1 || report.Counts["warnings"] != 1 {
		t.Fatalf("asset requests %v, counts %v", github.requests, report.Counts)
	}
}

func TestRefreshFailsClosedWithoutAnExplicitToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-gh")
	t.Setenv("GITHUB_TOKEN", "ambient-github")
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	for name, provider := range map[string]func(context.Context) string{
		"nil":   nil,
		"empty": func(context.Context) string { return " " },
	} {
		options := testOptions(github, clock)
		options.Token = provider
		if _, _, err := Refresh(context.Background(), emptyCatalog(), options); !errors.Is(err, ErrCredentials) {
			t.Fatalf("%s provider: error = %v, want ErrCredentials", name, err)
		}
	}
	if len(github.requests) != 0 {
		t.Fatalf("missing token still reached the network: %v", github.requests)
	}
}

func TestRefreshStopsOnRejectedCredentials(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	repository := github.repository("owner/plugin", 10)
	github.publish(repository, "1.0.0", []string{""})
	first := listed(t, github, clock, "owner/plugin", 10)
	repository.status[""] = http.StatusUnauthorized

	if _, _, err := Refresh(context.Background(), first, testOptions(github, clock)); !errors.Is(err, ErrCredentials) {
		t.Fatalf("error = %v, want ErrCredentials", err)
	}
}

func TestRefreshWarnsOnFullCheckBacklog(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	repository := github.repository("owner/plugin", 10)
	github.publish(repository, "1.0.0", []string{""})
	first := listed(t, github, clock, "owner/plugin", 10)
	repository.status["releases/latest"] = http.StatusBadGateway
	clock.now = fixtureNow.Add(fullCheckEvery)

	_, report := refresh(t, first, testOptions(github, clock))

	if !slices.ContainsFunc(report.Alerts, func(alert string) bool { return strings.HasPrefix(alert, "full-check backlog") }) {
		t.Fatalf("alerts = %v, want backlog warning at zero progress", report.Alerts)
	}
}

func TestRefreshStopsOnCredentialRejectionDuringDiscovery(t *testing.T) {
	for name, reject := range map[string]func(*fakeGitHub, *fakeRepository){
		"first search page":  func(g *fakeGitHub, _ *fakeRepository) { g.searchStatus = map[int]int{1: http.StatusUnauthorized} },
		"second search page": func(g *fakeGitHub, _ *fakeRepository) { g.searchStatus = map[int]int{2: http.StatusUnauthorized} },
		"consumer file":      func(_ *fakeGitHub, app *fakeRepository) { app.status["contents/agents.yaml"] = http.StatusUnauthorized },
	} {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			github := newFakeGitHub(t, clock)
			app := github.repository("user/app", 20)
			app.files["agents.yaml"] = "dependencies:\n  - source: github:dep/one\n"
			github.addSearch(consumerQuery, 150, hit("user/app", 20, "agents.yaml", false))
			reject(github, app)

			if _, _, err := Refresh(context.Background(), emptyCatalog(), testOptions(github, clock)); !errors.Is(err, ErrCredentials) {
				t.Fatalf("error = %v, want ErrCredentials and no snapshot", err)
			}
		})
	}
}

func TestRefreshMarksIncompleteConsumerReadsPartial(t *testing.T) {
	for name, limit := range map[string]func(*Options, *fakeRepository){
		"transient read":      func(_ *Options, app *fakeRepository) { app.status["contents/agents.yaml"] = http.StatusBadGateway },
		"oversized file":      func(options *Options, _ *fakeRepository) { options.Limits.ConsumerFileBytes = 16 },
		"per-file source cap": func(options *Options, _ *fakeRepository) { options.Limits.LeadsPerFile = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			github := newFakeGitHub(t, clock)
			app := github.repository("user/app", 20)
			app.files["agents.yaml"] = "dependencies:\n  - source: github:dep/one\n  - source: github:dep/two\n"
			github.publish(github.repository("dep/one", 30), "1.0.0", []string{""})
			github.publish(github.repository("dep/two", 40), "1.0.0", []string{""})
			github.addSearch(consumerQuery, 1, hit("user/app", 20, "agents.yaml", false))
			options := testOptions(github, clock)
			limit(&options, app)

			value, _ := refresh(t, emptyCatalog(), options)

			if !value.Partial {
				t.Fatalf("incomplete consumer read published partial=false: %v", sources(value))
			}
		})
	}
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	app := github.repository("user/app", 20)
	app.files["agents.yaml"] = "dependencies:\n  - source: github:dep/one\n"
	github.publish(github.repository("dep/one", 30), "1.0.0", []string{""})
	github.addSearch(consumerQuery, 1, hit("user/app", 20, "agents.yaml", false))
	options := testOptions(github, clock)
	options.Limits.LeadsPerFile = 1
	if value, _ := refresh(t, emptyCatalog(), options); value.Partial || !slices.Equal(sources(value), []string{"github:dep/one"}) {
		t.Fatalf("a file exactly at the cap was marked partial: %#v", value)
	}
}

func TestRefreshRechecksRepositoryLargerThanKnownSources(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t, clock)
	big := github.repository("owner/big", 10)
	github.publish(big, "1.0.0", []string{"a", "b", "c", "d", "e"})
	var hits []searchHit
	for _, root := range []string{"a", "b", "c", "d", "e"} {
		hits = append(hits, hit("owner/big", 10, "plugins/"+root+"/agent-plugin.yaml", false))
	}
	github.addSearch(producerQuery, len(hits), hits...)
	options := testOptions(github, clock)
	options.Limits.KnownSources = 2
	prior, _ := refresh(t, emptyCatalog(), options)
	delete(github.search, producerQuery)
	if len(prior.Plugins) != 5 {
		t.Fatalf("seed listed %v", sources(prior))
	}

	for day := 1; day <= 10; day++ {
		github.resetRequests()
		clock.now = fixtureNow.Add(time.Duration(day) * 24 * time.Hour)
		next, report := refresh(t, prior, options)
		if len(next.Plugins) != 5 || report.Counts["expired"] != 0 || github.count("api.github.com/repos/owner/big/") == 0 {
			t.Fatalf("day %d: rows=%v counts=%v", day, sources(next), report.Counts)
		}
		prior = next
	}
	for _, row := range prior.Plugins {
		if clock.now.Sub(parseTime(t, row.CheckedAt)) >= expireAfter {
			t.Fatalf("row %s was not rechecked: checked_at %s", row.Source, row.CheckedAt)
		}
	}
}

func parseTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}
