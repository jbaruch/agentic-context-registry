package dependency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestParseSource(t *testing.T) {
	t.Parallel()

	repository, err := ParseSource("github:owner/plugin")
	if err != nil || repository.FullName() != "owner/plugin" {
		t.Fatalf("ParseSource() = %#v, %v", repository, err)
	}
	for _, source := range []string{"owner/plugin", "github:Owner/plugin", "github:owner", "github:owner/plugin/extra"} {
		if _, err := ParseSource(source); err == nil || !strings.Contains(err.Error(), "github:owner/repository") {
			t.Errorf("ParseSource(%q) error = %v, want canonical guidance", source, err)
		}
	}
	if _, err := ParseSource("vendor:example/orphan"); err == nil {
		t.Fatal("ParseSource accepted a vendor source")
	}
	_, err = SourceScheme("github:Owner/Plugin")
	var schemeErr *SourceSchemeError
	if !errors.As(err, &schemeErr) || schemeErr.Source != "github:Owner/Plugin" {
		t.Fatalf("SourceScheme() error = %#v, want SourceSchemeError", err)
	}
}

func TestCanceledMegabyteTagPreservesTransportCause(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := NewGitHubClient(WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, ctx.Err()
	})}))
	client.tokenOnce.Do(func() {})
	_, err := client.ReleaseByTag(ctx, Repository{Owner: "example", Name: "alpha"}, strings.Repeat("t", 1<<20))
	want := `resolve release tag "` + strings.Repeat("t", 128) + `...[truncated]" for "github:example/alpha": request GitHub API: context canceled; check network access and retry`
	var urlErr *url.Error
	var remote *RemoteError
	if err == nil || err.Error() != want || !errors.Is(err, context.Canceled) ||
		!errors.As(err, &urlErr) || !errors.As(err, &remote) || remote.StatusCode != 0 {
		t.Fatal("cancellation output, identity or status changed")
	}
	if urlErr.URL != "https://api.github.com/repos/example/alpha/releases/tags/"+strings.Repeat("t", 1<<20) {
		t.Fatal("original URL error mutated")
	}
}

func TestGitHubClientReleaseAndCommitContracts(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("a", 40)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/repos/owner/plugin/releases/latest":
			writeTestResponse(t, writer, `{"id":42,"tag_name":"v1.2.3","draft":false,"prerelease":false}`)
		case "/repos/owner/plugin/releases/tags/v1.2.3":
			writeTestResponse(t, writer, `{"id":42,"tag_name":"v1.2.3","draft":false,"prerelease":false}`)
		case "/repos/owner/plugin/commits/v1.2.3":
			writeTestResponse(t, writer, fmt.Sprintf(`{"sha":%q}`, commit))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	client := newGitHubClient(server.URL, server.Client())
	client.tokenOnce.Do(func() {})
	repository := Repository{Owner: "owner", Name: "plugin"}

	latest, err := client.LatestRelease(context.Background(), repository)
	if err != nil || latest.ID != 42 || latest.Tag != "v1.2.3" {
		t.Fatalf("LatestRelease() = %#v, %v", latest, err)
	}
	exact, err := client.ReleaseByTag(context.Background(), repository, "v1.2.3")
	if err != nil || !reflect.DeepEqual(exact, latest) {
		t.Fatalf("ReleaseByTag() = %#v, %v, want %#v", exact, err, latest)
	}
	gotCommit, err := client.ResolveCommit(context.Background(), repository, latest.Tag)
	if err != nil || gotCommit != commit {
		t.Fatalf("ResolveCommit() = %q, %v", gotCommit, err)
	}
}

func TestInstallResolvesReleaseTagWithSameNamedBranch(t *testing.T) {
	t.Parallel()

	tagCommit := strings.Repeat("a", 40)
	branchCommit := strings.Repeat("b", 40)
	tagArchive := packageArchive(t, "1.2.3", "tag contents\n")
	noCommit := func(writer http.ResponseWriter, reference string) {
		// GitHub answers 422, not 404, when a commits reference does not resolve.
		writer.WriteHeader(http.StatusUnprocessableEntity)
		writeTestResponse(t, writer, fmt.Sprintf(`{"message":"No commit found for SHA: %s"}`, reference))
	}
	for _, tag := range []string{"annotated", "missing"} {
		t.Run(tag, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/repos/owner/plugin/releases/tags/v1.2.3":
					writeTestResponse(t, writer, `{"id":42,"tag_name":"v1.2.3"}`)
				case "/repos/owner/plugin/commits/refs/tags/v1.2.3":
					if tag == "missing" {
						noCommit(writer, "refs/tags/v1.2.3")
						return
					}
					writeTestResponse(t, writer, fmt.Sprintf(`{"sha":%q}`, tagCommit))
				case "/repos/owner/plugin/commits/tags/v1.2.3":
					noCommit(writer, "tags/v1.2.3")
				case "/repos/owner/plugin/commits/v1.2.3":
					writeTestResponse(t, writer, fmt.Sprintf(`{"sha":%q}`, branchCommit))
				case "/repos/owner/plugin/tarball/" + tagCommit:
					writeTestResponse(t, writer, string(tagArchive))
				default:
					t.Errorf("unexpected GitHub request %s", request.URL.Path)
					http.NotFound(writer, request)
				}
			}))
			defer server.Close()
			client := newGitHubClient(server.URL, server.Client())
			client.tokenOnce.Do(func() {})

			locked, err := NewResolver(client).Resolve(context.Background(), Declaration{
				Source: "github:owner/plugin", Requested: "v1.2.3",
			})
			if tag == "missing" {
				var remote *RemoteError
				if !errors.As(err, &remote) || locked.Commit != "" || !strings.Contains(err.Error(), "verify the tag or commit exists in the repository") {
					t.Fatalf("Resolve() = %#v, %v, want missing tag advice and no locked commit", locked, err)
				}
				return
			}
			if err != nil || locked.Commit != tagCommit {
				t.Fatalf("Resolve() = %#v, %v, want tag commit %s", locked, err, tagCommit)
			}
		})
	}
}

func TestGitHubClientRejectsPrereleaseTag(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writeTestResponse(t, writer, `{"id":7,"tag_name":"v2.0.0-rc.1","draft":false,"prerelease":true}`)
	}))
	defer server.Close()
	client := newGitHubClient(server.URL, server.Client())
	client.tokenOnce.Do(func() {})

	_, err := client.ReleaseByTag(context.Background(), Repository{Owner: "owner", Name: "plugin"}, "v2.0.0-rc.1")
	if err == nil || !strings.Contains(err.Error(), "choose a stable release tag") {
		t.Fatalf("ReleaseByTag() error = %v, want stable-release guidance", err)
	}
}

func TestGitHubClientReleasePublishingContracts(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("b", 40)
	tagObject := strings.Repeat("c", 40)
	created := false
	assets := make(map[string][]byte)
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/repos/owner/plugin/releases/tags/v1.2.3":
			if !created {
				http.NotFound(writer, request)
				return
			}
			writeTestResponse(t, writer, `{"id":77,"tag_name":"v1.2.3","target_commitish":"`+commit+`","draft":true,"prerelease":false,"assets":[]}`)
		case request.Method == http.MethodGet && request.URL.Path == "/repos/owner/plugin/git/ref/tags/v1.2.3":
			writeTestResponse(t, writer, `{"object":{"type":"tag","sha":"`+tagObject+`"}}`)
		case request.Method == http.MethodGet && request.URL.Path == "/repos/owner/plugin/commits/refs/tags/v1.2.3":
			writeTestResponse(t, writer, `{"sha":"`+commit+`"}`)
		case request.Method == http.MethodGet && request.URL.Path == "/repos/owner/plugin/commits/v1.2.3":
			writeTestResponse(t, writer, `{"sha":"`+strings.Repeat("d", 40)+`"}`)
		case request.Method == http.MethodPost && request.URL.Path == "/repos/owner/plugin/releases":
			var payload struct {
				Body       string `json:"body"`
				Tag        string `json:"tag_name"`
				Target     string `json:"target_commitish"`
				Draft      bool   `json:"draft"`
				Prerelease bool   `json:"prerelease"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				t.Errorf("decode create payload: %v", err)
			}
			if payload.Body != "Changes\n\n- Fix" || payload.Tag != "v1.2.3" || payload.Target != commit || !payload.Draft || payload.Prerelease {
				t.Errorf("create payload = %#v", payload)
			}
			created = true
			writer.WriteHeader(http.StatusCreated)
			writeTestResponse(t, writer, `{"id":77,"tag_name":"v1.2.3","target_commitish":"`+commit+`","draft":true,"prerelease":false}`)
		case request.Method == http.MethodPost && request.URL.Path == "/repos/owner/plugin/releases/77/assets":
			name := request.URL.Query().Get("name")
			contents, err := io.ReadAll(request.Body)
			if err != nil {
				t.Errorf("read uploaded asset: %v", err)
			}
			assets[name] = contents
			writer.WriteHeader(http.StatusCreated)
			writeTestResponse(t, writer, `{"id":91,"name":`+fmt.Sprintf("%q", name)+`,"url":`+fmt.Sprintf("%q", server.URL+"/assets/91")+`}`)
		case request.Method == http.MethodGet && request.URL.Path == "/assets/91":
			writer.Header().Set("Content-Type", "application/octet-stream")
			writeTestResponse(t, writer, string(assets["checksums.txt"]))
		case request.Method == http.MethodPatch && request.URL.Path == "/repos/owner/plugin/releases/77":
			writeTestResponse(t, writer, `{"id":77,"tag_name":"v1.2.3","target_commitish":"`+commit+`","draft":false,"prerelease":false,"html_url":"https://github.com/owner/plugin/releases/tag/v1.2.3"}`)
		case request.Method == http.MethodDelete && request.URL.Path == "/repos/owner/plugin/releases/77":
			writer.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	client := newGitHubClient(server.URL, server.Client())
	client.tokenOnce.Do(func() {})
	repository := Repository{Owner: "owner", Name: "plugin"}

	if _, exists, err := client.LookupRelease(context.Background(), repository, "v1.2.3"); err != nil || exists {
		t.Fatalf("LookupRelease(absent) exists = %t, error = %v", exists, err)
	}
	gotTagObject, exists, err := client.TagObject(context.Background(), repository, "v1.2.3")
	if err != nil || !exists || gotTagObject != tagObject {
		t.Fatalf("TagObject() = %q, %t, %v", gotTagObject, exists, err)
	}
	gotCommit, exists, err := client.TagCommit(context.Background(), repository, "v1.2.3")
	if err != nil || !exists || gotCommit != commit {
		t.Fatalf("TagCommit() = %q, %t, %v", gotCommit, exists, err)
	}
	draft, err := client.CreateReleaseWithNotes(context.Background(), repository, "v1.2.3", commit, "Changes\n\n- Fix")
	if err != nil || draft.ID != 77 || !draft.Draft {
		t.Fatalf("CreateRelease() = %#v, %v", draft, err)
	}
	if _, exists, err := client.LookupRelease(context.Background(), repository, "v1.2.3"); err != nil || !exists {
		t.Fatalf("LookupRelease(draft) exists = %t, error = %v", exists, err)
	}
	asset := []byte("digest  archive.tar.gz\n")
	_, verified, err := client.UploadAsset(context.Background(), repository, draft.ID, "checksums.txt", "text/plain", asset)
	if err != nil || string(verified) != string(asset) {
		t.Fatalf("UploadAsset() verified = %q, error = %v", verified, err)
	}
	published, err := client.PublishRelease(context.Background(), repository, draft.ID)
	if err != nil || published.Draft || published.Prerelease || published.HTMLURL == "" {
		t.Fatalf("PublishRelease() = %#v, %v", published, err)
	}
	if err := client.DeleteRelease(context.Background(), repository, draft.ID); err != nil {
		t.Fatalf("DeleteRelease() error = %v", err)
	}
}

func TestGitHubClientUploadAssetRequestContract(t *testing.T) {
	t.Parallel()

	const (
		token        = "placeholder"
		assetName    = "acr-darwin-amd64.tar.gz"
		assetType    = "application/gzip"
		assetContent = "release\x00bytes"
	)
	uploaded := false
	downloaded := false
	httpClient := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Host {
		case "uploads.github.com":
			uploaded = true
			if request.Method != http.MethodPost {
				t.Errorf("upload method = %q, want POST", request.Method)
			}
			if request.Host != "uploads.github.com" {
				t.Errorf("upload Host = %q, want uploads.github.com", request.Host)
			}
			if request.URL.Path != "/repos/owner/plugin/releases/77/assets" || request.URL.Query().Get("name") != assetName {
				t.Errorf("upload URL = %q, want release asset endpoint and name", request.URL.String())
			}
			wantHeaders := http.Header{
				"Accept":               {"application/vnd.github+json"},
				"Authorization":        {"Bearer " + token},
				"Content-Type":         {assetType},
				"User-Agent":           {"acr"},
				"X-Github-Api-Version": {"2022-11-28"},
			}
			if !reflect.DeepEqual(request.Header, wantHeaders) {
				t.Errorf("upload headers = %#v, want %#v", request.Header, wantHeaders)
			}
			if request.ContentLength != int64(len(assetContent)) {
				t.Errorf("upload ContentLength = %d, want %d", request.ContentLength, len(assetContent))
			}
			if request.GetBody == nil {
				t.Error("upload GetBody is nil, want replayable request body")
			}
			contents, err := io.ReadAll(request.Body)
			if err != nil {
				t.Fatalf("read upload body: %v", err)
			}
			if string(contents) != assetContent {
				t.Errorf("upload body = %q, want %q", contents, assetContent)
			}
			return &http.Response{
				StatusCode: http.StatusCreated,
				Status:     "201 Created",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"id":91,"name":"` + assetName + `","url":"https://api.github.com/repos/owner/plugin/releases/assets/91"}`)),
				Request:    request,
			}, nil
		case "api.github.com":
			downloaded = true
			if request.Method != http.MethodGet || request.URL.Path != "/repos/owner/plugin/releases/assets/91" {
				t.Errorf("download request = %s %s, want release asset GET", request.Method, request.URL.String())
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(assetContent)),
				Request:    request,
			}, nil
		default:
			t.Fatalf("unexpected request host %q", request.URL.Host)
			return nil, nil
		}
	})}
	client := newGitHubClient("https://api.github.com", httpClient)
	client.token = token
	client.tokenOnce.Do(func() {})

	_, verified, err := client.UploadAsset(context.Background(), Repository{Owner: "owner", Name: "plugin"}, 77, assetName, assetType, []byte(assetContent))
	if err != nil {
		t.Fatalf("UploadAsset() error = %v", err)
	}
	if string(verified) != assetContent || !uploaded || !downloaded {
		t.Fatalf("UploadAsset() verified = %q, uploaded = %t, downloaded = %t", verified, uploaded, downloaded)
	}
}

func TestGitHubClientPrivateRepositoryGuidance(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusNotFound)
		writeTestResponse(t, writer, `{"message":"Not Found"}`)
	}))
	defer server.Close()
	client := newGitHubClient(server.URL, server.Client())
	client.tokenOnce.Do(func() {})

	_, err := client.LatestRelease(context.Background(), Repository{Owner: "owner", Name: "private"})
	if err == nil || !strings.Contains(err.Error(), "gh auth login") {
		t.Fatalf("LatestRelease() error = %v, want authentication guidance", err)
	}
	var remote *RemoteError
	if !errors.As(err, &remote) || remote.StatusCode != http.StatusNotFound {
		t.Fatalf("LatestRelease() error = %v, want RemoteError with status 404", err)
	}
	if !IsGitHubStatus(err, http.StatusNotFound) {
		t.Fatalf("LatestRelease() error = %v, want nested GitHubAPIError with status 404", err)
	}
}

func TestGitHubClientHTTPErrorGuidance(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		status    int
		body      string
		want      string
		doNotWant string
	}{
		{
			name:      "terminal plain-text client error",
			status:    http.StatusBadRequest,
			body:      "request Host does not match upload endpoint",
			want:      "request Host does not match upload endpoint",
			doNotWant: "retry the request",
		},
		{
			name:   "retryable JSON server error",
			status: http.StatusServiceUnavailable,
			body:   `{"message":"release service unavailable"}`,
			want:   `GitHub API returned "503 Service Unavailable": "release service unavailable"; retry the request`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(test.status)
				writeTestResponse(t, writer, test.body)
			}))
			defer server.Close()
			client := newGitHubClient(server.URL, server.Client())
			client.tokenOnce.Do(func() {})

			_, err := client.LatestRelease(context.Background(), Repository{Owner: "owner", Name: "plugin"})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("LatestRelease() error = %v, want %q", err, test.want)
			}
			if test.doNotWant != "" && strings.Contains(err.Error(), test.doNotWant) {
				t.Fatalf("LatestRelease() error = %v, do not want %q", err, test.doNotWant)
			}
		})
	}
}

func TestPrivateArchiveRedirectKeepsTokenWithinAPI(t *testing.T) {
	t.Parallel()
	commit := strings.Repeat("a", 40)
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		authorized := request.Header.Get("Authorization") == "Bearer placeholder"
		switch request.URL.String() {
		case "https://api.github.com/repos/owner/old-name/tarball/" + commit:
			http.Redirect(response, request, "https://api.github.com/repositories/1/tarball/"+commit, http.StatusMovedPermanently)
		case "https://api.github.com/repos/owner/plugin/tarball/" + commit, "https://api.github.com/repositories/1/tarball/" + commit:
			if !authorized {
				http.NotFound(response, request)
				break
			}
			http.Redirect(response, request, "https://codeload.github.com/owner/plugin/legacy.tar.gz/"+commit+"?token=signed", http.StatusFound)
		case "https://codeload.github.com/owner/plugin/legacy.tar.gz/" + commit + "?token=signed":
			// GitHub answers 404 here when it receives an unusable token.
			if request.Header.Get("Authorization") != "" {
				http.NotFound(response, request)
				break
			}
			writeTestResponse(t, response, "private archive")
		default:
			t.Errorf("unexpected request %s", request.URL)
		}
		return response.Result(), nil
	})
	for _, name := range []string{"plugin", "old-name"} {
		client := NewGitHubClient(WithHTTPClient(&http.Client{Transport: transport}))
		client.tokenProvider = func(context.Context) string { return "placeholder" }
		contents, err := client.DownloadArchive(t.Context(), Repository{Owner: "owner", Name: name}, commit)
		if err != nil || string(contents) != "private archive" {
			t.Errorf("%s: archive = %q, %v", name, contents, err)
		}
	}
}

func TestGitHubClientRejectsUntrustedArchiveRedirect(t *testing.T) {
	t.Parallel()

	archiveRequest := make(chan struct{}, 1)
	archiveServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		archiveRequest <- struct{}{}
		writeTestResponse(t, writer, "untrusted archive")
	}))
	defer archiveServer.Close()
	archiveOrigin := strings.Replace(archiveServer.URL, "127.0.0.1", "localhost", 1)
	apiServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, archiveOrigin+"/owner/plugin.tar.gz", http.StatusFound)
	}))
	defer apiServer.Close()
	client := newGitHubClient(apiServer.URL, apiServer.Client())
	client.token = "placeholder"
	client.tokenOnce.Do(func() {})

	_, err := client.DownloadArchive(context.Background(), Repository{Owner: "owner", Name: "plugin"}, strings.Repeat("a", 40))
	if err == nil || !strings.Contains(err.Error(), "untrusted origin") {
		t.Fatalf("DownloadArchive() error = %v, want untrusted-origin rejection", err)
	}
	select {
	case <-archiveRequest:
		t.Fatal("untrusted archive server received redirected request")
	default:
	}
}

func TestGitHubArchiveAccessUsesCurrentCredential(t *testing.T) {
	t.Parallel()
	repository := Repository{Owner: "owner", Name: "plugin"}
	commit := strings.Repeat("a", 40)
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host != "api.github.com" || request.URL.Path != "/repos/owner/plugin/tarball/"+commit {
			t.Fatalf("unexpected archive probe %s", request.URL)
		}
		response := httptest.NewRecorder()
		if request.Header.Get("Authorization") == "Bearer placeholder" {
			http.Redirect(response, request, "https://codeload.github.com/owner/plugin/tar.gz/"+commit, http.StatusFound)
		} else {
			http.NotFound(response, request)
		}
		return response.Result(), nil
	})
	for _, test := range []struct {
		token string
		want  bool
	}{{"placeholder", true}, {"unrecognized", false}} {
		client := NewGitHubClient(WithHTTPClient(&http.Client{Transport: transport}))
		client.tokenProvider = func(context.Context) string { return test.token }
		if got := client.ArchiveAccessible(context.Background(), repository, commit); got != test.want {
			t.Errorf("archive access check = %t, want %t", got, test.want)
		}
	}
}

func TestGitHubClientConfiguredRedirectErrors(t *testing.T) {
	t.Parallel()
	for _, resource := range []string{"archive", "release asset"} {
		t.Run(resource, func(t *testing.T) {
			targetRequests := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/target" {
					targetRequests <- struct{}{}
					t.Error("redirect target was requested")
					return
				}
				writer.Header().Set("Location", "/target")
				writer.WriteHeader(http.StatusFound)
				writeTestResponse(t, writer, "original redirect body")
			}))
			defer server.Close()
			ordinary := errors.New(strings.Repeat("x", 20000))
			for _, callbackError := range []error{http.ErrUseLastResponse, ordinary} {
				httpClient := server.Client()
				httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return callbackError }
				client := NewGitHubClient(WithHTTPClient(httpClient))
				downloadClient := client.archiveHTTPClient()
				if resource == "release asset" {
					downloadClient = client.releaseAssetHTTPClient()
				}
				response, err := downloadClient.Get(server.URL + "/redirect")
				if callbackError == http.ErrUseLastResponse {
					if err != nil {
						t.Fatalf("redirect sentinel returned an error: %v", err)
					}
					body, readErr := io.ReadAll(response.Body)
					closeErr := response.Body.Close()
					if response.StatusCode != http.StatusFound || readErr != nil || closeErr != nil || string(body) != "original redirect body" {
						t.Fatal("sentinel lost the original readable 302 response")
					}
				} else {
					var urlErr *url.Error
					if !errors.Is(err, ordinary) || !errors.As(err, &urlErr) || urlErr.Err.Error() != strings.Repeat("x", 16384)+"...[truncated]" {
						t.Fatal("ordinary callback error lost its bounded display or original identity")
					}
				}
				select {
				case <-targetRequests:
					t.Fatal("redirect callback did not stop the target request")
				default:
				}
			}
		})
	}
}

func TestGitHubClientReleaseAssetRedirectPolicy(t *testing.T) {
	t.Parallel()

	t.Run("trusted allowlisted origin strips authentication", func(t *testing.T) {
		const token = "placeholder"
		assetAuthorization := make(chan string, 1)
		assetServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			assetAuthorization <- request.Header.Get("Authorization")
			writeTestResponse(t, writer, "release asset")
		}))
		defer assetServer.Close()
		apiServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, assetServer.URL+"/asset", http.StatusFound)
		}))
		defer apiServer.Close()
		httpClient := apiServer.Client()
		httpClient.CheckRedirect = func(request *http.Request, _ []*http.Request) error {
			request.Header.Set("Authorization", "Bearer configured")
			return nil
		}
		client := newGitHubClient(apiServer.URL, httpClient)
		client.trustedReleaseAssetOrigins[urlOrigin(mustParseURL(t, assetServer.URL))] = struct{}{}
		client.token = token
		client.tokenOnce.Do(func() {})

		contents, err := client.DownloadReleaseAsset(context.Background(), Repository{Owner: "owner", Name: "plugin"}, ReleaseAsset{ID: 1, Name: "acr-package.json", URL: apiServer.URL + "/assets/1"})
		if err != nil {
			t.Fatalf("DownloadReleaseAsset() error = %v", err)
		}
		if string(contents) != "release asset" {
			t.Fatalf("DownloadReleaseAsset() = %q, want release asset", contents)
		}
		if authorization := <-assetAuthorization; authorization != "" {
			t.Fatalf("redirect Authorization = %q, want empty", authorization)
		}
	})

	t.Run("untrusted origin", func(t *testing.T) {
		assetRequest := make(chan struct{}, 1)
		assetServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
			assetRequest <- struct{}{}
			writeTestResponse(t, writer, "untrusted asset")
		}))
		defer assetServer.Close()
		apiServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			http.Redirect(writer, request, assetServer.URL+"/asset", http.StatusFound)
		}))
		defer apiServer.Close()
		client := newGitHubClient(apiServer.URL, apiServer.Client())
		client.tokenOnce.Do(func() {})

		_, err := client.DownloadReleaseAsset(context.Background(), Repository{Owner: "owner", Name: "plugin"}, ReleaseAsset{ID: 1, Name: "acr-package.json", URL: apiServer.URL + "/assets/1"})
		if err == nil || !strings.Contains(err.Error(), "untrusted origin") {
			t.Fatalf("DownloadReleaseAsset() error = %v, want untrusted-origin rejection", err)
		}
		select {
		case <-assetRequest:
			t.Fatal("untrusted asset server received redirected request")
		default:
		}
	})

	t.Run("bounded chain", func(t *testing.T) {
		var apiServer *httptest.Server
		apiServer = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			step, err := strconv.Atoi(strings.TrimPrefix(request.URL.Path, "/assets/"))
			if err != nil {
				t.Errorf("parse redirect step: %v", err)
				http.Error(writer, "invalid step", http.StatusBadRequest)
				return
			}
			http.Redirect(writer, request, apiServer.URL+"/assets/"+strconv.Itoa(step+1), http.StatusFound)
		}))
		defer apiServer.Close()
		client := newGitHubClient(apiServer.URL, apiServer.Client())
		client.tokenOnce.Do(func() {})

		_, err := client.DownloadReleaseAsset(context.Background(), Repository{Owner: "owner", Name: "plugin"}, ReleaseAsset{ID: 1, Name: "acr-package.json", URL: apiServer.URL + "/assets/0"})
		if err == nil || !strings.Contains(err.Error(), "stop after 10 GitHub release asset redirects") {
			t.Fatalf("DownloadReleaseAsset() error = %v, want bounded-redirect rejection", err)
		}
	})
}

func TestGitHubClientProductionDownloadOrigins(t *testing.T) {
	t.Parallel()

	client := NewGitHubClient()
	wantArchives := map[string]struct{}{"https://codeload.github.com": {}}
	wantReleaseAssets := map[string]struct{}{
		"https://objects.githubusercontent.com":        {},
		"https://release-assets.githubusercontent.com": {},
	}
	if !reflect.DeepEqual(client.trustedArchiveOrigins, wantArchives) {
		t.Fatalf("trustedArchiveOrigins = %#v, want %#v", client.trustedArchiveOrigins, wantArchives)
	}
	if !reflect.DeepEqual(client.trustedReleaseAssetOrigins, wantReleaseAssets) {
		t.Fatalf("trustedReleaseAssetOrigins = %#v, want %#v", client.trustedReleaseAssetOrigins, wantReleaseAssets)
	}
}

func mustParseURL(t *testing.T, rawURL string) *url.URL {
	t.Helper()

	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse URL %q: %v", rawURL, err)
	}
	return parsed
}

func writeTestResponse(t *testing.T, writer io.Writer, response string) {
	t.Helper()
	if _, err := io.WriteString(writer, response); err != nil {
		t.Errorf("write response: %v", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

func TestResolveLatestWithoutTagAdvisesPublisher(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/repos/owner/plugin/releases/latest":
			writeTestResponse(t, writer, `{"id":42,"tag_name":"v1.2.3"}`)
		default:
			writer.WriteHeader(http.StatusUnprocessableEntity)
			writeTestResponse(t, writer, `{"message":"No commit found for SHA: refs/tags/v1.2.3"}`)
		}
	}))
	defer server.Close()
	client := newGitHubClient(server.URL, server.Client())
	client.tokenOnce.Do(func() {})

	_, err := NewResolver(client).Resolve(context.Background(), Declaration{Source: "github:owner/plugin", Requested: "latest"})
	if err == nil || !strings.Contains(err.Error(), "has no matching tag") || !strings.Contains(err.Error(), "ask the publisher") || strings.Contains(err.Error(), "verify the tag or commit") {
		t.Fatalf("Resolve(latest) error = %v, want publisher advice replacing the generic one", err)
	}
	var remote *RemoteError
	var api *GitHubAPIError
	if !errors.As(err, &remote) || !errors.As(err, &api) || api.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("Resolve(latest) error = %v, want the wrapped RemoteError and GitHubAPIError with status 422", err)
	}
}

func TestResolveLatestOtherUnprocessableKeepsGenericDiagnostic(t *testing.T) {
	t.Parallel()

	summary := "Validation Failed " + strings.Repeat("x", 65536)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/repos/owner/plugin/releases/latest" {
			writeTestResponse(t, writer, `{"id":42,"tag_name":"v1.2.3"}`)
			return
		}
		writer.WriteHeader(http.StatusUnprocessableEntity)
		writeTestResponse(t, writer, fmt.Sprintf(`{"message":%q,"errors":[{"field":"target_commitish","code":"custom","message":"No commit found under this repository rule"}]}`, summary))
	}))
	defer server.Close()
	client := newGitHubClient(server.URL, server.Client())
	client.tokenOnce.Do(func() {})

	_, err := NewResolver(client).Resolve(context.Background(), Declaration{Source: "github:owner/plugin", Requested: "latest"})
	if err == nil || strings.Contains(err.Error(), "has no matching tag") || !strings.Contains(err.Error(), "Validation Failed") {
		t.Fatalf("Resolve(latest) error = %v, want the generic 422 diagnostic", err)
	}
	var api *GitHubAPIError
	if !errors.As(err, &api) || len(api.Summary) >= len(summary) || len(err.Error()) >= len(summary) || !strings.Contains(err.Error(), "[truncated]") {
		t.Fatal("expected bounded GitHub diagnostics with a truncation marker")
	}

}
