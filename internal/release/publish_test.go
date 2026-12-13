package release

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

const fixtureCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const fixtureNotes = "Changes\n\n- Fix"
const fixtureTagObject = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func TestGuardRefusesPublishedTag(t *testing.T) {
	t.Parallel()

	remote := &fakeRemote{tagObject: fixtureTagObject, tagExists: true, exists: true, release: dependency.Release{ID: 1, Tag: "v1.2.3"}}
	_, err := Guard(context.Background(), remote, fixtureRepository(), "v1.2.3", fixtureCommit, fixtureTagObject)
	assertReleaseCode(t, err, CodeReleaseExists)
	if remote.writeCalls() != 0 {
		t.Fatalf("Guard() performed %d writes", remote.writeCalls())
	}

	// A published, non-draft release is refused through Publish without touching its assets.
	published := dependency.Release{ID: 7, Tag: "v1.2.3", Assets: []dependency.ReleaseAsset{{ID: 42, Name: "acr-darwin-amd64.tar.gz"}}}
	remote = &fakeRemote{tagObject: fixtureTagObject, tagExists: true, exists: true, release: published}
	_, err = Publish(context.Background(), remote, fixtureRepository(), "v1.2.3", fixtureCommit, fixtureTagObject, fixtureNotes, fixtureReleaseAssets(t))
	assertReleaseCode(t, err, CodeReleaseExists)
	if remote.writeCalls() != 0 || len(remote.release.Assets) != 1 || remote.release.Assets[0] != published.Assets[0] {
		t.Fatalf("Publish() writes = %d, assets = %#v", remote.writeCalls(), remote.release.Assets)
	}

	// A bare tag is refused before GitHub is probed.
	remote = &fakeRemote{tagObject: fixtureTagObject, tagExists: true}
	_, err = Guard(context.Background(), remote, fixtureRepository(), "1.2.3", fixtureCommit, fixtureTagObject)
	assertReleaseCode(t, err, CodeTagCommit)
	if remote.writeCalls() != 0 || remote.tagCalls != 0 || remote.lookupCalls != 0 {
		t.Fatalf("Guard() probed GitHub for a non-canonical tag: %#v", remote)
	}
}

func TestPublishRefusesForeignDraft(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		remote *fakeRemote
		code   string
	}{
		{
			name: "foreign assets",
			remote: &fakeRemote{
				tagObject: fixtureTagObject, tagExists: true, exists: true,
				release: dependency.Release{ID: 1, Tag: "v1.2.3", Draft: true, Target: fixtureCommit, Assets: []dependency.ReleaseAsset{{Name: "notes.txt"}}},
			},
			code: CodeForeignDraft,
		},
		{
			name: "draft at a different commit",
			remote: &fakeRemote{
				tagObject: fixtureTagObject, tagExists: true, exists: true,
				release: dependency.Release{
					ID: 1, Tag: "v1.2.3", Draft: true, Target: strings.Repeat("b", 40),
					Assets: []dependency.ReleaseAsset{{Name: ChecksumsAssetName}},
				},
			},
			code: CodeForeignDraft,
		},
		{
			name: "replaced tag object before draft writes",
			remote: &fakeRemote{
				tagObject: strings.Repeat("c", 40), tagExists: true, exists: true,
				release: dependency.Release{ID: 1, Tag: "v1.2.3", Draft: true, Target: fixtureCommit, Assets: []dependency.ReleaseAsset{{Name: ChecksumsAssetName}}},
			},
			code: CodeTagCommit,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := Publish(context.Background(), test.remote, fixtureRepository(), "v1.2.3", fixtureCommit, fixtureTagObject, fixtureNotes, fixtureReleaseAssets(t))
			assertReleaseCode(t, err, test.code)
			if test.remote.writeCalls() != 0 {
				t.Fatalf("Publish() performed %d writes", test.remote.writeCalls())
			}
		})
	}
}

func TestPublishReusesOwnStaleDraft(t *testing.T) {
	t.Parallel()

	remote := &fakeRemote{
		tagObject: fixtureTagObject, tagExists: true, exists: true,
		release: dependency.Release{ID: 1, Tag: "v1.2.3", Draft: true, Target: fixtureCommit, Assets: []dependency.ReleaseAsset{{Name: ChecksumsAssetName}}},
	}
	result, err := Publish(context.Background(), remote, fixtureRepository(), "v1.2.3", fixtureCommit, fixtureTagObject, fixtureNotes, fixtureReleaseAssets(t))
	if err != nil {
		t.Fatal(err)
	}
	if remote.deleteCalls != 1 || remote.createCalls != 1 || remote.uploadCalls != 12 || remote.publishCalls != 1 {
		t.Fatalf("Publish() calls = delete %d create %d upload %d publish %d", remote.deleteCalls, remote.createCalls, remote.uploadCalls, remote.publishCalls)
	}
	if remote.notes != fixtureNotes {
		t.Fatalf("draft body = %q, want %q", remote.notes, fixtureNotes)
	}
	if len(result.Assets) != 12 || result.ReleaseID != 2 || result.ReleaseURL == "" {
		t.Fatalf("Publish() result = %#v", result)
	}
}

func TestTornUploadStaysDraft(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		remote   *fakeRemote
		code     string
		uploads  int
		tagCalls int
	}{
		{name: "upload failure", remote: &fakeRemote{tagObject: fixtureTagObject, tagExists: true, uploadErrorAt: 4}, code: CodeReleaseUpload, uploads: 4},
		{name: "remote bytes differ", remote: &fakeRemote{tagObject: fixtureTagObject, tagExists: true, corruptAt: 4}, code: CodeReleaseUpload, uploads: 4},
		{
			name: "tag object changes before publication",
			remote: &fakeRemote{
				tagObject: fixtureTagObject, tagObjects: []string{fixtureTagObject, strings.Repeat("c", 40)}, tagExists: true,
			},
			code: CodeTagCommit, uploads: 12, tagCalls: 2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := Publish(context.Background(), test.remote, fixtureRepository(), "v1.2.3", fixtureCommit, fixtureTagObject, fixtureNotes, fixtureReleaseAssets(t))
			assertReleaseCode(t, err, test.code)
			remote := test.remote
			if remote.createCalls != 1 || remote.uploadCalls != test.uploads || remote.publishCalls != 0 || !remote.draft || (test.tagCalls != 0 && remote.tagCalls != test.tagCalls) {
				t.Fatalf("Publish() state = create %d upload %d publish %d draft %t tag %d", remote.createCalls, remote.uploadCalls, remote.publishCalls, remote.draft, remote.tagCalls)
			}
		})
	}
}

func TestPublishRefusesLostCreateRace(t *testing.T) {
	t.Parallel()

	remote := &fakeRemote{
		tagObject: fixtureTagObject, tagExists: true,
		createErr: &dependency.GitHubAPIError{StatusCode: http.StatusUnprocessableEntity, Message: "already exists"},
	}
	_, err := Publish(context.Background(), remote, fixtureRepository(), "v1.2.3", fixtureCommit, fixtureTagObject, fixtureNotes, fixtureReleaseAssets(t))
	assertReleaseCode(t, err, CodeReleaseExists)
	if remote.createCalls != 1 || remote.uploadCalls != 0 || remote.publishCalls != 0 {
		t.Fatalf("Publish() calls = create %d upload %d publish %d", remote.createCalls, remote.uploadCalls, remote.publishCalls)
	}
}

func TestReleaseAssetContractIsExactlyTwelve(t *testing.T) {
	t.Parallel()

	assets := fixtureReleaseAssets(t)
	ordered, err := validateCompleteAssets("1.2.3", assets)
	if err != nil {
		t.Fatal(err)
	}
	if len(ordered) != 12 {
		t.Fatalf("release assets = %d, want 12", len(ordered))
	}
	for _, asset := range ordered {
		if asset.Name == "acr-windows-amd64.zip" && asset.ContentType != "application/zip" {
			t.Fatalf("Windows ZIP upload content type = %q", asset.ContentType)
		}
	}
	for _, missing := range []string{"acr-windows-amd64.zip", "acr-windows-amd64.cdx.json"} {
		var partial []Asset
		for _, asset := range assets {
			if asset.Name != missing {
				partial = append(partial, asset)
			}
		}
		if _, err := validateCompleteAssets("1.2.3", partial); err == nil || !strings.Contains(err.Error(), missing+"\" is missing") {
			t.Fatalf("asset contract without %s: %v", missing, err)
		}
	}
	legacy := append(append([]Asset(nil), assets...), Asset{Name: "acr.cdx.json", Bytes: assets[0].Bytes})
	if _, err := validateCompleteAssets("1.2.3", legacy); err == nil || !strings.Contains(err.Error(), "acr.cdx.json") {
		t.Fatalf("legacy single SBOM error = %v", err)
	}

	got := map[string]bool{}
	for _, asset := range ordered {
		got[asset.Name] = true
	}
	for _, name := range []string{
		"acr-darwin-amd64.cdx.json", "acr-darwin-amd64.tar.gz",
		"acr-darwin-arm64.cdx.json", "acr-darwin-arm64.tar.gz",
		"acr-linux-amd64.cdx.json", "acr-linux-amd64.tar.gz",
		"acr-linux-arm64.cdx.json", "acr-linux-arm64.tar.gz",
		"acr-windows-amd64.cdx.json", "acr-windows-amd64.zip",
		ChecksumsAssetName, SignatureAssetName,
	} {
		if !got[name] {
			t.Fatalf("release assets omit %s: %v", name, got)
		}
	}

	byName := map[string]int{}
	for index, asset := range assets {
		byName[asset.Name] = index
	}
	linux := Target{GOOS: "linux", GOARCH: "amd64"}
	darwin := Target{GOOS: "darwin", GOARCH: "arm64"}
	swapped := fixtureReleaseAssets(t)
	swapped[byName[linux.SBOMName()]].Bytes, swapped[byName[darwin.SBOMName()]].Bytes =
		swapped[byName[darwin.SBOMName()]].Bytes, swapped[byName[linux.SBOMName()]].Bytes
	if _, err := validateCompleteAssets("1.2.3", swapped); err == nil {
		t.Fatal("swapped SBOMs were accepted")
	} else if !strings.Contains(err.Error(), cyclonedxPropertyGOOS) && !strings.Contains(err.Error(), cyclonedxPropertyGOARCH) && !strings.Contains(err.Error(), "purl describes") {
		t.Fatalf("swapped SBOM error = %v, want a target constraint mismatch", err)
	}
	duplicated := fixtureReleaseAssets(t)
	duplicated = append(duplicated, duplicated[byName[linux.SBOMName()]])
	if _, err := validateCompleteAssets("1.2.3", duplicated); err == nil || !strings.Contains(err.Error(), "more than once") {
		t.Fatalf("duplicate SBOM error = %v", err)
	}
	malformed := fixtureReleaseAssets(t)
	malformed[byName[linux.SBOMName()]].Bytes = []byte(`{`)
	if _, err := validateCompleteAssets("1.2.3", malformed); err == nil || !strings.Contains(err.Error(), "decode CycloneDX JSON") {
		t.Fatalf("malformed SBOM error = %v", err)
	}
}

func fixtureReleaseAssets(t *testing.T) []Asset {
	t.Helper()
	bundle := fixtureBundle(t, true)
	assets := append([]Asset(nil), bundle.Archives...)
	assets = append(assets, bundle.Checksums)
	assets = append(assets, Asset{Name: SignatureAssetName, ContentType: "application/json", Bytes: []byte(`{"verificationMaterial":{}}`)})
	for _, target := range Targets() {
		assets = append(assets, Asset{
			Name:        target.SBOMName(),
			ContentType: "application/json",
			Bytes:       []byte(sbomFixture("CycloneDX", "1.6", "acr", "1.2.3", target.GOOS, target.GOARCH)),
		})
	}
	return assets
}

func fixtureRepository() dependency.Repository {
	return dependency.Repository{Owner: "jbaruch", Name: "agentic-context-registry"}
}

func assertReleaseCode(t *testing.T, err error, code string) {
	t.Helper()
	if !IsCode(err, code) {
		t.Fatalf("error = %#v, want release code %s", err, code)
	}
}

type fakeRemote struct {
	tagObject     string
	tagObjects    []string
	tagExists     bool
	exists        bool
	release       dependency.Release
	lookupCalls   int
	tagCalls      int
	createCalls   int
	notes         string
	uploadCalls   int
	publishCalls  int
	deleteCalls   int
	uploadErrorAt int
	corruptAt     int
	createErr     error
	draft         bool
}

func (fake *fakeRemote) LookupRelease(context.Context, dependency.Repository, string) (dependency.Release, bool, error) {
	fake.lookupCalls++
	return fake.release, fake.exists, nil
}

func (fake *fakeRemote) TagObject(context.Context, dependency.Repository, string) (string, bool, error) {
	fake.tagCalls++
	if fake.tagCalls <= len(fake.tagObjects) {
		return fake.tagObjects[fake.tagCalls-1], fake.tagExists, nil
	}
	return fake.tagObject, fake.tagExists, nil
}

func (fake *fakeRemote) CreateReleaseWithNotes(_ context.Context, _ dependency.Repository, tag, commit, notes string) (dependency.Release, error) {
	fake.createCalls++
	fake.notes = notes
	if fake.createErr != nil {
		return dependency.Release{}, fake.createErr
	}
	fake.draft = true
	return dependency.Release{ID: 2, Tag: tag, Target: commit, Draft: true}, nil
}

func (fake *fakeRemote) UploadAsset(_ context.Context, _ dependency.Repository, _ int64, name, _ string, contents []byte) (dependency.ReleaseAsset, []byte, error) {
	fake.uploadCalls++
	if fake.uploadCalls == fake.uploadErrorAt {
		return dependency.ReleaseAsset{}, nil, errors.New("injected upload failure")
	}
	if fake.uploadCalls == fake.corruptAt {
		return dependency.ReleaseAsset{ID: int64(fake.uploadCalls), Name: name}, []byte("corrupt"), nil
	}
	return dependency.ReleaseAsset{ID: int64(fake.uploadCalls), Name: name}, append([]byte(nil), contents...), nil
}

func (fake *fakeRemote) PublishRelease(_ context.Context, _ dependency.Repository, releaseID int64) (dependency.Release, error) {
	fake.publishCalls++
	fake.draft = false
	return dependency.Release{ID: releaseID, Tag: "v1.2.3", HTMLURL: "https://github.com/jbaruch/agentic-context-registry/releases/tag/v1.2.3"}, nil
}

func (fake *fakeRemote) DeleteRelease(context.Context, dependency.Repository, int64) error {
	fake.deleteCalls++
	return nil
}

func (fake *fakeRemote) writeCalls() int {
	return fake.createCalls + fake.uploadCalls + fake.publishCalls + fake.deleteCalls
}
