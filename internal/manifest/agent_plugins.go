package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"go.yaml.in/yaml/v4"
)

const (
	AgentPluginsFilename    = "plugin.json"
	AgentPluginsMCPFilename = "mcp.json"
	agentPluginsSchema      = "https://agent-plugins.org/schemas/1.0.0/plugin.schema.json"
)

// ErrAgentPluginsMCP identifies a package that ships unsupported MCP configuration.
var ErrAgentPluginsMCP = errors.New("mcp.json bundles MCP configuration, which ACR does not support. Choose a skills-only release or publish one without mcp.json")

var (
	agentPluginsName      = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,62}[a-z0-9])?$`)
	agentPluginsSkillName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
)

// LoadAgentPlugins adapts an extracted repository root to the ACR package model.
// fallbackVersion comes from the immutable GitHub resolution.
func LoadAgentPlugins(packageFS fs.FS, identity, fallbackVersion string, hasMCP bool) (Manifest, []string, []string, error) {
	_, mcpErr := fs.Lstat(packageFS, AgentPluginsMCPFilename)
	if hasMCP || mcpErr == nil {
		return Manifest{}, nil, nil, ErrAgentPluginsMCP
	}
	if !errors.Is(mcpErr, fs.ErrNotExist) {
		return Manifest{}, nil, nil, fmt.Errorf("inspect mcp.json: %w", diagnostic.PathCause(mcpErr))
	}
	info, err := fs.Lstat(packageFS, AgentPluginsFilename)
	if err != nil || !info.Mode().IsRegular() {
		return Manifest{}, nil, nil, errors.New("plugin.json must be a regular file")
	}
	contents, err := fs.ReadFile(packageFS, AgentPluginsFilename)
	if err != nil {
		return Manifest{}, nil, nil, fmt.Errorf("read plugin.json: %w", diagnostic.PathCause(err))
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.UseNumber()
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil || fields == nil || !utf8.Valid(contents) ||
		len(bytes.Trim(contents[decoder.InputOffset():], " \t\r\n")) != 0 {
		return Manifest{}, nil, nil, errors.New("plugin.json must contain a valid JSON object")
	}
	if schema, _ := fields["$schema"].(string); schema != agentPluginsSchema {
		return Manifest{}, nil, nil, fmt.Errorf("plugin.json $schema must be %s", agentPluginsSchema)
	}
	name, _ := fields["name"].(string)
	if !agentPluginsName.MatchString(name) || strings.Contains(name, "--") || strings.Contains(name, "..") {
		return Manifest{}, nil, nil, errors.New("plugin.json name must be 1–64 lowercase ASCII letters, digits, hyphens or periods, with alphanumeric ends and no consecutive hyphens or consecutive periods")
	}
	warnings, err := validateAgentPluginsMetadata(fields)
	if err != nil {
		return Manifest{}, nil, nil, err
	}

	version, _ := fields["version"].(string)
	if !isSemver(version) {
		version = fallbackVersion
	}
	description, _ := fields["description"].(string)
	value := Manifest{
		SchemaVersion: CurrentSchemaVersion,
		Name:          identity,
		Version:       version,
		Description:   description,
		Source:        Source{Repository: "https://github.com/" + identity},
	}
	if !isSemver(version) {
		return Manifest{}, nil, nil, errors.New("plugin.json needs a semantic version or a semantic GitHub release tag")
	}
	skills, skillWarnings, err := discoverAgentPluginsSkills(packageFS)
	if err != nil {
		return Manifest{}, nil, nil, err
	}
	value.Artifacts.Skills = skills
	warnings = append(warnings, skillWarnings...)
	files, err := collectContentFilesFS(packageFS, value, AgentPluginsFilename)
	if err == nil {
		err = ValidateDistributionPaths(files)
	}
	return value, files, warnings, err
}

func validateAgentPluginsMetadata(fields map[string]any) ([]string, error) {
	var warnings []string
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		value := fields[field]
		switch field {
		case "$schema", "name":
		case "version", "description", "homepage", "repository", "license":
			if _, ok := value.(string); !ok {
				return nil, fmt.Errorf("plugin.json %s must be a string", field)
			}
		case "author":
			author, ok := value.(map[string]any)
			if !ok {
				return nil, errors.New("plugin.json author must be an object")
			}
			for key, entry := range author {
				if _, ok := entry.(string); !ok || key != "name" && key != "email" && key != "url" {
					return nil, errors.New("plugin.json author allows only name, email and url strings")
				}
			}
		case "keywords":
			keywords, ok := value.([]any)
			if !ok || slices.ContainsFunc(keywords, func(keyword any) bool {
				_, ok := keyword.(string)
				return !ok
			}) {
				return nil, errors.New("plugin.json keywords must be an array of strings")
			}
		case "extensions":
			if _, ok := value.(map[string]any); !ok {
				warnings = append(warnings, "plugin.json extensions must be an object and was ignored")
			}
		default:
			warnings = append(warnings, "plugin.json ignored unknown field "+diagnostic.Token(field))
		}
	}
	return warnings, nil
}

func discoverAgentPluginsSkills(packageFS fs.FS) ([]SkillArtifact, []string, error) {
	root, err := fs.ReadDir(packageFS, ".")
	if err != nil {
		return nil, nil, fmt.Errorf("inspect plugin root: %w", diagnostic.PathCause(err))
	}
	if !slices.ContainsFunc(root, func(entry fs.DirEntry) bool {
		return entry.Name() == "skills" && entry.IsDir()
	}) {
		return nil, nil, nil
	}
	entries, err := fs.ReadDir(packageFS, "skills")
	if err != nil {
		return nil, nil, fmt.Errorf("read skills directory: %w", diagnostic.PathCause(err))
	}
	var skills []SkillArtifact
	var warnings []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		directory := path.Join("skills", entry.Name())
		children, err := fs.ReadDir(packageFS, directory)
		if err != nil {
			return nil, nil, fmt.Errorf("read skill directory %s: %w", diagnostic.Token(directory), diagnostic.PathCause(err))
		}
		if !slices.ContainsFunc(children, func(child fs.DirEntry) bool {
			return child.Name() == "SKILL.md" && child.Type().IsRegular()
		}) {
			continue
		}
		filename := path.Join(directory, "SKILL.md")
		data, err := fs.ReadFile(packageFS, filename)
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", diagnostic.Token(filename), diagnostic.PathCause(err))
		}
		if !validAgentPluginsSkill(data, entry.Name()) {
			warnings = append(warnings, "ignored "+diagnostic.Token(filename)+" with invalid Agent Skills frontmatter")
			continue
		}
		if err := validateSkillTreeFS(packageFS, directory); err != nil {
			return nil, nil, err
		}
		skills = append(skills, SkillArtifact{ID: entry.Name(), Path: directory})
	}
	return skills, warnings, nil
}

func validAgentPluginsSkill(data []byte, folder string) bool {
	if len(folder) > 64 || !agentPluginsSkillName.MatchString(folder) || !utf8.Valid(data) {
		return false
	}
	first, rest, _ := bytes.Cut(data, []byte("\n"))
	if string(bytes.TrimSuffix(first, []byte("\r"))) != "---" {
		return false
	}
	for before := rest; len(rest) > 0; {
		line, after, _ := bytes.Cut(rest, []byte("\n"))
		if string(bytes.TrimSuffix(line, []byte("\r"))) == "---" {
			var fields map[string]any
			if err := yaml.Unmarshal(before[:len(before)-len(rest)], &fields); err != nil {
				return false
			}
			name, _ := fields["name"].(string)
			description, _ := fields["description"].(string)
			return name == folder && strings.TrimSpace(description) != "" && utf8.RuneCountInString(description) <= 1024
		}
		rest = after
	}
	return false
}
