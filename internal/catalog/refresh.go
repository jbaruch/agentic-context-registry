package catalog

import (
	"context"
	"fmt"
	"time"
)

const expireAfter = 7 * 24 * time.Hour

// Options configures one crawl pass.
type Options struct {
	// Clock supplies the pass time. Nil uses the system clock.
	Clock Clock
}

// Clock supplies time so tests control it.
type Clock interface {
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// Report is the pass summary: aggregate counts and owner alerts only, never
// names, paths, response bodies or raw errors.
type Report struct {
	Counts map[string]int
	Alerts []string
}

type crawler struct {
	now     time.Time
	rows    map[string]Plugin // published candidates by source
	partial bool
	counts  map[string]int
}

// Refresh runs one pass over the validated prior snapshot and returns the
// next snapshot. An error means no snapshot, so the live one stays published.
func Refresh(ctx context.Context, prior Catalog, options Options) (Catalog, Report, error) {
	if err := prior.Validate(); err != nil {
		return Catalog{}, Report{}, fmt.Errorf("prior catalog: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Catalog{}, Report{}, err
	}
	if options.Clock == nil {
		options.Clock = systemClock{}
	}
	c := &crawler{now: options.Clock.Now().UTC(), rows: map[string]Plugin{}, counts: map[string]int{}}
	for _, plugin := range prior.Plugins {
		c.rows[plugin.Source] = plugin
	}
	// No check runs yet, so every listed row is carried unchecked.
	c.counts["skipped"] = len(prior.Plugins)
	c.partial = len(prior.Plugins) > 0
	return c.publish()
}

func (c *crawler) count(key string) { c.counts[key]++ }

func (c *crawler) checkedAt(plugin Plugin) time.Time {
	checked, _ := parseUTC(plugin.CheckedAt)
	return checked
}

// publish drops rows seven days past their full verification and packs the
// rest within the size limit.
func (c *crawler) publish() (Catalog, Report, error) {
	var rows []Plugin
	for _, plugin := range c.rows {
		if c.now.Sub(c.checkedAt(plugin)) >= expireAfter {
			c.count("expired")
			continue
		}
		rows = append(rows, plugin)
	}
	generated := formatUTC(c.now)
	plugins, omitted, err := pack(generated, rows)
	if err != nil {
		return Catalog{}, Report{}, err
	}
	var alerts []string
	if omitted {
		c.partial = true
		c.counts["overflow"] = len(rows) - len(plugins)
		alerts = append(alerts, "snapshot size limit omitted rows")
	}
	c.counts["published"] = len(plugins)
	value := Catalog{SchemaVersion: SchemaVersion, GeneratedAt: generated, Partial: c.partial, Plugins: plugins}
	if err := value.Validate(); err != nil {
		return Catalog{}, Report{}, fmt.Errorf("refreshed catalog: %w", err)
	}
	return value, Report{Counts: c.counts, Alerts: alerts}, nil
}
