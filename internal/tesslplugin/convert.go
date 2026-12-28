package tesslplugin

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/gitpattern"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// PrivateDestination is the destination repository visibility already read
// from the GitHub provider. private: true is honored only when Repository is
// the resolved destination and Visibility is exactly "private" or "internal".
// The migration service sets it after that read. It is not a command flag.
type PrivateDestination struct {
	Repository string
	Visibility string
	// Guidance is the caller's fixed remedy when Visibility could not be read.
	// Each line holds one cause or fix.
	Guidance string
}

// Options configures producer conversion of one Tessl plugin package.
type Options struct {
	PackageRoot        string
	Repository         string
	DryRun             bool
	PrivateDestination PrivateDestination
}

// Convert maps Tessl plugin manifests onto agent-plugin.yaml.
func Convert(opts Options) (report Report, err error) {
	report = newReport(opts.DryRun)
	root, err := os.OpenRoot(opts.PackageRoot)
	if err != nil {
		cause := fmt.Errorf("open package root %s: %w", opts.PackageRoot, err)
		if errors.Is(err, fs.ErrNotExist) {
			return report, &InputError{
				Code:   "package_directory_not_found",
				Field:  opts.PackageRoot,
				Remedy: "pass the path to an existing Tessl package directory and repeat the original producer migration with the same arguments",
				cause:  cause,
			}
		}
		return report, cause
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close package root %s: %w", opts.PackageRoot, closeErr))
		}
	}()

	value, report, err := MapRoot(root, opts, "", "")
	if err != nil {
		return report, err
	}
	rendered, err := renderManifest(value)
	if err != nil {
		return report, err
	}
	wrote, err := writeManifest(root, rendered, opts.DryRun)
	if err != nil {
		return report, err
	}

	report.ReportVersion = reportVersion
	report.Wrote = wrote
	report.Manifest = manifest.Filename
	report.Artifacts = reportArtifacts(value)
	sortReport(&report)
	return report, nil
}

func buildManifest(root *os.Root, sources Sources, opts Options, targetRepository, targetVersion string) (manifest.Manifest, Report, error) {
	report := newReport(opts.DryRun)
	name, version, description, repository, homepage, license, author, _, rulesSpec, skillsSpec := identityFrom(sources)
	report.Package = name
	report.Version = version
	if sources.Plugin != nil {
		report.SourceManifest = pluginManifest
	} else {
		report.SourceManifest = tileManifestName
	}

	sourceName := name
	name, version, resolvedRepo, err := resolveDestination(name, version, repository, opts.Repository, targetRepository, targetVersion)
	if err != nil {
		return manifest.Manifest{}, report, err
	}
	report.Package, report.Version = name, version
	var findings []error
	if privateTrue(sources.Plugin, sources.Tile) {
		if lines := privateRefusal(resolvedRepo, opts.PrivateDestination); lines != nil {
			args := make([]any, len(lines))
			for i, line := range lines {
				args[i] = line
			}
			findings = append(findings, conversionError(CodeUnmappedField, "private", strings.TrimSuffix(strings.Repeat("%s\n", len(lines)), "\n"), args...))
		}
	}
	appendProvenance(&report, homepage, license, author)

	rulePaths, err := expandRules(root, rulesSpec)
	if err != nil {
		return manifest.Manifest{}, report, err
	}
	skillPaths, err := expandSkills(root, skillsSpec)
	if err != nil {
		return manifest.Manifest{}, report, err
	}
	assignIDs(rulePaths, tilePathIndex(sources, false))
	assignIDs(skillPaths, tilePathIndex(sources, true))
	appendKeyLossy(&report, rulePaths, skillPaths)

	rules, lossy, notes, err := convertRules(root, rulePaths)
	if err != nil {
		if len(ManualMigrationErrors(err)) == 0 {
			return manifest.Manifest{}, report, err
		}
		findings = append(findings, err)
	}
	report.Lossy = append(report.Lossy, lossy...)
	report.Notes = append(report.Notes, notes...)

	var plugin *PluginManifest
	if sources.Plugin != nil {
		plugin = sources.Plugin
	}
	mapped, err := mapPluginHooks(plugin)
	if err != nil {
		if len(ManualMigrationErrors(err)) == 0 {
			return manifest.Manifest{}, report, err
		}
		findings = append(findings, err)
	}

	ignored, tesslNotes, err := collectIgnoreAndNotes(root)
	if err != nil {
		return manifest.Manifest{}, report, err
	}
	report.Ignored = ignored
	report.Notes = append(report.Notes, tesslNotes...)

	value := manifest.Manifest{
		SchemaVersion: manifest.SchemaVersionV1,
		Name:          name,
		Version:       version,
		Description:   description,
		// The Tessl name is the identity a consumer installed this package
		// under, so the package's own `.tessl/plugins/<identity>/...`
		// references can be resolved after publication. resolvedRepo binds
		// Name to the GitHub repository, which a package hosted under a
		// different repository name would otherwise lose.
		Source: manifest.Source{Repository: resolvedRepo, TesslIdentity: sourceName},
		Artifacts: manifest.Artifacts{
			Rules:  rules,
			Skills: convertSkills(skillPaths),
			Hooks:  assignHookIDs(mapped),
		},
	}
	value.SchemaVersion = hookSchemaVersion(value)
	return value, report, errors.Join(findings...)
}

func identityFrom(sources Sources) (name, version, description, repository, homepage, license string, author *Author, private *bool, rules, skills PathSpec) {
	if sources.Plugin != nil {
		plugin := sources.Plugin
		if sources.Tile == nil {
			return plugin.Name, plugin.Version, plugin.Description, plugin.Repository, plugin.Homepage, plugin.License, plugin.Author, plugin.Private, plugin.Rules, plugin.Skills
		}
		tile := sources.Tile
		return firstDeclared(plugin.Name, tile.Name),
			firstDeclared(plugin.Version, tile.Version),
			firstDeclared(plugin.Description, tile.Summary),
			firstDeclared(plugin.Repository, tile.Repository),
			firstDeclared(plugin.Homepage, tile.Homepage),
			firstDeclared(plugin.License, tile.License),
			mergeAuthors(plugin.Author, tile.Author),
			plugin.Private, plugin.Rules, plugin.Skills
	}
	tile := sources.Tile
	return tile.Name, tile.Version, tile.Summary, tile.Repository, tile.Homepage, tile.License, tile.Author, tile.Private, tile.Rules, tile.Skills
}

func firstDeclared(primary, secondary string) string {
	if primary != "" {
		return primary
	}
	return secondary
}

func mergeAuthors(plugin, tile *Author) *Author {
	if plugin == nil {
		return tile
	}
	if tile == nil {
		return plugin
	}
	return &Author{
		Name:  firstDeclared(plugin.Name, tile.Name),
		Email: firstDeclared(plugin.Email, tile.Email),
		URL:   firstDeclared(plugin.URL, tile.URL),
	}
}

// InspectPrivateDestination reads one package and reports whether private: true
// is set and which repository conversion would publish. It does not write.
// An error means the caller must not treat the package as a verified destination.
func InspectPrivateDestination(packageRoot, repositoryFlag, targetRepository, targetVersion string) (repository string, private bool, err error) {
	root, err := os.OpenRoot(packageRoot)
	if err != nil {
		return "", false, err
	}
	defer func() {
		if closeErr := root.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close package root %s: %w", packageRoot, closeErr))
		}
	}()
	sources, err := ReadRoot(root)
	if err != nil {
		return "", false, err
	}
	if err := checkAmbiguous(root, sources); err != nil {
		return "", false, err
	}
	name, version, _, declared, _, _, _, _, _, _ := identityFrom(sources)
	_, _, resolved, err := resolveDestination(name, version, declared, repositoryFlag, targetRepository, targetVersion)
	if err != nil {
		return "", false, err
	}
	return resolved, privateTrue(sources.Plugin, sources.Tile), nil
}

func resolveDestination(name, version, repository, repositoryFlag, targetRepository, targetVersion string) (string, string, string, error) {
	if targetRepository != "" {
		name = strings.TrimPrefix(targetRepository, "https://github.com/")
		repository = targetRepository
		if targetVersion != "" {
			version = targetVersion
		}
	}
	resolved, err := resolveRepository(repository, repositoryFlag, name)
	if err != nil {
		return "", "", "", err
	}
	return name, version, resolved, nil
}

// privateRefusal returns the refusal's lines, or none when private is honored.
func privateRefusal(repository string, destination PrivateDestination) []string {
	guidance := "confirm the repository is private or internal on GitHub, then retry"
	if destination.Repository == repository {
		switch destination.Visibility {
		case "private", "internal":
			return nil
		case "public":
			return []string{fmt.Sprintf("private: true cannot be honored for public repository %s", diagnostic.Token(repository)), "set private to false or publish from a private or internal repository"}
		}
		if destination.Guidance != "" {
			guidance = destination.Guidance
		}
	}
	return append([]string{fmt.Sprintf("private: true cannot be honored because visibility of %s could not be read", diagnostic.Token(repository))}, strings.Split(guidance, "\n")...)
}

func resolveRepository(declared, flag, name string) (string, error) {
	repository := declared
	if repository == "" {
		repository = flag
	}
	if repository == "" {
		return "", conversionError(string(manifest.CodeRequired), "source.repository",
			"source.repository is required\npass --repository https://github.com/<owner>/<package> rather than guessing from %q", name)
	}
	want := "https://github.com/" + name
	if repository != want {
		return "", conversionError(string(manifest.CodeInvalidSource), "source.repository",
			"repository %q must equal %s\nnever synthesize it from the Tessl name", repository, want)
	}
	return repository, nil
}

func appendProvenance(report *Report, homepage, license string, author *Author) {
	if homepage != "" {
		report.Lossy = append(report.Lossy, LossyItem{Field: "homepage", Value: homepage, Reason: "provenance"})
	}
	if license != "" {
		report.Lossy = append(report.Lossy, LossyItem{Field: "license", Value: license, Reason: "provenance"})
	}
	if author == nil {
		return
	}
	if author.Name != "" {
		report.Lossy = append(report.Lossy, LossyItem{Field: "author.name", Value: author.Name, Reason: "provenance"})
	}
	if author.Email != "" {
		report.Lossy = append(report.Lossy, LossyItem{Field: "author.email", Value: author.Email, Reason: "provenance"})
	}
	if author.URL != "" {
		report.Lossy = append(report.Lossy, LossyItem{Field: "author.url", Value: author.URL, Reason: "provenance"})
	}
}

func tilePathIndex(sources Sources, skills bool) map[string]string {
	if sources.Tile == nil {
		return nil
	}
	spec := sources.Tile.Rules
	if skills {
		spec = sources.Tile.Skills
	}
	index := make(map[string]string, len(spec.Named)+len(spec.List))
	for _, named := range spec.Named {
		relative := named.Path
		if skills {
			relative = skillDirectory(relative)
		}
		index[relative] = named.ID
	}
	return index
}

func assignIDs(paths []NamedPath, tileKeys map[string]string) {
	for index, named := range paths {
		if named.ID != "" {
			continue
		}
		if id, ok := tileKeys[named.Path]; ok {
			paths[index].ID = id
			continue
		}
		paths[index].ID = basenameID(named.Path)
	}
}

func appendKeyLossy(report *Report, rules, skills []NamedPath) {
	for _, named := range rules {
		if base := basenameID(named.Path); named.ID != "" && named.ID != base {
			report.Lossy = append(report.Lossy, LossyItem{ID: named.ID, Kind: "rule", Field: named.Path, Value: named.ID, Reason: "tile-key"})
		}
	}
	for _, named := range skills {
		if base := basenameID(named.Path); named.ID != "" && named.ID != base {
			report.Lossy = append(report.Lossy, LossyItem{ID: named.ID, Kind: "skill", Field: named.Path, Value: named.ID, Reason: "tile-key"})
		}
	}
}

func convertRules(root *os.Root, paths []NamedPath) ([]manifest.RuleArtifact, []LossyItem, []NoteItem, error) {
	rules := make([]manifest.RuleArtifact, 0, len(paths))
	var lossy []LossyItem
	var notes []NoteItem
	var findings []error
	for _, named := range paths {
		content, err := root.ReadFile(named.Path)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("read %s: %w", named.Path, err)
		}
		activation, err := activationFromRuleFile(named.Path, content)
		if err != nil {
			if len(ManualMigrationErrors(err)) == 0 {
				return nil, nil, nil, err
			}
			findings = append(findings, err)
			continue
		}
		for index := range activation.Lossy {
			activation.Lossy[index].ID = named.ID
			activation.Lossy[index].Kind = "rule"
		}
		lossy = append(lossy, activation.Lossy...)
		for _, pattern := range activation.Activation.Paths {
			if tesslOnlyGlob(pattern) {
				notes = append(notes, NoteItem{Path: named.Path, Reason: "activation-glob-tessl-only:" + pattern})
			}
		}
		rules = append(rules, manifest.RuleArtifact{ID: named.ID, Path: named.Path, Activation: activation.Activation})
	}
	return rules, lossy, notes, errors.Join(findings...)
}

func convertSkills(paths []NamedPath) []manifest.SkillArtifact {
	skills := make([]manifest.SkillArtifact, 0, len(paths))
	for _, named := range paths {
		skills = append(skills, manifest.SkillArtifact{ID: named.ID, Path: named.Path})
	}
	return skills
}

func assignHookIDs(hooks []mappedHook) []manifest.HookArtifact {
	counts := make(map[string]int, len(hooks))
	for _, hook := range hooks {
		counts[hookBasename(hook.Path)]++
	}
	result := make([]manifest.HookArtifact, 0, len(hooks))
	for _, hook := range hooks {
		id := hookBasename(hook.Path)
		if counts[id] > 1 {
			id = id + "-" + string(hook.Event)
		}
		args := hook.Args
		if len(args) == 0 {
			args = nil
		}
		result = append(result, manifest.HookArtifact{ID: id, Event: hook.Event, Path: hook.Path, Args: args, Tool: hook.Tool})
	}
	return result
}

func tesslOnlyGlob(pattern string) bool {
	switch pattern {
	case ".tessl-plugin/plugin.json", ".tesslignore", ".tileignore", "tile.json":
		return true
	default:
		return false
	}
}

func collectIgnoreAndNotes(root *os.Root) ([]IgnoredItem, []NoteItem, error) {
	ignored := []IgnoredItem{}
	var notes []NoteItem
	tesslLines, err := readIgnoreLines(root, ".tesslignore")
	if err != nil {
		return nil, nil, err
	}
	for _, line := range tesslLines {
		ignored = append(ignored, IgnoredItem{Path: line, Reason: "tesslignore"})
	}
	tileLines, err := readIgnoreLines(root, ".tileignore")
	if err != nil {
		return nil, nil, err
	}
	for _, line := range tileLines {
		ignored = append(ignored, IgnoredItem{Path: line, Reason: "tileignore"})
	}
	present, err := rootFileExists(root, "tessl-package.json")
	if err != nil {
		return nil, nil, err
	}
	if present {
		notes = append(notes, NoteItem{Path: "tessl-package.json", Reason: "install-time-state"})
	}
	return ignored, notes, nil
}

func readIgnoreLines(root *os.Root, relative string) ([]string, error) {
	data, err := root.ReadFile(relative)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", relative, err)
	}
	var lines []string
	for _, raw := range bytes.Split(data, []byte("\n")) {
		// Git keeps leading spaces in a pattern, so only its own trailing trim applies.
		line := gitpattern.TrimTrailingSpaces(strings.TrimSuffix(string(raw), "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
	}
	return lines, nil
}

func rootFileExists(root *os.Root, relative string) (bool, error) {
	_, err := root.ReadFile(relative)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read %s: %w", relative, err)
	}
	return true, nil
}

func rejectUnpublishable(files []string) error {
	for _, relative := range files {
		for _, segment := range strings.Split(relative, "/") {
			switch segment {
			case "__pycache__", "node_modules", ".git", ".DS_Store":
				return conversionError(CodeUnpublishableContent, relative,
					"published path %s contains unpublishable segment %q\nrename or remove it before converting", relative, segment)
			}
		}
		if strings.HasSuffix(relative, ".pyc") || strings.HasSuffix(relative, ".pyo") {
			return conversionError(CodeUnpublishableContent, relative,
				"published path %s has a bytecode suffix\nrename or remove it before converting", relative)
		}
	}
	return nil
}

func validateConverted(packageRoot *os.Root, value manifest.Manifest) error {
	err := manifest.ValidateFS(packageRoot.FS(), value)
	if err == nil {
		return nil
	}
	var issues *manifest.ValidationErrors
	if !errors.As(err, &issues) {
		return err
	}
	filtered := make([]manifest.ValidationError, 0, len(issues.Issues))
	for _, issue := range issues.Issues {
		if issue.Field == manifest.Filename && issue.Code == manifest.CodePathNotFound {
			continue
		}
		filtered = append(filtered, issue)
	}
	if len(filtered) == 0 {
		return nil
	}
	return wrapValidation(&manifest.ValidationErrors{Issues: filtered})
}

func wrapValidation(err error) error {
	var issues *manifest.ValidationErrors
	if errors.As(err, &issues) && len(issues.Issues) != 0 {
		first := issues.Issues[0]
		return conversionError(string(first.Code), first.Field, "%s", issues.Error())
	}
	return err
}

func checkAmbiguous(root *os.Root, sources Sources) error {
	if sources.Plugin == nil || sources.Tile == nil {
		return nil
	}
	plugin, tile := sources.Plugin, sources.Tile
	pluginAuthorName, pluginAuthorEmail, pluginAuthorURL := authorValues(plugin.Author)
	tileAuthorName, tileAuthorEmail, tileAuthorURL := authorValues(tile.Author)
	for _, pair := range []struct {
		field  string
		plugin string
		tile   string
	}{
		{field: "name", plugin: plugin.Name, tile: tile.Name},
		{field: "version", plugin: plugin.Version, tile: tile.Version},
		{field: "description", plugin: plugin.Description, tile: tile.Summary},
		{field: "repository", plugin: plugin.Repository, tile: tile.Repository},
		{field: "homepage", plugin: plugin.Homepage, tile: tile.Homepage},
		{field: "license", plugin: plugin.License, tile: tile.License},
		{field: "author.name", plugin: pluginAuthorName, tile: tileAuthorName},
		{field: "author.email", plugin: pluginAuthorEmail, tile: tileAuthorEmail},
		{field: "author.url", plugin: pluginAuthorURL, tile: tileAuthorURL},
	} {
		if pair.plugin != "" && pair.tile != "" && pair.plugin != pair.tile {
			return conversionError(CodeAmbiguousManifest, pair.field,
				"plugin.json %s disagrees with tile.json %s\nmake them match or keep one manifest", pair.field, pair.field)
		}
	}
	if plugin.Private != nil && tile.Private != nil && *plugin.Private != *tile.Private {
		return conversionError(CodeAmbiguousManifest, "private",
			"plugin.json private disagrees with tile.json private\nmake them match or keep one manifest")
	}
	pluginRules, err := comparableRulePaths(root, plugin.Rules)
	if err != nil {
		return err
	}
	tileRules, err := comparableRulePaths(root, tile.Rules)
	if err != nil {
		return err
	}
	if err := comparePathSets("rules", pluginRules, tileRules); err != nil {
		return err
	}
	pluginSkills, err := comparableSkillPaths(root, plugin.Skills)
	if err != nil {
		return err
	}
	tileSkills, err := comparableSkillPaths(root, tile.Skills)
	if err != nil {
		return err
	}
	if err := comparePathSets("skills", pluginSkills, tileSkills); err != nil {
		return err
	}
	return nil
}

func authorValues(author *Author) (name, email, url string) {
	if author == nil {
		return "", "", ""
	}
	return author.Name, author.Email, author.URL
}

func comparableRulePaths(root *os.Root, spec PathSpec) ([]string, error) {
	switch spec.Kind {
	case PathSpecEmpty:
		return []string{}, nil
	case PathSpecDirectory:
		expanded, err := expandRules(root, spec)
		if err != nil {
			return nil, err
		}
		return namedPaths(expanded), nil
	default:
		return declaredRulePaths(spec), nil
	}
}

func comparableSkillPaths(root *os.Root, spec PathSpec) ([]string, error) {
	switch spec.Kind {
	case PathSpecEmpty:
		return []string{}, nil
	case PathSpecDirectory:
		expanded, err := expandSkills(root, spec)
		if err != nil {
			return nil, err
		}
		return namedPaths(expanded), nil
	default:
		return declaredSkillPaths(spec), nil
	}
}

func namedPaths(paths []NamedPath) []string {
	result := make([]string, 0, len(paths))
	for _, named := range paths {
		result = append(result, named.Path)
	}
	return result
}

func declaredRulePaths(spec PathSpec) []string {
	switch spec.Kind {
	case PathSpecList:
		return append([]string(nil), spec.List...)
	case PathSpecNamed:
		paths := make([]string, 0, len(spec.Named))
		for _, named := range spec.Named {
			paths = append(paths, named.Path)
		}
		return paths
	default:
		return []string{}
	}
}

func declaredSkillPaths(spec PathSpec) []string {
	switch spec.Kind {
	case PathSpecList:
		return append([]string(nil), spec.List...)
	case PathSpecNamed:
		paths := make([]string, 0, len(spec.Named))
		for _, named := range spec.Named {
			paths = append(paths, skillDirectory(named.Path))
		}
		return paths
	default:
		return []string{}
	}
}

func privateTrue(plugin *PluginManifest, tile *TileManifest) bool {
	if plugin != nil && isPrivateTrue(plugin.Private) {
		return true
	}
	if tile != nil && isPrivateTrue(tile.Private) {
		return true
	}
	return false
}

func isPrivateTrue(value *bool) bool {
	return value != nil && *value
}

func comparePathSets(field string, pluginPaths, tilePaths []string) error {
	if len(pluginPaths) == 0 && len(tilePaths) == 0 {
		return nil
	}
	pluginSet := make(map[string]struct{}, len(pluginPaths))
	for _, relative := range pluginPaths {
		pluginSet[relative] = struct{}{}
	}
	tileSet := make(map[string]struct{}, len(tilePaths))
	for _, relative := range tilePaths {
		tileSet[relative] = struct{}{}
	}
	if len(pluginPaths) == 0 || len(tilePaths) == 0 || len(pluginSet) != len(tileSet) {
		return conversionError(CodeAmbiguousManifest, field,
			"plugin.json %s paths disagree with tile.json\nmake them match or keep one manifest", field)
	}
	for relative := range pluginSet {
		if _, ok := tileSet[relative]; !ok {
			return conversionError(CodeAmbiguousManifest, field,
				"plugin.json %s path %q is missing from tile.json\nmake them match or keep one manifest", field, relative)
		}
	}
	return nil
}
