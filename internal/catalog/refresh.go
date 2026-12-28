package catalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"go.yaml.in/yaml/v4"
)

const (
	fullCheckEvery = 5 * 24 * time.Hour
	expireAfter    = 7 * 24 * time.Hour

	producerQuery = `schemaVersion filename:agent-plugin.yaml`
	consumerQuery = `schemaVersion "github:" filename:agents.yaml`
)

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
	// PriorChecked counts prior entries with a conclusive repository identity or manifest check.
	PriorChecked int
	Counts       map[string]int
	// QuotaRunOut is when the core quota runs out at the current pace: a UTC
	// RFC 3339 time, "none" when it lasts until reset, or "unavailable"
	// when GitHub has not confirmed usage.
	QuotaRunOut string
	// SearchRunOut uses the same format for the independent code-search quota.
	SearchRunOut string
	Alerts       []string
}

// ErrCredentials reports a missing or rejected crawl credential.
var ErrCredentials = errors.New("GitHub credential missing or rejected")

func credentialError() error {
	return diagnostic.WithAdvice(ErrCredentials, "supply a read-only GitHub token with contents: read and retry")
}

type crawler struct {
	priorChecked int
	limits       Limits
	now          time.Time
	day          int64
	budget       *budget
	api          *api
	github       *dependency.GitHubClient
	warnings     *countingWriter
	repositories map[dependency.Repository]*repositoryCache
	stars        map[string]int64 // latest valid count this pass by repository ID
	prior        map[string]Plugin
	rows         map[string]Plugin // published candidates by source
	added        map[string]bool   // rows admitted or replaced from scratch
	partial      bool
	fatal        error
	counts       map[string]int
}

// ErrFuturePrior indicates the previous snapshot postdates the pass.
var ErrFuturePrior = errors.New("system clock precedes prior generated_at: check the system clock and the snapshot timestamp")

// Refresh runs one pass over the validated prior snapshot, then discovers
// new sources while verification capacity remains, and returns the next
// snapshot. Failure to start, or a rejected credential, returns an error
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
		return Catalog{}, Report{}, ErrFuturePrior
	}
	token := ""
	if options.Token != nil {
		token = strings.TrimSpace(options.Token(ctx))
	}
	if token == "" {
		return Catalog{}, Report{}, credentialError()
	}
	b := newBudget(options.Clock, options.Limits)
	httpClient := newHTTPClient(options.Transport, b)
	c := &crawler{
		partial: prior.Partial,
		limits:  options.Limits, now: now, day: now.Unix() / 86400, budget: b,
		api: &api{client: httpClient, token: token},
		github: dependency.NewGitHubClient(dependency.WithHTTPClient(httpClient),
			dependency.WithTokenProvider(func(context.Context) string { return token })),
		repositories: map[dependency.Repository]*repositoryCache{},
		stars:        map[string]int64{},
		warnings:     &countingWriter{}, prior: map[string]Plugin{}, rows: map[string]Plugin{},
		added: map[string]bool{}, counts: map[string]int{},
	}
	for _, plugin := range prior.Plugins {
		c.prior[plugin.Source] = plugin
		c.rows[plugin.Source] = plugin
	}
	core, search, err := c.api.rateLimit(ctx)
	if c.rejected(err) {
		return Catalog{}, Report{}, c.fatal
	}
	if err != nil {
		advice := "retry the pass later"
		if b.retryAfter != "" {
			advice = b.retryAfter
		}
		return Catalog{}, Report{}, diagnostic.WithAdvice(fmt.Errorf("read rate limits: %w", err), advice)
	}
	b.plan(core, search)
	c.checkKnown(ctx)
	if c.fatal == nil {
		if b.spare() >= verifyCalls {
			c.checkLeads(ctx, c.discover(ctx))
		} else {
			// No lead could be verified, so its search would be wasted.
			c.partial = true
			c.count("skipped.discovery")
		}
	}
	if c.fatal == nil {
		c.refreshQuota(ctx, false)
	}
	if b.haltReason() == "credentials rejected" {
		return Catalog{}, Report{}, credentialError()
	}
	if c.fatal != nil {
		return Catalog{}, Report{}, c.fatal
	}
	return c.publish()
}

// refreshQuota uses the pass's single extra probe when an expired reading
// would block a search or leave the published report stale.
func (c *crawler) refreshQuota(ctx context.Context, forSearch bool) bool {
	if !c.budget.prepareQuotaProbe(forSearch) {
		return false
	}
	core, search, err := c.api.rateLimit(ctx)
	if err != nil {
		c.rejected(err)
		c.count("failed.quota_refresh")
		return true
	}
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	c.budget.observeCore(core)
	c.budget.firstPageAt = time.Time{}
	c.budget.search, c.budget.searchObserved = search, c.budget.clock.Now()
	return true
}

func (c *crawler) count(key string) { c.counts[key]++ }

func (c *crawler) remove(source, reason string) {
	if _, listed := c.rows[source]; listed {
		delete(c.rows, source)
		c.count("removed." + reason)
	} else {
		c.count("rejected." + reason)
	}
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
func (c *crawler) rotate(values []string, stride int) []string {
	if len(values) == 0 {
		return values
	}
	shift := int((c.day * int64(stride)) % int64(len(values)))
	return slices.Concat(values[shift:], values[:shift])
}

func (c *crawler) compareKnown(a, b string) int {
	left, right := c.checkedAt(c.prior[a]), c.checkedAt(c.prior[b])
	leftDue := c.now.Sub(left) >= fullCheckEvery
	rightDue := c.now.Sub(right) >= fullCheckEvery
	switch {
	case leftDue && rightDue:
		return left.Compare(right)
	case leftDue:
		return -1
	case rightDue:
		return 1
	default:
		return 0
	}
}

// checkKnown revisits listed sources by repository, due full checks oldest
// first, then the rest in a daily rotation, within the known-source slots.
func (c *crawler) checkKnown(ctx context.Context) {
	ordered := c.rotate(slices.Sorted(maps.Keys(c.prior)), c.limits.KnownSources)
	slices.SortStableFunc(ordered, c.compareKnown)
	byRepository := map[string][]string{}
	slots := map[string]int{}
	var repositories []string
	for i, source := range ordered {
		key, _, _ := strings.Cut(source, "#")
		if len(byRepository[key]) == 0 {
			repositories = append(repositories, key)
		}
		byRepository[key] = append(byRepository[key], source)
		if i < c.limits.KnownSources {
			slots[key]++
		}
	}
	for _, key := range repositories {
		sources := byRepository[key]
		if slots[key] == 0 || c.budget.haltReason() != "" || c.fatal != nil {
			c.partial = true
			c.counts["skipped"] += len(sources)
			continue
		}
		repository, _ := dependency.ParseSource(key)
		c.checkRepository(ctx, repository, sources, slots[key])
	}
}

// discover reads the producer and consumer search channels one page at a
// time and returns new sources in admission order, at most NewSources of
// them. Each admitted lead reserves its verification calls, and no search
// page, consumer file or further lead is read once its leads could no
// longer be verified behind the reserved ones.
func (c *crawler) discover(ctx context.Context) []string {
	var leads []string
	seen := map[string]bool{}
	queued := map[string][]string{}
	reserved := 0
	// admit queues source if its verification still fits and reports
	// whether a further lead could.
	admit := func(source string) bool {
		if seen[source] || c.prior[source].Source != "" {
			return true
		}
		if scheme, err := dependency.SourceScheme(source); err != nil || scheme != dependency.SchemeGitHub {
			return true
		}
		if len(leads) >= c.limits.NewSources {
			c.partial = true
			return false
		}
		seen[source] = true
		key, _, _ := strings.Cut(source, "#")
		group := append(queued[key], source)
		cost := groupCalls(key, group) - groupCalls(key, queued[key])
		if c.budget.spare() < reserved+cost {
			c.partial = true
			c.count("skipped")
			return true // later hits may be siblings of an admitted lead
		}
		queued[key] = group
		reserved += cost
		leads = append(leads, source)
		return true
	}
	files := 0
	visit := func(channel int, hits []searchHit, rotation int64) bool {
		for offset := range hits {
			// Advance within a page each time it gets first turn.
			hit := hits[(int(rotation%int64(len(hits)))+offset)%len(hits)]
			if len(leads) >= c.limits.NewSources || c.fatal != nil {
				c.partial = true
				return false
			}
			if channel == 0 {
				if source, ok := producerSource(hit); ok && !admit(source) {
					return false
				}
				continue
			}
			if !publicHit(hit) || path.Base(hit.Path) != dependency.ProjectFilename || !cleanPath(hit.Path) {
				continue
			}
			if files >= c.limits.ConsumerFiles {
				c.partial = true
				return true
			}
			if c.budget.spare() < reserved+consumerReadCalls+verifyCalls {
				// Reading the file would leave too little to verify a lead from it.
				c.partial = true
				c.count("skipped.consumer")
				return true
			}
			files++
			for _, source := range c.consumerSources(ctx, hit, rotation/int64(len(hits))) {
				if !admit(source) {
					return false
				}
			}
		}
		return true
	}
	more := func(channel int) bool {
		spare := c.budget.spareAfterSearch() - reserved
		if len(leads) >= c.limits.NewSources || c.fatal != nil || spare < verifyCalls {
			c.partial = true
			return false
		}
		if channel == 1 && (files >= c.limits.ConsumerFiles || spare < consumerReadCalls+verifyCalls) {
			c.partial = true
			c.count("skipped.consumer")
			return false
		}
		return true
	}
	c.search(ctx, more, visit, producerQuery, consumerQuery)
	c.counts["leads"] = len(leads)
	return leads
}

// search uses page one's total to rotate the first page and first hit
// considered. Both channels get priority in turn, even with a single slot.
func (c *crawler) search(ctx context.Context, more func(int) bool, visit func(int, []searchHit, int64) bool, queries ...string) {
	read := func(channel, page, firstTotal int) searchPage {
		if c.refreshQuota(ctx, true) && (c.fatal != nil || !more(channel)) {
			return searchPage{}
		}
		result, err := c.api.search(ctx, queries[channel], page)
		if err != nil {
			c.rejected(err)
			c.partial = true
			c.count("deferred.search")
		} else if *result.Incomplete || (page > 1 && result.Total != firstTotal) {
			c.partial = true
			c.count("incomplete.search")
		}
		return result
	}
	turn := c.day / int64(len(queries))
	for offset := range queries {
		channel := (int(c.day%int64(len(queries))) + offset) % len(queries)
		if !more(channel) {
			continue
		}
		first := read(channel, 1, 0)
		if c.fatal != nil {
			return
		}
		pages := max(1, (min(first.Total, 1000)+99)/100)
		rotation := turn / int64(pages)
		primary := 1 + int(turn%int64(pages))
		c.partial = c.partial || pages > 2
		if primary != 1 && more(channel) {
			result := read(channel, primary, first.Total)
			if c.fatal != nil || !visit(channel, result.Items, rotation) {
				return
			}
		}
		if !visit(channel, first.Items, rotation) {
			return
		}
		if primary == 1 && pages > 1 && more(channel) {
			result := read(channel, 2+int(rotation%int64(pages-1)), first.Total)
			if c.fatal != nil || !visit(channel, result.Items, rotation) {
				return
			}
		}
	}
}

func publicHit(hit searchHit) bool {
	return hit.Repository.ID > 0 && hit.Repository.Private != nil && !*hit.Repository.Private
}

func cleanPath(value string) bool {
	return value != "" && path.Clean(value) == value && !strings.HasPrefix(value, "/") && !strings.HasPrefix(value, "../") && value != ".."
}

// producerSource maps only a root manifest and plugins/<slug>/ manifests.
func producerSource(hit searchHit) (string, bool) {
	if !publicHit(hit) {
		return "", false
	}
	source := "github:" + strings.ToLower(hit.Repository.FullName)
	switch {
	case hit.Path == manifest.Filename:
	case strings.HasPrefix(hit.Path, "plugins/") && strings.Count(hit.Path, "/") == 2 && path.Base(hit.Path) == manifest.Filename:
		source += "#" + strings.Split(hit.Path, "/")[1]
	default:
		return "", false
	}
	scheme, err := dependency.SourceScheme(source)
	return source, err == nil && scheme == dependency.SchemeGitHub
}

// consumerSources reads one public consumer file after an identity check and
// returns its GitHub dependency sources. Pins, paths and holds are ignored.
func (c *crawler) consumerSources(ctx context.Context, hit searchHit, rotation int64) []string {
	repository, err := dependency.ParseSource("github:" + strings.ToLower(hit.Repository.FullName))
	if err != nil {
		return nil
	}
	if verdict, _ := c.identity(ctx, repository); verdict != "" {
		if verdict == "deferred" {
			c.count("deferred.consumer")
			c.partial = true
		}
		return nil
	}
	contents, present, err := c.api.file(ctx, repository, hit.Path, c.limits.ConsumerFileBytes)
	if c.rejected(err) {
		return nil
	}
	if err != nil {
		// Inconclusive or over the size bound: its declarations were skipped.
		c.count("deferred.consumer")
		c.partial = true
		c.count("consumer.unreadable")
		return nil
	}
	if !present {
		c.count("consumer.unreadable")
		return nil
	}
	var project struct {
		Dependencies []struct {
			Source string `yaml:"source"`
		} `yaml:"dependencies"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(contents))
	if decoder.Decode(&project) != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		c.count("consumer.unreadable")
		return nil
	}
	var sources []string
	seen := map[string]bool{}
	for _, declaration := range project.Dependencies {
		source := declaration.Source
		if seen[source] || c.prior[source].Source != "" {
			continue
		}
		if scheme, err := dependency.SourceScheme(source); err != nil || scheme != dependency.SchemeGitHub {
			continue
		}
		seen[source] = true
		sources = append(sources, source)
	}
	c.count("consumer.files")
	if len(sources) == 0 {
		return nil
	}
	// Each time this file gets first turn, advance past a different lead.
	start := int(rotation % int64(len(sources)))
	sources = slices.Concat(sources[start:], sources[:start])
	if len(sources) > c.limits.LeadsPerFile {
		c.partial = true
		sources = sources[:c.limits.LeadsPerFile]
	}
	return sources
}

// groupCalls reserves one verification per repository, plus a shallow root
// lookup if a recursive tree cannot answer for both root and selectors.
func groupCalls(repository string, sources []string) int {
	if len(sources) == 0 {
		return 0
	}
	if len(sources) > 1 && slices.Contains(sources, repository) {
		return verifyCalls + 1
	}
	return verifyCalls
}

// checkLeads verifies new sources from scratch, grouped by repository.
func (c *crawler) checkLeads(ctx context.Context, leads []string) {
	before := c.counts["deferred"]
	byRepository := map[string][]string{}
	var repositories []string
	for _, source := range leads {
		key, _, _ := strings.Cut(source, "#")
		if byRepository[key] == nil {
			repositories = append(repositories, key)
		}
		byRepository[key] = append(byRepository[key], source)
	}
	for _, key := range repositories {
		// Discovery reserved each group's calls, but outside use of the
		// token may have spent them since.
		if c.fatal != nil || c.budget.spare() < groupCalls(key, byRepository[key]) {
			c.partial = true
			c.counts["skipped"] += len(byRepository[key])
			continue
		}
		repository, _ := dependency.ParseSource(key)
		c.checkRepository(ctx, repository, byRepository[key], len(byRepository[key]))
	}
	if deferred := c.counts["deferred"] - before; deferred > 0 {
		c.counts["deferred.leads"] = deferred
	}
}

// identity confirms one public repository from a single GET, rechecking a
// 404 once. It returns "" when public, otherwise the removal reason or
// "deferred".
func (c *crawler) identity(ctx context.Context, repository dependency.Repository) (string, repositoryInfo) {
	info, err := c.api.repository(ctx, repository)
	if status(err) == http.StatusNotFound {
		info, err = c.api.repository(ctx, repository)
	}
	switch {
	case c.rejected(err):
		return "deferred", repositoryInfo{}
	case status(err) == http.StatusNotFound:
		return "missing", repositoryInfo{}
	case err != nil || info.ID <= 0 || info.Private == nil || info.Visibility == "" || info.FullName == "",
		info.Stars == nil || *info.Stars < 0 || *info.Stars > maxStars:
		return "deferred", repositoryInfo{}
	case !strings.EqualFold(info.FullName, repository.FullName()):
		return "moved", repositoryInfo{}
	case *info.Private || info.Visibility != "public":
		return "nonpublic", repositoryInfo{}
	}
	c.stars[repositoryID(info.ID)] = *info.Stars
	return "", info
}

func manifestPath(source string) string {
	if _, plugin, selected := strings.Cut(source, "#"); selected {
		return "plugins/" + plugin + "/" + manifest.Filename
	}
	return manifest.Filename
}

// checkRepository applies identity verdicts to all siblings. It checks manifests
// within the slot limit and fully verifies new, changed or due releases.
func (c *crawler) checkRepository(ctx context.Context, repository dependency.Repository, sources []string, slots int) {
	verdict, info := c.identity(ctx, repository)
	switch verdict {
	case "":
	case "deferred":
		for range sources {
			c.deferOne()
		}
		return
	default:
		for _, source := range sources {
			if _, known := c.prior[source]; known {
				c.priorChecked++
			}
			c.remove(source, verdict)
		}
		return
	}
	var present []string
	var eligible []string
	id := info.ID
	for i, source := range sources {
		if prior, known := c.prior[source]; known && prior.RepositoryID != repositoryID(id) {
			c.priorChecked++
			c.remove(source, "reused")
			continue
		}
		if i >= slots {
			c.partial = true
			c.count("skipped")
			continue
		}
		eligible = append(eligible, source)
	}
	if len(eligible) == 0 {
		return
	}
	recursive := slices.ContainsFunc(eligible, func(source string) bool { return strings.Contains(source, "#") })
	cache := c.repositories[repository]
	if cache == nil || cache.id != id {
		cache = &repositoryCache{id: id, recursive: recursive, GitHub: c.github, archives: map[string]downloadResult{}, assets: map[int64]downloadResult{}}
		cache.tree, cache.treeErr = c.api.repositoryTree(ctx, repository, recursive)
		if _, listed := c.prior[eligible[0]]; listed {
			c.repositories[repository] = cache
		}
	} else if recursive && !cache.recursive {
		// Discovery needs selector paths that the listed root's tree did not cover.
		cache.tree, cache.treeErr = c.api.repositoryTree(ctx, repository, true)
		cache.recursive = true
	}
	if c.rejected(cache.treeErr) {
		return
	}
	for _, source := range eligible {
		file := manifestPath(source)
		tree, err := cache.tree, cache.treeErr
		var exists bool
		if err == nil {
			exists, err = tree.regularFile(file)
		}
		if err != nil && cache.recursive && file == manifest.Filename && c.budget.haltReason() == "" {
			// An oversized or incomplete recursive tree can still have a verifiable root.
			tree, err = c.api.repositoryTree(ctx, repository, false)
			if c.rejected(err) {
				return
			}
			if err == nil {
				exists, err = tree.regularFile(file)
			}
		}
		if _, known := c.prior[source]; known && err == nil {
			c.priorChecked++
		}
		switch {
		case exists:
			c.count("confirmed")
			present = append(present, source)
		case err != nil:
			c.deferOne()
		default:
			c.remove(source, "withdrawn")
		}
	}
	if len(present) == 0 {
		return
	}
	release, err := c.github.LatestRelease(ctx, repository)
	commit := ""
	if err == nil {
		commit, err = c.github.ResolveCommit(ctx, repository, "refs/tags/"+release.Tag)
	}
	if err != nil {
		for _, source := range present {
			c.failed(source, err, "no_release")
		}
		return
	}
	resolver := dependency.NewResolverWithWarnings(cache, c.warnings)
	for _, source := range present {
		previous, known := c.prior[source]
		if known && previous.Tag == release.Tag && previous.Commit == commit && c.now.Sub(c.checkedAt(previous)) < fullCheckEvery {
			c.count("unchanged")
			continue
		}
		if c.budget.haltReason() != "" {
			c.deferOne()
			continue
		}
		failures := c.budget.readFailures()
		verified, err := resolver.VerifyReleaseAt(ctx, dependency.Declaration{Source: source, Requested: "latest"}, release, commit)
		if err == nil && verified.ManifestFilename != manifest.Filename {
			err = errors.New("package has no native manifest")
		}
		if err != nil {
			var remote *dependency.RemoteError
			if errors.As(err, &remote) || c.budget.readFailures() != failures {
				c.deferOne()
			} else {
				c.failed(source, err, "invalid")
			}
			continue
		}
		row := c.row(source, id, verified)
		if err := row.validate(c.now); err != nil {
			c.remove(source, "invalid")
			continue
		}
		c.rows[source] = row
		if known {
			c.count("verified")
		} else {
			c.added[source] = true
			c.count("admitted")
		}
	}
}

// failed removes a source on a definitive answer and defers it otherwise.
func (c *crawler) failed(source string, err error, reason string) {
	var remote *dependency.RemoteError
	switch {
	case dependency.IsGitHubStatus(err, http.StatusUnauthorized):
		c.fatal = credentialError()
	case dependency.IsGitHubStatus(err, http.StatusNotFound), dependency.IsGitHubStatus(err, http.StatusUnprocessableEntity):
		c.remove(source, reason)
	case c.budget.haltReason() != "", errors.As(err, &remote), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		c.deferOne()
	case errors.Is(err, dependency.ErrPackageStorage), errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT), errors.Is(err, syscall.EROFS), errors.Is(err, syscall.EIO), errors.Is(err, syscall.EMFILE), errors.Is(err, syscall.ENFILE):
		c.count("deferred.storage")
		c.deferOne()
	case reason == "no_release":
		// A malformed release answer is inconclusive.
		c.deferOne()
	default:
		c.remove(source, reason)
	}
}

func (c *crawler) row(source string, id int64, verified dependency.VerifiedRelease) Plugin {
	value := verified.Manifest
	plugin := Plugin{
		SchemaVersion: SchemaVersion, Source: source, RepositoryID: repositoryID(id),
		Version: verified.Lock.PackageVersion, Tag: verified.Lock.Tag, Commit: verified.Lock.Commit,
		CheckedAt: formatUTC(c.now), Description: safeDescription(value.Description),
		Skills: []string{}, Rules: []string{}, Scripts: []string{}, Hooks: [][2]string{},
	}
	if len(value.OS) > 0 {
		plugin.OS = slices.Compact(slices.Sorted(slices.Values(value.OS)))
	}
	for _, skill := range value.Artifacts.Skills {
		plugin.Skills = append(plugin.Skills, skill.ID)
	}
	for _, rule := range value.Artifacts.Rules {
		plugin.Rules = append(plugin.Rules, rule.ID)
	}
	for _, script := range value.Artifacts.Scripts {
		plugin.Scripts = append(plugin.Scripts, script.ID)
	}
	for _, hook := range value.Artifacts.Hooks {
		plugin.Hooks = append(plugin.Hooks, [2]string{hook.ID, string(hook.Event)})
	}
	slices.Sort(plugin.Skills)
	slices.Sort(plugin.Rules)
	slices.Sort(plugin.Scripts)
	slices.SortFunc(plugin.Hooks, compareHooks)
	return plugin
}

// publish drops rows seven days past their full verification, packs the
// survivors before new rows, and reports backlog, budget and quota alerts.
func (c *crawler) publish() (Catalog, Report, error) {
	var carried, added []Plugin
	var oldestDue time.Time
	due := 0
	for source, plugin := range c.rows {
		if stars, ok := c.stars[plugin.RepositoryID]; ok {
			plugin.Stars = stars
		}
		age := c.now.Sub(c.checkedAt(plugin))
		if age >= expireAfter {
			c.count("expired")
			continue
		}
		if age >= fullCheckEvery {
			due++
			if oldestDue.IsZero() || c.checkedAt(plugin).Before(oldestDue) {
				oldestDue = c.checkedAt(plugin)
			}
		}
		if c.added[source] {
			added = append(added, plugin)
		} else {
			carried = append(carried, plugin)
		}
	}
	generated := formatUTC(c.now)
	plugins, omitted, err := pack(generated, c.partial, carried, added)
	if err != nil {
		return Catalog{}, Report{}, err
	}
	runOut, searchRunOut, alerts := c.budget.report(c.counts)
	if c.counts["failed.quota_refresh"] > 0 {
		alerts = append(alerts, "search quota refresh failed: check GitHub status and retry the report on the next pass")
	}
	if c.counts["incomplete.search"] > 0 {
		alerts = append(alerts, "GitHub returned incomplete code search results: check GitHub status and retry the pass")
	}
	if c.counts["deferred.search"] > 0 {
		alerts = append(alerts, "code search deferred: check search quota, GitHub status and token access, then retry")
	}
	if c.counts["deferred.leads"] > 0 {
		alerts = append(alerts, "lead verification deferred: check GitHub status, token read access and pass limits, then retry")
	}
	if c.counts["deferred.consumer"] > 0 {
		alerts = append(alerts, "consumer reads deferred: check GitHub status, token read access and the consumer file size limit, then retry")
	}
	if c.counts["deferred.storage"] > 0 {
		alerts = append(alerts, "verification deferred: check temporary storage space and permissions, then retry")
	}
	if omitted {
		c.partial = true
		c.counts["overflow"] = len(carried) + len(added) - len(plugins)
		alerts = append(alerts, "snapshot size limit omitted rows; they stay unlisted until found again: if overflow recurs, raise maxBytes in internal/catalog and catalog-json.md")
	}
	c.counts["published"] = len(plugins)
	c.counts["warnings"] = c.warnings.count()
	if due > 0 {
		// At the observed completions per pass, would the oldest due row
		// reach expiry before its turn?
		completed := c.counts["verified"]
		if completed == 0 || !c.now.Add(time.Duration((due+completed-1)/completed)*24*time.Hour).Before(oldestDue.Add(expireAfter)) {
			alerts = append(alerts, fmt.Sprintf("full-check backlog: %d due rows at %d completions per pass; due rows will expire unpublished: check the deferred and requests.core counts, then raise Limits.CoreCalls or run passes more often", due, completed))
		}
	}
	value := Catalog{SchemaVersion: SchemaVersion, GeneratedAt: generated, Partial: c.partial, Plugins: plugins}
	return value, Report{PriorChecked: c.priorChecked, Counts: c.counts, QuotaRunOut: runOut, SearchRunOut: searchRunOut, Alerts: alerts}, nil
}

// repositoryCache shares immutable downloads across the selectors of one
// repository for one pass, and rebuilds release asset endpoints from the
// validated repository and asset ID instead of supplied links.
type repositoryCache struct {
	dependency.GitHub
	id        int64
	tree      repositoryTree
	treeErr   error
	recursive bool
	archives  map[string]downloadResult
	assets    map[int64]downloadResult
}

type downloadResult struct {
	contents []byte
	err      error
}

func (cache *repositoryCache) DownloadArchive(ctx context.Context, repository dependency.Repository, commit string) ([]byte, error) {
	if archive, ok := cache.archives[commit]; ok {
		return archive.contents, archive.err
	}
	archive, err := cache.GitHub.DownloadArchive(ctx, repository, commit)
	cache.archives[commit] = downloadResult{archive, err}
	return archive, err
}

func (cache *repositoryCache) DownloadReleaseAsset(ctx context.Context, repository dependency.Repository, asset dependency.ReleaseAsset) ([]byte, error) {
	if asset.ID <= 0 {
		return nil, errors.New("release asset has no ID")
	}
	if contents, ok := cache.assets[asset.ID]; ok {
		return contents.contents, contents.err
	}
	asset.URL = fmt.Sprintf("%s/repos/%s/%s/releases/assets/%d", apiOrigin, repository.Owner, repository.Name, asset.ID)
	contents, err := cache.GitHub.DownloadReleaseAsset(ctx, repository, asset)
	cache.assets[asset.ID] = downloadResult{contents, err}
	return contents, err
}

// countingWriter counts resolver warnings and discards their text, which may
// name untrusted repository content.
type countingWriter struct {
	mu    sync.Mutex
	lines int
}

func (writer *countingWriter) Write(contents []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	writer.lines += bytes.Count(contents, []byte("\n"))
	return len(contents), nil
}

func (writer *countingWriter) count() int {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return writer.lines
}

func repositoryID(id int64) string { return strconv.FormatInt(id, 10) }
