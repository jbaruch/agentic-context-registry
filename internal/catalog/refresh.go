package catalog

import (
	"errors"
	"time"
)

const expireAfter = 7 * 24 * time.Hour

// Report is the pass summary: aggregate counts and owner alerts only, never
// names, paths, response bodies or raw errors.
type Report struct {
	Counts map[string]int
	Alerts []string
}

// Refresh expires and packs rows from a decoded prior. Every pass is partial
// because it performs no verification or discovery.
func Refresh(prior Catalog, now time.Time) (Catalog, Report, error) {
	generatedAt, _ := parseUTC(prior.GeneratedAt)
	if now.Before(generatedAt) {
		return Catalog{}, Report{}, errors.New("system clock precedes prior generated_at: check the clock and the snapshot timestamp")
	}
	counts := map[string]int{"skipped": len(prior.Plugins)}
	var rows []Plugin
	for _, plugin := range prior.Plugins {
		checked, _ := parseUTC(plugin.CheckedAt)
		if now.Sub(checked) >= expireAfter {
			counts["expired"]++
			continue
		}
		rows = append(rows, plugin)
	}
	generated := formatUTC(now)
	plugins, omitted, err := pack(generated, rows)
	if err != nil {
		return Catalog{}, Report{}, err
	}
	var alerts []string
	if omitted {
		counts["overflow"] = len(rows) - len(plugins)
		alerts = append(alerts, "snapshot size limit omitted rows")
	}
	counts["published"] = len(plugins)
	return Catalog{SchemaVersion: schemaVersion, GeneratedAt: generated, Partial: true, Plugins: plugins}, Report{Counts: counts, Alerts: alerts}, nil
}
