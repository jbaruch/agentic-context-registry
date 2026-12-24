package catalog

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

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
		return respondWith(http.StatusOK, http.Header{}, "{}")(request)
	})
	client := newHTTPClient(base, newBudget(&fakeClock{now: fixtureNow}, DefaultLimits()))

	post, _ := http.NewRequest(http.MethodPost, apiOrigin+"/repos/owner/plugin", nil)
	if _, err := client.Do(post); err == nil || !strings.Contains(err.Error(), "refuse POST") {
		t.Fatalf("POST error = %v", err)
	}
	for _, location := range []string{"https://example.com/x", "http://api.github.com/x", "https://codeload.github.com/owner/plugin/legacy.tar.gz/abc"} {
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
}

func TestBudgetCaps(t *testing.T) {
	t.Run("core calls", func(t *testing.T) {
		limits := DefaultLimits()
		limits.CoreCalls = 2
		client := newHTTPClient(respondWith(http.StatusOK, http.Header{}, "{}"), newBudget(&fakeClock{now: fixtureNow}, limits))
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
		client := newHTTPClient(respondWith(http.StatusOK, http.Header{}, "{}"), newBudget(clock, DefaultLimits()))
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
			b := newBudget(&fakeClock{now: fixtureNow}, limits)
			client := newHTTPClient(roundTripFunc(func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(body), Request: request}, nil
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
	headers := func(pairs ...string) http.Header {
		header := http.Header{}
		for index := 0; index < len(pairs); index += 2 {
			header.Set(pairs[index], pairs[index+1])
		}
		return header
	}
	for name, test := range map[string]struct {
		status int
		header http.Header
		body   string
		halts  bool
	}{
		"429":                       {http.StatusTooManyRequests, headers(), "", true},
		"403 with no remaining":     {http.StatusForbidden, headers("X-RateLimit-Remaining", "0"), "", true},
		"403 with Retry-After":      {http.StatusForbidden, headers("Retry-After", "60"), "", true},
		"403 secondary rate limit":  {http.StatusForbidden, headers("X-RateLimit-Remaining", "900"), `{"message":"You have exceeded a secondary rate limit."}`, true},
		"plain 403":                 {http.StatusForbidden, headers("X-RateLimit-Remaining", "900"), `{"message":"Resource not accessible"}`, false},
		"404 naming the rate limit": {http.StatusNotFound, headers(), `{"message":"secondary rate limit"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBudget(&fakeClock{now: fixtureNow}, DefaultLimits())
			client := newHTTPClient(respondWith(test.status, test.header, test.body), b)

			body, err := get(client, apiOrigin+"/repos/owner/plugin")

			if err != nil || body != test.body {
				t.Fatalf("body = %q, error = %v; the message must stay readable", body, err)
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
		}), newBudget(systemClock{}, limits))
		time.Sleep(50 * time.Second)

		_, err := get(client, apiOrigin+"/repos/owner/plugin")

		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != limits.Window {
			t.Fatalf("error = %v after %s, want the deadline at %s", err, time.Since(start), limits.Window)
		}
	})
}
