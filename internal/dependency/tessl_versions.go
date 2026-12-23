package dependency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const (
	tesslVersionPages = 100
	tesslPageBytes    = 2 << 20
)

type tesslVersionPage struct {
	Links struct {
		Next json.RawMessage `json:"next"`
	} `json:"links"`
	Data []struct {
		Attributes struct {
			Version    string  `json:"version"`
			Prerelease *string `json:"prerelease"`
			Archived   *bool   `json:"archived"`
		} `json:"attributes"`
	} `json:"data"`
}

// latestTesslVersion uses the public listPluginVersions endpoint, not the
// package-level latestVersion field, which has no stable-version guarantee.
func latestTesslVersion(ctx context.Context, source string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	client := publicTesslClient()
	endpoint := url.URL{Scheme: "https", Host: tesslHost, Path: "/v1/plugins/" + strings.TrimPrefix(source, "tessl:") + "/versions"}
	query := url.Values{"sort": {"-version"}}
	seen := make(map[string]bool)
	var selected string
	for range tesslVersionPages {
		endpoint.RawQuery = query.Encode()
		page, err := readTesslVersionPage(ctx, client, endpoint)
		if err != nil {
			return "", fmt.Errorf("list public Tessl versions for %s: %w", source, err)
		}
		for _, record := range page.Data {
			attributes := record.Attributes
			if attributes.Archived == nil || attributes.Version == "" {
				return "", diagnostic.WithAdvice(fmt.Errorf("public Tessl version listing for %s is missing version attributes", source), "retry or install an exact version")
			}
			if *attributes.Archived || attributes.Prerelease != nil && *attributes.Prerelease != "" || !isStableTesslVersion(attributes.Version) {
				continue
			}
			version := attributes.Version
			comparison := semver.Compare(semverForm(version), semverForm(selected))
			// Build metadata does not order versions. Break ties consistently
			// on first selection, preferring the plain version when present.
			if comparison > 0 || comparison == 0 && version < selected {
				selected = version
			}
		}
		cursor, err := tesslNextCursor(endpoint, page.Links.Next)
		if err != nil {
			return "", diagnostic.WithAdvice(fmt.Errorf("public Tessl version listing for %s has invalid pagination: %w", source, err), "retry or install an exact version")
		}
		if seen[cursor] {
			return "", diagnostic.WithAdvice(fmt.Errorf("public Tessl version listing for %s has invalid pagination (repeated cursor)", source), "retry or install an exact version")
		}
		if cursor == "" {
			if selected == "" {
				return "", diagnostic.WithAdvice(fmt.Errorf("public Tessl version listing for %s contains no stable version", source), "explicitly install a known public version")
			}
			return selected, nil
		}
		seen[cursor] = true
		query.Set("page[after]", cursor)
	}
	return "", diagnostic.WithAdvice(fmt.Errorf("public Tessl version listing for %s exceeds %d pages", source, tesslVersionPages), "install an exact version")
}

// Consume only the cursor from the link. The next request keeps the original
// origin, package, sort, and default exclusion of archived versions.
func tesslNextCursor(endpoint url.URL, raw json.RawMessage) (string, error) {
	var next *string
	if err := json.Unmarshal(raw, &next); err != nil || next != nil && *next == "" {
		return "", fmt.Errorf("expected a next-page URL or null")
	}
	if next == nil {
		return "", nil
	}
	link, err := endpoint.Parse(*next)
	if err != nil || link.Scheme != endpoint.Scheme || link.Host != endpoint.Host || link.EscapedPath() != endpoint.EscapedPath() || link.User != nil || link.Fragment != "" {
		return "", fmt.Errorf("next-page URL must use the same public endpoint")
	}
	query, err := url.ParseQuery(link.RawQuery)
	cursors := query["page[after]"]
	if err != nil || len(cursors) != 1 || cursors[0] == "" {
		return "", fmt.Errorf("expected one forward cursor in next-page URL")
	}
	return cursors[0], nil
}

func readTesslVersionPage(ctx context.Context, client *http.Client, endpoint url.URL) (_ tesslVersionPage, err error) {
	var page tesslVersionPage
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return page, fmt.Errorf("create metadata request: %w", diagnostic.OpaqueError(err))
	}
	request.Header.Set("Accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return page, diagnostic.WithAdvice(fmt.Errorf("request metadata: %w", diagnostic.OpaqueError(err)), "check network access and retry")
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil {
			err = errors.Join(err, diagnostic.WithAdvice(fmt.Errorf("close version listing response: %w", diagnostic.OpaqueError(closeErr)), "retry the lookup"))
		}
	}()
	if response.StatusCode != http.StatusOK {
		return page, diagnostic.WithAdvice(fmt.Errorf("HTTP %d", response.StatusCode), "check that the package is public and the registry is available")
	}
	kind, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		return page, diagnostic.WithAdvice(fmt.Errorf("expected JSON metadata"), "retry or report the registry response")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, tesslPageBytes+1))
	if err != nil {
		return page, diagnostic.WithAdvice(fmt.Errorf("read metadata: %w", diagnostic.OpaqueError(err)), "retry the lookup")
	}
	if len(data) > tesslPageBytes {
		return page, diagnostic.WithAdvice(fmt.Errorf("metadata exceeds %d MiB per page", tesslPageBytes>>20), "install an exact version")
	}
	if err := json.Unmarshal(data, &page); err != nil || page.Data == nil {
		return page, diagnostic.WithAdvice(fmt.Errorf("invalid JSON version listing"), "retry or report the registry response")
	}
	return page, nil
}
