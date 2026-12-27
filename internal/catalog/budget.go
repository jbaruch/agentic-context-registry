package catalog

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const apiOrigin = "https://api.github.com"

// Limits bounds one crawl pass. DefaultLimits holds the production values.
type Limits struct {
	CoreCalls      int           // core API calls, failures included
	Bytes          int64         // every response body byte
	Window         time.Duration // fetching deadline, measured from the pass start
	RequestTimeout time.Duration // one request, never past the deadline
	KnownSources   int           // listed sources checked per pass
}

// DefaultLimits returns the budget the approved design allots to one pass.
func DefaultLimits() Limits {
	return Limits{CoreCalls: 400, Bytes: 512 << 20, Window: 11 * time.Minute, RequestTimeout: 2 * time.Minute, KnownSources: 40}
}

// budget caps every request and body byte of one pass. Once halted, every
// later request fails without networking.
type budget struct {
	mu       sync.Mutex
	clock    Clock
	limits   Limits
	deadline time.Time
	bytes    int64
	halted   string
	requests map[string]int
}

func newBudget(clock Clock, limits Limits) *budget {
	return &budget{clock: clock, limits: limits, deadline: clock.Now().Add(limits.Window), requests: map[string]int{}}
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

// haltReason reports why fetching stopped, or "" while it may continue.
func (b *budget) haltReason() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.halted
}

type budgetError struct{ reason string }

func (err *budgetError) Error() string { return "crawl budget: " + err.reason }

// admit counts one request or refuses it, and returns how long the request
// may run: its timeout, cut short by the pass deadline.
func (b *budget) admit(class string) (time.Duration, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.halted != "" {
		return 0, &budgetError{reason: b.halted}
	}
	now := b.clock.Now()
	if !now.Before(b.deadline) {
		return 0, b.halt("deadline")
	}
	if class == "core" && b.requests["core"] >= b.limits.CoreCalls {
		return 0, b.halt("core call cap")
	}
	b.requests[class]++
	return min(b.limits.RequestTimeout, b.deadline.Sub(now)), nil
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

func (b *budget) read(count int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bytes += int64(count)
	if b.bytes > b.limits.Bytes {
		return b.halt("download byte cap")
	}
	return nil
}

// report adds request and byte counts and returns the stop alert, if any.
func (b *budget) report(counts map[string]int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	for class, count := range b.requests {
		counts["requests."+class] = count
	}
	counts["bytes"] = int(b.bytes)
	if b.halted != "" {
		return []string{"fetching stopped: " + b.halted}
	}
	return nil
}

// transport is the crawler's final RoundTripper. It admits only GETs to
// GitHub's API, bounds and meters them, and halts the pass on throttling.
type transport struct {
	base   http.RoundTripper
	budget *budget
}

// newHTTPClient returns the client every crawl request goes through. It sets
// no client-wide timeout: the transport bounds each request from admission.
func newHTTPClient(base http.RoundTripper, b *budget) *http.Client {
	return &http.Client{Transport: &transport{base: base, budget: b}}
}

func (t *transport) RoundTrip(request *http.Request) (*http.Response, error) {
	origin := strings.ToLower(request.URL.Scheme) + "://" + strings.ToLower(request.URL.Host)
	if request.Method != http.MethodGet {
		return nil, fmt.Errorf("refuse %s request", request.Method)
	}
	if origin != apiOrigin {
		return nil, fmt.Errorf("refuse request to untrusted origin %s", origin)
	}
	timeout, err := t.budget.admit("core")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(request.Context(), timeout)
	response, err := t.base.RoundTrip(request.Clone(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	response.Body = &meteredBody{ReadCloser: response.Body, budget: t.budget, cancel: cancel}
	if throttled(response) {
		t.budget.stop("throttled")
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
	if capErr := body.budget.read(count); capErr != nil {
		return count, capErr
	}
	return count, err
}

func (body *meteredBody) Close() error {
	err := body.ReadCloser.Close()
	body.cancel()
	return err
}
