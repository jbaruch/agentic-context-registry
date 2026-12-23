package tesslplugin

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"go.yaml.in/yaml/v4"
)

// RegistryManifest maps the validated archive files without converting or
// writing the source tree. Only rules and complete skill trees are supported.
func RegistryManifest(packageRoot, identity, version string, files []string) (_ manifest.Manifest, err error) {
	root, err := os.OpenRoot(packageRoot)
	if err != nil {
		return manifest.Manifest{}, diagnostic.WithAdvice(fmt.Errorf("open staged Tessl package: %w", err), "check temporary storage and retry")
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	for _, file := range files {
		for _, reserved := range []string{pluginManifestRel, tileManifestName, manifest.Filename} {
			if file != reserved && manifest.PortableComponentKey(file) == manifest.PortableComponentKey(reserved) {
				return manifest.Manifest{}, diagnostic.WithAdvice(fmt.Errorf("Tessl archive path %s aliases %s", cli.DiagnosticToken(file), cli.DiagnosticToken(reserved)), "publish it at the exact canonical path")
			}
		}
	}
	sources, err := ReadRoot(root)
	if err != nil {
		return manifest.Manifest{}, err
	}
	if slices.Contains(files, manifest.Filename) {
		return manifest.Manifest{}, diagnostic.WithAdvice(errors.New("authored agent-plugin.yaml is not supported in a Tessl registry package"), "install its ACR distribution directly")
	}
	if plugin := sources.Plugin; plugin != nil {
		if plugin.Name != identity || plugin.Version != version || !slices.Contains(files, pluginManifestRel) {
			return manifest.Manifest{}, errors.New("archived .tessl-plugin/plugin.json must have the exact requested name, version, and path")
		}
		if len(plugin.Hooks) != 0 || len(plugin.NativeHooks) != 0 {
			return manifest.Manifest{}, diagnostic.WithAdvice(errors.New("Tessl registry hooks and nativeHooks are not supported"), "select a rules-and-skills publication")
		}
		if slices.Contains(files, ".mcp.json") {
			return manifest.Manifest{}, diagnostic.WithAdvice(errors.New("bundled Tessl MCP servers are not supported"), "select a rules-and-skills publication")
		}
	}
	if tile := sources.Tile; tile != nil {
		if tile.Name != identity || tile.Version != version || !slices.Contains(files, tileManifestName) {
			return manifest.Manifest{}, errors.New("archived tile.json must have the exact requested name, version, and path")
		}
	}
	if privateTrue(sources.Plugin, sources.Tile) {
		return manifest.Manifest{}, diagnostic.WithAdvice(errors.New("private Tessl registry packages are not supported"), "choose a public publication")
	}
	if err := normalizeRegistryPaths(sources); err != nil {
		return manifest.Manifest{}, err
	}
	if plugin := sources.Plugin; plugin != nil {
		discoverRegistryArtifacts(plugin, files)
	}
	if err := checkAmbiguous(root, sources); err != nil {
		return manifest.Manifest{}, err
	}
	_, _, description, _, _, _, _, _, ruleSpec, skillSpec := identityFrom(sources)
	rules, err := expandRules(root, ruleSpec)
	if err != nil {
		return manifest.Manifest{}, err
	}
	skills, err := expandSkills(root, skillSpec)
	if err != nil {
		return manifest.Manifest{}, err
	}
	if ruleSpec.Kind == PathSpecDirectory && len(rules) == 0 || skillSpec.Kind == PathSpecDirectory && len(skills) == 0 {
		return manifest.Manifest{}, diagnostic.WithAdvice(errors.New("declared Tessl rule or skill directory has no artifacts"), "publish the complete directory")
	}
	if len(rules)+len(skills) == 0 {
		return manifest.Manifest{}, errors.New("Tessl registry packages must contain a supported rule or skill")
	}
	for index := range skills {
		skills[index].Path = skillDirectory(skills[index].Path)
		if !slices.Contains(files, path.Join(skills[index].Path, "SKILL.md")) {
			return manifest.Manifest{}, diagnostic.WithAdvice(fmt.Errorf("Tessl skill %s needs an exact SKILL.md path in the archive", cli.DiagnosticToken(skills[index].Path)), "publish the complete skill")
		}
	}
	assignIDs(rules, tilePathIndex(sources, false))
	assignIDs(skills, tilePathIndex(sources, true))
	value := manifest.Manifest{
		SchemaVersion: manifest.SchemaVersionV1,
		Name:          identity,
		Version:       version,
		Description:   description,
		Source:        manifest.Source{TesslIdentity: identity},
	}
	for _, rule := range rules {
		if !slices.Contains(files, rule.Path) {
			return manifest.Manifest{}, diagnostic.WithAdvice(fmt.Errorf("Tessl rule %s is missing at its exact archive path", cli.DiagnosticToken(rule.Path)), "publish the complete rule")
		}
		activation, err := registryRuleActivation(root, rule.Path)
		if err != nil {
			return manifest.Manifest{}, err
		}
		value.Artifacts.Rules = append(value.Artifacts.Rules, manifest.RuleArtifact{ID: rule.ID, Path: rule.Path, Activation: activation})
	}
	value.Artifacts.Skills = convertSkills(skills)
	if err := manifest.ValidateArtifacts(root.FS(), value); err != nil {
		return manifest.Manifest{}, manifest.ConsumerError(err)
	}
	return value, nil
}

func normalizeRegistryPaths(sources Sources) error {
	var specs []*PathSpec
	if sources.Plugin != nil {
		specs = append(specs, &sources.Plugin.Rules, &sources.Plugin.Skills)
	}
	if sources.Tile != nil {
		specs = append(specs, &sources.Tile.Rules, &sources.Tile.Skills)
	}
	for _, spec := range specs {
		// Only manifest declarations permit a leading ./; archive names
		// were checked verbatim before extraction.
		var paths []string
		for i, relative := range spec.List {
			spec.List[i] = strings.TrimPrefix(relative, "./")
			paths = append(paths, spec.List[i])
		}
		for i, named := range spec.Named {
			spec.Named[i].Path = strings.TrimPrefix(named.Path, "./")
			paths = append(paths, spec.Named[i].Path)
		}
		if spec.Kind == PathSpecDirectory {
			spec.Directory = strings.TrimPrefix(spec.Directory, "./")
			paths = append(paths, strings.TrimSuffix(spec.Directory, "/"))
		}
		if err := manifest.ValidateDistributionPaths(paths); err != nil {
			return manifest.ConsumerError(err)
		}
	}
	return nil
}

func discoverRegistryArtifacts(plugin *PluginManifest, files []string) {
	if plugin.Rules.Kind == PathSpecEmpty {
		plugin.Rules.Kind = PathSpecList
		for _, file := range files {
			if path.Dir(file) == "rules" && strings.HasSuffix(file, ".md") {
				plugin.Rules.List = append(plugin.Rules.List, file)
			}
		}
	}
	if plugin.Skills.Kind == PathSpecEmpty {
		plugin.Skills.Kind = PathSpecList
		for _, file := range files {
			dir := path.Dir(file)
			if path.Dir(dir) == "skills" && path.Base(file) == "SKILL.md" {
				plugin.Skills.List = append(plugin.Skills.List, dir)
			}
		}
	}
}

func registryRuleActivation(root *os.Root, relative string) (manifest.RuleActivation, error) {
	content, err := root.ReadFile(relative)
	if err != nil {
		return manifest.RuleActivation{}, diagnostic.WithAdvice(fmt.Errorf("read Tessl rule %s: %w", cli.DiagnosticToken(relative), err), "check the package and retry")
	}
	if _, err := adapter.StripLeadingFrontmatter(content); err != nil {
		return manifest.RuleActivation{}, err
	}
	metadata, _, ok := SplitRuleFrontmatter(content)
	if !ok {
		return manifest.RuleActivation{Mode: manifest.ActivationAlways}, nil
	}
	var fields ruleFrontmatter
	decoder := yaml.NewDecoder(bytes.NewReader(metadata))
	decoder.KnownFields(true)
	if decoder.Decode(&fields) != nil {
		return manifest.RuleActivation{}, diagnostic.WithAdvice(fmt.Errorf("Tessl rule %s has unsupported activation metadata", cli.DiagnosticToken(relative)), "use supported rule frontmatter")
	}
	activation, err := activationFromFrontmatter(relative, fields)
	if err != nil {
		return manifest.RuleActivation{}, err
	}
	var scopes int
	for _, scope := range []string{fields.ApplyTo, fields.Globs, fields.Paths} {
		if strings.TrimSpace(scope) != "" {
			scopes++
		}
	}
	if scopes > 1 || slices.ContainsFunc(activation.Lossy, func(item LossyItem) bool { return item.Reason != "description" }) ||
		slices.ContainsFunc(activation.Activation.Paths, tesslOnlyGlob) {
		return manifest.RuleActivation{}, diagnostic.WithAdvice(fmt.Errorf("Tessl rule %s uses activation that ACR cannot preserve", cli.DiagnosticToken(relative)), "publish a rule with portable activation")
	}
	return activation.Activation, nil
}
