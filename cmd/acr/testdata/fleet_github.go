// Compiled only into the temporary publisher checkout. Use its CLI composition
// with the journey server in place of GitHub, including for asset uploads.
package main

import (
	"net/http"
	"os"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

type fleetTransport string

func (endpoint fleetTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	routed := req.Clone(req.Context())
	routed.Host = req.URL.Host
	routed.URL.Scheme = "http"
	routed.URL.Host = string(endpoint)
	return http.DefaultTransport.RoundTrip(routed)
}

func init() {
	endpoint := os.Getenv("ACR_JOURNEY_FIXTURE_ENDPOINT")
	if endpoint == "" {
		panic("set the journey fixture endpoint before running the pinned publisher")
	}
	client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: fleetTransport(endpoint)}))
	os.Exit(runWith(client, os.Stdin, os.Stdout, os.Stderr, os.Args[1:]))
}
