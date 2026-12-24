// Package catalog crawls public GitHub plugins into the catalog.json snapshot
// the website searches. Install, update and realization never import it.
package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

const (
	// SchemaVersion is the only catalog.json document version.
	SchemaVersion = 1
	// MaxBytes bounds the complete serialized document, newline included.
	MaxBytes = 500_000
	// MaxDescriptionRunes bounds one displayed description.
	MaxDescriptionRunes = 512
)

// Catalog is the catalog.json document. See catalog-json.md.
type Catalog struct {
	SchemaVersion int      `json:"schema_version"`
	GeneratedAt   string   `json:"generated_at"`
	Partial       bool     `json:"partial"`
	Plugins       []Plugin `json:"plugins"`
}

// Plugin is one fully verified release of one installable source.
type Plugin struct {
	Source       string      `json:"source"`
	RepositoryID string      `json:"repository_id"`
	Version      string      `json:"version"`
	Tag          string      `json:"tag"`
	Commit       string      `json:"commit"`
	CheckedAt    string      `json:"checked_at"`
	Description  string      `json:"description,omitempty"`
	OS           []string    `json:"os,omitempty"`
	Skills       []string    `json:"skills"`
	Rules        []string    `json:"rules"`
	Scripts      []string    `json:"scripts"`
	Hooks        [][2]string `json:"hooks"`
}

var (
	commitPattern       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	repositoryIDPattern = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	artifactIDPattern   = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	hookEvents          = []string{"post-tool-use", "pre-tool-use", "session-end", "session-start", "stop", "user-prompt-submit"}
	operatingSystems    = []string{"darwin", "linux", "windows"}
	// Text that looks like a credential or a local path is never published.
	unsafeDescription = regexp.MustCompile(`(?i)gh[opsur]_[0-9a-z]{20,}|github_pat_|xox[abprs]-|\bAKIA[0-9A-Z]{12,}|-----BEGIN|\bsk-[0-9a-z_-]{16,}|(?:^|[\s"'(=])(?:/Users/|/home/|/root/|~/|[a-z]:\\)`)
)

// Decode reads and validates one catalog document. Any failure means the
// snapshot is unavailable; it is never repaired. Only the exact bytes Encode
// writes are accepted, so a case-variant or duplicate key, an extra array
// element, a null or missing field, trailing data or invalid UTF-8 is corrupt.
func Decode(reader io.Reader) (Catalog, error) {
	contents, err := io.ReadAll(io.LimitReader(reader, MaxBytes+1))
	if err != nil {
		return Catalog{}, fmt.Errorf("read catalog: %w", err)
	}
	if len(contents) > MaxBytes {
		return Catalog{}, fmt.Errorf("catalog exceeds %d bytes", MaxBytes)
	}
	var value Catalog
	if err := json.Unmarshal(contents, &value); err != nil {
		return Catalog{}, fmt.Errorf("decode catalog: %w", err)
	}
	canonical, err := Encode(value)
	if err != nil {
		return Catalog{}, err
	}
	if !bytes.Equal(canonical, contents) {
		return Catalog{}, errors.New("catalog is not in canonical form")
	}
	return value, nil
}

// Encode validates and serializes the document within MaxBytes.
func Encode(value Catalog) ([]byte, error) {
	if err := value.Validate(); err != nil {
		return nil, err
	}
	contents, err := marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode catalog: %w", err)
	}
	if len(contents) > MaxBytes {
		return nil, fmt.Errorf("catalog exceeds %d bytes", MaxBytes)
	}
	return contents, nil
}

// Validate checks the version, types, bounds, dates, ordering and grammar of
// the document and every row.
func (value Catalog) Validate() error {
	if value.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported catalog schema_version %d", value.SchemaVersion)
	}
	generated, err := parseUTC(value.GeneratedAt)
	if err != nil {
		return fmt.Errorf("generated_at: %w", err)
	}
	if value.Plugins == nil {
		return errors.New("plugins is required")
	}
	for index, plugin := range value.Plugins {
		if index > 0 && value.Plugins[index-1].Source >= plugin.Source {
			return fmt.Errorf("plugins[%d]: sources must be unique and sorted", index)
		}
		if err := plugin.validate(generated); err != nil {
			return fmt.Errorf("plugins[%d]: %w", index, err)
		}
	}
	return nil
}

func (plugin Plugin) validate(generated time.Time) error {
	if scheme, err := dependency.SourceScheme(plugin.Source); err != nil || scheme != dependency.SchemeGitHub {
		return errors.New("source must be a canonical github: source")
	}
	if !repositoryIDPattern.MatchString(plugin.RepositoryID) {
		return errors.New("repository_id must be a positive decimal string")
	}
	if !packageref.TesslVersion.MatchString(plugin.Version) {
		return errors.New("version must be SemVer")
	}
	if !dependency.TagMatchesVersion(plugin.Tag, plugin.Version) {
		return errors.New("tag must match version")
	}
	if !commitPattern.MatchString(plugin.Commit) {
		return errors.New("commit must be 40 lowercase hex characters")
	}
	checked, err := parseUTC(plugin.CheckedAt)
	if err != nil {
		return fmt.Errorf("checked_at: %w", err)
	}
	if checked.After(generated) {
		return errors.New("checked_at is after generated_at")
	}
	if plugin.Description != "" && SafeDescription(plugin.Description) != plugin.Description {
		return errors.New("description is unsafe or not normalized")
	}
	if plugin.OS != nil && (len(plugin.OS) == 0 || !sortedUnique(plugin.OS, func(value string) bool { return slices.Contains(operatingSystems, value) })) {
		return errors.New("os must be a sorted non-empty list of darwin, linux or windows")
	}
	for name, ids := range map[string][]string{"skills": plugin.Skills, "rules": plugin.Rules, "scripts": plugin.Scripts} {
		if ids == nil || !sortedUnique(ids, artifactIDPattern.MatchString) {
			return fmt.Errorf("%s must be a sorted list of unique artifact IDs", name)
		}
	}
	if plugin.Hooks == nil {
		return errors.New("hooks is required")
	}
	for index, hook := range plugin.Hooks {
		if !artifactIDPattern.MatchString(hook[0]) || !slices.Contains(hookEvents, hook[1]) {
			return fmt.Errorf("hooks[%d] must be an artifact ID and a supported event", index)
		}
		if index > 0 && compareHooks(plugin.Hooks[index-1], hook) >= 0 {
			return errors.New("hooks must be sorted and unique")
		}
	}
	return nil
}

// SafeDescription returns text fit for publication: whitespace collapsed,
// at most MaxDescriptionRunes, and empty when it holds controls, format
// characters, suspected credentials or local paths.
func SafeDescription(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if unsafeDescription.MatchString(text) || strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError
	}) {
		return ""
	}
	if runes := []rune(text); len(runes) > MaxDescriptionRunes {
		text = strings.TrimSpace(string(runes[:MaxDescriptionRunes]))
	}
	return text
}

// parseUTC accepts only whole-second UTC RFC 3339 times ending in Z.
func parseUTC(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil || parsed.UTC().Format(time.RFC3339) != value {
		return time.Time{}, errors.New("must be a whole-second UTC RFC 3339 time ending in Z")
	}
	return parsed, nil
}

func formatUTC(value time.Time) string {
	return value.UTC().Truncate(time.Second).Format(time.RFC3339)
}

// marshal serializes without HTML escaping and ends with a newline.
func marshal(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func sortedUnique(values []string, valid func(string) bool) bool {
	for index, value := range values {
		if !valid(value) || index > 0 && values[index-1] >= value {
			return false
		}
	}
	return true
}

func compareHooks(left, right [2]string) int {
	if left[0] != right[0] {
		return strings.Compare(left[0], right[0])
	}
	return strings.Compare(left[1], right[1])
}

// pack fits rows into MaxBytes: carried rows first, then new rows, each group
// in source order. A row that does not fit is skipped whole and later smaller
// rows still try. It reports whether any row was omitted.
func pack(generatedAt string, carried, added []Plugin) ([]Plugin, bool, error) {
	// Size the envelope with the longer "false" so either flag fits.
	envelope, err := marshal(Catalog{SchemaVersion: SchemaVersion, GeneratedAt: generatedAt, Plugins: []Plugin{}})
	if err != nil {
		return nil, false, err
	}
	used := len(envelope) // includes the trailing newline
	var kept []Plugin
	omitted := false
	for _, group := range [][]Plugin{carried, added} {
		group = slices.Clone(group)
		slices.SortFunc(group, func(left, right Plugin) int { return strings.Compare(left.Source, right.Source) })
		for _, plugin := range group {
			row, err := marshal(plugin)
			if err != nil {
				return nil, false, err
			}
			size := len(row) - 1 // without the newline
			if len(kept) > 0 {
				size++ // separator
			}
			if used+size > MaxBytes {
				omitted = true
				continue
			}
			used += size
			kept = append(kept, plugin)
		}
	}
	slices.SortFunc(kept, func(left, right Plugin) int { return strings.Compare(left.Source, right.Source) })
	if kept == nil {
		kept = []Plugin{}
	}
	return kept, omitted, nil
}
