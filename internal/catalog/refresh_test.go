package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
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
		{"reuse", func(_ *fakeGitHub, r *fakeRepository) { r.id = 99 }, "removed.reused", false, false},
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

func TestRefreshLightChecksDoNotPreventExpiry(t *testing.T) {
	clock := &fakeClock{now: fixtureNow.Add(7 * 24 * time.Hour)}
	github := newFakeGitHub(t)
	github.repository("owner/plugin", 10, "beta")
	prior := listedCatalog(10, "github:owner/plugin", "github:owner/plugin#beta")
	prior.Plugins[0].CheckedAt = formatUTC(fixtureNow.Add(-time.Second))
	clock.now = clock.now.Add(-time.Second)
	value, report := refresh(t, prior, testOptions(github, clock))
	if !slices.Equal(sources(value), []string{"github:owner/plugin#beta"}) || report.Counts["confirmed"] != 2 || report.Counts["expired"] != 1 {
		t.Fatalf("plugins=%v counts=%v", sources(value), report.Counts)
	}
}

func TestRefreshMissingRepositoryNeedsTwoNotFound(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)

	refresh(t, listedCatalog(10, "github:owner/plugin"), testOptions(github, clock))

	if got := github.count("api.github.com/repos/owner/plugin"); got != 2 {
		t.Fatalf("missing repository identity read %d times, want 2", got)
	}
}

func TestRefreshSendsOnlyTheExplicitToken(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	github := newFakeGitHub(t)
	github.repository("owner/plugin", 10, "beta")

	value, report := refresh(t, listedCatalog(10, "github:owner/plugin", "github:owner/plugin#beta"), testOptions(github, clock))

	if len(value.Plugins) != 2 || value.Partial || report.Counts["requests.core"] != 2 || report.Counts["requests.rate_limit"] != 1 || len(github.requests) != 3 {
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

	if len(next.Plugins) != 2 || !next.Partial || report.Counts["overflow"] != 1 || !slices.Contains(report.Alerts, "snapshot size limit omitted rows") {
		t.Fatalf("kept %v partial=%t report=%#v", sources(next), next.Partial, report)
	}

	following, report := refresh(t, next, testOptions(github, &fakeClock{now: fixtureNow.Add(time.Hour)}))
	if !following.Partial || !slices.Equal(sources(following), sources(next)) || report.Counts["confirmed"] != 2 || report.Counts["overflow"] != 0 {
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

func sources(value Catalog) []string { return rowSources(value.Plugins) }

func TestRefreshIdentityAppliesBeyondSlots(t *testing.T) {
	g := newFakeGitHub(t)
	r := g.repository("owner/plugin", 10, "beta")
	r.private = true
	o := testOptions(g, &fakeClock{now: fixtureNow})
	o.Limits.KnownSources = 1
	next, rep := refresh(t, listedCatalog(10, "github:owner/plugin", "github:owner/plugin#beta"), o)
	if len(next.Plugins) != 0 || rep.Counts["removed.nonpublic"] != 2 {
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
