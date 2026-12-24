package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/catalog"
)

// emptyGitHub answers the rate limit and an empty search, and records every
// request with its Authorization header.
type emptyGitHub struct{ requests []string }

func (github *emptyGitHub) RoundTrip(request *http.Request) (*http.Response, error) {
	github.requests = append(github.requests, request.URL.Path+" "+request.Header.Get("Authorization"))
	body := `{"total_count":0,"incomplete_results":false,"items":[]}`
	if request.URL.Path == "/rate_limit" {
		body = `{"resources":{"core":{"limit":1000,"remaining":1000,"used":0,"reset":4102444800},"code_search":{"limit":10,"remaining":10,"used":0,"reset":4102444800}}}`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
}

func TestRunUsesOnlyTheExplicitToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "ambient-gh")
	t.Setenv("GITHUB_TOKEN", "ambient-github")
	t.Setenv(tokenVariable, "")
	out := filepath.Join(t.TempDir(), "catalog.json")
	github := &emptyGitHub{}
	var stdout, stderr bytes.Buffer

	if exit := run(context.Background(), []string{"-bootstrap", "-out", out}, github, &stdout, &stderr); exit != 1 || len(github.requests) != 0 {
		t.Fatalf("exit = %d, requests = %v, stderr = %s", exit, github.requests, &stderr)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("catalog written without a token: %v", err)
	}

	t.Setenv(tokenVariable, "job-token")
	if exit := run(context.Background(), []string{"-bootstrap", "-out", out}, github, &stdout, &stderr); exit != 0 {
		t.Fatalf("exit = %d, stderr = %s", exit, &stderr)
	}
	for _, request := range github.requests {
		if !strings.HasSuffix(request, " Bearer job-token") {
			t.Fatalf("request used another credential: %s", request)
		}
	}
	file, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if value, err := catalog.Decode(file); err != nil || len(value.Plugins) != 0 {
		t.Fatalf("bootstrap catalog = %#v, %v", value, err)
	}
	if !strings.Contains(stdout.String(), "partial=false\n") {
		t.Fatalf("report = %s", &stdout)
	}
}

func TestRunRefusesUnavailablePriorState(t *testing.T) {
	t.Setenv(tokenVariable, "job-token")
	directory := t.TempDir()
	out := filepath.Join(directory, "catalog.json")
	unsupported := filepath.Join(directory, "prior.json")
	if err := os.WriteFile(unsupported, []byte(`{"schema_version":2,"generated_at":"2026-12-24T03:17:00Z","partial":false,"plugins":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	github := &emptyGitHub{}
	for _, args := range [][]string{
		{"-prior", filepath.Join(directory, "missing.json"), "-out", out},
		{"-prior", unsupported, "-out", out},
	} {
		var stdout, stderr bytes.Buffer
		if exit := run(context.Background(), args, github, &stdout, &stderr); exit != 1 {
			t.Fatalf("%v: exit = %d", args, exit)
		}
	}
	var stdout, stderr bytes.Buffer
	if exit := run(context.Background(), []string{"-prior", unsupported, "-bootstrap", "-out", out}, github, &stdout, &stderr); exit != 2 {
		t.Fatalf("ambiguous start: exit = %d", exit)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) || len(github.requests) != 0 {
		t.Fatalf("unavailable prior state still crawled or wrote: %v %v", err, github.requests)
	}
}
