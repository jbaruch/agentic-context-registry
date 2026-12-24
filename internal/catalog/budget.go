package catalog

import (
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
	Bytes             int64         // every downloaded body byte
	Window            time.Duration // pacing window and pass deadline
	RequestTimeout    time.Duration // one request, excluding its pacing wait
	SearchGap         time.Duration // minimum spacing of search pages
	CoreReserve       int           // core quota left for other jobs
	SearchReserve     int           // code search quota left for other jobs
	KnownSources      int           // known sources checked per pass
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

// quota is one rate-limit resource as GitHub reports it.
type quota struct {
	Limit     int   `json:"limit"`
	Remaining int   `json:"remaining"`
	Used      int   `json:"used"`
	Reset     int64 `json:"reset"`
}

// budget paces and caps every request of one pass. Once halted, every later
// request fails without networking.
type budget struct {
	mu        sync.Mutex
	clock     Clock
	limits    Limits
	started   time.Time
	deadline  time.Time
	interval  time.Duration
	allowed   int // affordable core calls
	coreUsed  int
	search    int
	nextCore  time.Time
	nextFind  time.Time
	bytes     int64
	readFails int
	// Quota state from rate_limit, then from every response header.
	startRemaining  int
	remaining       int
	reset           time.Time
	otherPerSecond  float64
	searchRemaining int
	halted          string
	requests        map[string]int
}

func newBudget(clock Clock, limits Limits) *budget {
	now := clock.Now()
	return &budget{clock: clock, limits: limits, started: now, deadline: now.Add(limits.Window), requests: map[string]int{}}
}

// plan derives the affordable core batch: remaining quota minus the other
// jobs' use projected to reset and the reserve, capped locally, then spread
// across the window.
func (b *budget) plan(core, search quota) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()
	b.reset = time.Unix(core.Reset, 0)
	untilReset := min(max(b.reset.Sub(now), 0), time.Hour)
	elapsed := max(time.Hour-untilReset, time.Minute)
	b.otherPerSecond = float64(core.Used) / elapsed.Seconds()
	b.startRemaining, b.remaining = core.Remaining, core.Remaining
	b.searchRemaining = search.Remaining
	b.allowed = min(max(core.Remaining-b.projectedOther(now)-b.limits.CoreReserve, 0), b.limits.CoreCalls)
	if b.allowed > 0 {
		b.interval = b.limits.Window / time.Duration(b.allowed)
	}
}

func (b *budget) projectedOther(now time.Time) int {
	return int(math.Ceil(b.otherPerSecond * max(b.reset.Sub(now), 0).Seconds()))
}

func (b *budget) halt(reason string) error {
	if b.halted == "" {
		b.halted = reason
	}
	return &budgetError{reason: b.halted}
}

// Halted reports why fetching stopped, or "" while it may continue.
func (b *budget) Halted() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.halted
}

type budgetError struct{ reason string }

func (err *budgetError) Error() string { return "crawl budget: " + err.reason }

// errSearchSpent ends discovery paging without stopping verification.
var errSearchSpent = errors.New("crawl budget: search pages spent")

// admit waits for the request's pacing slot or refuses it.
func (b *budget) admit(ctx context.Context, class string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.halted != "" {
		return &budgetError{reason: b.halted}
	}
	var wait time.Duration
	now := b.clock.Now()
	switch class {
	case "search":
		if b.search >= b.limits.SearchCalls || b.searchRemaining <= b.limits.SearchReserve {
			return errSearchSpent
		}
		wait = b.nextFind.Sub(now)
	case "core":
		if b.coreUsed >= b.allowed {
			return b.halt("core call cap")
		}
		if b.remaining-b.limits.CoreReserve-b.projectedOther(now) < 1 {
			return b.halt("core quota headroom")
		}
		wait = b.nextCore.Sub(now)
	}
	if wait > 0 {
		if err := b.clock.Sleep(ctx, wait); err != nil {
			return err
		}
		now = b.clock.Now()
	}
	if !now.Before(b.deadline) {
		return b.halt("deadline")
	}
	switch class {
	case "search":
		b.search++
		b.searchRemaining--
		b.nextFind = now.Add(b.limits.SearchGap)
	case "core":
		b.coreUsed++
		b.nextCore = now.Add(b.interval)
	}
	b.requests[class]++
	return nil
}

// observe updates quota from response headers and halts on throttling.
func (b *budget) observe(response *http.Response) {
	b.mu.Lock()
	defer b.mu.Unlock()
	header := response.Header
	remaining, err := strconv.Atoi(header.Get("X-RateLimit-Remaining"))
	if err == nil {
		switch header.Get("X-RateLimit-Resource") {
		case "core":
			b.remaining = remaining
			if reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				b.reset = time.Unix(reset, 0)
			}
			// Others' observed use since start raises the projection.
			if other := b.startRemaining - remaining - b.coreUsed; other > 0 {
				since := max(b.clock.Now().Sub(b.started), time.Second)
				b.otherPerSecond = max(b.otherPerSecond, float64(other)/since.Seconds())
			}
		case "search", "code_search":
			b.searchRemaining = remaining
		}
	}
	if response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusForbidden &&
		(header.Get("X-RateLimit-Remaining") == "0" || header.Get("Retry-After") != "") {
		b.halt("throttled")
	}
}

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

func (b *budget) readFailures() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.readFails
}

// alerts reports projected quota exhaustion for the owner.
func (b *budget) report(counts map[string]int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock.Now()
	for class, count := range b.requests {
		counts["requests."+class] = count
	}
	counts["bytes"] = int(b.bytes)
	counts["core.affordable"] = b.allowed
	counts["core.remaining"] = b.remaining
	projected := b.remaining - b.projectedOther(now)
	counts["core.projected_at_reset"] = projected
	counts["core.other_per_hour"] = int(math.Round(b.otherPerSecond * 3600))
	var alerts []string
	if b.halted != "" {
		alerts = append(alerts, "fetching stopped: "+b.halted)
	}
	if projected < b.limits.CoreReserve {
		runOut := "now"
		if b.otherPerSecond > 0 && b.remaining > 0 {
			runOut = formatUTC(now.Add(time.Duration(float64(b.remaining) / b.otherPerSecond * float64(time.Second))))
		}
		alerts = append(alerts, fmt.Sprintf("core quota projected below reserve before reset; run-out %s", runOut))
	}
	return alerts
}

// transport is the crawler's final RoundTripper. It admits only HTTPS GETs
// to GitHub's API and its trusted download origins, meters them, and strips
// Authorization from every origin except the API.
type transport struct {
	base   http.RoundTripper
	budget *budget
}

// newHTTPClient returns the client every crawl request goes through. It sets
// no client-wide timeout: the transport bounds each request from admission.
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
	if err := t.budget.admit(request.Context(), class); err != nil {
		return nil, err
	}
	// The deadline starts after the paced wait, so pacing never consumes it.
	ctx, cancel := context.WithTimeout(request.Context(), t.budget.limits.RequestTimeout)
	outbound := request.Clone(ctx)
	if origin != apiOrigin {
		outbound.Header.Del("Authorization")
	}
	response, err := t.base.RoundTrip(outbound)
	if err != nil {
		cancel()
		return nil, err
	}
	t.budget.observe(response)
	response.Body = &meteredBody{ReadCloser: response.Body, budget: t.budget, cancel: cancel}
	return response, nil
}

type meteredBody struct {
	io.ReadCloser
	budget *budget
	cancel context.CancelFunc
}

func (body *meteredBody) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
	return count, body.budget.read(count, err)
}

func (body *meteredBody) Close() error {
	err := body.ReadCloser.Close()
	body.cancel()
	return err
}
