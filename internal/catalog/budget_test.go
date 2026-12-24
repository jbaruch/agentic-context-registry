package catalog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

var fixtureNow = time.Date(2026, 12, 24, 3, 17, 0, 0, time.UTC)

type fakeClock struct{ now time.Time }

func (clock *fakeClock) Now() time.Time { return clock.now }

func (clock *fakeClock) Sleep(_ context.Context, duration time.Duration) error {
	clock.now = clock.now.Add(duration)
	return nil
}

func coreResponse(remaining int, reset time.Time) *http.Response {
	header := http.Header{}
	header.Set("X-RateLimit-Resource", "core")
	header.Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
	header.Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
	return &http.Response{StatusCode: http.StatusOK, Header: header}
}

// admitCore admits core calls until the budget refuses, returning how many
// were admitted and the refusal reason.
func admitCore(t *testing.T, b *budget, after func(int)) (int, string) {
	t.Helper()
	for calls := 0; calls < 1000; calls++ {
		err := b.admit(context.Background(), "core")
		var refused *budgetError
		if errors.As(err, &refused) {
			return calls, refused.reason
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
	t.Run("full batch spreads across the window", func(t *testing.T) {
		clock := &fakeClock{now: fixtureNow}
		b := newBudget(clock, DefaultLimits())
		b.plan(quota{Remaining: 1000, Reset: fixtureNow.Add(time.Hour).Unix()}, quota{Remaining: 10})
		calls, reason := admitCore(t, b, func(int) {})
		if calls != 400 || reason != "core call cap" || clock.now.Sub(fixtureNow) >= 11*time.Minute || clock.now.Sub(fixtureNow) < 10*time.Minute {
			t.Fatalf("calls=%d reason=%q elapsed=%s", calls, reason, clock.now.Sub(fixtureNow))
		}
	})
	t.Run("distant reset projects other use", func(t *testing.T) {
		clock := &fakeClock{now: fixtureNow}
		b := newBudget(clock, DefaultLimits())
		// 300 calls in the first ten minutes project 1,500 more before reset.
		b.plan(quota{Remaining: 700, Used: 300, Reset: fixtureNow.Add(50 * time.Minute).Unix()}, quota{Remaining: 10})
		if calls, reason := admitCore(t, b, func(int) {}); calls != 0 || reason != "core call cap" {
			t.Fatalf("calls=%d reason=%q, want none affordable", calls, reason)
		}
	})
	t.Run("falling headroom halts", func(t *testing.T) {
		clock := &fakeClock{now: fixtureNow}
		b := newBudget(clock, DefaultLimits())
		reset := fixtureNow.Add(time.Hour)
		b.plan(quota{Remaining: 1000, Reset: reset.Unix()}, quota{Remaining: 10})
		calls, reason := admitCore(t, b, func(calls int) {
			// Another job spends 20 calls for each of ours.
			b.observe(coreResponse(1000-21*calls, reset))
		})
		if calls == 0 || calls >= 400 || reason != "core quota headroom" {
			t.Fatalf("calls=%d reason=%q, want an early headroom stop", calls, reason)
		}
	})
	t.Run("deadline cuts off slow calls", func(t *testing.T) {
		clock := &fakeClock{now: fixtureNow}
		b := newBudget(clock, DefaultLimits())
		b.plan(quota{Remaining: 1000, Reset: fixtureNow.Add(time.Hour).Unix()}, quota{Remaining: 10})
		calls, reason := admitCore(t, b, func(int) { clock.now = clock.now.Add(2 * time.Minute) })
		if calls != 6 || reason != "deadline" {
			t.Fatalf("calls=%d reason=%q, want 6 before the deadline", calls, reason)
		}
		if err := b.admit(context.Background(), "download"); err == nil {
			t.Fatal("a halted budget admitted a download")
		}
	})
	t.Run("throttling halts", func(t *testing.T) {
		clock := &fakeClock{now: fixtureNow}
		b := newBudget(clock, DefaultLimits())
		b.plan(quota{Remaining: 1000, Reset: fixtureNow.Add(time.Hour).Unix()}, quota{Remaining: 10})
		response := coreResponse(900, fixtureNow.Add(time.Hour))
		response.StatusCode = http.StatusForbidden
		response.Header.Set("Retry-After", "60")
		b.observe(response)
		if b.Halted() != "throttled" {
			t.Fatalf("halted = %q, want throttled", b.Halted())
		}
	})
	t.Run("search pages are spaced and capped", func(t *testing.T) {
		clock := &fakeClock{now: fixtureNow}
		b := newBudget(clock, DefaultLimits())
		b.plan(quota{Remaining: 1000, Reset: fixtureNow.Add(time.Hour).Unix()}, quota{Remaining: 10})
		var times []time.Time
		for {
			if err := b.admit(context.Background(), "search"); err != nil {
				if !errors.Is(err, errSearchSpent) {
					t.Fatal(err)
				}
				break
			}
			times = append(times, clock.now)
		}
		if len(times) != 4 {
			t.Fatalf("admitted %d search pages, want 4", len(times))
		}
		for index := 1; index < len(times); index++ {
			if gap := times[index].Sub(times[index-1]); gap < 7*time.Second {
				t.Fatalf("search pages %s apart", gap)
			}
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// TestRequestTimeoutExcludesPacing uses real time: the request deadline is
// wall-clock, so only a real paced wait can show whether it counts.
func TestRequestTimeoutExcludesPacing(t *testing.T) {
	limits := DefaultLimits()
	limits.CoreCalls, limits.Window, limits.RequestTimeout = 2, 2*time.Second, 300*time.Millisecond
	newPlanned := func() *budget {
		b := newBudget(systemClock{}, limits)
		b.plan(quota{Remaining: 1000, Reset: time.Now().Add(time.Hour).Unix()}, quota{Remaining: 10})
		return b
	}
	get := func(client *http.Client) error {
		response, err := client.Get(apiOrigin + "/repos/owner/plugin")
		if err != nil {
			return err
		}
		defer response.Body.Close()
		_, err = io.ReadAll(response.Body)
		return err
	}

	t.Run("a paced wait longer than the timeout", func(t *testing.T) {
		client := newHTTPClient(roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}), newPlanned())
		for call := 1; call <= 2; call++ {
			// The second call waits about one second for its slot.
			if err := get(client); err != nil {
				t.Fatalf("call %d: %v", call, err)
			}
		}
	})
	t.Run("a slow response still times out", func(t *testing.T) {
		client := newHTTPClient(roundTripFunc(func(request *http.Request) (*http.Response, error) {
			<-request.Context().Done()
			return nil, request.Context().Err()
		}), newPlanned())
		if err := get(client); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want the request deadline", err)
		}
	})
}
