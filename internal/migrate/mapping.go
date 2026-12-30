package migrate

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"go.yaml.in/yaml/v4"
)

const (
	MappingSchemaVersion  = 1
	MappingOriginManifest = "manifest"
	MappingOriginFile     = "mapping-file"
	MappingOriginCLI      = "cli"
	MappingOriginVendor   = "vendor"
	// MappingOriginDeclared marks a Tessl package mapped to the GitHub source
	// agents.yaml already declares under the same identity.
	MappingOriginDeclared = "declared"
)

// Mapping declares how one Tessl package maps to an ACR package source.
type Mapping struct {
	From         string   `json:"from" yaml:"from"`
	Source       string   `json:"source" yaml:"source"`
	Requested    string   `json:"requested,omitempty" yaml:"requested,omitempty"`
	TesslVersion string   `json:"tesslVersion,omitempty" yaml:"-"`
	Origin       string   `json:"origin,omitempty" yaml:"-"`
	Overrides    []string `json:"overrides,omitempty" yaml:"-"`
	Explicit     bool     `json:"-" yaml:"-"`
	// LocalPath is the declared local row's path, set only for a declared mapping.
	LocalPath string `json:"-" yaml:"-"`
}

type mappingDocument struct {
	SchemaVersion int       `yaml:"schemaVersion"`
	Packages      []Mapping `yaml:"packages"`
}

// MappingConflictError reports contradictory declarations within one tier.
type MappingConflictError struct {
	Origin string
	From   string
}

func (err *MappingConflictError) Error() string {
	return fmt.Sprintf("mapping %s is declared more than once with different values in %s; keep one mapping for that package", DiagnosticToken(err.From), err.Origin)
}

// OperatorSourceError is an invalid source or target the operator typed in
// --map or a mapping file. A repository URL read from an installed plugin
// manifest is not an OperatorSourceError; that failure stays with the migration.
type OperatorSourceError struct {
	remedy  string
	message string
	cause   error
}

func (err *OperatorSourceError) Error() string {
	return err.message + "; " + err.remedy
}

func (err *OperatorSourceError) TextMessage() string {
	return diagnostic.Escape(err.message) + "\n" + diagnostic.Escape(err.remedy)
}

func (err *OperatorSourceError) Unwrap() error {
	return err.cause
}

// UnmappedPackageError reports a Tessl package with no explicit repository evidence.
type UnmappedPackageError struct {
	Package   string
	Candidate string
}

func (err *UnmappedPackageError) Error() string       { return err.message("; ") }
func (err *UnmappedPackageError) TextMessage() string { return err.message("\n") }
func (err *UnmappedPackageError) message(separator string) string {
	from, to := err.Package, err.Candidate
	displayFrom, displayTo := DiagnosticToken(from), DiagnosticToken(to)
	// Use placeholders when the displayed operands cannot be copied as-is.
	if displayFrom[1:len(displayFrom)-1] != from || displayTo[1:len(displayTo)-1] != to {
		from, to = "FROM", "github:owner/repository"
	}
	return fmt.Sprintf("Tessl package %s has no repository mapping%sadd --map %s=%s or declare it in --mapping-file", displayFrom, separator, from, to)
}

// DecodeMappingFile parses the versioned, strict migration mapping document.
func DecodeMappingFile(content []byte) ([]Mapping, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(content))
	decoder.KnownFields(true)
	var tree yaml.Node
	var document mappingDocument
	err := yaml.Unmarshal(content, &tree)
	if err == nil {
		err = diagnostic.CheckYAMLMappingKeys(content, &tree)
	}
	if err == nil {
		err = decoder.Decode(&document)
	}
	if err != nil {
		return nil, diagnostic.WithAdvice(fmt.Errorf("decode migration mapping file: %q", diagnostic.LegacyYAMLSyntaxError(err).Error()), fmt.Sprintf("use schemaVersion: %d with a packages list", MappingSchemaVersion))
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, diagnostic.WithAdvice(fmt.Errorf("decode trailing migration mapping content: %q", diagnostic.LegacyYAMLSyntaxError(err).Error()), "keep one YAML document")
		}
		return nil, errors.New("migration mapping file contains multiple YAML documents; keep one document")
	}
	if document.SchemaVersion != MappingSchemaVersion {
		return nil, diagnostic.WithAdvice(fmt.Errorf("unsupported migration mapping schemaVersion %d", document.SchemaVersion), fmt.Sprintf("use schemaVersion %d", MappingSchemaVersion))
	}
	return canonicalTier(document.Packages, MappingOriginFile)
}

// ParseInlineMapping parses FROM=github:owner/repository[@REQUESTED].
func ParseInlineMapping(value string) (Mapping, error) {
	from, target, found := strings.Cut(value, "=")
	if !found || from == "" || target == "" {
		return Mapping{}, diagnostic.WithAdvice(fmt.Errorf("invalid --map %s", DiagnosticToken(value)), "use FROM=github:owner/repository[@REQUESTED]")
	}
	if !validTesslIdentity(from) {
		return Mapping{}, diagnostic.WithAdvice(fmt.Errorf("invalid --map package %s", DiagnosticToken(from)), "use a workspace/package identity")
	}
	source, requested, err := parseMappingTarget(target)
	if err != nil {
		return Mapping{}, err
	}
	return Mapping{From: from, Source: source, Requested: requested}, nil
}

// ParseInlineMappings parses and canonicalizes one CLI mapping tier.
func ParseInlineMappings(values []string) ([]Mapping, error) {
	mappings := make([]Mapping, 0, len(values))
	for _, value := range values {
		mapping, err := ParseInlineMapping(value)
		if err != nil {
			return nil, err
		}
		mappings = append(mappings, mapping)
	}
	return canonicalTier(mappings, MappingOriginCLI)
}

func parseMappingTarget(value string) (string, string, error) {
	source := value
	requested := ""
	if separator := strings.LastIndexByte(value, '@'); separator >= 0 {
		if separator == 0 || separator == len(value)-1 || strings.Contains(value[separator+1:], "@") {
			return "", "", &OperatorSourceError{message: fmt.Sprintf("invalid mapping target %s", DiagnosticToken(value)), remedy: "use github:owner/repository[@REQUESTED]"}
		}
		source, requested = value[:separator], value[separator+1:]
	}
	identity, found := strings.CutPrefix(source, "github:")
	if !found || !validTesslIdentity(identity) {
		return "", "", &OperatorSourceError{message: fmt.Sprintf("invalid mapping source %s", DiagnosticToken(source)), remedy: "use github:owner/repository with lowercase canonical names"}
	}
	return source, requested, nil
}

// ResolveMappings applies CLI, mapping-file, then manifest precedence.
func ResolveMappings(packages []PackageReport, fileMappings, cliMappings []Mapping) ([]Mapping, error) {
	return ResolveMappingsWithVendor(packages, fileMappings, cliMappings, false)
}

// ResolveMappingsWithVendor permits an unmapped package to fall back to its
// local Tessl identity. Explicit mapping tiers still win.
func ResolveMappingsWithVendor(packages []PackageReport, fileMappings, cliMappings []Mapping, vendorUnmapped bool) ([]Mapping, error) {
	return ResolveMappingsWithVendorSources(packages, fileMappings, cliMappings, vendorUnmapped, nil, nil, false)
}

// ResolveMappingsWithVendorSources also preserves already-vendored package
// identities when a later migration invocation omits --vendor-unmapped.
//
// declared holds the project's current declarations. With installLatest, a package no mapping tier names resolves to the
// declared source of the same identity instead of a colliding tessl: source.
func ResolveMappingsWithVendorSources(packages []PackageReport, fileMappings, cliMappings []Mapping, vendorUnmapped bool, existing map[string]bool, declared []dependency.Declaration, installLatest bool) ([]Mapping, error) {
	fileTier, err := canonicalTier(fileMappings, MappingOriginFile)
	if err != nil {
		return nil, err
	}
	cliTier, err := canonicalTier(cliMappings, MappingOriginCLI)
	if err != nil {
		return nil, err
	}
	fileByPackage := indexMappings(fileTier)
	cliByPackage := indexMappings(cliTier)

	ordered := append([]PackageReport(nil), packages...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left].TesslIdentity < ordered[right].TesslIdentity })
	var missing []error
	result := make([]Mapping, 0, len(ordered))
	for _, pkg := range ordered {
		var tiers []Mapping
		if pkg.PackageMapping == mappingGitHub {
			tiers = append(tiers, Mapping{From: pkg.TesslIdentity, Source: pkg.MappingCandidate, Origin: MappingOriginManifest})
		}
		if mapping, ok := fileByPackage[pkg.TesslIdentity]; ok {
			tiers = append(tiers, mapping)
		}
		if mapping, ok := cliByPackage[pkg.TesslIdentity]; ok {
			tiers = append(tiers, mapping)
		}
		if len(tiers) == 0 && installLatest && !existing[pkg.TesslIdentity] {
			if mapping, ok := declaredMapping(pkg, declared); ok {
				tiers = append(tiers, mapping)
			}
		}
		if len(tiers) == 0 && (vendorUnmapped || existing[pkg.TesslIdentity]) {
			tiers = append(tiers, Mapping{From: pkg.TesslIdentity, Source: "vendor:" + pkg.TesslIdentity, Requested: "vendored", Origin: MappingOriginVendor, Explicit: true})
		}
		if len(tiers) == 0 {
			if !installLatest {
				missing = append(missing, &UnmappedPackageError{Package: pkg.TesslIdentity, Candidate: pkg.MappingCandidate})
				continue
			}
			tiers = append(tiers, Mapping{From: pkg.TesslIdentity, Source: "tessl:" + pkg.TesslIdentity, Origin: MappingOriginManifest})
		}
		requested := pkg.Version
		if installLatest || requested == "" {
			requested = "latest"
		}
		selected := tiers[len(tiers)-1]
		selected.TesslVersion = pkg.Version
		selected.Requested = effectiveRequested(selected, requested)
		for index := len(tiers) - 2; index >= 0; index-- {
			if tiers[index].Source != selected.Source || effectiveRequested(tiers[index], requested) != selected.Requested {
				selected.Overrides = append(selected.Overrides, tiers[index].Origin)
			}
		}
		sort.Strings(selected.Overrides)
		result = append(result, selected)
	}
	if len(missing) != 0 {
		return nil, errors.Join(missing...)
	}
	return result, nil
}

// declaredMapping maps a package to the GitHub source the project declares
// under its identity, keeping the declared request. Under freshness: install
// the installed Tessl version is discarded, so a declared pin never conflicts.
// A local row maps too; the caller restores its path.
func declaredMapping(pkg PackageReport, declared []dependency.Declaration) (Mapping, bool) {
	source := "github:" + pkg.TesslIdentity
	for _, declaration := range declared {
		if declaration.Source == source {
			mapping := Mapping{From: pkg.TesslIdentity, Source: source, Requested: declaration.Requested, Origin: MappingOriginDeclared, Explicit: true}
			if declaration.Requested == dependency.RequestedLocal {
				mapping.LocalPath = declaration.Path
			}
			return mapping, true
		}
	}
	return Mapping{}, false
}

func effectiveRequested(mapping Mapping, tesslVersion string) string {
	if mapping.Requested != "" {
		return mapping.Requested
	}
	return tesslVersion
}

func canonicalTier(mappings []Mapping, origin string) ([]Mapping, error) {
	byPackage := make(map[string]Mapping, len(mappings))
	for _, mapping := range mappings {
		if !validTesslIdentity(mapping.From) {
			return nil, diagnostic.WithAdvice(fmt.Errorf("invalid %s mapping package %s", origin, DiagnosticToken(mapping.From)), "use a workspace/package identity")
		}
		if _, _, err := parseMappingTarget(mapping.Source + requestedSuffix(mapping.Requested)); err != nil {
			return nil, err
		}
		// Explicit migration mappings still name a bare repository. Refusals
		// here are operator input errors, not manifest-candidate errors.
		if _, err := dependency.ParseSource(mapping.Source); err != nil {
			return nil, &OperatorSourceError{message: fmt.Sprintf("invalid source %s", DiagnosticToken(mapping.Source)), remedy: "use github:owner/repository with lowercase canonical names", cause: err}
		}
		mapping.Origin = origin
		mapping.Explicit = mapping.Requested != ""
		mapping.TesslVersion = ""
		mapping.Overrides = nil
		if previous, exists := byPackage[mapping.From]; exists {
			if previous.Source != mapping.Source || previous.Requested != mapping.Requested {
				return nil, &MappingConflictError{Origin: origin, From: mapping.From}
			}
			continue
		}
		byPackage[mapping.From] = mapping
	}
	result := make([]Mapping, 0, len(byPackage))
	for _, mapping := range byPackage {
		result = append(result, mapping)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].From < result[right].From })
	return result, nil
}

func requestedSuffix(requested string) string {
	if requested == "" {
		return ""
	}
	return "@" + requested
}

func indexMappings(mappings []Mapping) map[string]Mapping {
	result := make(map[string]Mapping, len(mappings))
	for _, mapping := range mappings {
		result[mapping.From] = mapping
	}
	return result
}
