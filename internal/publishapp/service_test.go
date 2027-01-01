package publishapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
)

func TestPublishRefusesPublishedRelease(t *testing.T) {
	t.Parallel()

	prepared := fixturePrepared(t)
	remote := &fakeReleases{existing: dependency.Release{ID: 1, Tag: prepared.Identity.Tag}, exists: true, tagCommit: prepared.Identity.Commit, tagExists: true}
	app := newApplication(NewService(fakePreparer{prepared: prepared}, remote), nil)
	_, err := app.Execute(t.Context(), cli.Invocation{Command: cli.CommandPublish, PublicationPath: "pkg", ProjectDirectory: "../project"})
	assertPublishCode(t, err, publish.CodeReleaseExists)
	if !strings.Contains(err.Error(), "push the tag before running acr publish pkg --project ../project --dry-run") {
		t.Fatal(err)
	}
	if remote.writeCalls() != 0 {
		t.Fatalf("immutable refusal performed %d writes", remote.writeCalls())
	}
}

func TestPublishRefusesTagAtDifferentCommit(t *testing.T) {
	t.Parallel()

	prepared := fixturePrepared(t)
	for _, test := range []struct {
		name   string
		remote *fakeReleases
		code   string
	}{
		{name: "different commit", remote: &fakeReleases{tagCommit: strings.Repeat("b", 40), tagExists: true}, code: publish.CodeTagCommit},
		{name: "not pushed", remote: &fakeReleases{}, code: publish.CodeTagNotPushed},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewService(fakePreparer{prepared: prepared}, test.remote).Publish(context.Background(), ".", false)
			assertPublishCode(t, err, test.code)
			if test.remote.writeCalls() != 0 {
				t.Fatalf("tag refusal performed %d writes", test.remote.writeCalls())
			}
		})
	}
}

func TestPublishReusesOwnStaleDraft(t *testing.T) {
	t.Parallel()

	prepared := fixturePrepared(t)
	remote := &fakeReleases{
		existing:   dependency.Release{ID: 1, Tag: prepared.Identity.Tag, Draft: true, Assets: []dependency.ReleaseAsset{{ID: 10, Name: publish.MetadataAssetName}}},
		exists:     true,
		tagCommit:  prepared.Identity.Commit,
		tagExists:  true,
		assetBytes: prepared.Assets.Metadata.Bytes,
	}
	result, err := NewService(fakePreparer{prepared: prepared}, remote).Publish(context.Background(), ".", false)
	if err != nil {
		t.Fatal(err)
	}
	if remote.assetDownloadCalls != 1 || remote.deleteCalls != 1 || remote.createCalls != 1 || remote.uploadCalls != 3 || remote.publishCalls != 1 {
		t.Fatalf("release calls = asset download %d delete %d create %d upload %d publish %d", remote.assetDownloadCalls, remote.deleteCalls, remote.createCalls, remote.uploadCalls, remote.publishCalls)
	}
	if result.ReleaseID != 2 || result.ReleaseURL == "" {
		t.Fatalf("Publish() result = %#v", result)
	}
}

func TestPublishRefusesUnverifiedStaleDraft(t *testing.T) {
	t.Parallel()

	prepared := fixturePrepared(t)
	tests := []struct {
		name       string
		assets     []dependency.ReleaseAsset
		assetBytes []byte
		assetErr   error
	}{
		{name: "empty"},
		{name: "foreign asset", assets: []dependency.ReleaseAsset{{ID: 1, Name: "notes.txt"}}},
		{name: "allowed names without marker", assets: []dependency.ReleaseAsset{{ID: 1, Name: prepared.Assets.Archive.Name}}},
		{name: "mismatched marker", assets: []dependency.ReleaseAsset{{ID: 1, Name: publish.MetadataAssetName}}, assetBytes: []byte("foreign metadata")},
		{name: "unavailable marker", assets: []dependency.ReleaseAsset{{ID: 1, Name: publish.MetadataAssetName}}, assetErr: errors.New("download failed")},
		{name: "duplicate marker", assets: []dependency.ReleaseAsset{{ID: 1, Name: publish.MetadataAssetName}, {ID: 2, Name: publish.MetadataAssetName}}, assetBytes: prepared.Assets.Metadata.Bytes},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			remote := &fakeReleases{
				existing: dependency.Release{ID: 1, Tag: prepared.Identity.Tag, Draft: true, Assets: test.assets},
				exists:   true, tagCommit: prepared.Identity.Commit, tagExists: true,
				assetBytes: test.assetBytes, assetErr: test.assetErr,
			}
			_, err := NewService(fakePreparer{prepared: prepared}, remote).Publish(context.Background(), ".", false)
			assertPublishCode(t, err, publish.CodeForeignDraft)
			if remote.writeCalls() != 0 {
				t.Fatalf("unverified draft performed %d writes", remote.writeCalls())
			}
		})
	}
}

func TestFailedPublishUploadsNothingVisible(t *testing.T) {
	t.Parallel()

	prepared := fixturePrepared(t)
	for _, test := range []struct {
		name   string
		remote *fakeReleases
		code   string
		upload int
	}{
		{name: "upload failure", remote: &fakeReleases{tagCommit: prepared.Identity.Commit, tagExists: true, uploadErrorAt: 2}, code: publish.CodeReleaseUpload, upload: 2},
		{name: "remote bytes differ", remote: &fakeReleases{tagCommit: prepared.Identity.Commit, tagExists: true, corruptAt: 2}, code: publish.CodeReleaseUpload, upload: 2},
		{name: "tag moves before publication", remote: &fakeReleases{tagCommits: []string{prepared.Identity.Commit, strings.Repeat("b", 40)}, tagExists: true}, code: publish.CodeTagCommit, upload: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			remote := test.remote
			_, err := NewService(fakePreparer{prepared: prepared}, remote).Publish(context.Background(), ".", false)
			assertPublishCode(t, err, test.code)
			if !strings.Contains(err.Error(), "created draft #2") || !strings.Contains(err.Error(), fmt.Sprintf("Uploaded %q", prepared.Assets.Archive.Name)) {
				t.Fatalf("missing completed writes: %v", err)
			}
			if remote.createCalls != 1 || remote.uploadCalls != test.upload || remote.publishCalls != 0 || !remote.draft {
				t.Fatalf("failed publish state = create %d upload %d publish %d draft %t", remote.createCalls, remote.uploadCalls, remote.publishCalls, remote.draft)
			}
		})
	}
}

type rejectedDraftTransport struct{}

func (rejectedDraftTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: 422, Status: "422 Unprocessable Content", Request: req,
		Body: io.NopCloser(strings.NewReader(`{"message":"Validation Failed","errors":[{"field":"tag_name","code":"custom","message":"Tag names must start with release-."},{"field":"target_commitish","code":"invalid","message":"Use an approved commit."}]}`)),
	}, nil
}

func TestRejectedReplacementDraft(t *testing.T) {
	prepared := fixturePrepared(t)
	client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: rejectedDraftTransport{}}),
		dependency.WithTokenProvider(func(context.Context) string { return "fixture" }))
	_, rejected := client.CreateRelease(t.Context(), dependency.Repository{Owner: "example", Name: "all-agents"}, prepared.Identity.Tag, prepared.Identity.Commit)
	for _, jsonMode := range []bool{false, true} {
		remote := &fakeReleases{
			existing: dependency.Release{ID: 1, Tag: prepared.Identity.Tag, Draft: true, Assets: []dependency.ReleaseAsset{{ID: 10, Name: publish.MetadataAssetName}}},
			exists:   true, tagCommit: prepared.Identity.Commit, tagExists: true,
			assetBytes: prepared.Assets.Metadata.Bytes, createErr: rejected,
		}
		args := []string{"publish"}
		if jsonMode {
			args = append(args, "--json")
		}
		var stdout, stderr bytes.Buffer
		app := newApplication(NewService(fakePreparer{prepared: prepared}, remote), nil)
		exit := cli.New(&stdout, &stderr, app, cli.Build{Version: "1.0.0"}).Run(t.Context(), args)
		got := stderr.String()
		if exit != 1 || stdout.Len() != 0 || remote.deleteCalls != 1 || remote.uploadCalls != 0 || remote.publishCalls != 0 || strings.Contains(got, "retry the command") {
			t.Errorf("rejected replacement: exit %d %s", exit, got)
		}
		for _, detail := range []string{"Tag names must start with release-.", "target_commitish", prepared.Identity.Commit, "Use an approved commit.", "custom", "Validation Failed", "repository owner", "push its matching tag", "tag_name", "invalid", prepared.Identity.Tag, "deleted", "Nothing was published or uploaded", "agent-plugin.yaml"} {
			if !strings.Contains(got, detail) {
				t.Errorf("missing %q in %s", detail, got)
			}
		}
	}
}

func TestUnavailableAfterDraftDeletion(t *testing.T) {
	prepared := fixturePrepared(t)
	remote := &fakeReleases{
		existing: dependency.Release{ID: 1, Draft: true, Assets: []dependency.ReleaseAsset{{Name: publish.MetadataAssetName}}},
		exists:   true, tagCommit: prepared.Identity.Commit, tagExists: true,
		assetBytes: prepared.Assets.Metadata.Bytes,
		createErr:  &dependency.GitHubAPIError{StatusCode: 503, Message: "503 Service Unavailable"},
	}
	_, err := NewService(fakePreparer{prepared: prepared}, remote).Publish(t.Context(), ".", false)
	assertPublishCode(t, err, publish.CodeReleaseUpload)
	if !strings.Contains(err.Error(), "deleted the previous draft #1") || !strings.Contains(err.Error(), "503") {
		t.Fatal(err)
	}
}

func TestPublishReportsRejectedDraft(t *testing.T) {
	prepared := fixturePrepared(t)
	remote := &fakeReleases{tagCommit: prepared.Identity.Commit, tagExists: true,
		createErr: &dependency.GitHubAPIError{StatusCode: http.StatusUnprocessableEntity, Summary: "invalid tag name"}}
	_, err := NewService(fakePreparer{prepared: prepared}, remote).Publish(t.Context(), ".", false)
	assertPublishCode(t, err, publish.CodeReleaseUpload)
	if !strings.Contains(err.Error(), "invalid tag name") || !strings.Contains(err.Error(), "Nothing was published or uploaded") || strings.Contains(err.Error(), "/releases/tag/") || remote.publishCalls != 0 || remote.uploadCalls != 0 {
		t.Fatalf("rejected draft: %v", err)
	}
}

func TestLargeTagRejectionKeepsRecovery(t *testing.T) {
	p := fixturePrepared(t)
	long := strings.Repeat("x", 65536)
	api := &dependency.GitHubAPIError{StatusCode: 422, Summary: long, Validation: []dependency.GitHubFieldError{
		{Field: "target_commitish", Code: "invalid", Message: long},
		{Field: "tag_name", Code: "custom", Message: "This tag cannot be reused."},
	}}
	remote := &fakeReleases{tagCommit: p.Identity.Commit, tagExists: true, createErr: api}
	_, err := NewService(fakePreparer{prepared: p}, remote).Publish(t.Context(), ".", false)
	var failure *publish.Error
	if !errors.As(err, &failure) {
		t.Fatal(err)
	}
	for _, message := range []string{failure.Message, failure.TextMessage} {
		if len(message) >= len(long) {
			t.Fatal("unbounded remote detail")
		}
		for _, part := range []string{"tag_name", "This tag cannot be reused.", "[truncated]", "Nothing was published or uploaded", "choose a new version", "After resolving the rejection, run acr publish ."} {
			if !strings.Contains(message, part) {
				t.Errorf("missing %q", part)
			}
		}
	}
}

func TestPublishRefusesLostCreateRace(t *testing.T) {
	t.Parallel()

	prepared := fixturePrepared(t)
	remote := &fakeReleases{
		tagCommit: prepared.Identity.Commit, tagExists: true,
		existing:  dependency.Release{ID: 7, Tag: prepared.Identity.Tag},
		createErr: &dependency.GitHubAPIError{StatusCode: http.StatusUnprocessableEntity, Message: "already exists"},
	}
	app := newApplication(NewService(fakePreparer{prepared: prepared}, remote), nil)
	_, err := app.Execute(t.Context(), cli.Invocation{Command: cli.CommandPublish, PublicationPath: "pkg", ProjectDirectory: "../project"})
	assertPublishCode(t, err, publish.CodeReleaseExists)
	if !strings.Contains(err.Error(), "push the tag before running acr publish pkg --project ../project --dry-run") {
		t.Fatal(err)
	}
	if remote.createCalls != 1 || remote.uploadCalls != 0 || remote.publishCalls != 0 {
		t.Fatalf("create race writes = create %d upload %d publish %d", remote.createCalls, remote.uploadCalls, remote.publishCalls)
	}
}

func assertPublishCode(t *testing.T, err error, want string) {
	t.Helper()
	var publishErr *publish.Error
	if !errors.As(err, &publishErr) || publishErr.Code != want {
		t.Fatalf("error = %#v, want publish code %s", err, want)
	}
}

type fakePreparer struct {
	prepared publish.Prepared
	err      error
}

func (fake fakePreparer) Prepare(context.Context, string) (publish.Prepared, error) {
	return fake.prepared, fake.err
}

type fakeReleases struct {
	existing           dependency.Release
	exists             bool
	tagCommit          string
	tagCommits         []string
	tagExists          bool
	lookupCalls        int
	tagCalls           int
	recheckErr         error
	verifyErr          error
	lookupErr          error
	nonFinal           bool
	createCalls        int
	uploadCalls        int
	publishCalls       int
	deleteCalls        int
	uploadErrorAt      int
	corruptAt          int
	createErr          error
	deleteErr          error
	publishErr         error
	assetBytes         []byte
	assetErr           error
	assetDownloadCalls int
	draft              bool
}

func (fake *fakeReleases) LookupRelease(context.Context, dependency.Repository, string) (dependency.Release, bool, error) {
	fake.lookupCalls++
	if fake.createCalls > 0 && fake.lookupErr != nil {
		return dependency.Release{}, false, fake.lookupErr
	}
	return fake.existing, fake.exists || (fake.createCalls > 0 && fake.existing.ID != 0), nil
}

func (fake *fakeReleases) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	fake.assetDownloadCalls++
	return append([]byte(nil), fake.assetBytes...), fake.assetErr
}

func (fake *fakeReleases) TagCommit(context.Context, dependency.Repository, string) (string, bool, error) {
	fake.tagCalls++
	if fake.tagCalls == 2 && fake.recheckErr != nil {
		return "", false, fake.recheckErr
	}
	if fake.tagCalls <= len(fake.tagCommits) {
		commit := fake.tagCommits[fake.tagCalls-1]
		return commit, commit != "" && fake.tagExists, nil
	}
	return fake.tagCommit, fake.tagExists, nil
}

func (fake *fakeReleases) CreateRelease(_ context.Context, _ dependency.Repository, tag, commit string) (dependency.Release, error) {
	fake.createCalls++
	if fake.createErr != nil {
		return dependency.Release{}, fake.createErr
	}
	fake.draft = true
	return dependency.Release{ID: 2, Tag: tag, Target: commit, Draft: true}, nil
}

func (fake *fakeReleases) UploadAsset(_ context.Context, _ dependency.Repository, _ int64, name, _ string, contents []byte) (dependency.ReleaseAsset, []byte, error) {
	fake.uploadCalls++
	if fake.verifyErr != nil {
		return dependency.ReleaseAsset{ID: 1, Name: name}, nil, fake.verifyErr
	}
	if fake.uploadErrorAt == fake.uploadCalls {
		return dependency.ReleaseAsset{}, nil, errors.New("injected upload failure")
	}
	if fake.corruptAt == fake.uploadCalls {
		return dependency.ReleaseAsset{ID: int64(fake.uploadCalls), Name: name}, []byte("corrupt"), nil
	}
	return dependency.ReleaseAsset{ID: int64(fake.uploadCalls), Name: name}, append([]byte(nil), contents...), nil
}

func (fake *fakeReleases) PublishRelease(_ context.Context, _ dependency.Repository, releaseID int64) (dependency.Release, error) {
	fake.publishCalls++
	if fake.nonFinal {
		return dependency.Release{ID: releaseID, Draft: true}, nil
	}
	if fake.publishErr != nil {
		return dependency.Release{}, fake.publishErr
	}
	fake.draft = false
	return dependency.Release{ID: releaseID, Tag: "v1.0.0", HTMLURL: "https://github.com/example/all-agents/releases/tag/v1.0.0"}, nil
}

func (fake *fakeReleases) DeleteRelease(context.Context, dependency.Repository, int64) error {
	fake.deleteCalls++
	if fake.deleteErr != nil {
		return fake.deleteErr
	}
	fake.exists = false
	fake.existing = dependency.Release{}
	return nil
}

func (fake *fakeReleases) writeCalls() int {
	return fake.createCalls + fake.uploadCalls + fake.publishCalls + fake.deleteCalls
}

func fixturePrepared(t *testing.T) publish.Prepared {
	t.Helper()
	value := manifest.Manifest{
		SchemaVersion: 1, Name: "example/all-agents", Version: "1.0.0",
		Source:    manifest.Source{Repository: "https://github.com/example/all-agents"},
		Artifacts: manifest.Artifacts{Rules: []manifest.RuleArtifact{{ID: "guidance", Path: "guidance.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}}},
	}
	identity := publish.Identity{Tag: "v1.0.0", Commit: strings.Repeat("a", 40)}
	assets, err := publish.BuildReleaseAssets(value, identity, []publish.File{
		{Path: manifest.Filename, Mode: 0o644, Content: []byte("schemaVersion: 1\n")},
		{Path: "guidance.md", Mode: 0o644, Content: []byte("guidance\n")},
	}, []adapter.Descriptor{{ID: "fixture", Version: "1.0.0", Boundary: 1}}, "acr test")
	if err != nil {
		t.Fatal(err)
	}
	return publish.Prepared{Manifest: value, Identity: identity, Assets: assets}
}

type incompleteUpload struct{ *fakeReleases }

type truncatedAssetResponse struct{}

func (truncatedAssetResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{Request: req, StatusCode: http.StatusCreated, Body: io.NopCloser(strings.NewReader(`{"id":`))}, nil
}

func (r incompleteUpload) UploadAsset(ctx context.Context, repo dependency.Repository, id int64, name, contentType string, body []byte) (dependency.ReleaseAsset, []byte, error) {
	client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: truncatedAssetResponse{}}), dependency.WithTokenProvider(func(context.Context) string { return "fixture" }))
	return client.UploadAsset(ctx, repo, id, name, contentType, body)
}

func TestPublishUploadWithTruncatedReceipt(t *testing.T) {
	p := fixturePrepared(t)
	remote := incompleteUpload{&fakeReleases{tagCommit: p.Identity.Commit, tagExists: true}}
	_, err := NewService(fakePreparer{prepared: p}, remote).Publish(t.Context(), ".", false)
	assertPublishCode(t, err, publish.CodeReleaseUpload)
	for _, part := range []string{"created draft #2", p.Assets.Archive.Name, "may have been accepted", p.Manifest.Source.Repository + "/releases", "unexpected EOF"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("missing %q in %v", part, err)
		}
	}
	if remote.publishCalls != 0 {
		t.Fatal("published without an upload receipt")
	}
}

func TestPublishMutationReceipts(t *testing.T) {
	p := fixturePrepared(t)
	for _, tc := range []struct {
		operation string
		failure   error
		want      string
	}{
		{"Deletion", io.EOF, "may have been accepted"},
		{"Draft creation", io.EOF, "may have been accepted"},
		{"Publication", io.EOF, "may have been accepted"},
		{"Publication", &dependency.GitHubAPIError{StatusCode: http.StatusForbidden, Summary: "access denied", Message: "access denied"}, "was rejected"},
	} {
		t.Run(tc.operation+"/"+tc.want, func(t *testing.T) {
			remote := &fakeReleases{tagCommit: p.Identity.Commit, tagExists: true}
			switch tc.operation {
			case "Deletion":
				remote.exists = true
				remote.existing = dependency.Release{ID: 1, Draft: true, Assets: []dependency.ReleaseAsset{{Name: publish.MetadataAssetName}}}
				remote.assetBytes = p.Assets.Metadata.Bytes
				remote.deleteErr = tc.failure
			case "Draft creation":
				remote.createErr = tc.failure
			case "Publication":
				remote.publishErr = tc.failure
			}
			_, err := NewService(fakePreparer{prepared: p}, remote).Publish(t.Context(), ".", false)
			assertPublishCode(t, err, publish.CodeReleaseUpload)
			for _, part := range []string{tc.operation, tc.want, tc.failure.Error(), p.Manifest.Source.Repository + "/releases"} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("missing %q in %v", part, err)
				}
			}
		})
	}
}

func TestPublicationRejectedField(t *testing.T) {
	p := fixturePrepared(t)
	remote := &fakeReleases{tagCommit: p.Identity.Commit, tagExists: true, publishErr: &dependency.GitHubAPIError{
		StatusCode: 422, Summary: "Validation Failed", Validation: []dependency.GitHubFieldError{{Field: "draft", Code: "invalid"}},
	}}
	_, err := NewService(fakePreparer{prepared: p}, remote).Publish(t.Context(), ".", false)
	assertPublishCode(t, err, publish.CodeReleaseUpload)
	failure := err.(*publish.Error)
	for _, message := range []string{failure.Message, failure.TextMessage} {
		before, _, ok := strings.Cut(message, "Inspect the release")
		if !ok || !strings.Contains(before, "draft: invalid") {
			t.Error(message)
		}
	}
}

type unavailableTransport struct{}

func (unavailableTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{Request: req, StatusCode: 503, Status: "503 Service Unavailable", Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

func TestPublishInspectAfterWrite(t *testing.T) {
	p := fixturePrepared(t)
	client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: unavailableTransport{}}),
		dependency.WithTokenProvider(func(context.Context) string { return "fixture" }))
	repo := dependency.Repository{Owner: "example", Name: "all-agents"}
	_, unavailable := client.CreateRelease(t.Context(), repo, p.Identity.Tag, p.Identity.Commit)
	_, publicationErr := client.PublishRelease(t.Context(), repo, 2)
	_, downloadErr := client.DownloadReleaseAsset(t.Context(), repo, dependency.ReleaseAsset{URL: "https://api.github.com/asset"})
	rejected := &dependency.GitHubAPIError{StatusCode: 422, Message: "rejected"}
	for _, tc := range []struct {
		name   string
		remote fakeReleases
		state  string
		detail string
	}{
		{"delete", fakeReleases{deleteErr: unavailable}, "Deletion of draft #1", "503"},
		{"replacement", fakeReleases{createErr: unavailable}, "deleted the previous draft #1", "Nothing was published or uploaded"},
		{"rejected replacement", fakeReleases{createErr: rejected}, "deleted the previous draft #1", "Nothing was published or uploaded"},
		{"rejected replacement lookup", fakeReleases{createErr: rejected, lookupErr: unavailable}, "deleted the previous draft #1", "503"},
		{"upload", fakeReleases{uploadErrorAt: 1}, "created draft #2", "may have been accepted"},
		{"verify", fakeReleases{verifyErr: downloadErr}, "Uploaded", "503"},
		{"checksum", fakeReleases{corruptAt: 1}, "Uploaded", "SHA-256"},
		{"tag probe", fakeReleases{recheckErr: unavailable}, "Uploaded", "503"},
		{"tag missing", fakeReleases{tagCommits: []string{p.Identity.Commit, ""}}, "Uploaded", "disappeared"},
		{"tag moved", fakeReleases{tagCommits: []string{p.Identity.Commit, "other"}}, "Uploaded", "moved"},
		{"publication", fakeReleases{publishErr: publicationErr}, "Publication of draft #2", "503"},
		{"receipt", fakeReleases{nonFinal: true}, "Publication of draft #2", "non-final"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, args := range [][]string{{"publish"}, {"publish", "--json"}} {
				remote := tc.remote
				if remote.createErr != nil || remote.deleteErr != nil {
					remote.exists = true
					remote.existing = dependency.Release{ID: 1, Draft: true, Assets: []dependency.ReleaseAsset{{Name: publish.MetadataAssetName}}}
					remote.assetBytes = p.Assets.Metadata.Bytes
				}
				remote.tagExists = true
				remote.tagCommit = p.Identity.Commit
				var out, diag bytes.Buffer
				app := newApplication(NewService(fakePreparer{prepared: p}, &remote), nil)
				exit := cli.New(&out, &diag, app, cli.Build{Version: "test"}).Run(t.Context(), args)
				got := diag.String()
				if exit != 1 || !strings.Contains(got, tc.state) || !strings.Contains(got, tc.detail) || strings.Count(got, "Inspect the release at "+p.Manifest.Source.Repository+"/releases") != 1 || strings.Contains(got, "retry") {
					t.Errorf("%v: exit %d, %s", args, exit, got)
				}
			}
		})
	}
}

func TestRejectedTargetCommit(t *testing.T) {
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	p := fixturePrepared(t)
	remote := &fakeReleases{tagCommit: p.Identity.Commit, tagExists: true, createErr: &dependency.GitHubAPIError{
		StatusCode: 422, Validation: []dependency.GitHubFieldError{{Field: "target_commitish", Code: "invalid", Message: "Use an approved commit."}},
	}}
	app := newApplication(NewService(fakePreparer{prepared: p}, remote), nil)
	var out, diag bytes.Buffer
	exit := cli.New(&out, &diag, app, cli.Build{Version: "test"}).Run(t.Context(), []string{"publish", "pkg", "--project", project})
	got := diag.String()
	if exit != 1 || !strings.Contains(got, "Use an approved commit.") || !strings.Contains(got, string(diagnostic.ShellCommand("acr", "publish", "pkg", "--project", project))) || strings.Contains(got, "pushed tag") {
		t.Fatalf("commit rejection: %d %s", exit, got)
	}
}

type loopbackTransport struct{ target *url.URL }

func (route loopbackTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	local := req.Clone(req.Context())
	local.URL.Scheme, local.URL.Host = route.target.Scheme, route.target.Host
	return http.DefaultTransport.RoundTrip(local)
}

func TestReleaseFailureRecovery(t *testing.T) {
	p := fixturePrepared(t)
	type step struct {
		method, path           string
		status                 int
		body, operation, state string
	}
	const base = "/repos/example/all-agents"
	const tag = "/releases/tags/v1.0.0"
	lookup := step{"GET", base + tag, 200, `{"id":1,"draft":true,"tag_name":"v1.0.0","assets":[{"id":1,"name":"acr-package.json","url":"https://api.github.com/old"}]}`, "", ""}
	ref := step{"GET", base + "/git/ref/tags/v1.0.0", 200, `{"object":{"sha":"ref"}}`, "", ""}
	commit := step{"GET", base + "/commits/refs/tags/v1.0.0", 200, fmt.Sprintf(`{"sha":%q}`, p.Identity.Commit), "", ""}
	steps := []step{lookup, {"GET", "/old", 200, string(p.Assets.Metadata.Bytes), "", ""}, ref, commit,
		{"DELETE", base + "/releases/1", 204, "", "Deletion of draft", ""},
		{"POST", base + "/releases", 201, `{"id":2,"draft":true,"tag_name":"v1.0.0"}`, "Draft creation", "deleted the previous draft"}}
	for _, asset := range []publish.Asset{p.Assets.Archive, p.Assets.Metadata, p.Assets.Checksums} {
		steps = append(steps, step{"POST", base + "/releases/2/assets", 201, fmt.Sprintf(`{"id":9,"name":%q,"url":"https://api.github.com/new"}`, asset.Name), "Upload of", "created draft"},
			step{"GET", "/new", 200, string(asset.Bytes), "Could not verify uploaded asset", "Uploaded"})
	}
	ref.operation, ref.state = "recheck pushed tag", "Uploaded"
	commit.operation, commit.state = ref.operation, ref.state
	steps = append(steps, ref, commit, step{"PATCH", base + "/releases/2", 200, "", "Publication of draft", "Uploaded"})
	recheck := append([]step(nil), steps[:6]...)
	recheck[5].status, recheck[5].body = 422, `{"message":"Validation failed"}`
	lookup.operation, lookup.state = "Could not verify the release", "deleted the previous draft"
	for i := range recheck {
		recheck[i].operation = ""
	}
	recheck = append(recheck, lookup)
	create := []step{steps[0], steps[2], steps[3], steps[5]}
	create[0].status, create[0].body = 404, "{}"
	create[3].state = "Nothing was published or uploaded"
	for _, sequence := range [][]step{steps, create, recheck} {
		for index, failed := range sequence {
			if failed.operation == "" {
				continue
			}
			for _, tc := range []struct {
				status                         int
				summary, header, value, remedy string
			}{
				{401, "Bad credentials", "", "", "gh auth login"}, {403, "Forbidden", "", "", "gh auth login"},
				{404, "Not Found", "", "", "gh auth login"}, {503, "Service unavailable", "", "", ""},
				{429, "Too many requests", "Retry-After", "60", "60 seconds"},
				{403, "API rate limit exceeded", "X-RateLimit-Reset", "3600", "1970-01-01T01:00:00Z"},
				{403, "You have exceeded a secondary rate limit. Please wait a few minutes before you try again.", "", "", "wait a few minutes"},
				{0, "EOF", "", "", ""},
			} {
				for _, args := range [][]string{{"publish"}, {"publish", "--json"}} {
					t.Run(fmt.Sprintf("%s-%d/%d/%s/%s", failed.method, index, tc.status, tc.header, strings.Join(args, " ")), func(t *testing.T) {
						requests := 0
						server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							w.Header().Set("Connection", "close")
							if requests > index {
								t.Errorf("unexpected request: %s", r.URL)
								http.Error(w, "unexpected", 500)
								return
							}
							i := requests
							requests++
							next := sequence[i]
							if r.Method != next.method || r.URL.Path != next.path {
								t.Errorf("step %d: %s %s", i, r.Method, r.URL.Path)
							}
							if i == index {
								if tc.status == 0 {
									panic(http.ErrAbortHandler)
								}
								if tc.header != "" {
									w.Header().Set(tc.header, tc.value)
									if tc.header == "X-RateLimit-Reset" {
										w.Header().Set("X-RateLimit-Remaining", "0")
									}
								}
								if tc.remedy == "wait a few minutes" {
									w.Header().Set("X-RateLimit-Remaining", "10")
									w.Header().Set("X-RateLimit-Reset", "3600")
								}
								w.WriteHeader(tc.status)
								fmt.Fprintf(w, `{"message":%q}`, tc.summary)
								return
							}
							w.WriteHeader(next.status)
							io.WriteString(w, next.body)
						}))
						target, err := url.Parse(server.URL)
						if err != nil {
							t.Fatal(err)
						}
						client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: loopbackTransport{target}}), dependency.WithTokenProvider(func(context.Context) string { return "fixture" }))
						var out, diag bytes.Buffer
						app := newApplication(NewService(fakePreparer{prepared: p}, client), nil)
						exit := cli.New(&out, &diag, app, cli.Build{}).Run(t.Context(), args)
						server.Close()
						message := diag.String()
						if len(args) > 1 {
							var envelope struct{ Error struct{ Message string } }
							if err := json.Unmarshal(diag.Bytes(), &envelope); err != nil {
								t.Fatal(err)
							}
							message = envelope.Error.Message
						}
						before, after, ok := strings.Cut(message, "Inspect the release at "+p.Manifest.Source.Repository+"/releases")
						if exit != 1 || requests != index+1 || !ok || strings.Contains(before, "try again") || strings.Contains(before, "retry") {
							t.Fatalf("%v: %s", args, message)
						}
						// The two existence probes consume 404 as a confirmed absence.
						if tc.status == 404 && (failed.path == base+tag || failed.path == ref.path) {
							if !strings.Contains(before, failed.state) || strings.Contains(after, "gh auth login") {
								t.Fatal(message)
							}
							return
						}
						detail := tc.summary
						if tc.status != 0 {
							detail = fmt.Sprintf("HTTP %d", tc.status)
						}
						op := strings.Index(before, failed.operation)
						if op < 0 || !strings.Contains(before[op:], detail) || (failed.state != "" && strings.Index(before, failed.state) < op) || !strings.Contains(after, tc.remedy) {
							t.Fatalf("%v: %s", args, message)
						}
						if strings.Contains(after, "gh auth login") != (tc.remedy == "gh auth login") {
							t.Fatal(message)
						}
						if tc.remedy == "gh auth login" && (!strings.Contains(after, "write access") || !strings.Contains(after, "releases")) {
							t.Fatal(message)
						}
						if tc.status == 403 && tc.summary == "Forbidden" {
							for _, part := range []string{"replace", "unset", "GH_TOKEN", "GITHUB_TOKEN"} {
								if !strings.Contains(strings.ToLower(after), strings.ToLower(part)) {
									t.Fatal(message)
								}
							}
						}
						if tc.remedy == "wait a few minutes" && strings.Contains(after, "Continue after") {
							t.Fatal(message)
						}
						if tc.status != 0 && !strings.Contains(message, tc.summary) {
							t.Fatal(message)
						}
						if tc.remedy == "" && !strings.HasSuffix(strings.TrimSpace(after), "before making changes.") {
							t.Fatal(message)
						}
					})
				}
			}
		}
	}
}

func (service *Service) Publish(ctx context.Context, root string, dryRun bool) (Result, error) {
	in := cli.Invocation{Command: cli.CommandPublish, PublicationPath: root, DryRun: dryRun}
	return service.publish(ctx, root, in)
}

type recordingPreparer struct{ root *string }

func (fake recordingPreparer) Prepare(_ context.Context, root string) (publish.Prepared, error) {
	*fake.root = root
	return publish.Prepared{}, errors.New("stop")
}

func TestPublishReadsTheDirectoryValidateReads(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "other", "child")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, filepath.Join(root, "via")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	for _, project := range []string{".", root} {
		var got string
		application := newApplication(NewService(recordingPreparer{&got}, nil), cli.UnavailableApplication{})
		_, _ = application.Execute(t.Context(), cli.Invocation{Command: cli.CommandPublish, ProjectDirectory: project, PublicationPath: "via/.."})
		physical, err := filepath.EvalSymlinks(got)
		want, _ := filepath.EvalSymlinks(filepath.Join(root, "other"))
		if err != nil || physical != want {
			t.Errorf("project %q: publish read %q (%s), validate reads %s", project, got, physical, want)
		}
	}
}
