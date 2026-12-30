package tesslplugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const (
	pluginManifestRel = ".tessl-plugin/plugin.json"
	tileManifestName  = "tile.json"
	pluginManifest    = "plugin.json"
)

// Author is Tessl provenance metadata with no #4 home.
type Author struct {
	Name  string
	Email string
	URL   string
}

// NamedPath is a tile.json map entry: the key is the live artifact identity.
type NamedPath struct {
	ID   string
	Path string
}

// PathSpecKind identifies which Tessl path form a field used.
type PathSpecKind int

const (
	PathSpecEmpty PathSpecKind = iota
	PathSpecDirectory
	PathSpecList
	PathSpecNamed
)

// PathSpec is one Tessl rules or skills field after closed decoding.
type PathSpec struct {
	Kind      PathSpecKind
	Directory string
	List      []string
	Named     []NamedPath
}

// HookCommand is one Tessl command hook.
type HookCommand struct {
	Type    string
	Command string
	Args    []string
}

// HookGroup is one Tessl matcher group.
type HookGroup struct {
	Matcher string
	Hooks   []HookCommand
}

// PluginManifest is a decoded .tessl-plugin/plugin.json.
type PluginManifest struct {
	Name        string
	Version     string
	Description string
	Repository  string
	Homepage    string
	License     string
	Author      *Author
	Private     *bool
	Rules       PathSpec
	Skills      PathSpec
	Hooks       map[string][]HookGroup
	NativeHooks map[string]map[string][]HookGroup
}

// TileManifest is a decoded tile.json.
type TileManifest struct {
	Name       string
	Version    string
	Summary    string
	Repository string
	Homepage   string
	License    string
	Author     *Author
	Private    *bool
	Rules      PathSpec
	Skills     PathSpec
}

// Sources is the Tessl evidence present at a package root.
type Sources struct {
	Root   string
	Plugin *PluginManifest
	Tile   *TileManifest
}

// Read loads tile.json and plugin.json with closed JSON decoders.
func Read(packageRoot string) (sources Sources, err error) {
	root, err := os.OpenRoot(packageRoot)
	if err != nil {
		return Sources{}, fmt.Errorf("open package root %s: %w", packageRoot, err)
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close package root %s: %w", packageRoot, closeErr))
		}
	}()
	return ReadRoot(root)
}

// ReadRoot reads source manifests through the caller's existing package handle.
// The caller retains ownership of the handle; its pathname is diagnostic only.
func ReadRoot(root *os.Root) (sources Sources, err error) {
	sources.Root = root.Name()
	pluginData, pluginErr := readOptionalFile(root, pluginManifestRel)
	if pluginErr != nil {
		return Sources{}, pluginErr
	}
	if pluginData != nil {
		plugin, err := decodePlugin(pluginData)
		if err != nil {
			return Sources{}, err
		}
		sources.Plugin = &plugin
	}

	tileData, tileErr := readOptionalFile(root, tileManifestName)
	if tileErr != nil {
		return Sources{}, tileErr
	}
	if tileData != nil {
		tile, err := decodeTile(tileData)
		if err != nil {
			return Sources{}, err
		}
		sources.Tile = &tile
	}

	if sources.Plugin == nil && sources.Tile == nil {
		return Sources{}, diagnostic.WithAdvice(fmt.Errorf("no Tessl plugin manifest found in %s", root.Name()), fmt.Sprintf("add %s or %s", pluginManifestRel, tileManifestName))
	}
	return sources, nil
}

func readOptionalFile(root *os.Root, relative string) (data []byte, err error) {
	file, err := root.Open(relative)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %s: %w", relative, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close %s: %w", relative, closeErr))
		}
	}()
	data, err = io.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", relative, err)
	}
	return data, nil
}

type jsonAuthor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	URL   string `json:"url"`
}

// HookDeclarations holds the consensus and agent-specific Tessl hook surfaces.
type HookDeclarations struct {
	Hooks       map[string][]json.RawMessage            `json:"hooks"`
	NativeHooks map[string]map[string][]json.RawMessage `json:"nativeHooks"`
}

// Decode validates command shapes before exposing hooks to any migration path.
func (raw HookDeclarations) Decode(decodeGroup func([]byte, any) error) (PluginManifest, error) {
	var result PluginManifest
	var err error
	result.Hooks, err = decodeHookMap(raw.Hooks, "", decodeGroup)
	if err != nil {
		return PluginManifest{}, err
	}
	if raw.NativeHooks != nil {
		result.NativeHooks = make(map[string]map[string][]HookGroup, len(raw.NativeHooks))
	}
	for _, agent := range sortedKeys(raw.NativeHooks) {
		result.NativeHooks[agent], err = decodeHookMap(raw.NativeHooks[agent], agent, decodeGroup)
		if err != nil {
			return PluginManifest{}, err
		}
	}
	return result, nil
}

type jsonPlugin struct {
	Name        string          `json:"name"`
	Version     string          `json:"version"`
	Description string          `json:"description"`
	Repository  json.RawMessage `json:"repository"`
	Homepage    string          `json:"homepage"`
	License     string          `json:"license"`
	Author      *jsonAuthor     `json:"author"`
	Private     *bool           `json:"private"`
	Rules       json.RawMessage `json:"rules"`
	Skills      json.RawMessage `json:"skills"`
	HookDeclarations
}

type jsonTile struct {
	Name       string          `json:"name"`
	Version    string          `json:"version"`
	Summary    string          `json:"summary"`
	Repository json.RawMessage `json:"repository"`
	Homepage   string          `json:"homepage"`
	License    string          `json:"license"`
	Author     *jsonAuthor     `json:"author"`
	Private    *bool           `json:"private"`
	Rules      json.RawMessage `json:"rules"`
	Skills     json.RawMessage `json:"skills"`
}

type jsonTileRule struct {
	Rules string `json:"rules"`
}

type jsonTileSkill struct {
	Path string `json:"path"`
}

type jsonRepositoryObject struct {
	URL string `json:"url"`
}

func decodePlugin(data []byte) (PluginManifest, error) {
	var raw jsonPlugin
	if err := decodeClosedJSON(data, &raw, pluginManifestRel); err != nil {
		return PluginManifest{}, err
	}
	repository, err := decodeRepository(raw.Repository, pluginManifestRel)
	if err != nil {
		return PluginManifest{}, err
	}
	rules, err := decodePathSpec(raw.Rules, "rules", pluginManifestRel, true)
	if err != nil {
		return PluginManifest{}, err
	}
	skills, err := decodePathSpec(raw.Skills, "skills", pluginManifestRel, false)
	if err != nil {
		return PluginManifest{}, err
	}
	hooks, err := raw.HookDeclarations.Decode(decodeClosedValue)
	if err != nil {
		return PluginManifest{}, classifyJSONError(err, pluginManifestRel)
	}
	return PluginManifest{
		Name:        raw.Name,
		Version:     raw.Version,
		Description: raw.Description,
		Repository:  repository,
		Homepage:    raw.Homepage,
		License:     raw.License,
		Author:      decodeAuthor(raw.Author),
		Private:     raw.Private,
		Rules:       rules,
		Skills:      skills,
		Hooks:       hooks.Hooks,
		NativeHooks: hooks.NativeHooks,
	}, nil
}

func decodeTile(data []byte) (TileManifest, error) {
	var raw jsonTile
	if err := decodeClosedJSON(data, &raw, tileManifestName); err != nil {
		return TileManifest{}, err
	}
	repository, err := decodeRepository(raw.Repository, tileManifestName)
	if err != nil {
		return TileManifest{}, err
	}
	rules, err := decodePathSpec(raw.Rules, "rules", tileManifestName, true)
	if err != nil {
		return TileManifest{}, err
	}
	skills, err := decodePathSpec(raw.Skills, "skills", tileManifestName, false)
	if err != nil {
		return TileManifest{}, err
	}
	return TileManifest{
		Name:       raw.Name,
		Version:    raw.Version,
		Summary:    raw.Summary,
		Repository: repository,
		Homepage:   raw.Homepage,
		License:    raw.License,
		Author:     decodeAuthor(raw.Author),
		Private:    raw.Private,
		Rules:      rules,
		Skills:     skills,
	}, nil
}

func decodeClosedJSON(data []byte, dest any, source string) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return classifyJSONError(err, source)
	}
	if decoder.More() {
		return conversionError(CodeUnknownField, source, "trailing JSON in %s is not supported\nkeep a single manifest object", source)
	}
	return nil
}

func classifyJSONError(err error, source string) error {
	message := err.Error()
	const prefix = "json: unknown field "
	if strings.HasPrefix(message, prefix) {
		field := strings.Trim(strings.TrimPrefix(message, prefix), `"`)
		return conversionError(CodeUnknownField, field, "unknown field %q in %s\nremove it or map it before converting", field, source)
	}
	cause := fmt.Errorf("decode %s: %w", source, err)
	if source == pluginManifestRel {
		return &InputError{
			Code:   "invalid_plugin_manifest",
			Field:  source,
			Remedy: "correct the JSON in .tessl-plugin/plugin.json and repeat the original producer migration with the same arguments",
			cause:  cause,
		}
	}
	return cause
}

func decodeAuthor(raw *jsonAuthor) *Author {
	if raw == nil {
		return nil
	}
	return &Author{Name: raw.Name, Email: raw.Email, URL: raw.URL}
}

func decodeRepository(raw json.RawMessage, source string) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var url string
	if err := unmarshalClosed(raw, &url, source+".repository"); err == nil {
		return url, nil
	}
	var object jsonRepositoryObject
	if err := unmarshalClosed(raw, &object, source+".repository"); err != nil {
		return "", conversionError(CodeUnknownField, "repository", "repository in %s must be a URL string or {\"url\":\"...\"}", source)
	}
	return object.URL, nil
}

func unmarshalClosed(raw json.RawMessage, dest any, field string) error {
	if err := decodeClosedValue(raw, dest); err != nil {
		return classifyJSONError(err, field)
	}
	return nil
}

func decodeClosedValue(data []byte, dest any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(dest)
}

func decodePathSpec(raw json.RawMessage, field, source string, rules bool) (PathSpec, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return PathSpec{}, nil
	}
	var directory string
	if err := unmarshalClosed(raw, &directory, source+"."+field); err == nil {
		if directory == "" {
			return PathSpec{}, nil
		}
		if rules && strings.HasSuffix(directory, ".md") {
			return PathSpec{Kind: PathSpecList, List: []string{directory}}, nil
		}
		return PathSpec{Kind: PathSpecDirectory, Directory: directory}, nil
	}
	var list []string
	if err := unmarshalClosed(raw, &list, source+"."+field); err == nil {
		return PathSpec{Kind: PathSpecList, List: append([]string(nil), list...)}, nil
	}
	if rules {
		var named map[string]jsonTileRule
		if err := unmarshalClosed(raw, &named, source+"."+field); err != nil {
			return PathSpec{}, conversionError(CodeUnknownField, field, "%s.%s must be a directory path, an array of paths, or a named map", source, field)
		}
		return namedRuleSpec(named), nil
	}
	var named map[string]jsonTileSkill
	if err := unmarshalClosed(raw, &named, source+"."+field); err != nil {
		return PathSpec{}, conversionError(CodeUnknownField, field, "%s.%s must be a directory path, an array of paths, or a named map", source, field)
	}
	return namedSkillSpec(named), nil
}

func namedRuleSpec(named map[string]jsonTileRule) PathSpec {
	keys := make([]string, 0, len(named))
	for key := range named {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := PathSpec{Kind: PathSpecNamed, Named: make([]NamedPath, 0, len(keys))}
	for _, key := range keys {
		result.Named = append(result.Named, NamedPath{ID: key, Path: named[key].Rules})
	}
	return result
}

func namedSkillSpec(named map[string]jsonTileSkill) PathSpec {
	keys := make([]string, 0, len(named))
	for key := range named {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := PathSpec{Kind: PathSpecNamed, Named: make([]NamedPath, 0, len(keys))}
	for _, key := range keys {
		result.Named = append(result.Named, NamedPath{ID: key, Path: named[key].Path})
	}
	return result
}

func decodeHookMap(raw map[string][]json.RawMessage, agent string, decodeGroup func([]byte, any) error) (map[string][]HookGroup, error) {
	if raw == nil {
		return nil, nil
	}
	result := make(map[string][]HookGroup, len(raw))
	for _, event := range sortedKeys(raw) {
		result[event] = make([]HookGroup, 0, len(raw[event]))
		for _, group := range raw[event] {
			decoded, err := decodeHookGroup(group, agent, decodeGroup)
			if err != nil {
				return nil, err
			}
			result[event] = append(result[event], decoded)
		}
	}
	return result, nil
}

func decodeHookGroup(data []byte, agent string, decodeGroup func([]byte, any) error) (HookGroup, error) {
	var fields struct {
		Command json.RawMessage
		Hooks   json.RawMessage
	}
	var result HookGroup
	if err := json.Unmarshal(data, &fields); err != nil {
		return result, err
	}
	if fields.Command != nil {
		if fields.Hooks != nil {
			return result, errors.New("cannot combine a flat command with a nested hooks array")
		}
		if agent != "cursor" {
			return result, errors.New("flat command is only valid in nativeHooks.cursor; use a nested hooks array")
		}
		var flat struct{ Command string }
		if err := decodeClosedValue(data, &flat); err != nil {
			return result, err
		}
		if flat.Command == "" {
			return result, errors.New("nativeHooks.cursor command must be a non-empty string")
		}
		result.Hooks = []HookCommand{{Type: "command", Command: flat.Command}}
		return result, nil
	}
	if agent == "cursor" {
		return result, errors.New("nativeHooks.cursor requires a flat command entry")
	}
	if len(fields.Hooks) == 0 || string(fields.Hooks) == "null" {
		return result, errors.New("hook group requires a nested hooks array")
	}
	err := decodeGroup(data, &result)
	return result, err
}
