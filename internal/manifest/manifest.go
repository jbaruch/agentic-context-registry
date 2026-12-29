// Package manifest defines and validates the agent-plugin.yaml package contract.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/nativepath"
	"go.yaml.in/yaml/v4"
)

const (
	// Filename is the package manifest name at the root of every plugin.
	Filename = "agent-plugin.yaml"
	// SchemaVersionV1 is the original contract, still emitted by legacy producers.
	SchemaVersionV1 = 1
	// CurrentSchemaVersion is the contract producers emit unless they need a
	// later field.
	CurrentSchemaVersion = 2
	// SchemaVersionHookTool is the first contract accepting a hook's tool.
	SchemaVersionHookTool = 3
	// SchemaVersionExclude is the first contract accepting exclude.
	SchemaVersionExclude = 4
	// SchemaVersionEvals permits a custom checkout-local suite directory.
	SchemaVersionEvals = 5
)

// ErrorCode identifies a machine-readable manifest validation failure.
type ErrorCode string

const (
	CodeRequired                ErrorCode = "required"
	CodeUnsupportedSchema       ErrorCode = "unsupported_schema_version"
	CodeInvalidPackageName      ErrorCode = "invalid_package_name"
	CodeInvalidVersion          ErrorCode = "invalid_version"
	CodeInvalidSource           ErrorCode = "invalid_source"
	CodeNoArtifacts             ErrorCode = "no_artifacts"
	CodeInvalidArtifactID       ErrorCode = "invalid_artifact_id"
	CodeDuplicateArtifactID     ErrorCode = "duplicate_artifact_id"
	CodeInvalidPath             ErrorCode = "invalid_path"
	CodePathNotFound            ErrorCode = "path_not_found"
	CodeInvalidArtifactType     ErrorCode = "invalid_artifact_type"
	CodeInvalidSkillTree        ErrorCode = "invalid_skill_tree"
	CodeInvalidRuleActivation   ErrorCode = "invalid_rule_activation"
	CodeUnsupportedHookEvent    ErrorCode = "unsupported_hook_event"
	CodeInvalidHookTool         ErrorCode = "invalid_hook_tool"
	CodeInvalidOS               ErrorCode = "invalid_os"
	CodeInvalidEvals            ErrorCode = "invalid_evals"
	CodeInvalidExclude          ErrorCode = "invalid_exclude"
	CodeDuplicateActivationPath ErrorCode = "duplicate_activation_path"
)

// HookEvent is an agent-neutral lifecycle event. Adapters own native naming.
type HookEvent string

const (
	HookSessionStart     HookEvent = "session-start"
	HookSessionEnd       HookEvent = "session-end"
	HookUserPromptSubmit HookEvent = "user-prompt-submit"
	HookPreToolUse       HookEvent = "pre-tool-use"
	HookPostToolUse      HookEvent = "post-tool-use"
	HookStop             HookEvent = "stop"
)

// HookToolShell restricts a pre-tool-use hook to shell command tool calls.
const HookToolShell = "shell"

// ActivationMode controls when an agent should load a rule.
type ActivationMode string

const (
	ActivationAlways ActivationMode = "always"
	ActivationPaths  ActivationMode = "paths"
)

// Manifest is the versioned, agent-neutral package description.
type Manifest struct {
	SchemaVersion int       `json:"schemaVersion" yaml:"schemaVersion"`
	Name          string    `json:"name" yaml:"name"`
	Version       string    `json:"version" yaml:"version"`
	Description   string    `json:"description,omitempty" yaml:"description,omitempty"`
	Source        Source    `json:"source" yaml:"source"`
	OS            []string  `json:"os,omitempty" yaml:"os,omitempty"`
	Evals         string    `json:"evals,omitempty" yaml:"evals,omitempty"`
	Exclude       []string  `json:"exclude,omitempty" yaml:"exclude,omitempty"` // .gitignore-style patterns removed from declared skills
	Artifacts     Artifacts `json:"artifacts" yaml:"artifacts"`
}

// Source identifies the GitHub repository that owns a package, and records
// the Tessl identity a converted package was installed under before ACR
// owned it.
type Source struct {
	Repository string `json:"repository" yaml:"repository"`
	// TesslIdentity is the `<workspace>/<package>` a Tessl consumer installed
	// this package under. Migration records it because a package's own files
	// address their bundled helpers through `.tessl/plugins/<identity>/...`,
	// and the ACR name cannot stand in: `Repository` binds the name to the
	// GitHub repository, so a package hosted under a different repository
	// name loses that identity entirely. Optional: a package whose files
	// carry no such reference needs none.
	TesslIdentity string `json:"tesslIdentity,omitempty" yaml:"tesslIdentity,omitempty"`
}

// Artifacts groups logical package content by adapter-neutral class.
type Artifacts struct {
	Rules   []RuleArtifact   `json:"rules,omitempty" yaml:"rules,omitempty"`
	Skills  []SkillArtifact  `json:"skills,omitempty" yaml:"skills,omitempty"`
	Scripts []ScriptArtifact `json:"scripts,omitempty" yaml:"scripts,omitempty"`
	Hooks   []HookArtifact   `json:"hooks,omitempty" yaml:"hooks,omitempty"`
}

// LayoutContents reports the artifact kinds that constrain the agent selection.
func (artifacts Artifacts) LayoutContents() cli.PackageContents {
	return cli.PackageContents{Rules: len(artifacts.Rules) != 0, Skills: len(artifacts.Skills) != 0, Scripts: len(artifacts.Scripts) != 0}
}

// RuleArtifact is a Markdown instruction and its activation policy.
type RuleArtifact struct {
	ID         string         `json:"id" yaml:"id"`
	Path       string         `json:"path" yaml:"path"`
	Activation RuleActivation `json:"activation" yaml:"activation"`
}

// RuleActivation describes either unconditional or path-based activation.
type RuleActivation struct {
	Mode  ActivationMode `json:"mode" yaml:"mode"`
	Paths []string       `json:"paths,omitempty" yaml:"paths,omitempty"`
}

// SkillArtifact names a complete skill directory.
type SkillArtifact struct {
	ID   string `json:"id" yaml:"id"`
	Path string `json:"path" yaml:"path"`
}

// ScriptArtifact names a standalone executable or helper file.
type ScriptArtifact struct {
	ID   string `json:"id" yaml:"id"`
	Path string `json:"path" yaml:"path"`
}

// HookArtifact binds an entrypoint file to an agent-neutral event.
type HookArtifact struct {
	ID    string    `json:"id" yaml:"id"`
	Event HookEvent `json:"event" yaml:"event"`
	Path  string    `json:"path" yaml:"path"`
	Args  []string  `json:"args,omitempty" yaml:"args,omitempty"`
	// Tool limits a pre-tool-use hook to one tool class; empty means every tool.
	Tool string `json:"tool,omitempty" yaml:"tool,omitempty"`
}

// ValidationError is one actionable failure at a stable manifest field.
type ValidationError struct {
	TrackedSupportFile bool   `json:"-"` // Selected from a skill tree, rather than required by its declaration.
	MissingDirectory   bool   `json:"-"` // The missing declaration requires a skill directory.
	Path               string // Original declared path for a missing file or directory.
	cause              error
	text               string
	Code               ErrorCode
	Field              string
	Message            string
}

func validationErrorf(code ErrorCode, field, format string, args ...any) ValidationError {
	return ValidationError{Code: code, Field: field, Message: diagnostic.Messagef(false, format, args...), text: diagnostic.Textf(format, args...)}
}

// adviceIssue keeps each remedy on its own text line and joins it with "; " in the message.
func adviceIssue(code ErrorCode, field, message string, advice ...string) ValidationError {
	issue := ValidationError{Code: code, Field: field, Message: message}
	if len(advice) != 0 {
		issue.Message += "; " + strings.Join(advice, "; ")
		issue.text = diagnostic.Escape(message)
		for _, remedy := range advice {
			issue.text += "\n" + diagnostic.Escape(remedy)
		}
	}
	return issue
}

func (e ValidationError) TextMessage() string {
	if e.text == "" {
		return diagnostic.Escape(e.Error())
	}
	return diagnostic.Textf("%s at %s: ", e.Code, e.Field) + e.text
}
func (e ValidationError) Error() string {
	return fmt.Sprintf("%s at %s: %s", e.Code, e.Field, e.Message)
}

// ValidationErrors preserves validation failures in deterministic field order.
type ValidationErrors struct {
	ArtifactCount int `json:"-"` // Declared artifacts before any suggested repair.
	Issues        []ValidationError
}

func (e *ValidationErrors) appendIssue(issue ValidationError) {
	e.Issues = append(e.Issues, issue)
}

func (e *ValidationErrors) Unwrap() []error {
	var causes []error
	for _, issue := range e.Issues {
		if issue.cause != nil {
			causes = append(causes, issue.cause)
		}
	}
	return causes
}

func (e *ValidationErrors) Error() string       { return e.message("; ") }
func (e *ValidationErrors) TextMessage() string { return e.message("\n") }
func (e *ValidationErrors) message(separator string) string {
	parts := make([]string, 0, len(e.Issues))
	for _, issue := range e.Issues {
		text := issue.Error()
		if separator == "\n" {
			text = issue.TextMessage()
		}
		parts = append(parts, text)
	}
	return "manifest validation failed: " + strings.Join(parts, separator)
}

// ConsumerError summarizes a direct validation failure before the caller adds
// context. The complete issue list remains available through errors.As.
func ConsumerError(err error) error {
	validation, ok := err.(*ValidationErrors)
	if !ok || len(validation.Issues) == 0 {
		return err
	}
	return &consumerValidationError{validation}
}

type consumerValidationError struct {
	validation *ValidationErrors
}

func (err *consumerValidationError) Error() string {
	issues := err.validation.Issues
	message := "manifest validation failed: " + diagnostic.OpaqueError(issues[0]).Error()
	if len(issues) > 1 {
		message += fmt.Sprintf("; and %d more", len(issues)-1)
	}
	return message
}

func (err *consumerValidationError) TextMessage() string {
	issues := err.validation.Issues
	message := "manifest validation failed: " + diagnostic.OpaqueError(errors.New(issues[0].TextMessage())).Error()
	if len(issues) > 1 {
		message += fmt.Sprintf("\nand %d more", len(issues)-1)
	}
	return message
}

func (err *consumerValidationError) Unwrap() error { return err.validation }

// Has reports whether the result contains a specific machine-readable code.
func (e *ValidationErrors) Has(code ErrorCode) bool {
	for _, issue := range e.Issues {
		if issue.Code == code {
			return true
		}
	}
	return false
}

// Load decodes and validates the package rooted at root.
func Load(root string) (Manifest, error) {
	contents, err := readManifest(root)
	if err != nil {
		return Manifest{}, err
	}
	result, err := decodeManifest(contents, root)
	if err != nil {
		return Manifest{}, err
	}
	if err := Validate(root, result); err != nil {
		return Manifest{}, err
	}
	return result, nil
}

// LoadSkillPaths checks the manifest identity and reads its declared skill
// directories without validating artifact files or unrelated metadata.
func LoadSkillPaths(root *os.Root) ([]string, error) {
	contents, err := readManifestFromRoot(root, root.Name())
	if err != nil {
		return nil, err
	}
	value, err := decodeManifest(contents, root.Name())
	if err != nil {
		return nil, err
	}
	var issues ValidationErrors
	add := func(code ErrorCode, field, message string, advice ...string) {
		issues.Issues = append(issues.Issues, adviceIssue(code, field, message, advice...))
	}
	validateSource(value, validateIdentity(value, add), add)
	validateArtifactPresence(value.Artifacts, add)
	paths := make([]string, 0, len(value.Artifacts.Skills))
	for i, skill := range value.Artifacts.Skills {
		field := fmt.Sprintf("artifacts.skills[%d].path", i)
		if validateRelativePath(skill.Path, field, add) {
			paths = append(paths, skill.Path)
		}
	}
	if len(issues.Issues) != 0 {
		return nil, &issues
	}
	return paths, nil
}

// DecodeError separates the parser diagnostic from the checkout path.
type DecodeError struct {
	Path string
	Err  error
}

func (e *DecodeError) Error() string { return fmt.Sprintf("decode %s: %v", e.Path, e.Err) }
func (e *DecodeError) Unwrap() error { return e.Err }

func decodeManifest(contents []byte, root string) (Manifest, error) {
	manifestPath := filepath.Join(root, Filename)
	var tree yaml.Node
	if err := yaml.Unmarshal(contents, &tree); err != nil {
		return Manifest{}, &DecodeError{manifestPath, diagnostic.OpaqueYAMLError(err)}
	}
	if err := diagnostic.CheckYAMLMappingKeys(contents, &tree); err != nil {
		return Manifest{}, &DecodeError{manifestPath, diagnostic.LegacyYAMLSyntaxError(err)}
	}

	var header struct {
		SchemaVersion *int `yaml:"schemaVersion"`
	}
	if err := yaml.Unmarshal(contents, &header); err != nil {
		return Manifest{}, &DecodeError{manifestPath, diagnostic.OpaqueYAMLError(err)}
	}
	if header.SchemaVersion == nil {
		return Manifest{}, &ValidationErrors{Issues: []ValidationError{{
			Code:    CodeRequired,
			Field:   "schemaVersion",
			Message: fmt.Sprintf("set schemaVersion to %d", CurrentSchemaVersion),
		}}}
	}
	if !supportedSchemaVersion(*header.SchemaVersion) {
		return Manifest{}, unsupportedSchemaVersion(*header.SchemaVersion)
	}
	var rulePaths [][]string
	if *header.SchemaVersion != SchemaVersionV1 {
		var err error
		if rulePaths, err = projectV2ActivationPaths(&tree, manifestPath); err != nil {
			return Manifest{}, err
		}
	}

	if err := validateEvalsShape(tree.Content[0], *header.SchemaVersion); err != nil {
		return Manifest{}, err
	}

	decoder := yaml.NewDecoder(bytes.NewReader(contents))
	decoder.KnownFields(true)

	var result Manifest
	if err := decoder.Decode(&result); err != nil {
		return Manifest{}, &DecodeError{manifestPath, diagnostic.OpaqueYAMLError(err)}
	}

	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err != nil {
			return Manifest{}, fmt.Errorf("decode trailing content in %s: %w", manifestPath, diagnostic.OpaqueYAMLError(err))
		}
		return Manifest{}, fmt.Errorf("decode %s: multiple YAML documents are not supported", manifestPath)
	}

	if err := validateDeclaredIdentity(&tree); err != nil {
		return Manifest{}, err
	}
	if err := validateOSShape(tree.Content[0], result.SchemaVersion); err != nil {
		return Manifest{}, err
	}
	if err := validateExcludeShape(tree.Content[0], result.SchemaVersion); err != nil {
		return Manifest{}, err
	}
	for i, paths := range rulePaths {
		result.Artifacts.Rules[i].Activation.Paths = paths
	}
	return result, nil
}

// validateDeclaredIdentity holds a written-out source.tesslIdentity to the
// same contract the shipped JSON Schema states: present means a package
// identity, absent means absent.
//
// Decoding cannot make that distinction on its own. `tesslIdentity: ""`,
// `tesslIdentity: null` and an omitted key all decode to the empty Go string,
// so the loader accepted two documents the schema rejects. The written bytes
// are the only place the difference survives, so presence is read from the
// document tree before the decoded value is validated.
//
// Presence is the only thing read from the spelling. The value itself is the
// one the decoder produces, so a `!!binary` identity the strict decode and
// the schema both accept is accepted here too rather than measured as base64
// against the identity pattern.
func validateDeclaredIdentity(document *yaml.Node) error {
	declared, present := declaredIdentityNode(document)
	if !present {
		return nil
	}
	if value, decoded := decodedScalar(declared); decoded && declared.Tag != nullTag && packageNamePattern.MatchString(value) {
		return nil
	}
	return &ValidationErrors{Issues: []ValidationError{{
		Code:  CodeInvalidSource,
		Field: "source.tesslIdentity",
		Message: "use the workspace/package identity the Tessl consumer installed under, such as owner/plugin, " +
			"or omit source.tesslIdentity entirely",
	}}}
}

// declaredIdentityNode returns the value written for source.tesslIdentity and
// whether the key appears at all. The strict decode runs before this walk.
func declaredIdentityNode(root *yaml.Node) (*yaml.Node, bool) {
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return nil, false
		}
		root = root.Content[0]
	}
	source, declared := mappingEntry(root, "source")
	if !declared {
		return nil, false
	}
	return mappingEntry(source, "tesslIdentity")
}

// mappingEntry returns the value a mapping gives one key, with the alias and
// merge-key resolution the decoder already performs.
//
// The walk exists to see presence and value before decoding flattens them, not
// to state a second, smaller YAML dialect. An anchored identity reached through
// `*alias` is the identity it names, and a `<<` merge supplies keys the strict
// decoder accepts, so leaving either out made the loader disagree with the
// shipped schema in both directions: it rejected a valid aliased identity and
// accepted a merged null one.
//
// A key is resolved the same way a value is. An AliasNode's own Value is the
// anchor name, not the name the document writes, so comparing it raw made
// `*identityKey: null` — where `identityKey` is anchored on the scalar
// `tesslIdentity` — a key this walk could not see while the strict decoder
// read it as the field it names. That hid an explicitly written null twice
// over: the loader accepted a document the schema rejects, and the merged
// value the walk found instead won a precedence contest the explicit key wins.
//
// A key is also decoded the same way a value is, for the same reason: a
// resolved node's Value is still its authored spelling, and the decoder reads
// a tagged scalar as what it encodes. See decodedScalar.
//
// Precedence follows the merge specification: a key written directly wins over
// every merged one, and among merged mappings the earliest listed wins.
func mappingEntry(node *yaml.Node, key string) (*yaml.Node, bool) {
	node = resolveAlias(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, false
	}
	var merged []*yaml.Node
	for index := 0; index+1 < len(node.Content); index += 2 {
		name := resolveAlias(node.Content[index])
		if name == nil {
			continue
		}
		if name.Tag == mergeTag {
			merged = append(merged, node.Content[index+1])
			continue
		}
		if spelled, decoded := decodedScalar(name); decoded && spelled == key {
			return resolveAlias(node.Content[index+1]), true
		}
	}
	for _, source := range merged {
		if value, found := mergedEntry(source, key); found {
			return value, true
		}
	}
	return nil, false
}

// decodedScalar returns the string a scalar node decodes to, which is not
// always the spelling the document writes. The pinned decoder base64-decodes
// a `!!binary` scalar before it reaches a Go string, keys included, so
// `!!binary dGVzc2xJZGVudGl0eQ==` names the field `tesslIdentity` names and
// `!!binary bGVnYWN5LXdvcmtzcGFjZS9hZHZvY2F0ZS1wbHVnaW4=` is the identity it
// encodes. Comparing the written spelling instead let an encoded key hide an
// explicitly written null from the walk while the strict decoder read it as
// the field, and rejected an encoded identity the same decoder accepts.
//
// Non-scalar nodes and failed scalar decodes are rejected. The decoder can
// coerce numeric and boolean scalars into Go strings using their authored
// spelling; callers still compare the decoded key or validate the identity.
func decodedScalar(node *yaml.Node) (string, bool) {
	if node == nil || node.Kind != yaml.ScalarNode {
		return "", false
	}
	var value string
	if err := node.Decode(&value); err != nil {
		return "", false
	}
	return value, true
}

// mergedEntry reads one `<<` value, which is a mapping or a sequence of them.
func mergedEntry(node *yaml.Node, key string) (*yaml.Node, bool) {
	node = resolveAlias(node)
	if node == nil {
		return nil, false
	}
	if node.Kind == yaml.SequenceNode {
		for _, item := range node.Content {
			if value, found := mappingEntry(item, key); found {
				return value, true
			}
		}
		return nil, false
	}
	return mappingEntry(node, key)
}

// resolveAlias follows an alias to the node its anchor names. The bound stops
// a document whose aliases cycle from spinning here. The parser does produce
// such a document — `&loop {<<: *loop}` and a self-merged mapping both parse
// into nodes — but the strict decode above runs first and rejects it with
// `anchor ... value contains itself`, so no cyclic document reaches this walk.
// The bound is the guard for that ordering rather than a claim about it.
func resolveAlias(node *yaml.Node) *yaml.Node {
	for step := 0; step < maxAliasDepth && node != nil && node.Kind == yaml.AliasNode; step++ {
		node = node.Alias
	}
	if node != nil && node.Kind == yaml.AliasNode {
		return nil
	}
	return node
}

// nullTag is the YAML tag an explicit null carries. An empty value written
// with no scalar at all carries it too.
const nullTag = "!!null"

// mergeTag is the tag the parser gives a plain `<<` key. A quoted `"<<"` is an
// ordinary string key and does not carry it, which is the specification's own
// distinction.
const mergeTag = "!!merge"

const maxAliasDepth = 100

type manifestRoot interface {
	Lstat(name string) (os.FileInfo, error)
	Open(name string) (*os.File, error)
}

func readManifest(root string) (contents []byte, err error) {
	packageRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open package root %s: %w", root, diagnostic.OpaqueError(err))
	}
	defer func() {
		if closeErr := packageRoot.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close package root %s: %w", root, diagnostic.OpaqueError(closeErr)))
		}
	}()

	return readManifestFromRoot(packageRoot, root)
}

func readManifestFromRoot(packageRoot manifestRoot, root string) ([]byte, error) {
	return readManifestFromRootBounded(packageRoot, root, -1)
}

func readManifestFromRootBounded(packageRoot manifestRoot, root string, byteLimit int64) (contents []byte, err error) {
	manifestPath := filepath.Join(root, Filename)
	info, err := packageRoot.Lstat(Filename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s not found: add %s at the package root: %w", manifestPath, Filename, diagnostic.OpaqueError(err))
		}
		return nil, fmt.Errorf("inspect %s: %w", manifestPath, diagnostic.OpaqueError(err))
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, &ValidationErrors{Issues: []ValidationError{validationErrorf(CodeInvalidArtifactType, Filename, "%q contains a symbolic link\npackage artifacts must be regular files or directories", Filename)}}
	}
	if !info.Mode().IsRegular() {
		return nil, invalidManifestType(fmt.Sprintf("%q must be a regular file", Filename))
	}

	manifestFile, err := packageRoot.Open(Filename)
	if err != nil {
		currentInfo, currentErr := packageRoot.Lstat(Filename)
		if currentErr == nil && currentInfo.Mode()&os.ModeSymlink != 0 {
			return nil, invalidManifestType(fmt.Sprintf("%q changed to a symbolic link while being opened", Filename))
		}
		return nil, fmt.Errorf("open %s: %w", manifestPath, diagnostic.OpaqueError(err))
	}
	defer func() {
		if closeErr := manifestFile.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", manifestPath, diagnostic.OpaqueError(closeErr)))
		}
	}()

	openedInfo, err := manifestFile.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened %s: %w", manifestPath, diagnostic.OpaqueError(err))
	}
	if !openedInfo.Mode().IsRegular() {
		return nil, invalidManifestType(fmt.Sprintf("%q must be a regular file", Filename))
	}

	currentInfo, err := packageRoot.Lstat(Filename)
	if err != nil {
		return nil, fmt.Errorf("inspect %s after opening: %w", manifestPath, diagnostic.OpaqueError(err))
	}
	if currentInfo.Mode()&os.ModeSymlink != 0 {
		return nil, invalidManifestType(fmt.Sprintf("%q changed to a symbolic link while being opened", Filename))
	}
	if !currentInfo.Mode().IsRegular() || !os.SameFile(openedInfo, currentInfo) {
		return nil, &ValidationErrors{Issues: []ValidationError{validationErrorf(CodeInvalidArtifactType, Filename, "%q changed while being opened\nretry with a stable regular file", Filename)}}
	}

	var reader io.Reader = manifestFile
	if byteLimit >= 0 {
		if openedInfo.Size() > byteLimit {
			return nil, diagnostic.WithAdvice(errors.New("local manifest exceeds byte limit"), "reduce package size")
		}
		reader = io.LimitReader(reader, byteLimit+1)
	}
	contents, err = io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", manifestPath, diagnostic.OpaqueError(err))
	}
	if byteLimit >= 0 && int64(len(contents)) > byteLimit {
		return nil, diagnostic.WithAdvice(errors.New("local manifest exceeds byte limit"), "reduce package size")
	}
	return contents, nil
}

func invalidManifestType(message string) *ValidationErrors {
	return &ValidationErrors{Issues: []ValidationError{{
		Code:    CodeInvalidArtifactType,
		Field:   Filename,
		Message: message,
	}}}
}

const packageNameExpression = `[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?/[a-z0-9](?:[a-z0-9._-]*[a-z0-9])?`

var (
	packageNamePattern      = regexp.MustCompile(`^` + packageNameExpression + `$`)
	sourceRepositoryPattern = regexp.MustCompile(`^https://github\.com/` + packageNameExpression + `$`)
	artifactIDPattern       = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
)

// Validate checks manifest semantics and every referenced package path.
func Validate(root string, value Manifest) error { return validate(root, value, true) }

// ValidatePlanned validates a manifest before its planned root file exists.
func ValidatePlanned(root string, value Manifest) error { return validate(root, value, false) }

func validate(root string, value Manifest, requireManifest bool) error {
	return validateFS(os.DirFS(root), value, requireManifest, nil)
}

// ValidateFS checks full metadata and artifact semantics on an already opened
// filesystem, including the existing root manifest's file type.
func ValidateFS(packageFS fs.FS, value Manifest) error {
	return validateFS(packageFS, value, true, nil)
}

// ValidatePlannedFS validates complete metadata and artifacts before manifest
// creation without reopening the pathname of an existing package handle.
func ValidatePlannedFS(packageFS fs.FS, value Manifest) error {
	return validateFS(packageFS, value, false, nil)
}

func validateFS(packageFS fs.FS, value Manifest, requireManifest bool, list ListFiles) error {
	problems := &ValidationErrors{}
	add := func(code ErrorCode, field, message string, advice ...string) {
		problems.Issues = append(problems.Issues, adviceIssue(code, field, message, advice...))
	}

	if !supportedSchemaVersion(value.SchemaVersion) {
		return unsupportedSchemaVersion(value.SchemaVersion)
	}

	if requireManifest {
		validateFilesystemPathFS(packageFS, Filename, Filename, false, problems.appendIssue)
	}

	validPackageName := validateIdentity(value, add)
	validateSource(value, validPackageName, add)
	validateOS(value, add)
	var listingErr error
	declared := []string{Filename}
	validateArtifacts(value, problems, add,
		func(relative, field string, wantDirectory bool) bool {
			if wantDirectory {
				// Represent the skill directory by its required leaf even if the
				// directory cannot be opened on this filesystem.
				declared = append(declared, path.Join(relative, "SKILL.md"))
			} else {
				declared = append(declared, relative)
			}
			valid := validateFilesystemPathFS(packageFS, relative, field, wantDirectory, problems.appendIssue)
			if !valid || list == nil || wantDirectory {
				return valid
			}
			paths, err := list(relative, false)
			if err != nil {
				if listingErr == nil {
					listingErr = err
				}
				return false
			}
			for _, name := range paths {
				if name != relative && !validateFilesystemPathFS(packageFS, name, field, false, problems.appendIssue) {
					valid = false
				}
			}
			return valid
		},
		func(relative, field string) error {
			if list == nil {
				_, err := collectSkillFilesFS(packageFS, relative)
				return err
			}
			paths, err := list(relative, true)
			if err != nil {
				if listingErr == nil {
					listingErr = err
				}
				return nil
			}
			for _, name := range paths {
				// Every selected leaf and ancestor is checked without walking siblings.
				validateFilesystemPathFS(packageFS, name, field, false, func(issue ValidationError) {
					if issue.Code == CodePathNotFound {
						issue.TrackedSupportFile = name != path.Join(relative, "SKILL.md")
					} else {
						issue.Code = CodeInvalidSkillTree
					}
					problems.appendIssue(issue)
				})
			}
			return nil
		},
	)
	if listingErr != nil {
		return listingErr
	}
	if err := ValidateDistributionPaths(declared); err != nil {
		if invalid, ok := err.(*ValidationErrors); ok {
			// Both commands use the first issue for the refusal code and field.
			invalid.Issues = append(invalid.Issues, problems.Issues...)
		}
		return err
	}

	if len(problems.Issues) != 0 {
		return problems
	}
	return nil
}

// ValidateArtifacts checks only the adapter-neutral artifact vocabulary and
// referenced paths against the immutable package image used to derive it.
// Importers call it before writing synthesized, non-publishable packages.
func ValidateArtifacts(packageFS fs.FS, value Manifest) error {
	if !supportedSchemaVersion(value.SchemaVersion) {
		return unsupportedSchemaVersion(value.SchemaVersion)
	}
	problems := &ValidationErrors{}
	add := func(code ErrorCode, field, message string, advice ...string) {
		problems.Issues = append(problems.Issues, adviceIssue(code, field, message, advice...))
	}
	validateArtifacts(value, problems, add,
		func(relative, field string, wantDirectory bool) bool {
			return validateFilesystemPathFS(packageFS, relative, field, wantDirectory, problems.appendIssue)
		},
		func(relative, _ string) error { return validateSkillTreeFS(packageFS, relative) },
	)
	if len(problems.Issues) != 0 {
		return problems
	}
	return nil
}

// ValidateArtifactsAt validates synthesized artifacts through the hardened
// on-disk path checks used by package manifests.
func ValidateArtifactsAt(root string, value Manifest) error {
	if !supportedSchemaVersion(value.SchemaVersion) {
		return unsupportedSchemaVersion(value.SchemaVersion)
	}
	problems := &ValidationErrors{}
	add := func(code ErrorCode, field, message string, advice ...string) {
		problems.Issues = append(problems.Issues, adviceIssue(code, field, message, advice...))
	}
	validateArtifacts(value, problems, add,
		func(relative, field string, wantDirectory bool) bool {
			return validateFilesystemPath(root, relative, field, wantDirectory, add)
		},
		func(relative, _ string) error {
			_, err := collectSkillFiles(root, relative)
			return err
		},
	)
	if len(problems.Issues) != 0 {
		return problems
	}
	return nil
}

func validateArtifactPresence(artifacts Artifacts, add func(ErrorCode, string, string, ...string)) int {
	count := len(artifacts.Rules) + len(artifacts.Skills) + len(artifacts.Scripts) + len(artifacts.Hooks)
	if count == 0 {
		add(CodeNoArtifacts, "artifacts", "declare at least one rule, skill, script, or hook")
	}
	return count
}

func validateArtifacts(
	value Manifest,
	problems *ValidationErrors,
	add func(ErrorCode, string, string, ...string),
	validatePath func(relative, field string, wantDirectory bool) bool,
	validateSkillTree func(relative, field string) error,
) {
	artifactCount := validateArtifactPresence(value.Artifacts, add)
	problems.ArtifactCount = artifactCount
	seenIDs := make(map[string]string, artifactCount)
	validateID := func(id, field, artifactPath string) {
		if !artifactIDPattern.MatchString(id) {
			add(CodeInvalidArtifactID, field, "use a lowercase kebab-case artifact ID")
			return
		}
		if firstPath, exists := seenIDs[id]; exists {
			add(CodeDuplicateArtifactID, field, fmt.Sprintf("artifact ID %s maps both source paths %s and %s", cli.DiagnosticToken(id), cli.DiagnosticToken(firstPath), cli.DiagnosticToken(artifactPath)), "rename one file upstream or map the package")
			return
		}
		seenIDs[id] = artifactPath
	}

	for index, rule := range value.Artifacts.Rules {
		field := fmt.Sprintf("artifacts.rules[%d]", index)
		validateID(rule.ID, field+".id", rule.Path)
		validateRuleActivation(rule.Activation, field+".activation", add)
		if validateRelativePath(rule.Path, field+".path", add) {
			validatePath(rule.Path, field+".path", false)
		}
	}

	for index, skill := range value.Artifacts.Skills {
		field := fmt.Sprintf("artifacts.skills[%d]", index)
		validateID(skill.ID, field+".id", skill.Path)
		if !validateRelativePath(skill.Path, field+".path", add) {
			continue
		}
		if !validatePath(skill.Path, field+".path", true) {
			continue
		}
		validatePath(path.Join(skill.Path, "SKILL.md"), field+".path", false)
		if err := validateSkillTree(skill.Path, field+".path"); err != nil {
			problems.Issues = append(problems.Issues, ValidationError{cause: err, Code: CodeInvalidSkillTree, Field: field + ".path", Message: err.Error(), text: diagnostic.AdviceText(err)})
		}
	}

	for index, script := range value.Artifacts.Scripts {
		field := fmt.Sprintf("artifacts.scripts[%d]", index)
		validateID(script.ID, field+".id", script.Path)
		if validateRelativePath(script.Path, field+".path", add) {
			validatePath(script.Path, field+".path", false)
		}
	}

	supportedEvents := map[HookEvent]struct{}{
		HookSessionStart:     {},
		HookSessionEnd:       {},
		HookUserPromptSubmit: {},
		HookPreToolUse:       {},
		HookPostToolUse:      {},
		HookStop:             {},
	}
	for index, hook := range value.Artifacts.Hooks {
		field := fmt.Sprintf("artifacts.hooks[%d]", index)
		validateID(hook.ID, field+".id", hook.Path)
		if _, supported := supportedEvents[hook.Event]; !supported {
			add(CodeUnsupportedHookEvent, field+".event", fmt.Sprintf("event %s is not in the v1 hook vocabulary", cli.DiagnosticToken(string(hook.Event))))
		}
		if hook.Tool != "" && value.SchemaVersion < SchemaVersionHookTool {
			add(CodeInvalidHookTool, field+".tool", fmt.Sprintf("use schemaVersion %d for tool or omit tool", SchemaVersionHookTool))
		} else if hook.Tool != "" && (hook.Tool != HookToolShell || hook.Event != HookPreToolUse) {
			add(CodeInvalidHookTool, field+".tool", "use tool: shell on a pre-tool-use hook or omit tool")
		}
		if validateRelativePath(hook.Path, field+".path", add) {
			validatePath(hook.Path, field+".path", false)
		}
	}
	validateExclude(value, problems)
	validateEvals(value, problems)
}

func validateIdentity(value Manifest, add func(ErrorCode, string, string, ...string)) bool {
	validPackageName := packageNamePattern.MatchString(value.Name)
	if !validPackageName {
		add(CodeInvalidPackageName, "name", "use a lowercase owner/package identity")
	}
	if !isSemver(value.Version) {
		add(CodeInvalidVersion, "version", "use a valid semantic version such as 1.2.3")
	}
	return validPackageName
}

func validateSource(value Manifest, validPackageName bool, add func(ErrorCode, string, string, ...string)) {
	if value.Source.Repository == "" {
		add(CodeRequired, "source.repository", "set the canonical GitHub repository URL")
		return
	}
	if !sourceRepositoryPattern.MatchString(value.Source.Repository) {
		add(CodeInvalidSource, "source.repository", "use a canonical URL such as https://github.com/owner/package")
		return
	}
	if !validPackageName {
		return
	}
	want := "https://github.com/" + value.Name
	if value.Source.Repository != want {
		add(CodeInvalidSource, "source.repository", fmt.Sprintf("repository must match package identity exactly: %s", cli.DiagnosticToken(want)))
	}
	if value.Source.TesslIdentity != "" && !packageNamePattern.MatchString(value.Source.TesslIdentity) {
		add(CodeInvalidSource, "source.tesslIdentity", "use the workspace/package identity the Tessl consumer installed under, such as owner/plugin")
	}
}

func validateRuleActivation(value RuleActivation, field string, add func(ErrorCode, string, string, ...string)) {
	switch value.Mode {
	case ActivationAlways:
		if len(value.Paths) != 0 {
			add(CodeInvalidRuleActivation, field+".paths", "omit paths when activation mode is always")
		}
	case ActivationPaths:
		if len(value.Paths) == 0 {
			add(CodeInvalidRuleActivation, field+".paths", "declare at least one glob when activation mode is paths")
		}
	default:
		add(CodeInvalidRuleActivation, field+".mode", "use activation mode always or paths")
	}

	seen := make(map[string]struct{}, len(value.Paths))
	for index, pattern := range value.Paths {
		patternField := fmt.Sprintf("%s.paths[%d]", field, index)
		if pattern == "" || strings.HasPrefix(pattern, "/") || strings.Contains(pattern, "\\") || containsParentSegment(pattern) {
			add(CodeInvalidRuleActivation, patternField, "use a non-empty, package-relative POSIX glob without parent traversal")
		}
		if _, exists := seen[pattern]; exists {
			add(CodeDuplicateActivationPath, patternField, fmt.Sprintf("glob %s is already declared", cli.DiagnosticToken(pattern)))
		}
		seen[pattern] = struct{}{}
	}
}

func validateRelativePath(value, field string, add func(ErrorCode, string, string, ...string)) bool {
	if value == "" {
		add(CodeRequired, field, "set a package-relative path")
		return false
	}
	if value == "." || strings.HasPrefix(value, "/") || hasWindowsVolumePrefix(value) || strings.Contains(value, "\\") || strings.ContainsRune(value, '\x00') || path.Clean(value) != value || containsParentSegment(value) {
		add(CodeInvalidPath, field, "use a normalized package-relative POSIX path without parent traversal")
		return false
	}
	if err := nativepath.Validate(value, "package artifact"); err != nil {
		add(CodeInvalidPath, field, err.Error(), "rename the artifact path and update its declaration")
		return false
	}
	return true
}

func hasWindowsVolumePrefix(value string) bool {
	if len(value) < 2 || value[1] != ':' {
		return false
	}
	letter := value[0]
	return letter >= 'A' && letter <= 'Z' || letter >= 'a' && letter <= 'z'
}

func containsParentSegment(value string) bool {
	for _, segment := range strings.Split(value, "/") {
		if segment == ".." {
			return true
		}
	}
	return false
}

func validateFilesystemPath(root, relative, field string, wantDirectory bool, add func(ErrorCode, string, string, ...string)) bool {
	current := filepath.Clean(root)
	segments := strings.Split(relative, "/")
	for index, segment := range segments {
		current = filepath.Join(current, filepath.FromSlash(segment))
		info, err := os.Lstat(current)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				add(CodePathNotFound, field, fmt.Sprintf("%s does not exist in the package", cli.DiagnosticToken(relative)))
			} else {
				add(CodeInvalidArtifactType, field, fmt.Sprintf("inspect %s: %q", cli.DiagnosticToken(relative), diagnostic.PathCause(err).Error()))
			}
			return false
		}
		if info.Mode()&os.ModeSymlink != 0 {
			add(CodeInvalidArtifactType, field, fmt.Sprintf("%s contains a symbolic link", cli.DiagnosticToken(relative)), "package artifacts must be regular files or directories")
			return false
		}
		if index < len(segments)-1 && !info.IsDir() {
			add(CodeInvalidArtifactType, field, fmt.Sprintf("%s has a non-directory parent", cli.DiagnosticToken(relative)))
			return false
		}
		if index == len(segments)-1 {
			if wantDirectory && !info.IsDir() {
				add(CodeInvalidArtifactType, field, fmt.Sprintf("%s must be a directory", cli.DiagnosticToken(relative)))
				return false
			}
			if !wantDirectory && !info.Mode().IsRegular() {
				add(CodeInvalidArtifactType, field, fmt.Sprintf("%s must be a regular file", cli.DiagnosticToken(relative)))
				return false
			}
		}
	}
	return true
}

func validateFilesystemPathFS(packageFS fs.FS, relative, field string, wantDirectory bool, add func(ValidationError)) bool {
	current := "."
	segments := strings.Split(relative, "/")
	for index, segment := range segments {
		current = path.Join(current, segment)
		info, err := fs.Lstat(packageFS, current)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				issue := adviceIssue(CodePathNotFound, field, fmt.Sprintf("%s does not exist in the package", cli.DiagnosticToken(relative)))
				issue.MissingDirectory = wantDirectory
				issue.Path = relative
				add(issue)
			} else {
				issue := adviceIssue(CodeInvalidArtifactType, field, fmt.Sprintf("inspect %s: %q", cli.DiagnosticToken(relative), diagnostic.PathCause(err).Error()))
				issue.cause = err
				add(issue)
			}
			return false
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			add(adviceIssue(CodeInvalidArtifactType, field, fmt.Sprintf("%s contains a symbolic link", cli.DiagnosticToken(relative)), "package artifacts must be regular files or directories"))
			return false
		}
		if index < len(segments)-1 && !info.IsDir() {
			add(adviceIssue(CodeInvalidArtifactType, field, fmt.Sprintf("%s has a non-directory parent", cli.DiagnosticToken(relative))))
			return false
		}
		if index == len(segments)-1 {
			if wantDirectory && !info.IsDir() {
				add(adviceIssue(CodeInvalidArtifactType, field, fmt.Sprintf("%s must be a directory", cli.DiagnosticToken(relative))))
				return false
			}
			if !wantDirectory && !info.Mode().IsRegular() {
				add(adviceIssue(CodeInvalidArtifactType, field, fmt.Sprintf("%s must be a regular file", cli.DiagnosticToken(relative))))
				return false
			}
		}
	}
	return true
}

func validateSkillTreeFS(packageFS fs.FS, relative string) error {
	return fs.WalkDir(packageFS, relative, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk skill directory %s: %w", cli.DiagnosticToken(current), diagnostic.PathCause(walkErr))
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return diagnostic.WithAdvice(fmt.Errorf("skill %s contains symbolic link %s", cli.DiagnosticToken(relative), cli.DiagnosticToken(current)), "replace it with a regular file or directory")
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect skill entry %s: %w", cli.DiagnosticToken(current), diagnostic.PathCause(err))
		}
		if !info.Mode().IsRegular() {
			return diagnostic.WithAdvice(fmt.Errorf("skill %s contains non-regular file %s", cli.DiagnosticToken(relative), cli.DiagnosticToken(current)), "keep only regular files and directories")
		}
		return nil
	})
}

func isSemver(value string) bool {
	coreAndPre := value
	if plus := strings.IndexByte(value, '+'); plus >= 0 {
		if plus == len(value)-1 || strings.Contains(value[plus+1:], "+") || !validIdentifiers(value[plus+1:], false) {
			return false
		}
		coreAndPre = value[:plus]
	}

	core := coreAndPre
	if dash := strings.IndexByte(coreAndPre, '-'); dash >= 0 {
		if dash == len(coreAndPre)-1 || !validIdentifiers(coreAndPre[dash+1:], true) {
			return false
		}
		core = coreAndPre[:dash]
	}

	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, part := range parts {
		if !validNumericIdentifier(part) {
			return false
		}
	}
	return true
}

func validIdentifiers(value string, rejectNumericLeadingZero bool) bool {
	for _, identifier := range strings.Split(value, ".") {
		if identifier == "" {
			return false
		}
		numeric := true
		for _, character := range identifier {
			if (character < '0' || character > '9') && (character < 'A' || character > 'Z') && (character < 'a' || character > 'z') && character != '-' {
				return false
			}
			if character < '0' || character > '9' {
				numeric = false
			}
		}
		if rejectNumericLeadingZero && numeric && len(identifier) > 1 && identifier[0] == '0' {
			return false
		}
	}
	return true
}

func validNumericIdentifier(value string) bool {
	if value == "" || (len(value) > 1 && value[0] == '0') {
		return false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

func supportedSchemaVersion(version int) bool {
	return version >= SchemaVersionV1 && version <= SchemaVersionEvals
}

func unsupportedSchemaVersion(version int) *ValidationErrors {
	return &ValidationErrors{Issues: []ValidationError{validationErrorf(CodeUnsupportedSchema, "schemaVersion", "version %d is not supported\nuse schemaVersion %d, %d, %d, %d or %d", version, SchemaVersionV1, CurrentSchemaVersion, SchemaVersionHookTool, SchemaVersionExclude, SchemaVersionEvals)}}
}
