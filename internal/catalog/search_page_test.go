package catalog

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

const validProducerHit = `{"path":"agent-plugin.yaml","repository":{"id":10,"full_name":"owner/plugin","private":false}}`

func refreshSearchBody(t *testing.T, body string) Catalog {
	t.Helper()
	g := newFakeGitHub(t)
	g.repository("owner/plugin", 10)
	g.repository("owner/second", 11)
	o := testOptions(g, &fakeClock{now: fixtureNow})
	o.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := g.RoundTrip(req)
		if err == nil && req.URL.Query().Get("q") == producerQuery {
			resp.Body.Close()
			resp.Body = io.NopCloser(strings.NewReader(body))
		}
		return resp, err
	})
	next, _ := refresh(t, emptyCatalog(), o)
	return next
}

func TestSearchPageKeepsValidHits(t *testing.T) {
	for _, tc := range []struct {
		name, item string
	}{
		{"null", "null"}, {"empty object", "{}"}, {"array", "[]"}, {"number", "42"},
		{"missing repository", `{"path":"agent-plugin.yaml"}`},
		{"wrong repository", `{"path":"agent-plugin.yaml","repository":[]}`},
		{"missing path", strings.Replace(validProducerHit, `"path":"agent-plugin.yaml",`, "", 1)},
		{"missing name", strings.Replace(validProducerHit, `"full_name":"owner/plugin",`, "", 1)},
		{"missing ID", strings.Replace(validProducerHit, `"id":10,`, "", 1)},
		{"missing visibility", strings.Replace(validProducerHit, `,"private":false`, "", 1)},
		{"wrong path", strings.Replace(validProducerHit, `"agent-plugin.yaml"`, "1", 1)},
		{"wrong name", strings.Replace(validProducerHit, `"owner/plugin"`, "[]", 1)},
		{"wrong ID", strings.Replace(validProducerHit, "10", `"10"`, 1)},
		{"wrong visibility", strings.Replace(validProducerHit, "false", `"false"`, 1)},
		{"empty path", strings.Replace(validProducerHit, "agent-plugin.yaml", "", 1)},
		{"empty name", strings.Replace(validProducerHit, "owner/plugin", "", 1)},
		{"zero ID", strings.Replace(validProducerHit, "10", "0", 1)},
		{"null visibility", strings.Replace(validProducerHit, "false", "null", 1)},
		{"junk only", `{"score":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"items":[%s,%s],"total_count":2,"incomplete_results":false}`, tc.item, validProducerHit)
			next := refreshSearchBody(t, body)
			if _, ok := find(next, "github:owner/plugin"); !ok || !next.Partial {
				t.Fatalf("partial=%v rows=%v", next.Partial, sources(next))
			}
		})
	}
}

func FuzzSearchPage(f *testing.F) {
	const second = `{"path":"agent-plugin.yaml","repository":{"id":11,"full_name":"owner/second","private":false},"score":1}`
	f.Add("null", "3", "false")
	f.Add(second, "3", "false")
	f.Add("{}", "1", "false")
	f.Add("[]", `"two"`, "null")
	f.Add(second, `"3"`, "false")
	f.Add(second, "3", "null")
	f.Add(second, "3", `"false"`)
	f.Add(second, "3", "true")
	f.Fuzz(func(t *testing.T, neighbor, count, incomplete string) {
		// Inject distinct verified producers around an arbitrary neighboring hit.
		for _, field := range []string{neighbor, count, incomplete} {
			if !json.Valid([]byte(field)) {
				return
			}
		}
		items := []string{validProducerHit, neighbor, second}
		body := fmt.Sprintf(`{"items":[%s],"total_count":%s,"incomplete_results":%s}`, strings.Join(items, ","), count, incomplete)
		if !json.Valid([]byte(body)) {
			return
		}
		next := refreshSearchBody(t, body)
		for _, source := range []string{"github:owner/plugin", "github:owner/second"} {
			if _, ok := find(next, source); !ok {
				t.Fatalf("lost %s: partial=%v rows=%v", source, next.Partial, sources(next))
			}
		}
		var n *int
		var flag *bool
		if json.Unmarshal([]byte(count), &n) != nil || n == nil || *n != len(items) ||
			json.Unmarshal([]byte(incomplete), &flag) != nil || flag == nil || *flag {
			if !next.Partial {
				t.Fatal("published a malformed or incomplete page as complete")
			}
		} else if neighbor == second && next.Partial {
			t.Fatal("valid GitHub metadata marked discovery partial")
		} else if neighbor == "null" && !next.Partial {
			t.Fatal("published a page with a null hit as complete")
		}
	})
}
