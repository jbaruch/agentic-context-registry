package manifest

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"go.yaml.in/yaml/v4"
)

// projectV2ActivationPaths checks authored artifact shapes before typed YAML
// decoding can erase them. Activation patterns use their JSON Schema string
// values for both validation and rendering.
func projectV2ActivationPaths(document *yaml.Node, manifestPath string) ([][]string, error) {
	var fields map[string]any
	// Untyped decoding resolves aliases and merges as in YAML-to-JSON
	// schema validation, without changing the types of the authored values.
	if err := document.Decode(&fields); err != nil {
		return nil, fmt.Errorf("decode %s: %w", manifestPath, diagnostic.OpaqueYAMLError(err))
	}
	value, present := fields["artifacts"]
	if !present {
		return nil, nil // The existing required-artifact validation handles absence.
	}
	artifacts, ok := value.(map[string]any)
	if !ok {
		return nil, artifactShapeError("artifacts", "use a mapping of artifact lists")
	}
	var rulePaths [][]string
	for _, kind := range [...]string{"rules", "skills", "scripts", "hooks"} {
		value, present := artifacts[kind]
		if !present {
			continue
		}
		listField := "artifacts." + kind
		items, ok := value.([]any)
		if !ok {
			return nil, artifactShapeError(listField, "use a list of artifact mappings or omit the field")
		}
		for i, item := range items {
			field := fmt.Sprintf("%s[%d]", listField, i)
			artifact, ok := item.(map[string]any)
			if !ok {
				return nil, artifactShapeError(field, "use an artifact mapping")
			}
			if err := validateArtifactStrings(artifact, field, "id", "path"); err != nil {
				return nil, err
			}
			switch kind {
			case "rules":
				paths, err := projectRuleActivationPaths(artifact, field)
				if err != nil {
					return nil, err
				}
				rulePaths = append(rulePaths, paths)
			case "hooks":
				if err := validateArtifactStrings(artifact, field, "event", "tool"); err != nil {
					return nil, err
				}
				if _, err := projectArtifactStringList(artifact, field, "args"); err != nil {
					return nil, err
				}
			}
		}
	}
	return rulePaths, nil
}

func projectRuleActivationPaths(artifact map[string]any, field string) ([]string, error) {
	value, present := artifact["activation"]
	if !present {
		return nil, nil // Semantic validation requires activation.
	}
	field += ".activation"
	activation, ok := value.(map[string]any)
	if !ok {
		return nil, artifactShapeError(field, "use an activation mapping")
	}
	if err := validateArtifactStrings(activation, field, "mode"); err != nil {
		return nil, err
	}
	return projectArtifactStringList(activation, field, "paths")
}

func validateArtifactStrings(mapping map[string]any, field string, keys ...string) error {
	for _, key := range keys {
		if value, present := mapping[key]; present && !projectsToJSONString(value) {
			return artifactShapeError(field+"."+key, "use a string, quoting it if needed")
		}
	}
	return nil
}

func projectArtifactStringList(mapping map[string]any, field, key string) ([]string, error) {
	value, present := mapping[key]
	if !present {
		return nil, nil
	}
	field += "." + key
	values, ok := value.([]any)
	if !ok {
		return nil, artifactShapeError(field, "use a list of strings or omit the field")
	}
	projected := make([]string, len(values))
	for i, value := range values {
		encoded, err := json.Marshal(value)
		if err != nil || encoded[0] != '"' || json.Unmarshal(encoded, &projected[i]) != nil {
			return nil, artifactShapeError(fmt.Sprintf("%s[%d]", field, i), "use a string, quoting it if needed")
		}
	}
	return projected, nil
}

func artifactShapeError(field, message string) *ValidationErrors {
	return compatibilityFieldError(CodeInvalidArtifactType, field, message)
}

// projectsToJSONString uses the schema's JSON representation for type checks.
// Typed YAML decoding still keeps the authored spelling for hook arguments.
func projectsToJSONString(value any) bool {
	encoded, err := json.Marshal(value)
	return err == nil && encoded[0] == '"'
}

// validateOSShape handles authored presence that the typed decoder
// can erase (in particular, null sequence entries and v1 keys set to null).
func validateOSShape(root *yaml.Node, version int) error {
	if systems, present := mappingEntry(root, "os"); present {
		if version == SchemaVersionV1 {
			return compatibilityFieldError(CodeInvalidOS, "os", "omit os in schemaVersion 1 or use schemaVersion 2")
		}
		if systems == nil || systems.Kind != yaml.SequenceNode {
			return compatibilityFieldError(CodeInvalidOS, "os", "declare a non-empty OS allowlist or omit os")
		}
		for index, item := range systems.Content {
			if item = resolveAlias(item); item == nil || item.Tag == nullTag {
				return compatibilityFieldError(CodeInvalidOS, fmt.Sprintf("os[%d]", index), "use darwin, linux, or windows")
			}
		}
	}
	return nil
}

func compatibilityFieldError(code ErrorCode, field, message string) *ValidationErrors {
	return &ValidationErrors{Issues: []ValidationError{{Code: code, Field: field, Message: message}}}
}

func knownOS(value string) bool {
	return value == "darwin" || value == "linux" || value == "windows"
}

func validateOS(value Manifest, add func(ErrorCode, string, string, ...string)) {
	if value.OS == nil {
		return
	}
	if value.SchemaVersion == SchemaVersionV1 {
		add(CodeInvalidOS, "os", "omit os in schemaVersion 1 or use schemaVersion 2")
		return
	}
	if len(value.OS) == 0 {
		add(CodeInvalidOS, "os", "declare a non-empty OS allowlist or omit os")
	}
	seen := make(map[string]bool, 3)
	for index, system := range value.OS {
		field := fmt.Sprintf("os[%d]", index)
		if !knownOS(system) {
			add(CodeInvalidOS, field, "use darwin, linux, or windows")
			continue
		}
		if seen[system] {
			add(CodeInvalidOS, field, "list each operating system only once")
		}
		seen[system] = true
	}
}

// CompatibilityError identifies the first package or hook that cannot be
// used on the requested OS. It is separate from producer validation errors.
type CompatibilityError struct {
	Source   string
	TargetOS string
	Field    string
	HookID   string
	Reason   string
	Remedy   string
}

func (e *CompatibilityError) Error() string {
	hook := ""
	if e.HookID != "" {
		hook = " for hook " + cli.DiagnosticToken(e.HookID)
	}
	return fmt.Sprintf("%s on %s at %s%s: %s. %s",
		cli.DiagnosticToken(e.Source), cli.DiagnosticToken(e.TargetOS), e.Field, hook, e.Reason, e.Remedy)
}

// CheckCompatibility checks a validated manifest against an explicit GOOS
// without probing the host or promising ACR or agent support for that target.
func CheckCompatibility(value Manifest, source, targetOS string) error {
	if !knownOS(targetOS) {
		return &CompatibilityError{Source: source, TargetOS: targetOS, Field: "os",
			Reason: "unrecognized target OS", Remedy: "Specify darwin, linux, or windows"}
	}
	if len(value.OS) != 0 && !slices.Contains(value.OS, targetOS) {
		return &CompatibilityError{Source: source, TargetOS: targetOS, Field: "os",
			Reason: "package does not allow this OS", Remedy: "Use a package version that declares this OS or use a listed OS"}
	}
	if targetOS == "windows" {
		for i, hook := range value.Artifacts.Hooks {
			if SupportsWindowsCodexHook(value, hook.Event, hook.Path) {
				continue
			}
			return &CompatibilityError{Source: source, TargetOS: targetOS, Field: fmt.Sprintf("artifacts.hooks[%d]", i),
				HookID: hook.ID, Reason: "direct-exec hooks are Unix-only",
				Remedy: "Use macOS or Linux, or select a v2 or v3 package explicitly listing windows with only PowerShell pre-tool-use hooks"}
		}
	}
	return nil
}

// SupportsWindowsCodexHook reports whether Codex can render a native Windows
// override for the hook. It does not imply support in other adapters.
func SupportsWindowsCodexHook(value Manifest, event HookEvent, hookPath string) bool {
	return value.SchemaVersion >= 2 && slices.Contains(value.OS, "windows") &&
		event == HookPreToolUse && strings.EqualFold(path.Ext(hookPath), ".ps1")
}
