package dependency

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

const tesslHost = "api.tessl.io"

func validateTesslResolution(lock LockedDependency) error {
	if !packageref.TesslSource.MatchString(lock.Source) || lock.Kind != ResolutionVersion ||
		!packageref.TesslVersion.MatchString(lock.PackageVersion) || lock.Requested != "latest" && lock.Requested != lock.PackageVersion ||
		!contentHashPattern.MatchString(lock.ContentHash) || lock.Commit != "" || lock.Tag != "" ||
		lock.ReleaseID != 0 || lock.Path != "" || len(lock.Extra) != 0 {
		return diagnostic.WithAdvice(fmt.Errorf("locked Tessl package %s must record an exact version and its observed content hash", cli.DiagnosticToken(lock.Source)), "restore the reviewed lock")
	}
	if hold := lock.Hold; hold != nil {
		if hold.RejectedReleaseID != 0 || hold.RejectedCommit != "" {
			return diagnostic.WithAdvice(fmt.Errorf("locked Tessl package %s cannot record GitHub release metadata in its hold", cli.DiagnosticToken(lock.Source)), "restore the reviewed lock")
		}
		if err := validateHold(&Hold{Pin: lock.PackageVersion, Rejected: hold.RejectedTag}, lock.Requested, SchemeTessl); err != nil {
			return diagnostic.WithAdvice(fmt.Errorf("locked Tessl package %s has an invalid hold: %w", cli.DiagnosticToken(lock.Source), err), "restore the reviewed lock")
		}
	} else if lock.Requested == "latest" && !isStableTesslVersion(lock.PackageVersion) {
		return diagnostic.WithAdvice(fmt.Errorf("locked Tessl package %s tracks latest without a stable version", cli.DiagnosticToken(lock.Source)), "restore the reviewed lock")
	}
	return nil
}

func tesslDrift(lock LockedDependency) error {
	return diagnostic.WithAdvice(fmt.Errorf("same-version Tessl content drift for %s@%s", lock.Source, lock.PackageVersion), "ACR kept the existing pin. Restore the original publication or install a different exact version")
}

// MissingTesslPins lists declarations that require an explicit install to
// establish a reviewed content pin.
func MissingTesslPins(project Project) []string {
	var pins []string
	for _, d := range project.Dependencies {
		if !strings.HasPrefix(d.Source, "tessl:") || d.Requested == "latest" && project.Freshness == string(cli.FreshnessInstall) {
			continue
		}
		pins = append(pins, d.Source+"@"+d.Requested)
	}
	return pins
}

// TesslPinRequiredError reports that reconciliation had no reviewed snapshot
// to replay and lacked an explicit operation to establish one.
type TesslPinRequiredError struct {
	Source, Requested string
	project           string
	lockOnly          bool
}

func tesslPinRequired(project string, state State, missing Declaration) error {
	err := &TesslPinRequiredError{Source: missing.Source, Requested: missing.Requested, project: project}
	for _, d := range state.Project.Dependencies {
		if d.Source != missing.Source && strings.HasPrefix(d.Source, "tessl:") && lockFor(state, d.Source) == nil {
			err.lockOnly = true
			break
		}
	}
	return err
}

func (err *TesslPinRequiredError) Error() string       { return err.message(false) }
func (err *TesslPinRequiredError) TextMessage() string { return err.message(true) }
func (err *TesslPinRequiredError) message(human bool) string {
	packageRef := err.Source + "@" + err.Requested
	args := []string{"acr", "install", packageRef}
	if err.lockOnly {
		args = append(args, "--lock-only")
	}
	const format = "Tessl dependency %s has no content pin\nrestore the reviewed lock or explicitly run `%s` to establish one"
	return diagnostic.Messagef(human, format, packageRef, cli.ProjectCommand(err.project, args...))
}

func isStableTesslVersion(version string) bool {
	return packageref.TesslVersion.MatchString(version) && semver.Prerelease(semverForm(version)) == ""
}

func publicTesslClient() *http.Client {
	// No credentials, cookies, or redirects belong to this public-origin reader.
	return &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func materializeTessl(ctx context.Context, source, version string) (_ MaterializedPackage, _ string, _ func() error, err error) {
	if !packageref.TesslSource.MatchString(source) || !packageref.TesslVersion.MatchString(version) {
		return MaterializedPackage{}, "", nil, errors.New("use tessl:workspace/package with an exact semantic version")
	}
	identity := strings.TrimPrefix(source, "tessl:")
	endpoint := url.URL{Scheme: "https", Host: tesslHost, Path: "/v1/plugins/" + identity + "/versions/" + version + "/files"}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	contents, err := downloadTesslArchive(ctx, publicTesslClient(), endpoint)
	if err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("download %s@%s: %w", source, version, err)
	}
	root, err := os.MkdirTemp("", "acr-tessl-*")
	if err != nil {
		return MaterializedPackage{}, "", nil, diagnostic.WithAdvice(fmt.Errorf("create Tessl package directory: %w", diagnostic.OpaqueError(err)), "verify temporary storage is writable")
	}
	remove := func() error { return diagnostic.OpaqueError(os.RemoveAll(root)) }
	defer func() {
		if err != nil {
			err = errors.Join(err, remove())
		}
	}()
	modes := make(map[string]os.FileMode)
	if err := extractPackageArchive(contents, root, SchemeTessl, "", modes); err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	files := slices.Sorted(maps.Keys(modes))
	value, err := tesslplugin.RegistryManifest(root, identity, version, files)
	if err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("validate %s@%s: %w", source, version, err)
	}
	inventoryHash, err := hashFileInventoryWithModes(root, files, modes)
	if err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	descriptor, err := json.Marshal(value)
	if err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("encode Tessl artifact descriptor: %w", err)
	}
	hash := sha256.New()
	hash.Write([]byte("acr:tessl:snapshot:v1\x00" + inventoryHash + "\x00"))
	hash.Write(descriptor)
	return MaterializedPackage{Root: root, Manifest: value}, fmt.Sprintf("sha256:%x", hash.Sum(nil)), remove, nil
}

func downloadTesslArchive(ctx context.Context, client *http.Client, endpoint url.URL) (_ []byte, err error) {
	const archiveMediaType = "application/gzip"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("create public Tessl request: %w", diagnostic.OpaqueError(err))
	}
	request.Header.Set("Accept", archiveMediaType)
	response, err := client.Do(request)
	if err != nil {
		return nil, diagnostic.WithAdvice(fmt.Errorf("request public Tessl registry: %w", diagnostic.OpaqueError(err)), "check network access and retry")
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil {
			err = errors.Join(err, diagnostic.WithAdvice(fmt.Errorf("close public Tessl response: %w", diagnostic.OpaqueError(closeErr)), "retry the download"))
		}
	}()
	switch response.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return nil, diagnostic.WithAdvice(fmt.Errorf("Tessl publication is not anonymously available (HTTP %d)", response.StatusCode), "check that this exact version is public")
	default:
		return nil, diagnostic.WithAdvice(fmt.Errorf("public Tessl registry returned HTTP %d", response.StatusCode), "check registry availability and retry")
	}
	kind, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || kind != archiveMediaType {
		return nil, diagnostic.WithAdvice(fmt.Errorf("public Tessl registry did not return %s", archiveMediaType), "retry or report the publication")
	}
	contents, err := io.ReadAll(io.LimitReader(response.Body, maxArchiveBytes+1))
	if err != nil {
		return nil, diagnostic.WithAdvice(fmt.Errorf("read public Tessl response: %w", diagnostic.OpaqueError(err)), "retry the download")
	}
	if len(contents) > maxArchiveBytes {
		return nil, diagnostic.WithAdvice(fmt.Errorf("public Tessl response exceeds %d MiB", maxArchiveBytes>>20), "use a smaller publication")
	}
	return contents, nil
}
