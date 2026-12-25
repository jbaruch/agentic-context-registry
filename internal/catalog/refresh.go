package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const expireAfter = 7 * 24 * time.Hour

// Options configures one crawl pass.
type Options struct {
	// Token is the explicit credential provider. A nil provider or an empty
	// token fails the pass before any request; nothing else is consulted.
	Token func(context.Context) string
	// Transport reaches the network beneath the crawler's metering
	// RoundTripper. Nil uses http.DefaultTransport.
	Transport http.RoundTripper
	// Clock supplies the pass time. Nil uses the system clock.
	Clock  Clock
	Limits Limits
}

// Clock supplies time and waiting so tests control pacing.
type Clock interface {
	Now() time.Time
	Sleep(context.Context, time.Duration) error
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) Sleep(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Report is the pass summary: aggregate counts and owner alerts only, never
// names, paths, response bodies or raw errors.
type Report struct {
	Counts map[string]int
	// QuotaRunOut is when the core quota runs out at the current pace: a UTC
	// RFC 3339 time, or "none" when it lasts until its reset.
	QuotaRunOut string
	Alerts      []string
}

// ErrCredentials reports a missing or rejected crawl credential.
var ErrCredentials = errors.New("GitHub credential missing or rejected")

func credentialError() error {
	return diagnostic.WithAdvice(ErrCredentials, "supply a read-only GitHub token with contents: read and retry")
}

type crawler struct {
	limits  Limits
	now     time.Time
	day     int64
	budget  *budget
	api     *api
	prior   map[string]Plugin
	rows    map[string]Plugin // published candidates by source
	partial bool
	fatal   error
	counts  map[string]int
}

// Refresh runs one pass over the validated prior snapshot and returns the
// next snapshot. Failure to start, or a rejected credential, returns an error
// and no snapshot, so the live one stays published.
func Refresh(ctx context.Context, prior Catalog, options Options) (Catalog, Report, error) {
	if options.Clock == nil {
		options.Clock = systemClock{}
	}
	if options.Transport == nil {
		options.Transport = http.DefaultTransport
	}
	now := options.Clock.Now().UTC()
	generatedAt, _ := parseUTC(prior.GeneratedAt)
	if now.Before(generatedAt) {
		return Catalog{}, Report{}, errors.New("system clock precedes prior generated_at: check the clock and the snapshot timestamp")
	}
	token := ""
	if options.Token != nil {
		token = strings.TrimSpace(options.Token(ctx))
	}
	if token == "" {
		return Catalog{}, Report{}, credentialError()
	}
	b := newBudget(options.Clock, options.Limits)
	c := &crawler{
		limits: options.Limits, now: now, day: now.Unix() / 86400, budget: b,
		api:   &api{client: newHTTPClient(options.Transport, b), token: token},
		prior: map[string]Plugin{}, rows: map[string]Plugin{}, counts: map[string]int{},
	}
	for _, plugin := range prior.Plugins {
		c.prior[plugin.Source] = plugin
		c.rows[plugin.Source] = plugin
	}
	core, err := c.api.rateLimit(ctx)
	if c.rejected(err) {
		return Catalog{}, Report{}, c.fatal
	}
	if err != nil {
		return Catalog{}, Report{}, diagnostic.WithAdvice(fmt.Errorf("read rate limits: %w", err), "retry the pass later")
	}
	b.plan(core)
	c.checkKnown(ctx)
	if c.fatal != nil {
		return Catalog{}, Report{}, c.fatal
	}
	return c.publish()
}

func (c *crawler) count(key string) { c.counts[key]++ }

func (c *crawler) remove(source, reason string) {
	delete(c.rows, source)
	c.count("removed." + reason)
}

// rejected records a credential rejection as fatal and reports it.
func (c *crawler) rejected(err error) bool {
	if status(err) != http.StatusUnauthorized {
		return false
	}
	c.fatal = credentialError()
	return true
}

// deferOne keeps a prior row unchanged after an inconclusive read.
func (c *crawler) deferOne() {
	c.partial = true
	c.count("deferred")
}

func (c *crawler) checkedAt(plugin Plugin) time.Time {
	checked, _ := parseUTC(plugin.CheckedAt)
	return checked
}

// rotate shifts values by the UTC day so every one gets a turn.
func (c *crawler) rotate(values []string) []string {
	if len(values) == 0 {
		return values
	}
	shift := int(c.day % int64(len(values)))
	return slices.Concat(values[shift:], values[:shift])
}

// checkKnown revisits listed sources by repository in a daily rotation,
// within the known-source slots.
func (c *crawler) checkKnown(ctx context.Context) {
	byRepository := map[string][]string{}
	var repositories []string
	for source := range c.prior {
		key, _, _ := strings.Cut(source, "#")
		if byRepository[key] == nil {
			repositories = append(repositories, key)
		}
		byRepository[key] = append(byRepository[key], source)
	}
	slices.Sort(repositories)
	// A repository larger than the remaining slots is checked in rotation
	// as far as they reach; the rest wait for a later pass.
	slots := c.limits.KnownSources
	for _, key := range c.rotate(repositories) {
		sources := byRepository[key]
		slices.Sort(sources)
		if slots <= 0 || c.budget.haltReason() != "" || c.fatal != nil {
			c.partial = true
			c.counts["skipped"] += len(sources)
			continue
		}
		if len(sources) > slots {
			sources = c.rotate(sources)
			c.partial = true
			c.counts["skipped"] += len(sources) - slots
			sources = sources[:slots]
		}
		slots -= len(sources)
		repository, _ := dependency.ParseSource(key)
		c.checkRepository(ctx, repository, sources)
	}
}

// identity confirms one public repository from a single GET, rechecking a
// 404 once. It returns "" when public, otherwise the removal reason or
// "deferred".
func (c *crawler) identity(ctx context.Context, repository dependency.Repository) (string, int64) {
	info, err := c.api.repository(ctx, repository)
	if status(err) == http.StatusNotFound {
		info, err = c.api.repository(ctx, repository)
	}
	switch {
	case c.rejected(err):
		return "deferred", 0
	case status(err) == http.StatusNotFound:
		return "missing", 0
	case err != nil || info.ID <= 0 || info.Private == nil || info.Visibility == "":
		return "deferred", 0
	case !strings.EqualFold(info.FullName, repository.FullName()):
		return "moved", 0
	case *info.Private || info.Visibility != "public":
		return "nonpublic", 0
	}
	return "", info.ID
}

func manifestPath(source string) string {
	if _, plugin, selected := strings.Cut(source, "#"); selected {
		return "plugins/" + plugin + "/" + manifest.Filename
	}
	return manifest.Filename
}

// checkRepository light-checks the given listed sources of one repository:
// public identity, the same repository ID and the default-branch manifest.
// A light check never advances checked_at.
func (c *crawler) checkRepository(ctx context.Context, repository dependency.Repository, sources []string) {
	verdict, id := c.identity(ctx, repository)
	switch verdict {
	case "":
	case "deferred":
		for range sources {
			c.deferOne()
		}
		return
	default:
		for _, source := range sources {
			c.remove(source, verdict)
		}
		return
	}
	for _, source := range sources {
		if c.prior[source].RepositoryID != repositoryID(id) {
			// The name now belongs to another repository.
			c.remove(source, "reused")
			continue
		}
		exists, err := c.api.regularFile(ctx, repository, manifestPath(source))
		switch {
		case c.rejected(err):
			return
		case exists:
			c.count("confirmed")
		case err != nil:
			c.deferOne()
		default:
			c.remove(source, "withdrawn")
		}
	}
}

// publish drops rows seven days past their full verification, packs the
// rest within the size limit and reports budget and quota alerts.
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
	plugins, omitted, err := pack(generated, c.partial, rows)
	if err != nil {
		return Catalog{}, Report{}, err
	}
	runOut, alerts := c.budget.report(c.counts)
	if omitted {
		c.partial = true
		c.counts["overflow"] = len(rows) - len(plugins)
		alerts = append(alerts, "snapshot size limit omitted rows")
	}
	c.counts["published"] = len(plugins)
	value := Catalog{SchemaVersion: schemaVersion, GeneratedAt: generated, Partial: c.partial, Plugins: plugins}
	return value, Report{Counts: c.counts, QuotaRunOut: runOut, Alerts: alerts}, nil
}

func repositoryID(id int64) string { return strconv.FormatInt(id, 10) }
