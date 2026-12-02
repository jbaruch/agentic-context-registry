package manifest

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"go.yaml.in/yaml/v4"
)

// validateV2HookShapes checks authored values before typed YAML decoding drops
// null entries or coerces scalars into strings.
func validateV2HookShapes(document *yaml.Node, manifestPath string) error {
	var fields struct {
		Artifacts struct {
			Hooks yaml.Node `yaml:"hooks"`
		} `yaml:"artifacts"`
	}
	if err := document.Decode(&fields); err != nil {
		return fmt.Errorf("decode %s: %w", manifestPath, diagnostic.OpaqueYAMLError(err))
	}
	if fields.Artifacts.Hooks.Kind == 0 {
		return nil
	}

	// Decode without target types so aliases and merge keys resolve without
	// changing the types of their values, just as in raw schema validation.
	var raw any
	if err := fields.Artifacts.Hooks.Decode(&raw); err != nil {
		return fmt.Errorf("decode %s: %w", manifestPath, diagnostic.OpaqueYAMLError(err))
	}
	const hookList = "artifacts.hooks"
	hooks, ok := raw.([]any)
	if !ok {
		return compatibilityFieldError(CodeInvalidArtifactType, hookList, "use a list of hook mappings or omit hooks")
	}
	for i, item := range hooks {
		field := fmt.Sprintf("%s[%d]", hookList, i)
		hook, ok := item.(map[string]any)
		if !ok {
			return compatibilityFieldError(CodeInvalidArtifactType, field, "use a hook mapping")
		}
		for _, key := range [...]string{"id", "event", "path"} {
			if value, present := hook[key]; present && !projectsToJSONString(value) {
				return compatibilityFieldError(CodeInvalidArtifactType, field+"."+key, "use a string, quoting it if needed")
			}
		}

		value, present := hook["args"]
		if !present {
			continue
		}
		args, ok := value.([]any)
		if !ok {
			return compatibilityFieldError(CodeInvalidArtifactType, field+".args", "use a list of strings or omit args")
		}
		for j, arg := range args {
			if !projectsToJSONString(arg) {
				return compatibilityFieldError(CodeInvalidArtifactType, fmt.Sprintf("%s.args[%d]", field, j), "use a string, quoting it if needed")
			}
		}
	}
	return nil
}

// projectsToJSONString uses the schema's JSON representation for type checks.
// A YAML timestamp projects to a string, but typed YAML decoding still keeps
// the authored spelling for the actual argument.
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

func validateOS(value Manifest, add func(ErrorCode, string, string)) {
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
	if targetOS == "windows" && len(value.Artifacts.Hooks) != 0 {
		return &CompatibilityError{Source: source, TargetOS: targetOS, Field: "artifacts.hooks[0]",
			HookID: value.Artifacts.Hooks[0].ID, Reason: "direct-exec hooks are Unix-only",
			Remedy: "Use macOS or Linux, or select a package without hooks"}
	}
	return nil
}
