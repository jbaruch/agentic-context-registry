package realizeapp

import (
	"bytes"
	"errors"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"go.yaml.in/yaml/v4"
)

// ErrGrokSkillCollision marks a refusal of a selection with Grok: two skills
// Grok would load under one name.
var ErrGrokSkillCollision = errors.New("Grok skill name collision")

// Grok names a skill by its descriptor, so two declared skills with one name
// collide even in distinct native directories.
func planGrokSkills(packages []adapter.Package, layout adapter.SkillLayout) error {
	groups := map[string][]string{}
	for _, pkg := range packages {
		for _, skill := range pkg.Manifest.Artifacts.Skills {
			dir, err := adapter.NativeArtifactName(pkg.Source, skill.ID)
			if err != nil {
				return err
			}
			descriptor, err := adapter.ReadPackageFile(pkg, path.Join(skill.Path, "SKILL.md"))
			if err != nil {
				return err
			}
			name, err := grokSkillName(path.Join(adapter.GrokSkillsRoot, dir, "SKILL.md"), descriptor.Content)
			if err != nil {
				return err
			}
			groups[name] = append(groups[name], dir)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		if group := groups[name]; len(group) > 1 {
			slices.Sort(group)
			return cli.Error{Code: "realization_failed", ExitCode: cli.ExitOperational, Cause: ErrGrokSkillCollision, Actionable: true}.WithMessage("Grok loads both %s and %s as %q from %s. Select packages with distinct skill names or rename one of the declared skills.", group[0], group[1], name, layout.Tree("grok"))
		}
	}
	// Grok discovers nested SKILL.md files as independent skills too.
	files, err := adapter.ProjectSkillFiles(packages, layout.Tree("grok"))
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, file := range files {
		// Any capitalization is a skill once it lands on a case-insensitive disk.
		if !strings.EqualFold(path.Base(file.Target), "SKILL.md") {
			continue
		}
		name, err := grokSkillName(file.Target, file.Content)
		if err != nil {
			return err
		}
		if prior := names[name]; prior != "" && prior != file.Target {
			return cli.Error{Code: "realization_failed", ExitCode: cli.ExitOperational, Cause: ErrGrokSkillCollision, Actionable: true}.WithMessage("Grok discovers both %s and %s as %q. Give the descriptors distinct names or rename the nested SKILL.md template.", prior, file.Target, name)
		}
		names[name] = file.Target
	}
	return nil
}

var grokFieldName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
var grokMappingSeparator = regexp.MustCompile(`:[ \t]`)
var grokHintArguments = regexp.MustCompile(`^\[[^\[\]]+\](?:[ \t]+\[[^\[\]]+\])+(?:[ \t]+#[^\r\n]*)?$`)
var grokSkillSeparators = regexp.MustCompile(`[^a-z0-9]+`)

// Grok accepts plain text containing mapping separators and bracketed
// argument hints. Quote those values for YAML without changing the file.
func grokMetadataLine(line []byte) []byte {
	key, value, found := bytes.Cut(line, []byte(":"))
	if !found || !grokFieldName.Match(key) || string(key) == "name" || len(value) == 0 || value[0] != ' ' && value[0] != '\t' {
		return line
	}
	value = bytes.TrimSpace(value)
	if string(key) != "argument-hint" || !grokHintArguments.Match(value) {
		if !grokMappingSeparator.Match(value) {
			return line
		}
		// Keep quoted, structured and tagged YAML intact. Only plain
		// scalars become text when the mapping separators are masked.
		var probe yaml.Node
		if err := yaml.Unmarshal(grokMappingSeparator.ReplaceAllLiteral(value, []byte("꞉ ")), &probe); err != nil ||
			len(probe.Content) != 1 || probe.Content[0].Kind != yaml.ScalarNode || probe.Content[0].Style != 0 {
			return line
		}
	}
	return []byte(string(key) + ": " + strconv.Quote(string(value)))
}

var grokHeaderEnd = regexp.MustCompile(`(?m)^---[\t\p{Zs}]*\r?$`)

func grokMetadataName(header []byte) (string, error) {
	end := grokHeaderEnd.FindIndex(header)
	if end == nil {
		return "", errors.New("frontmatter has no closing marker")
	}
	header = header[:end[0]]
	var metadata struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal(header, &metadata); err != nil {
		var document bytes.Buffer
		for line := range bytes.Lines(header) {
			document.Write(grokMetadataLine(bytes.TrimRight(line, "\r\n")))
			document.WriteByte('\n')
		}
		if err := yaml.Unmarshal(document.Bytes(), &metadata); err != nil {
			return "", err
		}
	}
	return metadata.Name, nil
}

func grokSkillName(filename string, content []byte) (string, error) {
	normalize := func(value string) string {
		return strings.Trim(grokSkillSeparators.ReplaceAllString(strings.ToLower(value), "-"), "-")
	}
	// Grok ignores space before the header and after either marker.
	first, header, _ := bytes.Cut(bytes.TrimSpace(content), []byte("\n"))
	if bytes.Equal(bytes.TrimSpace(first), []byte("---")) {
		name, err := grokMetadataName(header)
		if err != nil {
			return "", cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Cause: err, Actionable: true}.WithMessage("cannot verify Grok skill name in %s: %v; correct the YAML frontmatter and retry", filename, err)
		}
		if normalized := normalize(name); normalized != "" && len(normalized) <= 64 {
			return normalized, nil
		}
	}
	return normalize(path.Base(path.Dir(filename))), nil
}
