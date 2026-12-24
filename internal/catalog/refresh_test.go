package catalog

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

var fixtureNow = time.Date(2025, 12, 24, 3, 17, 0, 0, time.UTC)

func TestRefreshExpiresRowsAndRepublishes(t *testing.T) {
	prior := validCatalog()
	prior.GeneratedAt = formatUTC(fixtureNow.Add(-time.Hour))
	prior.Plugins[0].CheckedAt = formatUTC(fixtureNow.Add(-7 * 24 * time.Hour))
	prior.Plugins[1].CheckedAt = formatUTC(fixtureNow.Add(-7*24*time.Hour + time.Second))

	next, report, err := Refresh(prior, fixtureNow)

	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sources(next), []string{"github:owner/a#beta"}) || next.GeneratedAt != formatUTC(fixtureNow) || !next.Partial {
		t.Fatalf("next = %#v", next)
	}
	if report.Counts["expired"] != 1 || report.Counts["skipped"] != 2 || report.Counts["published"] != 1 || len(report.Alerts) != 0 {
		t.Fatalf("report = %#v", report)
	}
}

func TestRefreshAlertsWhenRowsOverflow(t *testing.T) {
	prior := validCatalog()
	prior.Plugins = nil
	for _, source := range []string{"github:owner/a", "github:owner/b", "github:owner/c"} {
		row := validRow(source)
		for index := range 15_000 {
			row.Skills = append(row.Skills, fmt.Sprintf("skill-%05d", index))
		}
		prior.Plugins = append(prior.Plugins, row)
	}

	next, report, err := Refresh(prior, fixtureNow)

	if err != nil {
		t.Fatal(err)
	}
	if len(next.Plugins) != 2 || !next.Partial || report.Counts["overflow"] != 1 || !slices.Equal(report.Alerts, []string{"snapshot size limit omitted rows"}) {
		t.Fatalf("kept %v partial=%t report=%#v", sources(next), next.Partial, report)
	}
	if _, err := Encode(next); err != nil {
		t.Fatalf("packed catalog does not encode: %v", err)
	}
}

func TestRefreshPublishesEmptyPartialCatalog(t *testing.T) {
	prior := validCatalog()
	prior.Plugins = []Plugin{}
	for _, partial := range []bool{false, true} {
		prior.Partial = partial
		next, report, err := Refresh(prior, fixtureNow)
		if err != nil || !next.Partial || next.Plugins == nil || len(next.Plugins) != 0 || report.Counts["overflow"] != 0 || len(report.Alerts) != 0 {
			t.Fatalf("empty prior partial=%t: next=%#v report=%#v err=%v", prior.Partial, next, report, err)
		}
	}
}

func TestRefreshKeepsExactLimitPartialRow(t *testing.T) {
	prior := catalogOfSize(t, 500_000, 1)
	next, report, err := Refresh(prior, fixtureNow)
	if err != nil || !next.Partial || len(next.Plugins) != 1 || report.Counts["overflow"] != 0 {
		t.Fatalf("rows=%d partial=%t report=%#v err=%v", len(next.Plugins), next.Partial, report, err)
	}
}

func sources(value Catalog) []string { return rowSources(value.Plugins) }
