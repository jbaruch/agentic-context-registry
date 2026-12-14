package dependency

import (
	"net/http"
)

// recordingTransport routes every request to one handler while preserving the
// URL an acceptance fixture needs to assert: scheme, host, path and method.
type recordingTransport struct {
	requests []string
	respond  func(*http.Request) *http.Response
}

func (transport *recordingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	transport.requests = append(transport.requests, request.Method+" "+request.URL.Scheme+"://"+request.URL.Host+request.URL.Path)
	return transport.respond(request), nil
}
