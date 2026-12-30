package catalog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// coreHeader is a complete core quota header set with remaining calls left,
// used calls spent and the reset an hour after fixtureNow, plus any extra
// pairs.
func coreHeader(remaining, used int, pairs ...string) http.Header {
	header := http.Header{}
	header.Set("X-RateLimit-Resource", "core")
	header.Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
	header.Set("X-RateLimit-Used", strconv.Itoa(used))
	header.Set("X-RateLimit-Reset", strconv.FormatInt(fixtureNow.Add(time.Hour).Unix(), 10))
	for index := 0; index < len(pairs); index += 2 {
		header.Set(pairs[index], pairs[index+1])
	}
	return header
}

// plannedBudget is a budget planned on a full quota that resets an hour
// after the clock's time.
func plannedBudget(clock Clock, limits Limits) *budget {
	b := newBudget(clock, limits)
	b.plan(quota{Remaining: 5000, Reset: clock.Now().Add(time.Hour).Unix()}, quota{Remaining: 10})
	return b
}

func respondWith(status int, header http.Header, body string) roundTripFunc {
	return func(request *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	}
}

func get(client *http.Client, location string) (string, error) {
	response, err := client.Get(location)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}

func stopReason(err error) string {
	var refused *budgetError
	if errors.As(err, &refused) {
		return refused.reason
	}
	return ""
}

func TestTransportGuards(t *testing.T) {
	var reached []*http.Request
	base := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		reached = append(reached, request)
		return respondWith(http.StatusOK, coreHeader(999, 1), "{}")(request)
	})
	client := newHTTPClient(base, plannedBudget(&fakeClock{now: fixtureNow}, DefaultLimits()))

	post, _ := http.NewRequest(http.MethodPost, apiOrigin+"/repos/owner/plugin", nil)
	if _, err := client.Do(post); err == nil || !strings.Contains(err.Error(), "refuse POST") {
		t.Fatalf("POST error = %v", err)
	}
	for _, location := range []string{"https://example.com/x", "http://api.github.com/x", "https://github.com/owner/plugin"} {
		if _, err := get(client, location); err == nil || !strings.Contains(err.Error(), "untrusted origin") {
			t.Fatalf("GET %s error = %v", location, err)
		}
	}
	if len(reached) != 0 {
		t.Fatalf("refused requests reached the network: %d", len(reached))
	}
	request, _ := http.NewRequest(http.MethodGet, apiOrigin+"/repos/owner/plugin", nil)
	request.Header.Set("Authorization", "Bearer crawl-token")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if len(reached) != 1 || reached[0].Header.Get("Authorization") != "Bearer crawl-token" {
		t.Fatalf("API request lost its Authorization: %v", reached)
	}
	for _, origin := range downloadOrigins {
		request, _ := http.NewRequest(http.MethodGet, origin+"/owner/plugin/legacy.tar.gz/abc", nil)
		request.Header.Set("Authorization", "Bearer crawl-token")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if sent := reached[len(reached)-1]; sent.URL.Host != request.URL.Host || sent.Header.Get("Authorization") != "" {
			t.Fatalf("download to %s carried Authorization %q", sent.URL.Host, sent.Header.Get("Authorization"))
		}
	}
}

func TestBudgetCaps(t *testing.T) {
	t.Run("core calls", func(t *testing.T) {
		limits := DefaultLimits()
		limits.CoreCalls = 2
		client := newHTTPClient(respondWith(http.StatusOK, coreHeader(999, 1), "{}"), plannedBudget(&fakeClock{now: fixtureNow}, limits))
		for call := 1; call <= 2; call++ {
			if _, err := get(client, apiOrigin+"/rate"); err != nil {
				t.Fatalf("call %d: %v", call, err)
			}
		}
		if _, err := get(client, apiOrigin+"/rate"); stopReason(err) != "core call cap" {
			t.Fatalf("third call error = %v", err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		clock := &fakeClock{now: fixtureNow}
		client := newHTTPClient(respondWith(http.StatusOK, coreHeader(999, 1), "{}"), plannedBudget(clock, DefaultLimits()))
		clock.now = fixtureNow.Add(DefaultLimits().Window)
		if _, err := get(client, apiOrigin+"/rate"); stopReason(err) != "deadline" {
			t.Fatalf("error = %v, want the pass deadline", err)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		for size, wantStop := range map[int]bool{8: false, 16: true} {
			limits := DefaultLimits()
			limits.Bytes = 8
			body := &countingReader{Reader: strings.NewReader(strings.Repeat("x", size))}
			b := plannedBudget(&fakeClock{now: fixtureNow}, limits)
			client := newHTTPClient(roundTripFunc(func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: coreHeader(999, 1), Body: io.NopCloser(body), Request: request}, nil
			}), b)

			_, err := get(client, apiOrigin+"/rate")

			if wantStop != (stopReason(err) == "download byte cap") || body.read > 9 {
				t.Fatalf("%d-byte body: error = %v, read %d bytes", size, err, body.read)
			}
			if _, err := get(client, apiOrigin+"/rate"); wantStop != (stopReason(err) == "download byte cap") {
				t.Fatalf("%d-byte body: next request error = %v", size, err)
			}
		}
	})
}

type countingReader struct {
	io.Reader
	read int
}

func (reader *countingReader) Read(buffer []byte) (int, error) {
	count, err := reader.Reader.Read(buffer)
	reader.read += count
	return count, err
}

func TestTransportHaltsOnThrottling(t *testing.T) {
	headers := func(pairs ...string) http.Header { return coreHeader(900, 100, pairs...) }
	for name, test := range map[string]struct {
		status int
		header http.Header
		body   string
		halts  bool
	}{
		"429":                       {http.StatusTooManyRequests, headers(), "", true},
		"403 with no remaining":     {http.StatusForbidden, headers("X-RateLimit-Remaining", "0"), "", true},
		"403 with Retry-After":      {http.StatusForbidden, headers("Retry-After", "120"), "", true},
		"403 secondary rate limit":  {http.StatusForbidden, headers("X-RateLimit-Remaining", "900"), `{"message":"You have exceeded a secondary rate limit."}`, true},
		"plain 403":                 {http.StatusForbidden, headers("X-RateLimit-Remaining", "900"), `{"message":"Resource not accessible"}`, false},
		"404 naming the rate limit": {http.StatusNotFound, headers(), `{"message":"secondary rate limit"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := plannedBudget(&fakeClock{now: fixtureNow}, DefaultLimits())
			client := newHTTPClient(respondWith(test.status, test.header, test.body), b)

			body, err := get(client, apiOrigin+"/repos/owner/plugin")

			if err != nil || body != test.body {
				t.Fatalf("body = %q, error = %v; the message must stay readable", body, err)
			}
			if test.header.Get("Retry-After") == "120" {
				_, _, alerts := b.report(map[string]int{})
				if !strings.Contains(strings.Join(alerts, " "), "120 seconds") {
					t.Errorf("retry delay missing from alerts: %v", alerts)
				}
			}
			if halted := b.haltReason() == "throttled"; halted != test.halts {
				t.Fatalf("halted = %q, want halt %t", b.haltReason(), test.halts)
			}
		})
	}
}

// TestRequestDeadlineStopsAtThePassDeadline runs on synctest's fake clock,
// which also drives context deadlines.
func TestRequestDeadlineStopsAtThePassDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := DefaultLimits()
		limits.Window, limits.RequestTimeout = time.Minute, 2*time.Minute
		start := time.Now()
		client := newHTTPClient(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}), plannedBudget(systemClock{}, limits))
		time.Sleep(50 * time.Second)

		_, err := get(client, apiOrigin+"/repos/owner/plugin")

		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != limits.Window {
			t.Fatalf("error = %v after %s, want the deadline at %s", err, time.Since(start), limits.Window)
		}
	})
}

// admitCore admits core calls until the budget refuses, returning how many
// were admitted and the refusal reason.
func admitCore(t *testing.T, b *budget, after func(int)) (int, string) {
	t.Helper()
	for calls := 0; calls < 1000; calls++ {
		_, err := b.admit(context.Background(), "core")
		if reason := stopReason(err); reason != "" {
			return calls, reason
		}
		if err != nil {
			t.Fatal(err)
		}
		after(calls + 1)
	}
	t.Fatal("budget never refused")
	return 0, ""
}

func TestBudgetPacing(t *testing.T) {
	reset := fixtureNow.Add(time.Hour)
	for name, test := range map[string]struct {
		core  quota
		after func(*fakeClock, *budget, int)
		calls int
		stop  string
	}{
		// 400 calls 1.65 s apart end just inside the 11-minute window; the
		// 4,900 affordable calls would allow 0.73 s over the hour.
		"full batch": {quota{Remaining: 5000, Reset: reset.Unix()}, nil, 400, "core call cap"},
		// 350 affordable calls spread over the hour to reset are 10.3 s
		// apart, so the 11-minute deadline ends the batch after 65.
		"tight quota paced to reset": {quota{Remaining: 450, Reset: reset.Unix()}, nil, 65, "deadline"},
		// The same quota resetting in five minutes may go at the window pace.
		"tight quota near reset": {quota{Remaining: 450, Reset: fixtureNow.Add(5 * time.Minute).Unix()}, nil, 350, "core quota headroom"},
		"rerun after 1000 calls": {quota{Remaining: 4000, Used: 1000, Reset: fixtureNow.Add(50 * time.Minute).Unix()}, nil, 400, "core call cap"},
		"slow responses":         {quota{Remaining: 1000, Reset: reset.Unix()}, func(clock *fakeClock, _ *budget, _ int) { clock.now = clock.now.Add(2 * time.Minute) }, 6, "deadline"},
	} {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			b := newBudget(clock, DefaultLimits())
			b.plan(test.core, quota{Remaining: 10})

			calls, reason := admitCore(t, b, func(calls int) {
				if test.after != nil {
					test.after(clock, b, calls)
				}
			})

			if calls != test.calls || reason != test.stop {
				t.Fatalf("calls=%d reason=%q, want %d then %q", calls, reason, test.calls, test.stop)
			}
			if elapsed := clock.now.Sub(fixtureNow); name == "full batch" && (elapsed >= 11*time.Minute || elapsed < 10*time.Minute) {
				t.Fatalf("full batch took %s", elapsed)
			}
		})
	}
}

func TestBudgetNeverSleepsPastTheDeadline(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	b := plannedBudget(clock, DefaultLimits())
	clock.now = fixtureNow.Add(DefaultLimits().Window - time.Second)
	if _, err := b.admit(context.Background(), "core"); err != nil {
		t.Fatal(err)
	}

	_, err := b.admit(context.Background(), "core")

	if stopReason(err) != "deadline" || clock.now != fixtureNow.Add(DefaultLimits().Window-time.Second) {
		t.Fatalf("error = %v, slept until %s", err, clock.now)
	}
}

func TestBudgetSleepsWithoutTheLock(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	b := plannedBudget(clock, DefaultLimits())
	slept := false
	clock.onSleep = func() {
		slept = true
		if !b.mu.TryLock() {
			t.Fatal("admit holds the budget lock while it sleeps")
		}
		b.mu.Unlock()
	}

	for range 2 {
		if _, err := b.admit(context.Background(), "core"); err != nil {
			t.Fatal(err)
		}
	}
	if !slept {
		t.Fatal("the second call was not paced")
	}
}

func TestDownloadsLeaveQuotaAndThrottlingAlone(t *testing.T) {
	b := plannedBudget(&fakeClock{now: fixtureNow}, DefaultLimits())
	b.observe(coreHeader(10, 990))
	client := newHTTPClient(respondWith(http.StatusForbidden, coreHeader(1000, 0, "Retry-After", "60"), ""), b)

	if _, err := get(client, "https://codeload.github.com/owner/plugin/legacy.tar.gz/abc"); err != nil {
		t.Fatal(err)
	}
	if b.remaining != 10 || b.haltReason() != "" {
		t.Fatalf("a download response changed API quota: remaining=%d halted=%q", b.remaining, b.haltReason())
	}
}

func TestBudgetObservesCoreHeaders(t *testing.T) {
	t.Run("missing or malformed headers halt", func(t *testing.T) {
		for name, header := range map[string]http.Header{
			"none":            {},
			"no used":         coreHeader(900, 100, "X-RateLimit-Used", ""),
			"malformed reset": coreHeader(900, 100, "X-RateLimit-Reset", "soon"),
			"other resource":  coreHeader(900, 100, "X-RateLimit-Resource", "search"),
		} {
			b := plannedBudget(&fakeClock{now: fixtureNow}, DefaultLimits())
			b.observe(header)
			if b.haltReason() != "quota headers missing" {
				t.Fatalf("%s: halted = %q", name, b.haltReason())
			}
		}
	})
	t.Run("shared account burst leaves room for the pass", func(t *testing.T) {
		clock := &fakeClock{now: fixtureNow}
		b := newBudget(clock, DefaultLimits())
		b.plan(quota{Remaining: 4964, Used: 36, Reset: fixtureNow.Add(time.Hour).Unix()}, quota{})
		calls, reason := admitCore(t, b, func(calls int) {
			if calls == 4 {
				// Four paced calls and 60 other calls in the first five seconds.
				b.observe(coreHeader(4900, 100))
				if b.spare() == 0 {
					t.Error("no room for discovery after the burst")
				}
				counts := map[string]int{}
				_, _, alerts := b.report(counts)
				if counts["core.remaining"] != 4900 || len(alerts) != 1 || !strings.Contains(alerts[0], "may run out") {
					t.Errorf("counts=%v alerts=%v", counts, alerts)
				}
			}
		})
		if calls != 400 || reason != "core call cap" {
			t.Fatalf("calls=%d reason=%q", calls, reason)
		}
	})
	t.Run("a new window reports its own usage", func(t *testing.T) {
		clock := &fakeClock{now: fixtureNow}
		b := plannedBudget(clock, DefaultLimits())
		admitCore(t, b, func(calls int) {
			if calls == 10 {
				header := coreHeader(1000, 0)
				header.Set("X-RateLimit-Reset", strconv.FormatInt(fixtureNow.Add(2*time.Hour).Unix(), 10))
				b.observe(header)
			}
			if calls == 20 {
				b.observe(coreHeader(990, 10, "X-RateLimit-Reset", strconv.FormatInt(fixtureNow.Add(2*time.Hour).Unix(), 10)))
				counts := map[string]int{}
				b.report(counts)
				if counts["core.used"] != 10 || counts["core.remaining"] != 990 {
					t.Fatalf("quota after ten calls in the new window: %v", counts)
				}
			}
		})
	})
}

func TestRateLimitRedirectCannotRepeatProbe(t *testing.T) {
	b := newBudget(&fakeClock{now: fixtureNow}, DefaultLimits())
	client := newHTTPClient(respondWith(http.StatusFound, http.Header{"Location": {apiOrigin + "/rate_limit"}}, ""), b)

	_, err := get(client, apiOrigin+"/rate_limit")

	if err == nil || !strings.Contains(err.Error(), "additional rate_limit read is outside the pass budget") || b.requests["rate_limit"] != 1 {
		t.Fatalf("redirected probe: error = %v, probes = %d", err, b.requests["rate_limit"])
	}
}

func TestTransportErrorCountsOnlyTowardLocalCap(t *testing.T) {
	limits := DefaultLimits()
	limits.CoreCalls, limits.CoreReserve = 1, 0
	b := newBudget(&fakeClock{now: fixtureNow}, limits)
	b.plan(quota{Remaining: 5, Reset: fixtureNow.Add(time.Hour).Unix()}, quota{Remaining: 10})
	client := newHTTPClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, io.ErrUnexpectedEOF
	}), b)

	if _, err := get(client, apiOrigin+"/repos/owner/plugin"); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("transport error = %v", err)
	}
	counts := map[string]int{}
	runOut, _, alerts := b.report(counts)
	_, hasUsage := counts["core.used"]
	_, hasProjection := counts["core.projected_at_reset"]
	if counts["requests.core"] != 1 || hasUsage || hasProjection || runOut != "unavailable" || len(alerts) != 0 {
		t.Fatalf("counts = %v, run-out = %q, alerts = %v", counts, runOut, alerts)
	}
	if _, err := get(client, apiOrigin+"/repos/owner/plugin"); stopReason(err) != "core call cap" {
		t.Fatalf("second request error = %v, want core call cap", err)
	}
}

func TestBudgetQuotaSignal(t *testing.T) {
	const reserveStop = "fetching stopped: core quota headroom; wait for the core quota to reset before retrying"
	runOut := func(after, reset time.Duration) string {
		return "core quota may run out at " + formatUTC(fixtureNow.Add(after)) + ", before its reset at " + formatUTC(fixtureNow.Add(reset)) + "; the estimate includes every tool on this account, so check what else is using it"
	}
	for name, test := range map[string]struct {
		core     quota
		calls    int   // crawler calls
		observed []int // remaining and used GitHub reports after them
		counts   map[string]int
		runOut   string // offset from fixtureNow, or none
		alerts   []string
	}{
		// 600 earlier calls in 20 minutes run the last 1,000 out at 33m20s.
		"earlier use runs it out before reset": {
			quota{Remaining: 1000, Used: 600, Reset: fixtureNow.Add(40 * time.Minute).Unix()}, 0, nil,
			map[string]int{"core.used": 600, "core.utilization_percent": 37, "core.projected_at_reset": -200, "core.per_hour": 1800},
			formatUTC(fixtureNow.Add(33*time.Minute + 20*time.Second)),
			[]string{runOut(33*time.Minute+20*time.Second, 40*time.Minute)},
		},
		// Nobody is calling, so the low quota lasts until its reset.
		"idle low quota lasts": {
			quota{Remaining: 50, Reset: fixtureNow.Add(time.Hour).Unix()}, 0, nil,
			map[string]int{"core.used": 0, "core.utilization_percent": 0, "core.projected_at_reset": 50, "core.per_hour": 0},
			"none", []string{reserveStop},
		},
		// 13 calls in the first minute of the window project 780 an hour.
		"this pass and earlier use counted": {
			quota{Remaining: 5000, Reset: fixtureNow.Add(time.Hour).Unix()}, 3, []int{4987, 13},
			map[string]int{"core.used": 13, "core.utilization_percent": 0, "core.remaining": 4987, "core.per_hour": 780, "core.projected_at_reset": 4207},
			"none", nil,
		},
		// The crawler's own call counts: one a minute runs five out in five.
		"this pass alone runs it out": {
			quota{Remaining: 5000, Reset: fixtureNow.Add(time.Hour).Unix()}, 1, []int{5, 1},
			map[string]int{"core.used": 1, "core.utilization_percent": 16, "core.per_hour": 60, "core.projected_at_reset": -55},
			formatUTC(fixtureNow.Add(5 * time.Minute)),
			[]string{runOut(5*time.Minute, time.Hour)},
		},
	} {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			b := newBudget(clock, DefaultLimits())
			b.plan(test.core, quota{Remaining: 10})
			if test.core.Remaining <= b.limits.CoreReserve {
				b.admit(context.Background(), "core")
			}
			for range test.calls {
				if _, err := b.admit(context.Background(), "core"); err != nil {
					t.Fatal(err)
				}
			}
			if test.observed != nil {
				b.observe(coreHeader(test.observed[0], test.observed[1]))
			}

			counts := map[string]int{}
			runOut, _, alerts := b.report(counts)

			for key, want := range test.counts {
				if got, ok := counts[key]; !ok || got != want {
					t.Errorf("%s = %d (present %t), want %d", key, got, ok, want)
				}
			}
			if runOut != test.runOut || !slices.Equal(alerts, test.alerts) {
				t.Fatalf("run-out = %q, alerts = %q", runOut, alerts)
			}
		})
	}
}

// TestRequestTimeoutExcludesPacing runs on synctest's fake clock, which
// also drives context deadlines.
func TestRequestTimeoutExcludesPacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limits := DefaultLimits()
		limits.CoreCalls, limits.Window, limits.RequestTimeout = 2, 2*time.Second, 300*time.Millisecond
		var timeouts []time.Duration
		start := time.Now()
		client := newHTTPClient(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			deadline, _ := request.Context().Deadline()
			timeouts = append(timeouts, time.Until(deadline))
			header := coreHeader(999, 1, "X-RateLimit-Reset", strconv.FormatInt(start.Add(time.Hour).Unix(), 10))
			return respondWith(http.StatusOK, header, "{}")(request)
		}), plannedBudget(systemClock{}, limits))

		for call := 1; call <= 2; call++ {
			// The second call waits one second for its slot.
			if _, err := get(client, apiOrigin+"/repos/owner/plugin"); err != nil {
				t.Fatalf("call %d: %v", call, err)
			}
		}

		if time.Since(start) != time.Second || !slices.Equal(timeouts, []time.Duration{300 * time.Millisecond, 300 * time.Millisecond}) {
			t.Fatalf("elapsed %s, request timeouts %v", time.Since(start), timeouts)
		}
	})
}

func TestRunOutWarningSurvivesTheReset(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	b := newBudget(clock, DefaultLimits())
	search := func(remaining, used int, reset time.Time) http.Header {
		return coreHeader(remaining, used, "X-RateLimit-Resource", "code_search", "X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
	}
	b.plan(quota{Remaining: 5000, Reset: fixtureNow.Add(time.Hour).Unix()}, quota{Remaining: 10, Reset: fixtureNow.Add(time.Minute).Unix()})
	b.observeSearch(search(2, 8, fixtureNow.Add(40*time.Second)))
	clock.now = fixtureNow.Add(time.Minute)
	_, runOut, alerts := b.report(map[string]int{})
	if runOut != "unavailable" || len(alerts) != 1 || !strings.HasPrefix(alerts[0], "code_search quota may run out at ") || !strings.Contains(alerts[0], "before its reset at "+formatUTC(fixtureNow.Add(40*time.Second))) {
		t.Fatalf("runOut=%s alerts=%q", runOut, alerts)
	}
}

func TestOpeningRunOutWarningSurvivesAFailedRequest(t *testing.T) {
	b := newBudget(&fakeClock{now: fixtureNow}, DefaultLimits())
	b.plan(quota{Remaining: 1000, Used: 4000, Reset: fixtureNow.Add(15 * time.Minute).Unix()}, quota{})
	if _, err := b.admit(context.Background(), "core"); err != nil {
		t.Fatal(err)
	}
	// The request fails in transit, so no reading confirms the quota.
	runOut, _, alerts := b.report(map[string]int{})
	if runOut != "unavailable" || len(alerts) != 1 || !strings.HasPrefix(alerts[0], "core quota may run out at ") {
		t.Fatalf("runOut=%s alerts=%q", runOut, alerts)
	}
}

func TestSustainedSharedUseSlowsThePass(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	b := newBudget(clock, DefaultLimits())
	reset := fixtureNow.Add(10 * time.Minute)
	b.plan(quota{Remaining: 300, Used: 700, Reset: reset.Unix()}, quota{})
	opening := b.interval
	calls, reason := admitCore(t, b, func(calls int) {
		// Something else spends a call every second.
		used := calls + int(clock.now.Sub(fixtureNow)/time.Second)
		b.observe(coreHeader(300-used, 700+used, "X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10)))
	})
	if calls > 40 || b.interval < 2*opening || reason != "core quota headroom" {
		t.Fatalf("%d calls, %s apart after %s: %s", calls, b.interval, opening, reason)
	}
}

func TestBudgetReportsFreshHeadroomAfterRollover(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	limits := DefaultLimits()
	b := newBudget(clock, limits)
	b.plan(quota{Remaining: limits.CoreReserve + 1, Reset: fixtureNow.Add(time.Second).Unix()}, quota{})
	if _, err := b.admit(context.Background(), "core"); err != nil {
		t.Fatal(err)
	}
	clock.now = fixtureNow.Add(time.Second)
	b.observe(coreHeader(4999, 1, "X-RateLimit-Reset", strconv.FormatInt(clock.now.Add(time.Hour).Unix(), 10)))
	if _, err := b.admit(context.Background(), "core"); stopReason(err) != "core quota headroom" {
		t.Fatalf("expected end of planned allowance, got %v", err)
	}
	counts := map[string]int{}
	_, _, alerts := b.report(counts)
	if counts["core.remaining"] != 4999 || !strings.Contains(strings.Join(alerts, " "), "retry now") {
		t.Fatalf("remaining=%d alerts=%v", counts["core.remaining"], alerts)
	}
}

func TestBudgetReportsCodeSearchWindow(t *testing.T) {
	clock := &fakeClock{now: fixtureNow}
	b := newBudget(clock, DefaultLimits())
	b.plan(quota{Remaining: 5000, Reset: fixtureNow.Add(time.Hour).Unix()}, quota{Remaining: 9, Used: 1, Reset: fixtureNow.Add(30 * time.Second).Unix()})
	initial := map[string]int{}
	_, runOut, _ := b.report(initial)
	if _, used := initial["code_search.used"]; used || initial["code_search.remaining"] != 9 || runOut != "unavailable" {
		t.Fatalf("initial search window: counts=%v runOut=%s", initial, runOut)
	}
	header := http.Header{}
	header.Set("X-RateLimit-Resource", "code_search")
	header.Set("X-RateLimit-Remaining", "2")
	header.Set("X-RateLimit-Used", "8")
	header.Set("X-RateLimit-Reset", strconv.FormatInt(fixtureNow.Add(40*time.Second).Unix(), 10))
	b.observeSearch(header)
	counts := map[string]int{}
	_, _, alerts := b.report(counts)
	if counts["code_search.used"] != 8 || counts["code_search.utilization_percent"] != 80 || counts["code_search.projected_at_reset"] != -14 || !strings.Contains(strings.Join(alerts, " "), "code_search quota may run out at "+formatUTC(fixtureNow.Add(5*time.Second))) {
		t.Fatalf("counts=%v alerts=%v", counts, alerts)
	}
}

func TestCodeSearchProjectionUsesIntervalsBetweenRequests(t *testing.T) {
	for _, test := range []struct {
		name            string
		previous, pages int
		first, gap      time.Duration
		perMinute       int
		want            string
	}{
		{"first page", 0, 1, 0, 0, 0, "none"},
		{"two paced pages", 0, 2, 0, 7 * time.Second, 9, "none"},
		{"four paced pages", 0, 4, 0, 7 * time.Second, 9, "none"},
		{"unpaced burst", 0, 2, 0, time.Second, 60, formatUTC(fixtureNow.Add(9 * time.Second))},
		{"earlier usage", 3, 2, 25 * time.Second, 15 * time.Second, 4, "none"},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := &fakeClock{now: fixtureNow}
			b := newBudget(clock, DefaultLimits())
			reset := fixtureNow.Add(time.Minute).Unix()
			b.plan(quota{Remaining: 5000, Reset: fixtureNow.Add(time.Hour).Unix()}, quota{Used: test.previous, Remaining: 10 - test.previous, Reset: reset})
			for page := 0; page < test.pages; page++ {
				clock.now = fixtureNow.Add(test.first + time.Duration(page)*test.gap)
				used := test.previous + page + 1
				b.observeSearch(coreHeader(10-used, used, "X-RateLimit-Resource", "code_search", "X-RateLimit-Reset", strconv.FormatInt(reset, 10)))
			}
			counts := map[string]int{}
			_, runOut, alerts := b.report(counts)
			if counts["code_search.per_minute"] != test.perMinute || runOut != test.want || (len(alerts) > 0) != (test.want != "none") {
				t.Fatalf("counts=%v runOut=%s alerts=%v", counts, runOut, alerts)
			}
		})
	}
}
