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
				return "", fmt.Errorf("public Tessl version listing for %s is missing version attributes; retry or install an exact version", source)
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
			return "", fmt.Errorf("public Tessl version listing for %s has invalid pagination: %w; retry or install an exact version", source, err)
		}
		if seen[cursor] {
			return "", fmt.Errorf("public Tessl version listing for %s has invalid pagination (repeated cursor); retry or install an exact version", source)
		}
		if cursor == "" {
			if selected == "" {
				return "", fmt.Errorf("public Tessl version listing for %s contains no stable version; explicitly install a known public version", source)
			}
			return selected, nil
		}
		seen[cursor] = true
		query.Set("page[after]", cursor)
	}
	return "", fmt.Errorf("public Tessl version listing for %s exceeds %d pages; install an exact version", source, tesslVersionPages)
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
		return page, fmt.Errorf("request metadata: %w; check network access and retry", diagnostic.OpaqueError(err))
	}
	defer func() {
		if closeErr := response.Body.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close version listing response: %w; retry the lookup", diagnostic.OpaqueError(closeErr)))
		}
	}()
	if response.StatusCode != http.StatusOK {
		return page, fmt.Errorf("HTTP %d; check that the package is public and the registry is available", response.StatusCode)
	}
	kind, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		return page, fmt.Errorf("expected JSON metadata; retry or report the registry response")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, tesslPageBytes+1))
	if err != nil {
		return page, fmt.Errorf("read metadata: %w; retry the lookup", diagnostic.OpaqueError(err))
	}
	if len(data) > tesslPageBytes {
		return page, fmt.Errorf("metadata exceeds %d MiB per page; install an exact version", tesslPageBytes>>20)
	}
	if err := json.Unmarshal(data, &page); err != nil || page.Data == nil {
		return page, fmt.Errorf("invalid JSON version listing; retry or report the registry response")
	}
	return page, nil
}
