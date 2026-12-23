package dependency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

const npmOrigin = "https://registry.npmjs.org"

var npmSourcePattern = regexp.MustCompile(`^` + packageref.NPMSourcePattern + `$`)

func npmPackageName(source string) (string, bool) {
	// npm's length limit includes the leading @.
	if len(source) > packageref.MaxNPMSourceBytes || !npmSourcePattern.MatchString(source) {
		return "", false
	}
	return "@" + strings.TrimPrefix(source, "npm:"), true
}

func isNPMVersion(version string) bool {
	v := "v" + version
	return semver.Canonical(v) == v && semver.Prerelease(v) == ""
}

func npmContentHashMismatch(source, version string) error {
	return diagnostic.WithAdvice(fmt.Errorf("content hash mismatch for %s@%s", source, version), "keep the existing lock and verify the npm publication")
}

type npmIdentity struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type npmVersion struct {
	npmIdentity
	Dist struct {
		Tarball   string `json:"tarball"`
		Integrity string `json:"integrity"`
	} `json:"dist"`
}

func npmCandidate(ctx context.Context, source, requested string) (npmVersion, error) {
	name, ok := npmPackageName(source)
	if !ok {
		return npmVersion{}, &SourceSchemeError{Source: source}
	}
	if err := validateRequestedForScheme(SchemeNPM, requested); err != nil {
		return npmVersion{}, err
	}
	endpoint := npmOrigin + "/" + url.PathEscape(name)
	const metadataLimit = 32 << 20
	var selected npmVersion
	version := requested
	if requested == "latest" {
		contents, err := npmGet(ctx, endpoint, "application/vnd.npm.install-v1+json", metadataLimit)
		if err != nil {
			return npmVersion{}, fmt.Errorf("look up stable versions for %s: %w", source, err)
		}
		var metadata struct {
			Name     string                     `json:"name"`
			Versions map[string]json.RawMessage `json:"versions"`
		}
		if err := json.Unmarshal(contents, &metadata); err != nil || metadata.Name != name {
			return npmVersion{}, diagnostic.WithAdvice(fmt.Errorf("npm returned invalid package metadata for %s", source), "verify the package on the public registry")
		}
		version = ""
		for published := range metadata.Versions {
			if isNPMVersion(published) && (version == "" || tagStrictlyNewer(published, version)) {
				version = published
			}
		}
		if version == "" {
			return npmVersion{}, diagnostic.WithAdvice(fmt.Errorf("no stable version is available for %s", source), "wait for a stable npm publication")
		}
		if err := json.Unmarshal(metadata.Versions[version], &selected); err != nil {
			return npmVersion{}, fmt.Errorf("npm returned invalid version metadata for %s@%s", source, version)
		}
	} else {
		contents, err := npmGet(ctx, endpoint+"/"+version, "application/json", metadataLimit)
		if err != nil {
			return npmVersion{}, fmt.Errorf("look up exact version %s@%s: %w", source, version, err)
		}
		if err := json.Unmarshal(contents, &selected); err != nil {
			return npmVersion{}, fmt.Errorf("npm returned invalid version metadata for %s@%s", source, version)
		}
	}
	if selected.Name != name || selected.Version != version {
		return npmVersion{}, diagnostic.WithAdvice(fmt.Errorf("npm version metadata does not match %s@%s", source, version), "verify the exact publication on the public registry")
	}
	return selected, nil
}

func npmGet(ctx context.Context, endpoint, accept string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create public npm request: %w", diagnostic.OpaqueError(err))
	}
	request.Header.Set("Accept", accept)
	// No npm or GitHub credentials, cookies, or redirect destinations belong
	// to this public-origin provider.
	client := http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(request)
	if err != nil {
		return nil, diagnostic.WithAdvice(fmt.Errorf("request public npm registry: %w", diagnostic.OpaqueError(err)), "check network access and retry")
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode >= 300 && response.StatusCode < 400:
		return nil, diagnostic.WithAdvice(errors.New("public npm registry redirects are not supported"), "verify the publication")
	case response.StatusCode == http.StatusNotFound:
		return nil, diagnostic.WithAdvice(errors.New("package or version not found on the public npm registry"), "verify it is still published")
	case response.StatusCode != http.StatusOK:
		return nil, diagnostic.WithAdvice(fmt.Errorf("public npm registry returned HTTP %d", response.StatusCode), "check registry availability and retry")
	}
	contents, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, diagnostic.WithAdvice(fmt.Errorf("read public npm response: %w", diagnostic.OpaqueError(err)), "retry the download")
	}
	if int64(len(contents)) > limit {
		return nil, diagnostic.WithAdvice(fmt.Errorf("public npm response exceeds %d MiB", limit>>20), "use a smaller distribution")
	}
	return contents, nil
}

func materializeNPM(ctx context.Context, source string, version npmVersion) (pkg MaterializedPackage, digest string, cleanup func() error, err error) {
	endpoint, err := url.Parse(version.Dist.Tarball)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host != "registry.npmjs.org" || endpoint.User != nil ||
		endpoint.Path == "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return MaterializedPackage{}, "", nil, errors.New("npm tarball must use the public HTTPS registry origin without credentials or query parameters")
	}
	integrity, found := strings.CutPrefix(version.Dist.Integrity, "sha512-")
	expected, err := base64.StdEncoding.Strict().DecodeString(integrity)
	if !found || err != nil || len(expected) != sha512.Size || base64.StdEncoding.EncodeToString(expected) != integrity {
		return MaterializedPackage{}, "", nil, errors.New("npm version must advertise a SHA-512 tarball integrity value")
	}
	contents, err := npmGet(ctx, endpoint.String(), "application/octet-stream", maxArchiveBytes)
	if err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("download %s@%s: %w", source, version.Version, err)
	}
	archiveHash := sha512.Sum512(contents)
	if !bytes.Equal(archiveHash[:], expected) {
		return MaterializedPackage{}, "", nil, diagnostic.WithAdvice(fmt.Errorf("npm tarball integrity mismatch for %s@%s", source, version.Version), "do not use this publication")
	}
	root, err := os.MkdirTemp("", "acr-npm-*")
	if err != nil {
		return MaterializedPackage{}, "", nil, diagnostic.WithAdvice(fmt.Errorf("create npm package directory: %w", diagnostic.OpaqueError(err)), "verify temporary storage is writable")
	}
	remove := func() error { return diagnostic.OpaqueError(os.RemoveAll(root)) }
	defer func() {
		if err != nil {
			err = errors.Join(err, remove())
		}
	}()
	if err := extractPackageArchive(contents, root, SchemeNPM, "", nil); err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	value, err := npmManifest(root, source, version.npmIdentity)
	if err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	// A domain, fixed-size transport checksum, and canonical JSON descriptor
	// bind both the original bytes and the exact set of exposed artifacts.
	descriptor, err := json.Marshal(value)
	if err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("encode npm artifact descriptor: %w", err)
	}
	hash := sha256.New()
	hash.Write([]byte("acr:npm:skills:v1\x00"))
	hash.Write(archiveHash[:])
	hash.Write(descriptor)
	return MaterializedPackage{Root: root, Manifest: value}, fmt.Sprintf("sha256:%x", hash.Sum(nil)), remove, nil
}

func npmManifest(root, source string, identity npmIdentity) (manifest.Manifest, error) {
	rootEntries, err := os.ReadDir(root)
	if err != nil {
		return manifest.Manifest{}, fmt.Errorf("inspect npm package root: %w", diagnostic.PathCause(err))
	}
	if !hasNPMEntry(rootEntries, "package.json", false) {
		return manifest.Manifest{}, fmt.Errorf("npm package must contain a root package.json for %s@%s", source, identity.Version)
	}
	var archived npmIdentity
	contents, err := readNPMDocument(filepath.Join(root, "package.json"))
	if err != nil {
		return manifest.Manifest{}, fmt.Errorf("read archived package.json: %w", err)
	}
	if json.Unmarshal(contents, &archived) != nil || archived != identity {
		return manifest.Manifest{}, fmt.Errorf("archived package.json name and version must match %s@%s", source, identity.Version)
	}
	if slices.ContainsFunc(rootEntries, func(entry os.DirEntry) bool { return entry.Name() == manifest.Filename }) {
		return manifest.Manifest{}, diagnostic.WithAdvice(errors.New("an authored agent-plugin.yaml is not supported in npm packages"), "use the GitHub package or publish a skills-only npm distribution")
	}
	if !hasNPMEntry(rootEntries, "skills", true) {
		return manifest.Manifest{}, errors.New("npm package must contain skills/<id>/SKILL.md")
	}
	entries, err := os.ReadDir(filepath.Join(root, "skills"))
	if err != nil {
		return manifest.Manifest{}, fmt.Errorf("npm package must contain skills/<id>/SKILL.md: %w", diagnostic.PathCause(err))
	}
	// The synthesized descriptor is part of the existing npm lock digest.
	value := manifest.Manifest{SchemaVersion: manifest.SchemaVersionV1, Name: source, Version: identity.Version}
	for _, entry := range entries {
		if entry.IsDir() {
			value.Artifacts.Skills = append(value.Artifacts.Skills, manifest.SkillArtifact{ID: entry.Name(), Path: path.Join("skills", entry.Name())})
		}
	}
	if err := manifest.ValidateArtifactsAt(root, value); err != nil {
		return manifest.Manifest{}, diagnostic.WithAdvice(fmt.Errorf("validate npm skills for %s: %w", source, manifest.ConsumerError(err)), "publish a valid skills/<id>/SKILL.md tree")
	}
	for _, skill := range value.Artifacts.Skills {
		directory := filepath.Join(root, filepath.FromSlash(skill.Path))
		entries, err := os.ReadDir(directory)
		if err != nil {
			return manifest.Manifest{}, fmt.Errorf("inspect npm skill %s: %w", skill.ID, diagnostic.PathCause(err))
		}
		if !hasNPMEntry(entries, "SKILL.md", false) {
			return manifest.Manifest{}, fmt.Errorf("npm skill %s must contain a file named SKILL.md", skill.ID)
		}
		content, err := readNPMDocument(filepath.Join(directory, "SKILL.md"))
		if err != nil {
			return manifest.Manifest{}, fmt.Errorf("read npm skill %s: %w", skill.ID, err)
		}
		values, _, err := adapter.ParseFrontmatter(content, "npm skill")
		name, _ := values["name"].(string)
		description, _ := values["description"].(string)
		if err != nil || name != skill.ID || strings.TrimSpace(description) == "" {
			return manifest.Manifest{}, fmt.Errorf("npm skill %s must declare a matching name and non-empty description in SKILL.md frontmatter", cli.DiagnosticToken(skill.ID))
		}
	}
	return value, nil
}

func readNPMDocument(filename string) ([]byte, error) {
	file, err := os.Open(filename)
	if err != nil {
		return nil, diagnostic.PathCause(err)
	}
	const limit = 1 << 20
	contents, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, diagnostic.PathCause(err)
	}
	if len(contents) > limit {
		return nil, diagnostic.WithAdvice(errors.New("npm document exceeds 1 MiB"), "shorten it and publish a new version")
	}
	return contents, nil
}

// Check directory entry spelling even on a case-insensitive filesystem.
func hasNPMEntry(entries []os.DirEntry, name string, directory bool) bool {
	return slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
		return entry.Name() == name && entry.IsDir() == directory
	})
}
