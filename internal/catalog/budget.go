package catalog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const apiOrigin = "https://api.github.com"

// Limits bounds one crawl pass. DefaultLimits holds the production values.
type Limits struct {
	CoreCalls         int           // core API calls, failures included
	SearchCalls       int           // code search pages
	Bytes             int64         // every response body byte
	Window            time.Duration // pacing window and fetching deadline
	RequestTimeout    time.Duration // one request, excluding its pacing wait
	SearchGap         time.Duration // minimum spacing of search pages
	CoreReserve       int           // core quota a pass leaves unspent
	SearchReserve     int           // code search quota a pass leaves unspent
	KnownSources      int           // listed sources checked per pass
	NewSources        int           // new sources admitted per pass
	ConsumerFiles     int           // consumer files read per pass
	LeadsPerFile      int           // unique sources taken from one consumer file
	ConsumerFileBytes int           // one consumer file
}

// DefaultLimits returns the budget the approved design allots to one pass.
func DefaultLimits() Limits {
	return Limits{
		CoreCalls: 400, SearchCalls: 4, Bytes: 512 << 20, Window: 11 * time.Minute, RequestTimeout: 2 * time.Minute, SearchGap: 7 * time.Second,
		CoreReserve: 100, SearchReserve: 2, KnownSources: 40, NewSources: 10, ConsumerFiles: 20, LeadsPerFile: 20,
		ConsumerFileBytes: 384 << 10,
	}
}

// verifyCalls reserves the core reads for one new repository:
// identity, manifest, latest release, tag commit, archive and optional release metadata. Each further
// selector can retry the archive if the previous download failed.
const verifyCalls = 6

// consumerReadCalls is the core cost of reading one consumer file: its
// repository identity and its Contents.
const consumerReadCalls = 2

// quota is one GitHub rate-limit resource as rate_limit reports it.
type quota struct {
	Remaining int   `json:"remaining"`
	Used      int   `json:"used"`
	Reset     int64 `json:"reset"`
}

// budget paces and caps every request and body byte of one pass. Once
// halted, every later request fails without networking.
type budget struct {
	mu        sync.Mutex
	clock     Clock
	limits    Limits
	deadline  time.Time
	allowed   int // affordable core calls
	interval  time.Duration
	nextCore  time.Time
	nextFind  time.Time
	bytes     int64
	readFails int
	halted    string
	requests  map[string]int
	// Core quota from rate_limit, then from every core response.
	remaining      int
	used           int
	quotaCurrent   bool
	reset          time.Time
	baselineUsed   int       // usage already reflected in the opening quota
	windowStart    int       // local core request count at that baseline
	baselineAt     time.Time // when the opening or rollover quota was observed
	outsideUsed    int       // concurrent calls between quota observations
	sampleDuration time.Duration
	retryAfter     string // validated Retry-After advice for a throttled pass
	// Code search quota from rate_limit, then from every search response.
	search         quota
	searchObserved time.Time
	firstPageAt    time.Time
	firstPageUsed  int
	quotaProbe     bool // allows one additional rate_limit read after the observed search window resets
}

func newBudget(clock Clock, limits Limits) *budget {
	return &budget{clock: clock, limits: limits, deadline: clock.Now().Add(limits.Window), allowed: limits.CoreCalls, requests: map[string]int{}}
}

// plan derives the affordable core budget from the rate_limit reading:
// remaining quota above the reserve. Calls are paced evenly across the time left until the reset, and
// never faster than the local cap spread across the window; the cap and the
// pass deadline truncate the batch.
func (b *budget) plan(core, search quota) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.search = search
	b.searchObserved = b.clock.Now()
	now := b.clock.Now()
	b.remaining, b.reset = core.Remaining, time.Unix(core.Reset, 0)
	b.used, b.quotaCurrent = core.Used, true
	b.baselineAt, b.baselineUsed, b.windowStart = now, core.Used, b.requests["core"]
	affordable := max(core.Remaining-b.limits.CoreReserve, 0)
	b.allowed = min(affordable, b.limits.CoreCalls)
	if b.allowed > 0 {
		b.interval = max(b.limits.Window/time.Duration(b.allowed), max(b.reset.Sub(now), 0)/time.Duration(affordable))
	}
}

// projectedOutside projects only concurrent usage observed since the opening reading.
func (b *budget) projectedOutside(now time.Time) int {
	if b.outsideUsed == 0 || !now.Before(b.reset) {
		return 0
	}
	if b.sampleDuration <= 0 {
		return b.remaining
	}
	projected := math.Ceil(float64(b.outsideUsed) * b.reset.Sub(now).Seconds() / b.sampleDuration.Seconds())
	if projected >= float64(b.remaining) {
		return b.remaining
	}
	return int(projected)
}

// halt records the first stop reason. The caller holds b.mu.
func (b *budget) halt(reason string) error {
	if b.halted == "" {
		b.halted = reason
	}
	return &budgetError{reason: b.halted}
}

func (b *budget) stop(reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.halt(reason)
}

func (b *budget) throttle(header http.Header) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.halt("throttled")
	value := header.Get("Retry-After")
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		b.retryAfter = fmt.Sprintf("retry after %d seconds", seconds)
	} else if at, err := http.ParseTime(value); err == nil {
		b.retryAfter = "retry after " + formatUTC(at)
	}
}

// haltReason reports why fetching stopped, or "" while it may continue.
func (b *budget) haltReason() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.halted
}

// spare reports how many more core calls the pass can make within its cap,
// quota headroom and deadline, so discovery spends only when its leads can
// land.
func (b *budget) spare() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.spareFrom(b.clock.Now())
}

// spareAfterSearch is spare once the next search's pacing wait has passed.
func (b *budget) spareAfterSearch() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	start := b.clock.Now()
	if b.nextFind.After(start) {
		start = b.nextFind
	}
	return b.spareFrom(start)
}

// spareFrom is spare for core calls paced from start. The caller holds b.mu.
func (b *budget) spareFrom(start time.Time) int {
	if b.halted != "" {
		return 0
	}
	left := min(b.allowed-b.requests["core"], b.remaining-b.limits.CoreReserve-b.projectedOutside(start))
	if b.nextCore.After(start) {
		start = b.nextCore
	}
	if !start.Before(b.deadline) || left <= 0 {
		return 0
	}
	if b.interval <= 0 {
		return left
	}
	return min(left, int((b.deadline.Sub(start)-1)/b.interval)+1)
}

type budgetError struct{ reason string }

func (err *budgetError) Error() string { return "crawl budget: " + err.reason }

// admit waits for the request's pacing slot or refuses it, and returns how
// long the request may run: its timeout, cut short by the pass deadline. It
// never sleeps past the deadline and holds no lock while sleeping.
func (b *budget) admit(ctx context.Context, class string) (time.Duration, error) {
	b.mu.Lock()
	if b.halted != "" {
		b.mu.Unlock()
		return 0, &budgetError{reason: b.halted}
	}
	now := b.clock.Now()
	start := now
	switch class {
	case "rate_limit":
		if b.requests[class] > 0 && !b.quotaProbe {
			b.mu.Unlock()
			return 0, errors.New("crawl budget: additional rate_limit read is outside the pass budget")
		}
		b.quotaProbe = false
	case "search":
		if b.requests[class] >= b.limits.SearchCalls || b.search.Remaining <= b.limits.SearchReserve {
			b.mu.Unlock()
			return 0, errSearchSpent
		}
		if b.nextFind.After(now) {
			start = b.nextFind
		}
	case "core":
		if b.requests[class] >= b.limits.CoreCalls {
			defer b.mu.Unlock()
			return 0, b.halt("core call cap")
		}
		if b.requests[class] >= b.allowed || b.remaining-b.limits.CoreReserve-b.projectedOutside(now) < 1 {
			defer b.mu.Unlock()
			return 0, b.halt("core quota headroom")
		}
		if b.nextCore.After(now) {
			start = b.nextCore
		}
	}
	if !start.Before(b.deadline) {
		defer b.mu.Unlock()
		return 0, b.halt("deadline")
	}
	switch class {
	case "core":
		b.nextCore = start.Add(b.interval)
	case "search":
		b.nextFind = start.Add(b.limits.SearchGap)

	}
	b.requests[class]++
	b.mu.Unlock()

	if wait := start.Sub(now); wait > 0 {
		if err := b.clock.Sleep(ctx, wait); err != nil {
			b.release(class)
			return 0, err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now = b.clock.Now()
	if b.halted != "" {
		b.requests[class]--
		return 0, &budgetError{reason: b.halted}
	}
	if class == "search" {
		b.searchObserved = time.Time{}
		b.search.Remaining--
	}
	if class == "core" {
		b.quotaCurrent = false // Only a response with quota headers confirms usage.
	}
	return min(b.limits.RequestTimeout, b.deadline.Sub(now)), nil
}

// release uncounts a request that never left.
func (b *budget) release(class string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.requests[class]--
}

// errSearchSpent ends discovery paging without stopping verification.
var errSearchSpent = errors.New("crawl budget: search pages spent")

// observeSearch tracks code search quota from a search response. Missing or
// malformed quota headers halt fetching.
func (b *budget) observeSearch(header http.Header) {
	q, ok := readQuota(header, "code_search")
	b.mu.Lock()
	defer b.mu.Unlock()
	if !ok {
		b.searchObserved = time.Time{}
		b.halt("quota headers missing")
		return
	}
	now := b.clock.Now()
	if b.firstPageAt.IsZero() || q.Reset != b.search.Reset {
		b.firstPageAt, b.firstPageUsed = now, q.Used
	}
	b.search, b.searchObserved = q, now
}

func readQuota(header http.Header, resource string) (quota, bool) {
	remaining, remainingErr := strconv.Atoi(header.Get("X-RateLimit-Remaining"))
	used, usedErr := strconv.Atoi(header.Get("X-RateLimit-Used"))
	reset, resetErr := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64)
	valid := header.Get("X-RateLimit-Resource") == resource && errors.Join(remainingErr, usedErr, resetErr) == nil &&
		remaining >= 0 && used >= 0 && reset > 0
	return quota{Remaining: remaining, Used: used, Reset: reset}, valid
}

// observe tracks core quota from a core response. Missing or malformed quota
// headers halt fetching, because the headroom they feed would go stale.
func (b *budget) observe(header http.Header) {
	q, ok := readQuota(header, "core")
	b.mu.Lock()
	defer b.mu.Unlock()
	if !ok {
		b.halt("quota headers missing")
		return
	}
	b.observeCore(q)
}

// observeCore updates the quota without changing the pass cap. The caller holds b.mu.
func (b *budget) observeCore(q quota) {
	now := b.clock.Now()
	if resetAt := time.Unix(q.Reset, 0); !resetAt.Equal(b.reset) {
		b.baselineAt = now
		b.reset, b.baselineUsed, b.windowStart = resetAt, q.Used, b.requests["core"]
	}
	b.outsideUsed = max(q.Used-b.baselineUsed-(b.requests["core"]-b.windowStart), 0)
	b.sampleDuration = now.Sub(b.baselineAt)
	b.remaining, b.used, b.quotaCurrent = q.Remaining, q.Used, true
}

// room returns how many body bytes the next read may take: what is left of
// the cap plus one, so a body over the cap is detected without reading on.
func (b *budget) room() (int64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.bytes > b.limits.Bytes {
		return 0, b.halt("download byte cap")
	}
	return b.limits.Bytes - b.bytes + 1, nil
}

// read meters one body read and counts a failed one.
func (b *budget) read(count int, err error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bytes += int64(count)
	if b.bytes > b.limits.Bytes {
		return b.halt("download byte cap")
	}
	if err != nil && !errors.Is(err, io.EOF) {
		b.readFails++
	}
	return err
}

// readFailures counts body reads that failed, so a caller can tell a broken
// transfer from invalid content.
func (b *budget) readFailures() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.readFails
}

// haltAdvice tells the owner what to do after each stop reason.
var haltAdvice = map[string]string{
	"core call cap":         "the next pass continues; raise Limits.CoreCalls only if core.utilization_percent leaves room",
	"core quota headroom":   "wait for the core quota to reset before retrying",
	"deadline":              "GitHub was slow or the quota forced slow pacing; compare requests.core with core.affordable before changing Limits.Window",
	"quota headers missing": "GitHub omitted rate-limit headers; check https://www.githubstatus.com and rerun after the reset",
	"download byte cap":     "a response exceeded the byte budget; check bytes and raise Limits.Bytes only for a known large plugin",
	"throttled":             "GitHub rate-limited the token; rerun after the reset, and check that nothing else uses the crawler's token",
}

// prepareQuotaProbe admits at most one additional quota read per pass.
func (b *budget) prepareQuotaProbe(forSearch bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()
	if forSearch && (b.search.Remaining > b.limits.SearchReserve || b.requests["search"] >= b.limits.SearchCalls) {
		return false
	}
	b.quotaProbe = b.requests["rate_limit"] == 1 && b.halted == "" && now.Before(b.deadline) &&
		!b.searchObserved.IsZero() && b.search.Reset > 0 && now.Unix() >= b.search.Reset
	return b.quotaProbe
}

// report attributes each quota window to the dedicated crawler principal.
// A request without confirmed usage leaves that resource unavailable.
func (b *budget) report(counts map[string]int) (string, string, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()
	for class, count := range b.requests {
		counts["requests."+class] = count
	}
	counts["bytes"] = int(b.bytes)
	counts["core.affordable"] = b.allowed
	var alerts []string
	if b.halted != "" {
		advice := haltAdvice[b.halted]
		switch {
		case b.halted == "throttled" && b.retryAfter != "":
			advice = b.retryAfter
		case b.halted == "core quota headroom" && !b.quotaCurrent:
			advice = "retry with a fresh core quota reading"
		case b.halted == "core quota headroom" && b.remaining-b.limits.CoreReserve > b.projectedOutside(now):
			advice = "the planned allowance is spent but core quota is available; retry now for a fresh allowance"
		}
		alerts = append(alerts, "fetching stopped: "+b.halted+"; "+advice)
	}
	coreOut, searchOut := "unavailable", "unavailable"
	if b.quotaCurrent {
		rate := float64(b.used) / max(now.Sub(b.reset.Add(-time.Hour)), time.Minute).Seconds()
		coreOut = quotaSignal(counts, "core", b.remaining, b.used, b.reset, now, rate)
	}
	if !b.searchObserved.IsZero() && now.Unix() < b.search.Reset {
		reset := time.Unix(b.search.Reset, 0)
		var rate float64
		if !b.firstPageAt.IsZero() && b.searchObserved.After(b.firstPageAt) {
			rate = float64(max(b.search.Used-b.firstPageUsed, 0)) / b.searchObserved.Sub(b.firstPageAt).Seconds()
		} else if b.search.Used > 1 {
			// Before a measured interval, prior calls provide a window-average estimate.
			rate = float64(b.search.Used) / max(b.searchObserved.Sub(reset.Add(-time.Minute)), time.Second).Seconds()
		}
		searchOut = quotaSignal(counts, "code_search", b.search.Remaining, b.search.Used, reset, b.searchObserved, rate)
	}
	if coreOut != "none" && coreOut != "unavailable" {
		alerts = append(alerts, "core quota projected to run out at "+coreOut+", before its reset at "+formatUTC(b.reset)+"; lower Limits.CoreCalls, and check that nothing else uses the crawler's token")
	}
	if searchOut != "none" && searchOut != "unavailable" {
		alerts = append(alerts, "code_search quota projected to run out at "+searchOut+", before its reset at "+formatUTC(time.Unix(b.search.Reset, 0))+"; lower Limits.SearchCalls and check the crawler account's usage")
	}
	return coreOut, searchOut, alerts
}

// quotaSignal projects the dedicated crawler principal's observed usage.
func quotaSignal(counts map[string]int, resource string, remaining, used int, reset, now time.Time, rate float64) string {
	counts[resource+".remaining"] = remaining
	counts[resource+".used"] = used
	if limit := remaining + used; limit > 0 {
		counts[resource+".utilization_percent"] = used * 100 / limit
	}
	if resource == "core" {
		counts[resource+".per_hour"] = int(math.Round(rate * 3600))
	} else {
		counts[resource+".per_minute"] = int(math.Round(rate * 60))
	}
	counts[resource+".projected_at_reset"] = remaining - int(math.Ceil(rate*max(reset.Sub(now), 0).Seconds()))
	if remaining <= 0 {
		return formatUTC(now)
	}
	if rate > 0 {
		if at := now.Add(time.Duration(float64(remaining) / rate * float64(time.Second))); at.Before(reset) {
			return formatUTC(at)
		}
	}
	return "none"
}

// transport is the crawler's final RoundTripper. It admits only GETs to
// GitHub's API and its trusted download origins, paces, bounds and meters
// them, strips Authorization from every origin except the API, tracks core
// quota and halts the pass on API throttling.
type transport struct {
	base   http.RoundTripper
	budget *budget
}

// newHTTPClient returns the client every crawl request goes through. It sets
// no client-wide timeout: the transport bounds each request from admission,
// after its pacing wait.
func newHTTPClient(base http.RoundTripper, b *budget) *http.Client {
	return &http.Client{Transport: &transport{base: base, budget: b}}
}

var downloadOrigins = []string{"https://codeload.github.com", "https://objects.githubusercontent.com", "https://release-assets.githubusercontent.com"}

func (t *transport) RoundTrip(request *http.Request) (*http.Response, error) {
	origin := strings.ToLower(request.URL.Scheme) + "://" + strings.ToLower(request.URL.Host)
	class := "download"
	switch {
	case request.Method != http.MethodGet:
		return nil, fmt.Errorf("refuse %s request", request.Method)
	case origin == apiOrigin && request.URL.Path == "/rate_limit":
		class = "rate_limit"
	case origin == apiOrigin && strings.HasPrefix(request.URL.Path, "/search/"):
		class = "search"
	case origin == apiOrigin:
		class = "core"
	case !slices.Contains(downloadOrigins, origin):
		return nil, fmt.Errorf("refuse request to untrusted origin %s", origin)
	}
	timeout, err := t.budget.admit(request.Context(), class)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(request.Context(), timeout)
	outbound := request.Clone(ctx)
	if origin != apiOrigin {
		outbound.Header.Del("Authorization")
	}
	response, err := t.base.RoundTrip(outbound)
	if err != nil {
		cancel()
		return nil, err
	}
	if origin == apiOrigin && response.StatusCode == http.StatusUnauthorized {
		t.budget.stop("credentials rejected")
	}
	response.Body = &meteredBody{ReadCloser: response.Body, budget: t.budget, cancel: cancel}
	if origin == apiOrigin && throttled(response) {
		t.budget.throttle(response.Header)
	}
	switch class {
	case "core":
		t.budget.observe(response.Header)
	case "search":
		t.budget.observeSearch(response.Header)
	}
	return response, nil
}

// throttled reports a primary or secondary GitHub rate limit. A 403 without
// rate-limit headers is judged by its message, which stays readable.
func throttled(response *http.Response) bool {
	header := response.Header
	switch {
	case response.StatusCode == http.StatusTooManyRequests:
		return true
	case response.StatusCode != http.StatusForbidden:
		return false
	case header.Get("X-RateLimit-Remaining") == "0" || header.Get("Retry-After") != "":
		return true
	}
	message, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	response.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(message), response.Body), response.Body}
	return bytes.Contains(bytes.ToLower(message), []byte("secondary rate limit"))
}

type meteredBody struct {
	io.ReadCloser
	budget *budget
	cancel context.CancelFunc
}

func (body *meteredBody) Read(buffer []byte) (int, error) {
	room, err := body.budget.room()
	if err != nil {
		return 0, err
	}
	if int64(len(buffer)) > room {
		buffer = buffer[:room]
	}
	count, err := body.ReadCloser.Read(buffer)
	return count, body.budget.read(count, err)
}

func (body *meteredBody) Close() error {
	err := body.ReadCloser.Close()
	body.cancel()
	return err
}
