package catalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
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
	Clock     Clock
	Limits    Limits
}

// Report is the pass summary: aggregate counts and owner alerts only, never
// names, paths, response bodies or raw errors.
type Report struct {
	Counts map[string]int
	Alerts []string
}

// ErrCredentials reports a missing or rejected crawl credential.
var ErrCredentials = errors.New("GitHub credential missing or rejected")

type crawler struct {
	limits   Limits
	now      time.Time
	day      int64
	budget   *budget
	api      *api
	github   *dependency.GitHubClient
	warnings *countingWriter
	prior    map[string]Plugin
	rows     map[string]Plugin // published candidates by source
	added    map[string]bool   // rows admitted or replaced from scratch
	partial  bool
	fatal    error
	counts   map[string]int
	full     int // successful full verifications
}

// Refresh runs one pass over the validated prior snapshot and returns the
// next snapshot. Failure to start, or a rejected credential, returns an error
// and no snapshot, so the live one stays published.
func Refresh(ctx context.Context, prior Catalog, options Options) (Catalog, Report, error) {
	if err := prior.Validate(); err != nil {
		return Catalog{}, Report{}, fmt.Errorf("prior catalog: %w", err)
	}
	token := ""
	if options.Token != nil {
		token = strings.TrimSpace(options.Token(ctx))
	}
	if token == "" {
		return Catalog{}, Report{}, ErrCredentials
	}
	if options.Clock == nil {
		options.Clock = systemClock{}
	}
	if options.Transport == nil {
		options.Transport = http.DefaultTransport
	}
	now := options.Clock.Now().UTC()
	b := newBudget(options.Clock, options.Limits)
	httpClient := newHTTPClient(options.Transport, b)
	c := &crawler{
		limits: options.Limits, now: now, day: now.Unix() / 86400, budget: b,
		api: &api{client: httpClient, token: token},
		github: dependency.NewGitHubClient(dependency.WithHTTPClient(httpClient),
			dependency.WithTokenProvider(func(context.Context) string { return token })),
		warnings: &countingWriter{}, prior: map[string]Plugin{}, rows: map[string]Plugin{},
		added: map[string]bool{}, counts: map[string]int{},
	}
	for _, plugin := range prior.Plugins {
		c.prior[plugin.Source] = plugin
		c.rows[plugin.Source] = plugin
	}
	core, search, err := c.api.rateLimit(ctx)
	if err != nil {
		if status(err) == http.StatusUnauthorized {
			return Catalog{}, Report{}, ErrCredentials
		}
		return Catalog{}, Report{}, fmt.Errorf("read rate limits: %w", err)
	}
	b.plan(core, search)
	c.checkKnown(ctx)
	if c.fatal == nil {
		c.checkLeads(ctx, c.discover(ctx))
	}
	if c.fatal != nil {
		return Catalog{}, Report{}, c.fatal
	}
	return c.publish()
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
	c.fatal = ErrCredentials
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

// checkKnown revisits listed sources, due full checks oldest first, then the
// rest in a daily rotation, within the known-source slots.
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
	if len(repositories) > 0 {
		shift := int(c.day % int64(len(repositories)))
		repositories = append(repositories[shift:], repositories[:shift]...)
	}
	oldest := func(key string) time.Time {
		first := c.now
		for _, source := range byRepository[key] {
			if checked := c.checkedAt(c.prior[source]); checked.Before(first) {
				first = checked
			}
		}
		return first
	}
	due := func(key string) bool { return c.now.Sub(oldest(key)) >= fullCheckEvery }
	slices.SortStableFunc(repositories, func(left, right string) int {
		switch leftDue, rightDue := due(left), due(right); {
		case leftDue && rightDue:
			return oldest(left).Compare(oldest(right))
		case leftDue:
			return -1
		case rightDue:
			return 1
		}
		return 0
	})
	// A repository larger than the remaining slots is checked oldest first as
	// far as they reach; the rest wait for a later pass, before they expire.
	slots := c.limits.KnownSources
	for _, key := range repositories {
		sources := byRepository[key]
		slices.Sort(sources)
		if slots <= 0 || c.budget.Halted() != "" || c.fatal != nil {
			c.partial = true
			c.counts["skipped"] += len(sources)
			continue
		}
		if len(sources) > slots {
			slices.SortStableFunc(sources, func(left, right string) int {
				return c.checkedAt(c.prior[left]).Compare(c.checkedAt(c.prior[right]))
			})
			c.partial = true
			c.counts["skipped"] += len(sources) - slots
			sources = sources[:slots]
		}
		slots -= len(sources)
		repository, _ := dependency.ParseSource(key)
		c.checkRepository(ctx, repository, sources)
	}
}

// discover reads the producer and consumer search channels and returns new
// sources in admission order, at most NewSources of them.
func (c *crawler) discover(ctx context.Context) []string {
	var leads []string
	seen := map[string]bool{}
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
		leads = append(leads, source)
		return true
	}
	channels := c.search(ctx, producerQuery, consumerQuery)
	for _, hit := range channels[0] {
		if source, ok := producerSource(hit); ok && !admit(source) {
			break
		}
	}
	files := 0
	for _, hit := range channels[1] {
		if len(leads) >= c.limits.NewSources || c.budget.Halted() != "" || c.fatal != nil {
			c.partial = true
			break
		}
		if !publicHit(hit) || path.Base(hit.Path) != dependency.ProjectFilename || !cleanPath(hit.Path) {
			continue
		}
		if files >= c.limits.ConsumerFiles {
			c.partial = true
			break
		}
		files++
		for _, source := range c.consumerSources(ctx, hit) {
			if !admit(source) {
				break
			}
		}
	}
	c.counts["leads"] = len(leads)
	return leads
}

// search samples page one of every channel, then one extra page per
// channel rotated by UTC day while the search budget lasts. Unread or
// incomplete results mark the pass partial.
func (c *crawler) search(ctx context.Context, queries ...string) [][]searchHit {
	hits := make([][]searchHit, len(queries))
	pages := make([]int, len(queries))
	for index, query := range queries {
		first, err := c.api.search(ctx, query, 1)
		if c.rejected(err) {
			return hits
		}
		if err != nil {
			c.partial = true
			c.count("deferred.search")
			continue
		}
		hits[index] = first.Items
		pages[index] = min((min(first.Total, 1000)+99)/100, 10)
		c.partial = c.partial || first.Incomplete || pages[index] > 2
	}
	for index, query := range queries {
		if pages[index] < 2 {
			continue
		}
		next, err := c.api.search(ctx, query, 2+int(c.day%int64(pages[index]-1)))
		if c.rejected(err) {
			return hits
		}
		if err != nil {
			c.partial = true
			continue
		}
		hits[index] = append(hits[index], next.Items...)
		c.partial = c.partial || next.Incomplete
	}
	return hits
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
func (c *crawler) consumerSources(ctx context.Context, hit searchHit) []string {
	repository, err := dependency.ParseSource("github:" + strings.ToLower(hit.Repository.FullName))
	if err != nil {
		return nil
	}
	if verdict, _ := c.identity(ctx, repository); verdict != "" {
		if verdict == "deferred" {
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
	for _, declaration := range project.Dependencies {
		if scheme, err := dependency.SourceScheme(declaration.Source); err != nil || scheme != dependency.SchemeGitHub || slices.Contains(sources, declaration.Source) {
			continue
		}
		if len(sources) >= c.limits.LeadsPerFile {
			c.partial = true
			break
		}
		sources = append(sources, declaration.Source)
	}
	c.count("consumer.files")
	return sources
}

// checkLeads verifies new sources from scratch, grouped by repository.
func (c *crawler) checkLeads(ctx context.Context, leads []string) {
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
		if c.budget.Halted() != "" || c.fatal != nil {
			c.partial = true
			c.counts["skipped"] += len(byRepository[key])
			continue
		}
		repository, _ := dependency.ParseSource(key)
		c.checkRepository(ctx, repository, byRepository[key])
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
	case status(err) == http.StatusUnauthorized:
		c.fatal = ErrCredentials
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

// checkRepository applies light checks to every given source of one repository and
// fully verifies the new, changed and due ones.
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
	priorRows := map[string]Plugin{}
	for _, source := range sources {
		if plugin, ok := c.prior[source]; ok {
			if plugin.RepositoryID != repositoryID(id) {
				// The name now belongs to another repository: retire the
				// old row and revalidate the replacement from scratch.
				c.remove(source, "reused")
				continue
			}
			priorRows[source] = plugin
		}
	}
	var present []string
	for _, source := range sources {
		_, exists, err := c.api.file(ctx, repository, manifestPath(source), 1<<20)
		switch {
		case status(err) == http.StatusUnauthorized:
			c.fatal = ErrCredentials
			return
		case exists:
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
	cache := &repositoryCache{GitHub: c.github, archives: map[string][]byte{}, assets: map[int64][]byte{}}
	resolver := dependency.NewResolverWithWarnings(cache, c.warnings)
	for _, source := range present {
		previous, known := priorRows[source]
		if known && previous.Tag == release.Tag && previous.Commit == commit && c.now.Sub(c.checkedAt(previous)) < fullCheckEvery {
			c.count("unchanged")
			continue
		}
		if c.budget.Halted() != "" {
			c.deferOne()
			continue
		}
		failures := c.budget.readFailures()
		verified, err := resolver.VerifyReleaseAt(ctx, dependency.Declaration{Source: source, Requested: "latest"}, release, commit)
		if err == nil && verified.ManifestFilename != manifest.Filename {
			err = errors.New("package has no native manifest")
		}
		if err != nil {
			if c.budget.readFailures() != failures {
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
		if !known {
			c.added[source] = true
			c.count("admitted")
		} else {
			c.count("verified")
		}
		c.full++
	}
}

// failed removes a source on a definitive answer and defers it otherwise.
func (c *crawler) failed(source string, err error, reason string) {
	var remote *dependency.RemoteError
	switch {
	case dependency.IsGitHubStatus(err, http.StatusUnauthorized):
		c.fatal = ErrCredentials
	case dependency.IsGitHubStatus(err, http.StatusNotFound), dependency.IsGitHubStatus(err, http.StatusUnprocessableEntity):
		c.remove(source, reason)
	case c.budget.Halted() != "", errors.As(err, &remote), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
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
		Source: source, RepositoryID: repositoryID(id),
		Version: verified.Lock.PackageVersion, Tag: verified.Lock.Tag, Commit: verified.Lock.Commit,
		CheckedAt: formatUTC(c.now), Description: SafeDescription(value.Description),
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

// publish expires rows past seven days since full verification, packs the
// survivors before new rows, and reports backlog and quota alerts.
func (c *crawler) publish() (Catalog, Report, error) {
	var carried, added []Plugin
	var oldestDue time.Time
	due := 0
	for source, plugin := range c.rows {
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
	plugins, omitted, err := pack(generated, carried, added)
	if err != nil {
		return Catalog{}, Report{}, err
	}
	if omitted {
		c.partial = true
		c.counts["overflow"] = len(carried) + len(added) - len(plugins)
	}
	c.counts["published"] = len(plugins)
	c.counts["warnings"] = c.warnings.count()
	alerts := c.budget.report(c.counts)
	if omitted {
		alerts = append(alerts, "snapshot size limit omitted rows")
	}
	if due > 0 {
		// At the observed completions per pass, would the oldest due row
		// reach expiry before its turn?
		if c.full == 0 || !c.now.Add(time.Duration((due+c.full-1)/c.full)*24*time.Hour).Before(oldestDue.Add(expireAfter)) {
			alerts = append(alerts, fmt.Sprintf("full-check backlog: %d due rows at %d completions per pass", due, c.full))
		}
	}
	value := Catalog{SchemaVersion: SchemaVersion, GeneratedAt: generated, Partial: c.partial, Plugins: plugins}
	if err := value.Validate(); err != nil {
		return Catalog{}, Report{}, fmt.Errorf("refreshed catalog: %w", err)
	}
	return value, Report{Counts: c.counts, Alerts: alerts}, nil
}

// repositoryCache shares immutable downloads across the selectors of one
// repository for one pass, and rebuilds release asset endpoints from the
// validated repository and asset ID instead of supplied links.
type repositoryCache struct {
	dependency.GitHub
	archives map[string][]byte
	assets   map[int64][]byte
}

func (cache *repositoryCache) DownloadArchive(ctx context.Context, repository dependency.Repository, commit string) ([]byte, error) {
	if archive, ok := cache.archives[commit]; ok {
		return archive, nil
	}
	archive, err := cache.GitHub.DownloadArchive(ctx, repository, commit)
	if err == nil {
		cache.archives[commit] = archive
	}
	return archive, err
}

func (cache *repositoryCache) DownloadReleaseAsset(ctx context.Context, repository dependency.Repository, asset dependency.ReleaseAsset) ([]byte, error) {
	if asset.ID <= 0 {
		return nil, errors.New("release asset has no ID")
	}
	if contents, ok := cache.assets[asset.ID]; ok {
		return contents, nil
	}
	asset.URL = fmt.Sprintf("%s/repos/%s/%s/releases/assets/%d", apiOrigin, repository.Owner, repository.Name, asset.ID)
	contents, err := cache.GitHub.DownloadReleaseAsset(ctx, repository, asset)
	if err == nil {
		cache.assets[asset.ID] = contents
	}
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
