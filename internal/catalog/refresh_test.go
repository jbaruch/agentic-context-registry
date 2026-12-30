package catalog

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"testing/iotest"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

var fixtureNow = time.Date(2025, 12, 24, 3, 17, 0, 0, time.UTC)

type fakeClock struct {
	now     time.Time
	onSleep func()
}

func (clock *fakeClock) Now() time.Time { return clock.now }

func (clock *fakeClock) Sleep(_ context.Context, duration time.Duration) error {
	if clock.onSleep != nil {
		clock.onSleep()
	}
	clock.now = clock.now.Add(duration)
	return nil
}

func TestOpeningProbeUsesCoreHeaders(t *testing.T) {
	g := newFakeGitHub(t)
	o := testOptions(g, &fakeClock{now: fixtureNow})
	o.Limits.CoreCalls = 0
	o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := g.RoundTrip(req)
		if err == nil && req.URL.Path == "/rate_limit" {
			resp.Header = coreHeader(997, 3)
		}
		return resp, err
	})
	_, report := refresh(t, listedCatalog(10), o)
	if report.Counts["core.used"] != 3 || report.Counts["core.remaining"] != 997 {
		t.Fatalf("probe counts = %v", report.Counts)
	}
}

func TestOpeningThrottleReportsRetryAfter(t *testing.T) {
	o := testOptions(newFakeGitHub(t), &fakeClock{now: fixtureNow})
	o.Transport = respondWith(http.StatusTooManyRequests, http.Header{"Retry-After": {"120"}}, "")
	_, _, err := Refresh(context.Background(), listedCatalog(10), o)
	if err == nil || !strings.Contains(diagnostic.AdviceText(err), "retry after 120 seconds") {
		t.Fatalf("opening throttle = %v", err)
	}
}

func TestRefreshLightChecks(t *testing.T) {
	for _, test := range []struct {
		name    string
		change  func(*fakeGitHub, *fakeRepository)
		count   string
		listed  bool
		partial bool
	}{
		{"confirmed", func(*fakeGitHub, *fakeRepository) {}, "confirmed", true, false},
		{"move", func(_ *fakeGitHub, r *fakeRepository) { r.fullName = "owner/renamed" }, "removed.moved", false, false},
		{"withdrawal", func(_ *fakeGitHub, r *fakeRepository) { delete(r.files, "agent-plugin.yaml") }, "removed.withdrawn", false, false},
		{"symlinked manifest", func(_ *fakeGitHub, r *fakeRepository) {
			r.files["real.yaml"] = r.files["agent-plugin.yaml"]
			r.links["agent-plugin.yaml"] = "real.yaml"
		}, "removed.withdrawn", false, false},
		{"symlink to a file holding the link text", func(_ *fakeGitHub, r *fakeRepository) {
			// The link blob and its target have the same bytes, so the same sha.
			r.files["real.yaml"] = "real.yaml"
			r.links["agent-plugin.yaml"] = "real.yaml"
		}, "removed.withdrawn", false, false},
		{"submodule manifest", func(_ *fakeGitHub, r *fakeRepository) {
			delete(r.files, "agent-plugin.yaml")
			r.submodules["agent-plugin.yaml"] = true
		}, "removed.withdrawn", false, false},
		{"nonpublic", func(_ *fakeGitHub, r *fakeRepository) { r.private, r.visibility = true, "private" }, "removed.nonpublic", false, false},
		{"missing", func(g *fakeGitHub, _ *fakeRepository) { delete(g.repositories, "owner/plugin") }, "removed.missing", false, false},
		{"transient identity", func(_ *fakeGitHub, r *fakeRepository) { r.status[""] = http.StatusBadGateway }, "deferred", true, true},
		{"missing full name", func(_ *fakeGitHub, r *fakeRepository) { r.fullName = "" }, "deferred", true, true},
		{"missing entry path", func(_ *fakeGitHub, r *fakeRepository) { r.missingPath = true }, "deferred", true, true},
		{"missing tree", func(_ *fakeGitHub, r *fakeRepository) { r.missingTree = true }, "deferred", true, true},
		{"truncated tree", func(_ *fakeGitHub, r *fakeRepository) { r.truncated = true }, "deferred", true, true},
		{"transient manifest", func(_ *fakeGitHub, r *fakeRepository) {
			r.status["git/trees/HEAD"] = http.StatusBadGateway
		}, "deferred", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow.Add(time.Hour)}
			github := newFakeGitHub(t)
			test.change(github, github.repository("owner/plugin", 10))
			prior := listedCatalog(10, "github:owner/plugin")

			value, report := refresh(t, prior, testOptions(github, clock))

			_, listed := find(value, "github:owner/plugin")
			if report.Counts[test.count] != 1 || listed != test.listed || value.Partial != test.partial {
				t.Fatalf("listed=%t partial=%t counts=%v", listed, value.Partial, report.Counts)
			}
			if listed && value.Plugins[0].CheckedAt != prior.Plugins[0].CheckedAt {
				t.Fatalf("light check moved checked_at to %s", value.Plugins[0].CheckedAt)
			}
		})
	}
}

func TestRefreshDefersInvalidStars(t *testing.T) {
	for _, stars := range []any{nil, "7", -1, 0.5, int64(1 << 53)} {
		t.Run(fmt.Sprint(stars), func(t *testing.T) {
			g := newFakeGitHub(t)
			repo := g.repository("owner/plugin", 10)
			repo.stars = stars
			prior := listedCatalog(10, "github:owner/plugin")
			prior.Plugins[0].Stars = 15
			options := testOptions(g, &fakeClock{now: fixtureNow.Add(time.Hour)})
			next, report := refresh(t, prior, options)
			if !next.Partial || report.Counts["deferred"] != 1 || !reflect.DeepEqual(next.Plugins, prior.Plugins) {
				t.Fatalf("incomplete count changed listing: %#v, %v", next, report.Counts)
			}
			repo.stars = 0
			retried, _ := refresh(t, next, options)
			if len(retried.Plugins) != 1 || retried.Plugins[0].Stars != 0 {
				t.Fatalf("retry failed to record zero stars: %#v", retried.Plugins)
			}
		})
	}
}

func TestRefreshMissingRepositoryNeedsTwoNotFound(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)

	_, report := refresh(t, listedCatalog(10, "github:owner/plugin"), testOptions(github, clock))
	if report.PriorChecked != 1 {
		t.Errorf("checked %d after confirmed 404", report.PriorChecked)
	}

	if got := github.count("api.github.com/repos/owner/plugin"); got != 2 {
		t.Fatalf("missing repository identity read %d times, want 2", got)
	}
}

func TestRefreshSendsOnlyTheExplicitToken(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.repository("owner/plugin", 10, "beta")

	value, report := refresh(t, listedCatalog(10, "github:owner/plugin", "github:owner/plugin#beta"), testOptions(github, clock))

	if len(value.Plugins) != 2 || value.Partial || report.Counts["requests.core"] != 4 || report.Counts["requests.rate_limit"] != 1 || report.Counts["requests.search"] != 2 || len(github.requests) != 7 {
		t.Fatalf("plugins=%v partial=%t counts=%v requests=%v", sources(value), value.Partial, report.Counts, github.requests)
	}
	for _, request := range github.requests {
		if request.authorization != "Bearer crawl-token" {
			t.Fatalf("request to %s carried Authorization %q", request.path, request.authorization)
		}
	}
}

func TestRefreshFailsClosedWithoutAnExplicitToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-gh")
	t.Setenv("GITHUB_TOKEN", "ambient-github")
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.repository("owner/plugin", 10)
	for name, provider := range map[string]func(context.Context) string{
		"nil":   nil,
		"empty": func(context.Context) string { return " " },
	} {
		options := testOptions(github, clock)
		options.Token = provider
		_, _, err := Refresh(context.Background(), listedCatalog(10, "github:owner/plugin"), options)
		if !errors.Is(err, ErrCredentials) || !strings.Contains(diagnostic.AdviceText(err), "supply a read-only GitHub token") {
			t.Fatalf("%s provider: error = %v, want ErrCredentials with advice", name, err)
		}
	}
	if len(github.requests) != 0 {
		t.Fatalf("missing token still reached the network: %v", github.requests)
	}
}

func TestRefreshStopsOnRejectedCredentials(t *testing.T) {
	for _, route := range []string{"rate_limit", "", "git/trees/HEAD"} {
		clock := &fakeClock{now: fixtureNow}
		github := newFakeGitHub(t)
		if route == "rate_limit" {
			github.rateStatus = http.StatusUnauthorized
		}
		github.repository("owner/plugin", 10).status[route] = http.StatusUnauthorized

		if _, _, err := Refresh(context.Background(), listedCatalog(10, "github:owner/plugin"), testOptions(github, clock)); !errors.Is(err, ErrCredentials) {
			t.Fatalf("401 on %q: error = %v, want ErrCredentials", route, err)
		}
	}
}

func TestRefreshRetriesMissingReleaseArchive(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	repository := github.repository("owner/plugin", 10)
	commit := github.publish(repository, "2.0.0", []string{""})
	archive := repository.archives[commit]
	delete(repository.archives, commit) // codeload returns 404 after the archive API redirects.
	options := testOptions(github, clock)
	prior := listedCatalog(10, "github:owner/plugin")

	next, report := refresh(t, prior, options)
	if !next.Partial || report.Counts["deferred"] != 1 || !reflect.DeepEqual(next.Plugins, prior.Plugins) {
		t.Fatalf("after codeload 404: rows=%v counts=%v", next.Plugins, report.Counts)
	}

	repository.archives[commit] = archive
	retried, report := refresh(t, next, options)
	row, ok := find(retried, prior.Plugins[0].Source)
	if !ok || row.Commit != commit || report.Counts["verified"] != 1 {
		t.Fatalf("after archive recovery: row=%+v counts=%v", row, report.Counts)
	}
}

func TestRefreshRetriesDiscoveredSelectorAfterArchive404(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	repository := github.repository("owner/multi", 10, "beta")
	github.addSearch(producerQuery, 1, hit("owner/multi", 10, "plugins/beta/agent-plugin.yaml", false))
	commit := repository.tagRefs[repository.release.Tag]
	archive := repository.archives[commit]
	delete(repository.archives, commit)
	options := testOptions(github, clock)

	next, report := refresh(t, emptyCatalog(), options)
	if !next.Partial || len(next.Plugins) != 0 || report.Counts["deferred.leads"] != 1 {
		t.Fatalf("after archive 404: rows=%v partial=%v counts=%v", sources(next), next.Partial, report.Counts)
	}

	clock.now = fixtureNow.Add(24 * time.Hour)
	repository.archives[commit] = archive
	retried, report := refresh(t, next, options)
	row, ok := find(retried, "github:owner/multi#beta")
	if !ok || row.Commit != commit || report.Counts["admitted"] != 1 {
		t.Fatalf("after archive recovery: row=%+v counts=%v", row, report.Counts)
	}
}

func TestFailedArchiveLeavesAllowanceForNextDueRow(t *testing.T) {
	g := newFakeGitHub(t)
	multi := g.repository("owner/multi", 10, "alpha")
	g.publish(multi, "2.0.0", []string{"", "alpha"})
	g.repository("owner/other", 20)
	prior := listedCatalog(10, "github:owner/multi", "github:owner/multi#alpha")
	prior.Plugins[0].CheckedAt = formatUTC(fixtureNow.Add(-fullCheckEvery - time.Hour))
	other := listedCatalog(20, "github:owner/other").Plugins[0]
	other.CheckedAt = formatUTC(fixtureNow.Add(-fullCheckEvery))
	prior.Plugins = append(prior.Plugins, other)
	o := testOptions(g, &fakeClock{now: fixtureNow})
	o.Limits.CoreCalls = 10 // identity, tree, release, commit and archive for each repository
	o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := g.RoundTrip(req)
		if err == nil && req.URL.Host == "codeload.github.com" && strings.HasPrefix(req.URL.Path, "/owner/multi/") {
			resp.Body.Close()
			resp.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
		}
		return resp, err
	})
	next, report := refresh(t, prior, o)
	verified, ok := find(next, other.Source)
	if !ok || verified.CheckedAt != formatUTC(fixtureNow) || report.Counts["deferred"] != 2 || g.count("owner/multi/tarball/") != 1 {
		t.Fatalf("due row=%+v counts=%v requests=%v", verified, report.Counts, g.requests)
	}
}

func TestRefreshGivesOnlySlotToDueSource(t *testing.T) {
	// fixtureNow is an even UTC day, so rotation leaves "a" ahead of "b".
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.repository("owner/a", 10)
	github.repository("owner/b", 20)
	prior := listedCatalog(10, "github:owner/a")
	due := listedCatalog(20, "github:owner/b").Plugins[0]
	due.CheckedAt = formatUTC(clock.now.Add(-fullCheckEvery))
	prior.Plugins = append(prior.Plugins, due)
	options := testOptions(github, clock)
	options.Limits.KnownSources = 1

	next, report := refresh(t, prior, options)
	row, ok := find(next, due.Source)
	if !ok || row.CheckedAt != formatUTC(fixtureNow) || report.Counts["skipped"] != 1 {
		t.Fatalf("due source after refresh = %+v, counts = %v", row, report.Counts)
	}
}

func TestCompareKnownStrictWeakOrdering(t *testing.T) {
	// Matching ordered equivalence classes for every pair implies both
	// transitivity of precedence and transitivity of equivalence.
	classes := [][]string{{"oldest"}, {"due", "also due"}, {"just fresh", "newest"}}
	ages := map[string]time.Duration{
		"oldest": fullCheckEvery + time.Hour, "due": fullCheckEvery,
		"also due": fullCheckEvery, "just fresh": fullCheckEvery - time.Second, "newest": 0,
	}
	c := crawler{now: fixtureNow, prior: map[string]Plugin{}}
	for key, age := range ages {
		c.prior[key] = Plugin{CheckedAt: formatUTC(fixtureNow.Add(-age))}
	}
	for i, left := range classes {
		for j, right := range classes {
			for _, a := range left {
				for _, b := range right {
					if got := cmp.Compare(c.compareKnown(a, b), 0); got != cmp.Compare(i, j) {
						t.Errorf("compareKnown(%q, %q) sign = %d, want %d", a, b, got, cmp.Compare(i, j))
					}
				}
			}
		}
	}
}

func TestRefreshRotatesKnownSourcesAcrossPasses(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	slugs := []string{"a", "b", "c", "d", "e"}
	// Withdraw all six manifests so the rows removed reveal which slots ran.
	github.repository("owner/big", 10)
	delete(github.repository("owner/small", 20).files, "agent-plugin.yaml")
	var listed []string
	for _, slug := range slugs {
		listed = append(listed, "github:owner/big#"+slug)
	}
	prior := listedCatalog(10, listed...)
	prior.Plugins = append(prior.Plugins, listedCatalog(20, "github:owner/small").Plugins...)
	options := testOptions(github, clock)
	options.Limits.KnownSources = 2

	checked := map[string]bool{}
	for day := 1; day <= 5; day++ {
		clock.now = fixtureNow.Add(time.Duration(day) * 24 * time.Hour)
		next, report := refresh(t, prior, options)
		if !next.Partial || len(next.Plugins) != 4 || report.Counts["removed.withdrawn"] != 2 {
			t.Fatalf("day %d: partial=%t rows=%v counts=%v", day, next.Partial, sources(next), report.Counts)
		}
		for _, plugin := range prior.Plugins {
			if _, listed := find(next, plugin.Source); !listed {
				checked[plugin.Source] = true
			}
		}
	}
	for _, plugin := range prior.Plugins {
		if !checked[plugin.Source] {
			t.Errorf("source %s was never checked", plugin.Source)
		}
	}
}

func TestRefreshStopsWhenTheTokenIsSpentElsewhere(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	var listed []string
	for _, name := range []string{"owner/a", "owner/b", "owner/c", "owner/d"} {
		github.repository(name, 10)
		listed = append(listed, "github:"+name)
	}
	// A new quota window opens as the pass starts, and something else
	// spends 50 calls of the crawler's token alongside its first one.
	github.core = quota{Remaining: 450, Reset: fixtureNow.Add(time.Hour).Unix()}
	github.outsidePerCall = 50

	value, report := refresh(t, listedCatalog(10, listed...), testOptions(github, clock))

	if report.Counts["core.affordable"] != 350 || github.count("/repos/") != 1 || !value.Partial || len(value.Plugins) != 4 ||
		report.Counts["deferred"] != 1 || report.Counts["skipped"] != 3 {
		t.Fatalf("counts=%v requests=%v partial=%t", report.Counts, github.requests, value.Partial)
	}
	if !slices.ContainsFunc(report.Alerts, func(alert string) bool { return strings.HasPrefix(alert, "core quota projected to run out at ") }) ||
		!slices.ContainsFunc(report.Alerts, func(alert string) bool { return strings.HasPrefix(alert, "fetching stopped: core quota headroom; ") }) {
		t.Fatalf("alerts = %v", report.Alerts)
	}
}

const overflowAlert = "snapshot size limit omitted rows; they stay unlisted until found again: if overflow recurs, raise maxBytes in internal/catalog and catalog-json.md"

func TestRefreshAlertsWhenRowsOverflow(t *testing.T) {
	github := newFakeGitHub(t)
	prior := listedCatalog(42)
	for _, name := range []string{"owner/a", "owner/b", "owner/c"} {
		github.repository(name, 42)
		row := validRow("github:" + name)
		row.CheckedAt = formatUTC(fixtureNow)
		for index := range 15_000 {
			row.Skills = append(row.Skills, fmt.Sprintf("skill-%05d", index))
		}
		prior.Plugins = append(prior.Plugins, row)
	}

	next, report := refresh(t, prior, testOptions(github, &fakeClock{now: fixtureNow}))

	if len(next.Plugins) != 2 || !next.Partial || report.Counts["overflow"] != 1 || !slices.Contains(report.Alerts, overflowAlert) {
		t.Fatalf("kept %v partial=%t report=%#v", sources(next), next.Partial, report)
	}

	github.addSearch(producerQuery, 1, hit("owner/c", 42, "agent-plugin.yaml", false))
	following, report := refresh(t, next, testOptions(github, &fakeClock{now: fixtureNow.Add(time.Hour)}))
	if following.Partial || len(following.Plugins) != 3 || report.Counts["admitted"] != 1 || report.Counts["overflow"] != 0 {
		t.Fatalf("after overflow: rows=%v partial=%t counts=%v", sources(following), following.Partial, report.Counts)
	}
}

func TestRefreshPublishesEmptyCatalogComplete(t *testing.T) {
	github := newFakeGitHub(t)

	next, _ := refresh(t, listedCatalog(1), testOptions(github, &fakeClock{now: fixtureNow}))

	if next.Partial || len(next.Plugins) != 0 || github.count("/repos/") != 0 {
		t.Fatalf("Refresh() = %#v, requests %v", next, github.requests)
	}
}

func TestRefreshKeepsExactLimitPartialRow(t *testing.T) {
	github := newFakeGitHub(t)
	github.repository("owner/a", 42).status[""] = http.StatusBadGateway
	prior := catalogOfSize(t, 500_000, 1)
	next, report := refresh(t, prior, testOptions(github, &fakeClock{now: fixtureNow}))
	if !next.Partial || len(next.Plugins) != 1 || report.Counts["overflow"] != 0 {
		t.Fatalf("rows=%d partial=%t report=%#v", len(next.Plugins), next.Partial, report)
	}
}

func TestRefreshDiscoversProducersAndConsumerDependencies(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	multi := github.repository("owner/multi", 10)
	multi.stars = 1234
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
	for _, plugin := range value.Plugins {
		if plugin.RepositoryID == "10" && plugin.Stars != 1234 {
			t.Errorf("%s has %d stars, want 1234", plugin.Source, plugin.Stars)
		}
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

func TestRefreshStopsOnCredentialRejectionDuringDiscovery(t *testing.T) {
	for name, reject := range map[string]func(*fakeGitHub, *fakeRepository){
		"first search page":  func(g *fakeGitHub, _ *fakeRepository) { g.searchStatus = map[int]int{1: http.StatusUnauthorized} },
		"second search page": func(g *fakeGitHub, _ *fakeRepository) { g.searchStatus = map[int]int{2: http.StatusUnauthorized} },
		"consumer file":      func(_ *fakeGitHub, app *fakeRepository) { app.status["contents/agents.yaml"] = http.StatusUnauthorized },
	} {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			github := newFakeGitHub(t)
			app := github.repository("user/app", 20)
			app.files["agents.yaml"] = "dependencies:\n  - source: github:dep/one\n"
			for range 101 {
				github.addSearch(consumerQuery, 101, hit("user/app", 20, "agents.yaml", false))
			}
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
			github := newFakeGitHub(t)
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
	github := newFakeGitHub(t)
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

func TestRefreshSkipsDiscoveryWithoutVerificationCapacity(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.publish(github.repository("dep/one", 30), "1.0.0", []string{""})
	github.addSearch(producerQuery, 1, hit("dep/one", 30, "agent-plugin.yaml", false))
	// Four affordable core calls cannot admit a new source.
	github.core = quota{Remaining: 104, Reset: fixtureNow.Add(time.Hour).Unix()}

	value, report := refresh(t, emptyCatalog(), testOptions(github, clock))

	if github.count("/search/") != 0 || !value.Partial || len(value.Plugins) != 0 || report.Counts["skipped.discovery"] != 1 {
		t.Fatalf("partial=%t counts=%v requests=%v", value.Partial, report.Counts, github.requests)
	}
}

func TestRefreshReservesVerificationBeforeConsumerReads(t *testing.T) {
	for name, test := range map[string]struct {
		affordable int
		listed     bool
	}{
		// Seven calls cover one producer, but no consumer read.
		"seven calls skip the consumer page": {7, false},
		// Three consumer calls plus seven verification calls fit exactly.
		"ten calls list the lead": {10, true},
	} {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			github := newFakeGitHub(t)
			app := github.repository("user/app", 20)
			app.files["agents.yaml"] = "dependencies:\n  - source: github:dep/one\n"
			github.publish(github.repository("dep/one", 30), "1.0.0", []string{""})
			github.addSearch(consumerQuery, 1, hit("user/app", 20, "agents.yaml", false))
			// A near reset lets the few affordable calls go at the window pace.
			github.core = quota{Remaining: 100 + test.affordable, Reset: fixtureNow.Add(5 * time.Minute).Unix()}

			value, report := refresh(t, emptyCatalog(), testOptions(github, clock))

			if test.listed {
				if !slices.Equal(sources(value), []string{"github:dep/one"}) {
					t.Fatalf("sources = %v counts = %v", sources(value), report.Counts)
				}
				return
			}
			if github.count("/search/") != 1 || github.count("user/app") != 0 || !value.Partial || len(value.Plugins) != 0 || report.Counts["skipped.consumer"] != 1 {
				t.Fatalf("partial=%t counts=%v requests=%v", value.Partial, report.Counts, github.requests)
			}
		})
	}
}

func TestRefreshSharesReservationAcrossSelectors(t *testing.T) {
	// Seven calls cover both selectors. Including the root reserves one fallback read.
	for allowance, want := range map[int]int{7: 2, 8: 3} {
		t.Run(fmt.Sprintf("allowance=%d", allowance), func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			github := newFakeGitHub(t)
			multi := github.repository("owner/multi", 10)
			github.publish(multi, "1.0.0", []string{"", "alpha", "beta"})
			github.addSearch(producerQuery, 3,
				hit("owner/multi", 10, "agent-plugin.yaml", false),
				hit("owner/multi", 10, "plugins/alpha/agent-plugin.yaml", false),
				hit("owner/multi", 10, "plugins/beta/agent-plugin.yaml", false),
			)
			github.addSearch(consumerQuery, 1, hit("user/app", 20, "agents.yaml", false))
			github.core = quota{Remaining: 100 + allowance, Reset: fixtureNow.Add(5 * time.Minute).Unix()}

			value, report := refresh(t, emptyCatalog(), testOptions(github, clock))

			if len(value.Plugins) != want || report.Counts["admitted"] != want || !value.Partial || report.Counts["skipped"] != 3-want {
				t.Fatalf("sources=%v partial=%t counts=%v", sources(value), value.Partial, report.Counts)
			}
			if github.count("/search/") != 1 || github.count("git/trees/HEAD") != 1 {
				t.Fatalf("spent on results that could not land: %v", github.requests)
			}
		})
	}
}

func TestRefreshStopsReadingOnceLeadsAreFull(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.publish(github.repository("dep/one", 30), "1.0.0", []string{""})
	github.addSearch(producerQuery, 1, hit("dep/one", 30, "agent-plugin.yaml", false))
	github.addSearch(consumerQuery, 1, hit("user/app", 20, "agents.yaml", false))
	options := testOptions(github, clock)
	options.Limits.NewSources = 1

	value, _ := refresh(t, emptyCatalog(), options)

	if github.count("/search/") != 1 || !value.Partial || !slices.Equal(sources(value), []string{"github:dep/one"}) {
		t.Fatalf("searches=%d partial=%t sources=%v", github.count("/search/"), value.Partial, sources(value))
	}
}

func TestRefreshSkipsALeadGroupOtherJobsLeftNoRoomFor(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	multi := github.repository("owner/multi", 10)
	github.publish(multi, "1.0.0", []string{"", "alpha", "beta"})
	one := github.repository("user/one", 20)
	one.files["agents.yaml"] = "dependencies:\n  - source: github:owner/multi\n  - source: github:owner/multi#alpha\n  - source: github:owner/multi#beta\n"
	two := github.repository("user/two", 21)
	two.files["agents.yaml"] = one.files["agents.yaml"]
	github.addSearch(consumerQuery, 2, hit("user/one", 20, "agents.yaml", false), hit("user/two", 21, "agents.yaml", false))
	// The group is admitted after the first file, but outside use of the
	// token spends five calls per crawler call while the second file is read.
	github.core = quota{Remaining: 131, Reset: fixtureNow.Add(5 * time.Minute).Unix()}
	options := testOptions(github, clock)
	options.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := github.RoundTrip(req)
		if strings.HasSuffix(req.URL.Path, "/contents/agents.yaml") {
			github.outsidePerCall = 5
		}
		return resp, err
	})

	value, report := refresh(t, emptyCatalog(), options)

	if github.count("owner/multi") != 0 || !value.Partial || report.Counts["skipped"] != 3 || report.Counts["leads"] != 3 {
		t.Fatalf("partial=%t counts=%v requests=%v", value.Partial, report.Counts, github.requests)
	}
}

func TestRefreshStopsSearchingWhenNoLeadCouldLand(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.publish(github.repository("dep/one", 30), "1.0.0", []string{""})
	app := github.repository("user/app", 20)
	app.files["agents.yaml"] = "dependencies:\n  - source: github:dep/two\n"
	github.addSearch(producerQuery, 1, hit("dep/one", 30, "agent-plugin.yaml", false))
	github.addSearch(consumerQuery, 1, hit("user/app", 20, "agents.yaml", false))
	options := testOptions(github, clock)
	// Ten core calls are 4 s apart. One verification fits a 28 s pass from
	// its start, but the queued one and another do not fit after the 7 s
	// wait for a second search.
	options.Limits.CoreCalls, options.Limits.Window, options.Limits.SearchGap = 10, 28*time.Second, 7*time.Second

	value, report := refresh(t, emptyCatalog(), options)

	if github.count("/search/") != 1 || !value.Partial || !slices.Equal(sources(value), []string{"github:dep/one"}) {
		t.Fatalf("searches=%d partial=%t sources=%v counts=%v", github.count("/search/"), value.Partial, sources(value), report.Counts)
	}
}

func TestRefreshResolvesTheTagNotASameNamedBranch(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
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

func TestRefreshVerifiesTheReleasedManifest(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.publish(github.repository("owner/multi", 10, "alpha"), "1.0.0", []string{"", "alpha"})

	value, report := refresh(t, listedCatalog(10, "github:owner/multi", "github:owner/multi#alpha"), testOptions(github, clock))

	root, _ := find(value, "github:owner/multi")
	if root.SchemaVersion != 1 || root.RepositoryID != "10" || root.Version != "1.0.0" || root.Tag != "v1.0.0" || root.CheckedAt != formatUTC(fixtureNow) ||
		root.Description != "Finds facts." || !slices.Equal(root.Skills, []string{"helper"}) || !slices.Equal(root.Rules, []string{"guide"}) || report.Counts["verified"] != 2 {
		t.Fatalf("root row = %#v, counts %v", root, report.Counts)
	}
	if got := github.count("owner/multi/legacy.tar.gz"); got != 1 {
		t.Fatalf("selectors of one repository downloaded its archive %d times, want 1", got)
	}
	for _, request := range github.requests {
		bearer := request.authorization == "Bearer crawl-token"
		if request.host == "api.github.com" != bearer {
			t.Fatalf("request to %s%s carried Authorization %q", request.host, request.path, request.authorization)
		}
	}
}

func TestRefreshSharesStarsWithSkippedSibling(t *testing.T) {
	github := newFakeGitHub(t)
	repo := github.repository("owner/multi", 10)
	github.publish(repo, "1.0.0", []string{"", "alpha"})
	options := testOptions(github, &fakeClock{now: fixtureNow})
	prior, _ := refresh(t, listedCatalog(10, "github:owner/multi", "github:owner/multi#alpha"), options)

	repo.stars = 25
	options.Limits.KnownSources = 1
	next, report := refresh(t, prior, options)
	if report.PriorChecked != 1 || len(next.Plugins) != 2 || report.Counts["unchanged"] != 1 || report.Counts["skipped"] != 1 {
		t.Fatalf("checked %d, sources = %v, counts = %v", report.PriorChecked, sources(next), report.Counts)
	}
	for _, plugin := range next.Plugins {
		if plugin.Stars != 25 {
			t.Errorf("%s has %d stars, want 25", plugin.Source, plugin.Stars)
		}
	}
}

func TestRefreshSchedulesFullChecks(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	repository := github.repository("owner/plugin", 10)
	github.publish(repository, "1.0.0", []string{""})
	first := listed(t, github, clock, "owner/plugin", 10)

	repository.stars = 21
	clock.now = fixtureNow.Add(fullCheckEvery - time.Hour)
	unchanged, report := refresh(t, first, testOptions(github, clock))
	if github.count("legacy.tar.gz") != 0 || unchanged.Plugins[0].CheckedAt != first.Plugins[0].CheckedAt || report.Counts["unchanged"] != 1 {
		t.Fatalf("light check downloaded or advanced checked_at: %#v, %v", unchanged.Plugins[0], report.Counts)
	}

	if unchanged.Plugins[0].Stars != 21 {
		t.Fatalf("light check stars = %d, want 21", unchanged.Plugins[0].Stars)
	}

	repository.stars = 12
	clock.now = fixtureNow.Add(fullCheckEvery)
	start := clock.now
	due, _ := refresh(t, unchanged, testOptions(github, clock))
	if github.count("legacy.tar.gz") != 1 || due.Plugins[0].CheckedAt != formatUTC(start) {
		t.Fatalf("due row was not fully verified: %#v", due.Plugins[0])
	}

	if due.Plugins[0].Stars != 12 {
		t.Fatalf("full check stars = %d, want 12", due.Plugins[0].Stars)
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

func TestRefreshReleaseTransitions(t *testing.T) {
	for _, test := range []struct {
		name    string
		change  func(*fakeGitHub, *fakeRepository)
		advance time.Duration
		want    func(Catalog) bool
		partial bool
	}{
		{"reuse", func(_ *fakeGitHub, r *fakeRepository) { r.id = 99 }, time.Hour, empty, false},
		{"release removed", func(_ *fakeGitHub, r *fakeRepository) { r.release = nil }, time.Hour, empty, false},
		{"tag removed", func(_ *fakeGitHub, r *fakeRepository) { clear(r.tagRefs) }, time.Hour, empty, false},
		{"transient failure", func(_ *fakeGitHub, r *fakeRepository) { r.status["releases/latest"] = http.StatusBadGateway }, 7*24*time.Hour - time.Second, func(value Catalog) bool {
			return len(value.Plugins) == 1 && value.Plugins[0].CheckedAt == formatUTC(fixtureNow)
		}, true},
		{"expiry", func(_ *fakeGitHub, r *fakeRepository) { r.status["releases/latest"] = http.StatusBadGateway }, 7 * 24 * time.Hour, empty, true},
		{"invalid new release", func(g *fakeGitHub, r *fakeRepository) {
			commit := g.publish(r, "2.0.0", []string{""})
			r.archives[commit] = archive(g.t, "owner/plugin", commit, []file{{path: "agent-plugin.yaml", body: manifestYAML("owner/plugin", "2.0.0", "")}})
		}, time.Hour, empty, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			github := newFakeGitHub(t)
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

func TestRefreshHaltsOnASecondaryRateLimitFromTheResolver(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.repository("owner/one", 10).status["releases/latest"] = http.StatusForbidden
	github.repository("owner/two", 10)

	value, report := refresh(t, listedCatalog(10, "github:owner/one", "github:owner/two"), testOptions(github, clock))

	if len(value.Plugins) != 2 || !value.Partial || !slices.ContainsFunc(report.Alerts, func(alert string) bool { return strings.HasPrefix(alert, "fetching stopped: throttled; ") }) || github.count("owner/two") != 0 {
		t.Fatalf("plugins=%v alerts=%v requests=%v", sources(value), report.Alerts, github.requests)
	}
}

func TestRefreshProgressesAcrossPartialPasses(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.publish(github.repository("owner/one", 10), "1.0.0", []string{""})
	github.publish(github.repository("owner/two", 10), "1.0.0", []string{""})
	prior, _ := refresh(t, listedCatalog(10, "github:owner/one", "github:owner/two"), testOptions(github, clock))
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
	github := newFakeGitHub(t)
	filler := strings.Builder{}
	seed := sha256.Sum256([]byte("filler"))
	for filler.Len() < 200_000 {
		seed = sha256.Sum256(seed[:])
		filler.WriteString(hex.EncodeToString(seed[:]))
	}
	padding := file{path: "assets/padding.txt", body: filler.String()}
	github.publish(github.repository("owner/one", 10), "1.0.0", []string{""}, padding)
	github.publish(github.repository("owner/two", 10), "1.0.0", []string{""}, padding)
	options := testOptions(github, clock)
	options.Limits.Bytes = 150_000

	value, report := refresh(t, listedCatalog(10, "github:owner/one", "github:owner/two"), options)

	one, _ := find(value, "github:owner/one")
	two, _ := find(value, "github:owner/two")
	if one.Version != "1.0.0" || two.Version != "1.2.3" || !value.Partial || !slices.ContainsFunc(report.Alerts, func(alert string) bool { return strings.HasPrefix(alert, "fetching stopped: download byte cap; ") }) {
		t.Fatalf("byte cap: rows=%#v partial=%t alerts=%v", value.Plugins, value.Partial, report.Alerts)
	}
	if github.count("owner/two/legacy.tar.gz") > 1 {
		t.Fatal("crawler kept downloading after the byte cap")
	}
}

func TestRefreshExcludesInvalidPackagesAndNeverRunsHooks(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	sentinel := filepath.Join(t.TempDir(), "hook-ran")
	hooked := github.repository("owner/hooked", 10)
	github.publish(hooked, "1.0.0", []string{""})
	commit := hooked.tagRefs["v1.0.0"]
	hooked.archives[commit] = archive(t, "owner/hooked", commit, []file{
		{path: "agent-plugin.yaml", body: "schemaVersion: 2\nname: owner/hooked\nversion: 1.0.0\nos: [linux, darwin]\ndescription: |\n  Runs <script>alert(1)</script>\n  at start.\n" +
			"source:\n  repository: https://github.com/owner/hooked\nartifacts:\n  hooks:\n    - id: start\n      event: session-start\n      path: hooks/start.sh\n"},
		{path: "hooks/start.sh", body: "#!/bin/sh\ntouch '" + sentinel + "'\n", executable: true},
	})
	broken := github.repository("owner/broken", 10)
	commit = github.publish(broken, "1.0.0", []string{""})
	broken.archives[commit] = archive(t, "owner/broken", commit, []file{{path: "agent-plugin.yaml", body: manifestYAML("owner/broken", "1.0.0", "")}})

	value, report := refresh(t, listedCatalog(10, "github:owner/broken", "github:owner/hooked"), testOptions(github, clock))

	row, ok := find(value, "github:owner/hooked")
	if !ok || len(value.Plugins) != 1 || !slices.Equal(row.Hooks, [][2]string{{"start", "session-start"}}) || !slices.Equal(row.OS, []string{"darwin", "linux"}) ||
		row.Description != "Runs <script>alert(1)</script> at start." || report.Counts["removed.invalid"] != 1 {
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
	github := newFakeGitHub(t)
	repository := github.repository("owner/plugin", 10)
	github.publish(repository, "1.0.0", []string{""})
	repository.release.Assets = []map[string]any{{"id": 7, "name": "acr-package.json", "url": "https://api.github.com/repos/evil/other/releases/assets/1"}}
	repository.assets[7] = []byte(`{"metadataVersion":2}`)

	_, report := refresh(t, listedCatalog(10, "github:owner/plugin"), testOptions(github, clock))

	if github.count("evil/other") != 0 || github.count("api.github.com/repos/owner/plugin/releases/assets/7") != 1 || report.Counts["warnings"] != 1 {
		t.Fatalf("asset requests %v, counts %v", github.requests, report.Counts)
	}
}

func TestRefreshKeepsLargeRepositoriesFromExpiring(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	slugs := []string{"a", "b", "c", "d", "e"}
	github.repository("owner/big", 10, slugs...)
	var listedSources []string
	for _, slug := range slugs {
		listedSources = append(listedSources, "github:owner/big#"+slug)
	}
	prior := listedCatalog(10, listedSources...)
	options := testOptions(github, clock)
	options.Limits.KnownSources = 2

	for day := 1; day <= 10; day++ {
		clock.now = fixtureNow.Add(time.Duration(day) * 24 * time.Hour)
		next, report := refresh(t, prior, options)
		if len(next.Plugins) != 5 || report.Counts["expired"] != 0 {
			t.Fatalf("day %d: rows=%v counts=%v", day, sources(next), report.Counts)
		}
		prior = next
	}
	for _, row := range prior.Plugins {
		if checked, _ := parseUTC(row.CheckedAt); clock.now.Sub(checked) >= expireAfter {
			t.Fatalf("row %s was not rechecked: checked_at %s", row.Source, row.CheckedAt)
		}
	}
}

func TestRefreshWarnsOnFullCheckBacklog(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	repository := github.repository("owner/plugin", 10)
	github.publish(repository, "1.0.0", []string{""})
	first := listed(t, github, clock, "owner/plugin", 10)
	repository.status["releases/latest"] = http.StatusBadGateway
	clock.now = fixtureNow.Add(fullCheckEvery)

	github.repository("owner/new", 20)
	github.addSearch(producerQuery, 1, hit("owner/new", 20, "agent-plugin.yaml", false))
	_, report := refresh(t, first, testOptions(github, clock))

	if report.Counts["admitted"] != 1 || !slices.Contains(report.Alerts, "full-check backlog: 1 due rows at 0 completions per pass; due rows will expire unpublished: check the deferred and requests.core counts, then raise Limits.CoreCalls or run passes more often") {
		t.Fatalf("alerts = %v, want backlog warning at zero progress", report.Alerts)
	}
}

func sources(value Catalog) []string { return rowSources(value.Plugins) }

func TestRefreshIdentityAppliesBeyondSlots(t *testing.T) {
	g := newFakeGitHub(t)
	r := g.repository("owner/plugin", 10, "beta")
	r.private = true
	o := testOptions(g, &fakeClock{now: fixtureNow})
	o.Limits.KnownSources = 1
	next, rep := refresh(t, listedCatalog(10, "github:owner/plugin", "github:owner/plugin#beta"), o)
	if len(next.Plugins) != 0 || rep.Counts["removed.nonpublic"] != 2 || rep.PriorChecked != 2 {
		t.Fatalf("rows=%v report=%v", sources(next), rep)
	}
}

func TestRefreshVisitsEachBatchBeforeExpiry(t *testing.T) {
	g := newFakeGitHub(t)
	var listed []string
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		g.repository("owner/"+name, 10)
		listed = append(listed, "github:owner/"+name)
	}
	clock := &fakeClock{now: fixtureNow}
	o := testOptions(g, clock)
	o.Limits.KnownSources = 2
	prior := listedCatalog(10, listed...)
	for range 4 {
		prior, _ = refresh(t, prior, o)
		clock.now = clock.now.Add(24 * time.Hour)
	}
	for _, source := range listed {
		if g.count(strings.TrimPrefix(source, "github:")+"/git/trees/HEAD") == 0 {
			t.Errorf("never checked %s", source)
		}
	}
}

func TestRefreshConfirmsNonDirectorySelector(t *testing.T) {
	for _, link := range []bool{false, true} {
		g := newFakeGitHub(t)
		r := g.repository("owner/plugin", 10)
		if link {
			r.links["plugins/beta"] = "target"
		} else {
			r.files["plugins/beta"] = "file"
		}
		r.status["git/trees/HEAD:plugins/beta"] = http.StatusUnprocessableEntity
		next, rep := refresh(t, listedCatalog(10, "github:owner/plugin#beta"), testOptions(g, &fakeClock{now: fixtureNow}))
		if len(next.Plugins) != 0 || rep.Counts["removed.withdrawn"] != 1 {
			t.Fatalf("link=%t report=%v", link, rep)
		}
	}
}

func TestRefreshWithdrawsSelectorBehindGitlink(t *testing.T) {
	github := newFakeGitHub(t)
	repository := github.repository("owner/plugin", 10)
	repository.submodules["plugins/beta"] = true

	next, report := refresh(t, listedCatalog(10, "github:owner/plugin#beta"), testOptions(github, &fakeClock{now: fixtureNow}))
	if len(next.Plugins) != 0 || report.Counts["removed.withdrawn"] != 1 {
		t.Fatalf("gitlink selector: rows=%v counts=%v", sources(next), report.Counts)
	}
}

func TestRefreshRejectsUnauthorizedReleaseMetadata(t *testing.T) {
	g := newFakeGitHub(t)
	r := g.repository("owner/plugin", 10)
	g.publish(r, "1.0.0", []string{""})
	r.release.Assets = []map[string]any{{"id": 7, "name": "acr-package.json", "url": "https://api.github.com/repos/owner/plugin/releases/assets/7"}}
	r.status["releases/assets/7"] = http.StatusUnauthorized
	next, _, err := Refresh(context.Background(), listedCatalog(10, "github:owner/plugin"), testOptions(g, &fakeClock{now: fixtureNow}))
	if !errors.Is(err, ErrCredentials) || next.GeneratedAt != "" {
		t.Fatalf("catalog=%v err=%v", next, err)
	}
}

func TestRefreshDefersUnavailableStaging(t *testing.T) {
	g := newFakeGitHub(t)
	r := g.repository("owner/plugin", 10)
	g.publish(r, "1.0.0", []string{""})
	missing := filepath.Join(t.TempDir(), "missing")
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, missing)
	}
	prior := listedCatalog(10, "github:owner/plugin")
	next, report := refresh(t, prior, testOptions(g, &fakeClock{now: fixtureNow}))
	if !next.Partial || !reflect.DeepEqual(next.Plugins, prior.Plugins) || !strings.Contains(strings.Join(report.Alerts, " "), "temporary storage") {
		t.Fatalf("rows=%v report=%v", sources(next), report)
	}
}

func TestVerificationDefersStorageErrors(t *testing.T) {
	for _, cause := range []error{syscall.ENOSPC, syscall.EACCES, syscall.EDQUOT} {
		c := crawler{rows: map[string]Plugin{"github:owner/plugin": {}}, counts: map[string]int{}, budget: newBudget(&fakeClock{now: fixtureNow}, DefaultLimits())}
		c.failed("github:owner/plugin", diagnostic.OpaqueError(&os.PathError{Op: "write", Path: "package", Err: cause}), "invalid")
		if !c.partial || len(c.rows) != 1 || c.counts["deferred"] != 1 {
			t.Errorf("%v: rows=%v counts=%v", cause, c.rows, c.counts)
		}
	}
}

type unreadableArtifactFS struct{ fs.FS }

func (f unreadableArtifactFS) Open(name string) (fs.File, error) {
	if name == "run.sh" {
		return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.EACCES}
	}
	return f.FS.Open(name)
}

func TestVerificationDefersUnreadableArtifact(t *testing.T) {
	value := manifest.Manifest{
		SchemaVersion: 1, Name: "owner/plugin", Version: "1.0.0",
		Source:    manifest.Source{Repository: "https://github.com/owner/plugin"},
		Artifacts: manifest.Artifacts{Scripts: []manifest.ScriptArtifact{{ID: "run", Path: "run.sh"}}},
	}
	err := manifest.ValidateFS(unreadableArtifactFS{fstest.MapFS{manifest.Filename: {}, "run.sh": {}}}, value)
	const source = "github:owner/plugin"
	c := crawler{rows: map[string]Plugin{source: {}}, counts: map[string]int{}, budget: newBudget(&fakeClock{now: fixtureNow}, DefaultLimits())}
	c.failed(source, manifest.ConsumerError(err), "invalid")
	if !errors.Is(err, fs.ErrPermission) || !c.partial || len(c.rows) != 1 || c.counts["deferred.storage"] != 1 {
		t.Fatalf("error=%v rows=%v counts=%v", err, c.rows, c.counts)
	}
}

type unreadableSkillFS struct{ fstest.MapFS }

func (f unreadableSkillFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == "skills/demo/support" {
		return nil, &fs.PathError{Op: "readdir", Path: name, Err: syscall.EACCES}
	}
	return f.MapFS.ReadDir(name)
}

func TestVerificationDefersUnreadableSkillDirectory(t *testing.T) {
	files := unreadableSkillFS{fstest.MapFS{"skills/demo/SKILL.md": {}, "skills/demo/support/file": {}}}
	value := manifest.Manifest{SchemaVersion: 1, Artifacts: manifest.Artifacts{Skills: []manifest.SkillArtifact{{ID: "demo", Path: "skills/demo"}}}}
	err := manifest.ValidateArtifacts(files, value)
	const source = "github:owner/plugin"
	c := crawler{rows: map[string]Plugin{source: {}}, counts: map[string]int{}, budget: newBudget(&fakeClock{now: fixtureNow}, DefaultLimits())}
	c.failed(source, manifest.ConsumerError(err), "invalid")
	if !errors.Is(err, fs.ErrPermission) || !c.partial || len(c.rows) != 1 || c.counts["deferred.storage"] != 1 {
		t.Fatalf("error=%v rows=%v counts=%v", err, c.rows, c.counts)
	}
}

func emptyCatalog() Catalog {
	return Catalog{SchemaVersion: SchemaVersion, GeneratedAt: "1970-01-01T00:00:00Z", Plugins: []Plugin{}}
}

func TestRefreshRotatesDiscoveryUnderSaturation(t *testing.T) {
	seen := map[string]bool{}
	for day := range 6 {
		g := newFakeGitHub(t)
		clock := &fakeClock{now: fixtureNow.Add(time.Duration(day) * 24 * time.Hour)}
		g.core.Reset = clock.now.Add(time.Hour).Unix()
		for _, name := range []string{"dep/unreleased", "dep/producer", "dep/consumer"} {
			g.repository(name, 10)
		}
		g.repositories["dep/unreleased"].release = nil
		g.addSearch(producerQuery, 2, hit("dep/unreleased", 10, "agent-plugin.yaml", false), hit("dep/producer", 10, "agent-plugin.yaml", false))
		for _, name := range []string{"app/empty", "app/use"} {
			app := g.repository(name, 20)
			app.files["agents.yaml"] = "dependencies: []"
			if name == "app/use" {
				app.files["agents.yaml"] = "dependencies:\n  - source: github:dep/consumer\n"
			}
			g.addSearch(consumerQuery, 2, hit(name, 20, "agents.yaml", false))
		}
		o := testOptions(g, clock)
		o.Limits.NewSources = 1
		o.Limits.ConsumerFiles = 1
		value, _ := refresh(t, emptyCatalog(), o)
		for _, p := range value.Plugins {
			seen[p.Source] = true
		}
	}
	for _, name := range []string{"github:dep/producer", "github:dep/consumer"} {
		if !seen[name] {
			t.Errorf("never discovered %s", name)
		}
	}
}

func TestRefreshReservesMetadataForEachRepository(t *testing.T) {
	g := newFakeGitHub(t)
	for _, name := range []string{"dep/one", "dep/two"} {
		r := g.repository(name, 10)
		r.release.Assets = []map[string]any{{"id": 7, "name": "acr-package.json", "url": "https://api.github.com/repos/" + name + "/releases/assets/7"}}
		r.assets[7] = []byte(`{"metadataVersion":2}`)
		g.addSearch(producerQuery, 2, hit(name, 10, "agent-plugin.yaml", false))
	}
	g.core = quota{Remaining: 110, Reset: fixtureNow.Add(5 * time.Minute).Unix()}
	next, rep := refresh(t, emptyCatalog(), testOptions(g, &fakeClock{now: fixtureNow}))
	if len(next.Plugins) != 1 || rep.Counts["leads"] != 1 || rep.Counts["warnings"] != 1 {
		t.Fatalf("rows=%v report=%v", sources(next), rep)
	}
}

func TestRefreshSearchTotalChangesBetweenPages(t *testing.T) {
	for _, total := range []int{200, 201, 199} {
		t.Run(fmt.Sprintf("200 to %d", total), func(t *testing.T) {
			g := newFakeGitHub(t)
			g.repository("dep/listable", 20)
			for range 100 {
				g.addSearch(producerQuery, 200, hit("dep/private", 10, "agent-plugin.yaml", true))
			}
			for range min(100, total-100) {
				g.addSearch(producerQuery, 200, hit("dep/listable", 20, "agent-plugin.yaml", false))
			}
			o := testOptions(g, &fakeClock{now: fixtureNow})
			o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				q := req.URL.Query()
				if q.Get("q") == producerQuery && q.Get("page") == "2" {
					g.total[producerQuery] = total
				}
				return g.RoundTrip(req)
			})
			next, _ := refresh(t, emptyCatalog(), o)
			if _, ok := find(next, "github:dep/listable"); !ok || next.Partial != (total != 200) {
				t.Fatalf("partial=%v sources=%v", next.Partial, sources(next))
			}
		})
	}
}

func TestRefreshReachesNextPageWhenFirstPageFillsSlots(t *testing.T) {
	g := newFakeGitHub(t)
	unreleased := g.repository("dep/unreleased", 10)
	unreleased.release = nil
	g.repository("dep/listable", 20)
	for i := range 100 {
		manifestPath := fmt.Sprintf("plugins/plugin-%d/agent-plugin.yaml", i)
		unreleased.files[manifestPath] = "present"
		g.addSearch(producerQuery, 101, hit("dep/unreleased", 10, manifestPath, false))
	}
	g.addSearch(producerQuery, 101, hit("dep/listable", 20, "agent-plugin.yaml", false))
	opts := testOptions(g, &fakeClock{now: fixtureNow})
	opts.Limits.NewSources = 1
	next, _ := refresh(t, emptyCatalog(), opts)
	if _, ok := find(next, "github:dep/listable"); !ok {
		t.Fatalf("second page never reached: %v", sources(next))
	}
}

func TestRefreshReportsDeferredDiscoveryReads(t *testing.T) {
	for _, tc := range []struct{ name, route, alert string }{
		{"search", "", "code search deferred"},
		{"lead verification", "releases/latest", "lead verification deferred"},
		{"consumer identity", "", "consumer reads deferred"},
		{"consumer file", "contents/agents.yaml", "consumer reads deferred"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGitHub(t)
			if tc.name == "search" {
				g.searchStatus = map[int]int{1: http.StatusBadGateway}
			} else if tc.name == "lead verification" {
				r := g.repository("user/app", 20)
				r.status[tc.route] = http.StatusBadGateway
				g.addSearch(producerQuery, 1, hit("user/app", 20, "agent-plugin.yaml", false))
			} else {
				r := g.repository("user/app", 20)
				r.status[tc.route] = http.StatusBadGateway
				g.addSearch(consumerQuery, 1, hit("user/app", 20, "agents.yaml", false))
			}
			next, report := refresh(t, emptyCatalog(), testOptions(g, &fakeClock{now: fixtureNow}))
			var matching []string
			for _, alert := range report.Alerts {
				if strings.Contains(alert, tc.alert) {
					matching = append(matching, alert)
				}
			}
			if !next.Partial || len(matching) != 1 || !strings.Contains(matching[0], "retry") || strings.Contains(matching[0], "user/app") {
				t.Fatalf("partial=%t alerts=%v", next.Partial, report.Alerts)
			}
		})
	}
}

func TestRefreshRotatesDependenciesBeyondConsumerFileCap(t *testing.T) {
	var declarations strings.Builder
	declarations.WriteString("dependencies:\n")
	for i := range 21 {
		fmt.Fprintf(&declarations, "  - source: github:dep/plugin-%d\n", i)
	}
	clock := &fakeClock{now: fixtureNow}
	prior := emptyCatalog()
	for range 8 {
		github := newFakeGitHub(t)
		github.core.Reset = clock.now.Add(time.Hour).Unix()
		github.repository("user/app", 20).files["agents.yaml"] = declarations.String()
		github.repository("dep/plugin-20", 21)
		github.addSearch(consumerQuery, 1, hit("user/app", 20, "agents.yaml", false))
		options := testOptions(github, clock)
		options.Limits.NewSources = 1
		next, _ := refresh(t, prior, options)
		if _, listed := find(next, "github:dep/plugin-20"); listed {
			return
		}
		prior = next
		clock.now = clock.now.Add(24 * time.Hour)
	}
	t.Fatal("the twenty-first dependency was never admitted behind unreleasable leads")
}

func TestRefreshDiscoversAfterAnExhaustedSearchWindowResets(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	g := newFakeGitHub(t)
	g.codeSearch = quota{Remaining: 2, Used: 8, Reset: fixtureNow.Add(time.Minute).Unix()}
	g.repository("owner/prior", 10)
	g.repository("owner/new", 20)
	g.addSearch(producerQuery, 1, hit("owner/new", 20, "agent-plugin.yaml", false))
	o := testOptions(g, clock)
	o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/repos/owner/prior" {
			clock.now = fixtureNow.Add(time.Minute)
			g.codeSearch = quota{Remaining: 10, Reset: clock.now.Add(time.Minute).Unix()}
		}
		return g.RoundTrip(req)
	})
	next, report := refresh(t, listedCatalog(10, "github:owner/prior"), o)
	if _, listed := find(next, "github:owner/new"); !listed || report.Counts["requests.search"] != 2 {
		t.Fatalf("rows=%v counts=%v", sources(next), report.Counts)
	}
}

func TestRefreshSharesUnavailableReleaseMetadata(t *testing.T) {
	g := newFakeGitHub(t)
	multi := g.repository("dep/multi", 10, "beta")
	multi.release.Assets = []map[string]any{{"id": 7, "name": "acr-package.json", "url": "https://api.github.com/repos/dep/multi/releases/assets/7"}}
	multi.status["releases/assets/7"] = http.StatusBadGateway
	g.repository("dep/third", 20)
	g.addSearch(producerQuery, 3, hit("dep/multi", 10, "agent-plugin.yaml", false),
		hit("dep/multi", 10, "plugins/beta/agent-plugin.yaml", false), hit("dep/third", 20, "agent-plugin.yaml", false))
	g.core = quota{Remaining: 115, Reset: fixtureNow.Add(5 * time.Minute).Unix()}
	next, report := refresh(t, emptyCatalog(), testOptions(g, &fakeClock{now: fixtureNow}))
	if len(next.Plugins) != 3 || report.Counts["leads"] != 3 || g.count("releases/assets/7") != 1 {
		t.Fatalf("rows=%v counts=%v asset reads=%d", sources(next), report.Counts, g.count("releases/assets/7"))
	}
}

func TestRefreshReportsSearchQuotaAfterReset(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadGateway} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			g := newFakeGitHub(t)
			g.codeSearch.Used, g.codeSearch.Remaining = 4, 6
			g.repository("owner/plugin", 10)
			g.addSearch(producerQuery, 1, hit("owner/plugin", 10, "agent-plugin.yaml", false))
			o := testOptions(g, clock)
			o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "codeload.github.com" {
					clock.now = fixtureNow.Add(time.Minute)
					g.core = quota{Remaining: 5000, Reset: clock.now.Add(time.Hour).Unix()}
					g.codeSearch = quota{Remaining: 10, Reset: clock.now.Add(time.Minute).Unix()}
					if status != http.StatusOK {
						g.rateStatus = status
					}
				}
				resp, err := g.RoundTrip(req)
				if err == nil && req.URL.Path == "/rate_limit" && !clock.now.Before(fixtureNow.Add(time.Minute)) {
					resp.Header.Set("X-RateLimit-Used", "3")
				}
				return resp, err
			})
			next, report := refresh(t, emptyCatalog(), o)
			if len(next.Plugins) != 1 || report.Counts["requests.rate_limit"] != 2 {
				t.Fatalf("rows=%v counts=%v", sources(next), report.Counts)
			}
			if status == http.StatusOK {
				if _, used := report.Counts["code_search.used"]; used || report.SearchRunOut != "unavailable" || report.Counts["code_search.remaining"] != 10 || report.Counts["core.remaining"] != 5000 || report.Counts["core.used"] != 3 {
					t.Fatalf("refreshed quota: %+v", report)
				}
			} else if _, ok := report.Counts["code_search.remaining"]; ok || report.SearchRunOut != "unavailable" || strings.Contains(strings.Join(report.Alerts, " "), "code_search quota projected") {
				t.Fatalf("expired quota: %+v", report)
			}
		})
	}
}

func TestRefreshSharesListedRepositoryWithDiscoveredSelector(t *testing.T) {
	for source, trees := range map[string]int{"github:owner/multi#old": 1, "github:owner/multi": 2} {
		t.Run(source, func(t *testing.T) {
			g := newFakeGitHub(t)
			g.repository("owner/multi", 10, "old", "new")
			g.addSearch(producerQuery, 1, hit("owner/multi", 10, "plugins/new/agent-plugin.yaml", false))
			prior := listedCatalog(10, source)
			prior.Plugins[0].CheckedAt = formatUTC(fixtureNow.Add(-fullCheckEvery))
			next, report := refresh(t, prior, testOptions(g, &fakeClock{now: fixtureNow}))
			if len(next.Plugins) != 2 || report.Counts["verified"] != 1 || report.Counts["admitted"] != 1 ||
				g.count("git/trees/HEAD") != trees || g.count("legacy.tar.gz") != 1 {
				t.Fatalf("rows=%v counts=%v trees=%d archives=%d", sources(next), report.Counts, g.count("git/trees/HEAD"), g.count("legacy.tar.gz"))
			}
		})
	}
}

func TestListedRootSurvivesOversizeRecursiveTree(t *testing.T) {
	for mixed, deferred := range map[bool]int{false: 0, true: 1} {
		t.Run(fmt.Sprintf("mixed=%t", mixed), func(t *testing.T) {
			g := newFakeGitHub(t)
			g.repository("owner/large", 10, "nested")
			prior := listedCatalog(10, "github:owner/large")
			if mixed {
				prior = listedCatalog(10, "github:owner/large", "github:owner/large#nested")
			}
			prior.Plugins[0].CheckedAt = formatUTC(fixtureNow.Add(-expireAfter))
			o := testOptions(g, &fakeClock{now: fixtureNow})
			o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				resp, err := g.RoundTrip(req)
				if err == nil && req.URL.Query().Has("recursive") {
					resp.Body.Close()
					resp.Body = io.NopCloser(strings.NewReader(strings.Repeat(" ", 4<<20) + `{"tree":[]}`))
				}
				return resp, err
			})
			next, report := refresh(t, prior, o)
			if _, ok := find(next, "github:owner/large"); !ok || report.Counts["verified"] != 1 || report.Counts["deferred"] != deferred {
				t.Fatalf("root rows=%v counts=%v", sources(next), report.Counts)
			}
		})
	}
}

func TestRefreshReservesIdentityRetry(t *testing.T) {
	g := newFakeGitHub(t)
	for _, name := range []string{"dep/one", "dep/two"} {
		r := g.repository(name, 10)
		r.release.Assets = []map[string]any{{"id": 7, "name": "acr-package.json"}}
		r.assets[7] = []byte(`{"metadataVersion":2}`)
		g.addSearch(producerQuery, 2, hit(name, 10, "agent-plugin.yaml", false))
	}
	g.core = quota{Remaining: 112, Reset: fixtureNow.Add(5 * time.Minute).Unix()}
	o := testOptions(g, &fakeClock{now: fixtureNow})
	o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := g.RoundTrip(req)
		if err == nil && strings.HasPrefix(req.URL.Path, "/repos/dep/") && strings.Count(req.URL.Path, "/") == 3 && g.count(req.URL.Path) == 1 {
			resp.StatusCode = http.StatusNotFound
		}
		return resp, err
	})
	next, report := refresh(t, emptyCatalog(), o)
	if len(next.Plugins) != 1 || report.Counts["leads"] != 1 || !next.Partial {
		t.Fatalf("rows=%v counts=%v partial=%v", sources(next), report.Counts, next.Partial)
	}
}

func TestRefreshDefersMalformedSearchPage(t *testing.T) {
	for _, body := range []string{
		`{}`, `null`, `[]`, `{"incomplete_results":false,"items":[]}`, `{"incomplete_results":false,"total_count":null,"items":[]}`,
		`{"incomplete_results":false,"total_count":1.5,"items":[]}`, `{"incomplete_results":false,"total_count":-1,"items":[]}`,
		`{"incomplete_results":false,"total_count":0}`, `{"incomplete_results":false,"total_count":0,"items":null}`, `{"incomplete_results":false,"total_count":0,"items":{}}`,
		`{"incomplete_results":false,"total_count":1,"items":[]}`, `{"incomplete_results":false,"total_count":2,"items":[{}]}`, `{"incomplete_results":false,"total_count":0,"items":[{}]}`,
		`{"total_count":0,"items":[]}`, `{"total_count":0,"items":[],"incomplete_results":null}`,
	} {
		t.Run(body, func(t *testing.T) {
			g := newFakeGitHub(t)
			o := testOptions(g, &fakeClock{now: fixtureNow})
			o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				resp, err := g.RoundTrip(req)
				if err == nil && req.URL.Query().Get("q") == producerQuery {
					resp.Body.Close()
					resp.Body = io.NopCloser(strings.NewReader(body))
				}
				return resp, err
			})
			next, report := refresh(t, emptyCatalog(), o)
			if !next.Partial || report.Counts["deferred.search"] != 1 {
				t.Fatalf("partial=%v counts=%v", next.Partial, report.Counts)
			}
		})
	}
}

func TestRefreshDiscoversSelectorAfterShallowTreeFailure(t *testing.T) {
	g := newFakeGitHub(t)
	g.repository("owner/multi", 10, "new")
	g.addSearch(producerQuery, 1, hit("owner/multi", 10, "plugins/new/agent-plugin.yaml", false))
	o := testOptions(g, &fakeClock{now: fixtureNow})
	o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := g.RoundTrip(req)
		if err == nil && req.URL.Path == "/repos/owner/multi/git/trees/HEAD" && !req.URL.Query().Has("recursive") {
			resp.StatusCode = http.StatusBadGateway
		}
		return resp, err
	})
	next, report := refresh(t, listedCatalog(10, "github:owner/multi"), o)
	if _, ok := find(next, "github:owner/multi#new"); !ok || !next.Partial || report.Counts["deferred"] != 1 || g.count("git/trees/HEAD") != 2 || g.count("legacy.tar.gz") != 1 {
		t.Fatalf("rows=%v report=%v requests=%v", sources(next), report, g.requests)
	}
}

func TestIncompleteSearchReportsRetryAndKeepsHits(t *testing.T) {
	g := newFakeGitHub(t)
	g.incompleteSearch = true
	g.repository("owner/plugin", 10)
	g.addSearch(producerQuery, 1, hit("owner/plugin", 10, "agent-plugin.yaml", false))
	next, report := refresh(t, emptyCatalog(), testOptions(g, &fakeClock{now: fixtureNow}))
	if _, ok := find(next, "github:owner/plugin"); !ok || !next.Partial || report.Counts["incomplete.search"] != 2 {
		t.Fatalf("rows=%v partial=%v counts=%v", sources(next), next.Partial, report.Counts)
	}
	if !slices.ContainsFunc(report.Alerts, func(alert string) bool {
		return strings.Contains(alert, "incomplete") && strings.Contains(alert, "retry")
	}) {
		t.Fatalf("incomplete search alerts = %v", report.Alerts)
	}
}
