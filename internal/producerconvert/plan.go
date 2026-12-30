package producerconvert

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/pythonref"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
	"go.yaml.in/yaml/v4"
	"golang.org/x/mod/semver"
)

// Plan holds a complete delta and private fingerprint-bound source evidence.
// Apply never trusts caller-edited report fields as filesystem operations.
type Plan struct {
	Report                 Report
	root                   string
	rootIgnore             string
	options                Options
	before                 tree
	after                  tree
	changes                []Change
	receipt                []byte
	inputDigest            string
	exampleIndexDigest     string
	absentCheckoutPaths    map[string]bool
	pythonDescriptiveFiles map[string]bool // package-relative source files and target entrypoints
	skillListingFromGit    bool
	upgradeFrom            int
}

const currentReceiptVersion = 4

// receipt is the historical schema 3 wire shape shared by the other versions.
type receipt struct {
	SchemaVersion  int                          `json:"schemaVersion"`
	Options        Options                      `json:"options"`
	SourcePackage  string                       `json:"sourcePackage"`
	SourceVersion  string                       `json:"sourceVersion"`
	Package        string                       `json:"package"`
	Version        string                       `json:"version"`
	PublishedFiles []string                     `json:"publishedFiles"`
	Artifacts      []tesslplugin.ArtifactRecord `json:"artifacts"`
	Source         tree                         `json:"source"`
	Output         tree                         `json:"output"`
}

type receiptV4 struct {
	receipt
	InputDigest string `json:"conversionInputSha256,omitempty"`
}

// Convert plans first; unsupported sources and previews do not change the source.
// private: true stays unmapped because this entry has not verified a destination.
func Convert(options Options) (Report, error) {
	return ConvertHonoring(options, tesslplugin.PrivateDestination{})
}

// ConvertHonoring plans the same conversion after the caller has verified the
// destination repository visibility. The receipt records options only.
func ConvertHonoring(options Options, destination tesslplugin.PrivateDestination) (Report, error) {
	plan, err := prepare(options, destination)
	if err != nil {
		return plan.Report, err
	}
	if options.DryRun || (plan.Report.Current && plan.receipt == nil) {
		return plan.Report, nil
	}
	return plan.Apply()
}

// Prepare determines identity, the exact delta and distribution inventory.
func Prepare(options Options) (Plan, error) {
	return prepare(options, tesslplugin.PrivateDestination{})
}

func prepare(options Options, destination tesslplugin.PrivateDestination) (plan Plan, err error) {
	plan.Report = Report{ReportVersion: 1, DryRun: options.DryRun, Manifest: manifest.Filename, Receipt: ReceiptPath, Changes: []Change{}, Blockers: []Blocker{}, Notes: []string{}, PublishedFiles: []string{}}
	if options.Repository == "" {
		return plan, refuse("invalid_options", "--repository", "clean mode requires an explicit target repository")
	}
	options.Repository = strings.TrimSuffix(options.Repository, ".git")
	boundary, selected, err := repositoryBoundary(options.PackageRoot)
	if err != nil {
		return plan, err
	}
	exclusion := snapshotExclusion(selected)
	const excludedSelectionReason = "installed consumer and reserved paths cannot be selected as authored producers"
	// Only the newly excluded producer paths can have historical selections.
	if exclusion != "" && legacySnapshotExcluded(selected) {
		return plan, refuse("unsafe_path", selected, excludedSelectionReason)
	}
	plan.root = boundary
	plan.Report.RepositoryRoot = boundary
	plan.options = options
	plan.options.PackageRoot = selected
	plan.options.DryRun = false
	plan.options.ConversionInput = ""
	root, err := os.OpenRoot(boundary)
	if err != nil {
		return plan, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if _, err := root.Lstat(transactionPath); err == nil {
		return plan, refuse("transaction_conflict", transactionPath, "another migration or interrupted transaction exists", "inspect its backups before retrying")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return plan, err
	}
	data, receiptInfo, receiptErr := readRegular(root, ReceiptPath)
	if receiptErr != nil {
		if !errors.Is(receiptErr, fs.ErrNotExist) {
			return plan, receiptErr
		}
		if exclusion != "" {
			return plan, refuse("unsafe_path", selected, excludedSelectionReason)
		}
	}
	input, inputDigest, err := readConversionInput(options.ConversionInput, boundary)
	if err != nil {
		return plan, err
	}
	plan.inputDigest = inputDigest
	plan.before, err = snapshot(root, selected, nil)
	if err != nil {
		return plan, err
	}
	rootIgnore, hidden, err := rootGitignore(root, plan.before)
	if err != nil {
		return plan, err
	}
	if hidden {
		plan.block(".gitignore", indexOnlyRootIgnoreReason, indexOnlyRootIgnoreAdvice)
		return plan, plan.blocked()
	}
	plan.rootIgnore = rootIgnore
	if receiptErr == nil {
		return resume(root, plan, fileState{Mode: receiptMode(receiptInfo.Mode()), Content: data}, exclusion != "")
	}
	plan.after = tree{}
	for name, state := range plan.before {
		plan.after[name] = state
	}
	// The enclosing repository is a single distribution boundary. Installed
	// consumers are excluded from this inventory and never counted as producers.
	for _, name := range sortedPaths(plan.before) {
		state := plan.before[name]
		if path.Base(name) == manifest.Filename {
			plan.block(name, "existing ACR manifest competes with root output", "use the original source checkout")
		}
		if state.Directory {
			continue
		}
		if state.Link != "" && (within(selected, name) || strings.HasPrefix(name, ".github/")) {
			return plan, refuse("unsafe_path", name, "selected producer and workflow paths must be regular files", "symlink traversal is unsupported")
		}
		if (strings.HasSuffix(name, "/.tessl-plugin/plugin.json") || name == ".tessl-plugin/plugin.json" || path.Base(name) == "tile.json") && name != path.Join(selected, ".tessl-plugin/plugin.json") && name != path.Join(selected, "tile.json") {
			plan.block(name, "another authored Tessl package makes root distribution ambiguous", "select a repository with one producer package")
		}
	}
	packageRoot := filepath.Join(boundary, filepath.FromSlash(selected))
	packageHandle, err := root.OpenRoot(selected)
	if err != nil {
		return plan, err
	}
	defer func() { err = errors.Join(err, packageHandle.Close()) }()
	sources, err := tesslplugin.ReadRoot(packageHandle)
	if err != nil {
		return plan, err
	}
	if sources.Plugin != nil {
		plan.Report.SourcePackage = sources.Plugin.Name
		plan.Report.SourceVersion = sources.Plugin.Version
	}
	if sources.Tile != nil {
		if plan.Report.SourcePackage == "" {
			plan.Report.SourcePackage = sources.Tile.Name
		}
		if plan.Report.SourceVersion == "" {
			plan.Report.SourceVersion = sources.Tile.Version
		}
	}
	retired := map[string]bool{}
	for _, name := range []string{".tessl-plugin/plugin.json", "tile.json", ".tesslignore", ".tileignore"} {
		full := path.Join(selected, name)
		if state, exists := plan.before[full]; exists && !state.Directory {
			retired[full] = true
			plan.remove(full)
		}
	}
	replacements, err := input.resolve(plan.before, selected, retired)
	if err != nil {
		return plan, err
	}
	fleetWorkflow := ""
	var bindings []publisherBinding
	acceptBinding := func(name string, binding publisherBinding) {
		if binding.field != "" {
			binding.workflow = name
			bindings = append(bindings, binding)
		}
	}
	// Delivery files have their own translator and cannot be edited by input.
	for _, name := range sortedPaths(plan.before) {
		state := plan.before[name]
		if state.Directory || retired[name] || consumerFile(name) {
			continue
		}
		if name == plan.rootIgnore || rootIgnoreMetadata(name, state) {
			if name == plan.rootIgnore {
				if err := plan.planGitignore(root, name, state); err != nil {
					return plan, err
				}
			}
			continue
		}
		if strings.HasPrefix(name, ".github/") && workflowSemantic(state.Content) {
			if strings.HasPrefix(name, ".github/workflows/") && (strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
				switch publisherRoute(state.Content) {
				case patchPublisher:
				case fleetPublisher:
					next, notes, binding, e := translateFleet(state.Content, selected, plan.before)
					if e != nil {
						plan.blockError(name, "unsupported fleet publication workflow: ", e)
						continue
					}
					if workflowSemantic(next) {
						plan.block(name, "translated fleet workflow still contains Tessl operations", "migrate this file manually with your own agent while preserving independent jobs")
						continue
					}
					plan.change(name, next, state.Mode)
					acceptBinding(name, binding)
					fleetWorkflow = name
					plan.Report.Notes = append(plan.Report.Notes, append([]string{"Fleet publication moves to ACR publish-from-branch.yml with the original triggers, permissions, CHANGELOG stamping and auto-bump commit-back. Versions continue from the highest vX.Y.Z tag; the first ACR release uses the --package-version you chose above every Tessl release. Tessl plugin lint and skill review are not carried over; acr validate runs before every release."}, notes...)...)
					continue
				default:
					plan.block(name, "Tessl-dependent workflow is not the recognized standalone publisher", "its commands and policy require manual migration")
					continue
				}
				next, binding, e := translateWorkflow(state.Content, selected)
				if e != nil {
					plan.blockError(name, "unsupported Tessl workflow/review policy: ", e)
					continue
				}
				if len(next) > 0 && workflowSemantic(next) {
					plan.block(name, "retained publisher workflow still contains Tessl operations", "migrate this file manually with your own agent while preserving independent jobs")
					continue
				}
				if _, exists := plan.after[publishWorkflowPath]; exists {
					plan.block(publishWorkflowPath, "tag-publish output already exists or multiple publishers select it")
					continue
				}
				if len(next) == 0 {
					plan.remove(name)
				} else {
					plan.change(name, next, state.Mode)
				}
				plan.change(publishWorkflowPath, []byte(publishWorkflow), 0o644)
				acceptBinding(name, binding)
				plan.Report.Notes = append(plan.Report.Notes, "Publication changes from patch releases on main to explicit v* version tags. Independent tests retain their original triggers. Update agent-plugin.yaml before tagging.")
			} else {
				plan.block(name, "Tessl-dependent file outside the recognized standalone publisher requires manual migration")
			}
			continue
		}
		// Only the root producer owns these delivery scripts. Keep workflow
		// classification above separate from the shell scan of script bodies.
		if selected == "." && strings.HasPrefix(name, ".github/") && isShellSource(name, state.Content) {
			if _, problem := inspectInstructions(name, state, false, false, false, sourceSpan{}); problem != nil {
				plan.blockText(name, reviewedFile{content: state.Content}, problem, editRestriction(name, selected, state, true, retired), nil)
			}
		}
	}
	if err := validateOutputModes(plan.changes); err != nil {
		return plan, err
	}
	value, compat, mappingErr := tesslplugin.MapRoot(packageHandle, tesslplugin.Options{PackageRoot: packageRoot, DryRun: true, PrivateDestination: destination}, options.Repository, options.PackageVersion)
	if mappingErr != nil {
		findings := tesslplugin.ManualMigrationErrors(mappingErr)
		if len(findings) == 0 {
			return plan, mappingErr
		}
		for _, conversion := range findings {
			name := path.Join(selected, ".tessl-plugin/plugin.json")
			if sources.Plugin == nil {
				name = path.Join(selected, "tile.json")
			}
			if _, exists := plan.before[path.Join(selected, conversion.Field)]; exists {
				name = path.Join(selected, conversion.Field)
			}
			plan.blockError(name, "", conversion)
		}
	}
	plan.Report.Package, plan.Report.Version = value.Name, value.Version
	if fleetWorkflow != "" && mappingErr == nil {
		if released := fleetReleased(plan.Report.SourceVersion, plan.before); !semver.IsValid("v"+released) || semver.Compare("v"+value.Version, "v"+released) <= 0 {
			plan.block(fleetWorkflow, fmt.Sprintf("the first ACR release %s would reuse Tessl-released version %s: the fleet commits each published version back to the manifest and auto-bumps past it", value.Version, released), "rerun with --package-version above the latest version Tessl published")
		}
	}
	original := value
	var published []string
	var selfInstall instructionReplacement
	if mappingErr == nil {
		published, err = manifest.PlannedPackageFilesFS(packageHandle.FS(), original)
		if err != nil {
			return plan, err
		}
		selfInstall = bindSelfInstall(options.Repository, original)
	}
	// Outside an exact Markdown mention, only skill trees have a native path
	// contract across all three agents.
	files := map[string]string{}
	inlineFiles := map[string]string{}
	installed := legacyMount + "/" + plan.Report.SourcePackage + "/"
	plan.absentCheckoutPaths = make(map[string]bool)
	directories := directoryReferences{
		selected: selected, installed: installed, retained: plan.after,
		nativeIdentity: value.Name, checkout: root, absentCheckoutPaths: plan.absentCheckoutPaths,
	}
	addOwner := func(aliases map[string]string, spelling, target string) {
		if previous, exists := aliases[spelling]; exists && previous != target {
			aliases[spelling] = "" // No unique destination for this spelling.
		} else {
			aliases[spelling] = target
		}
	}
	addFile := func(name string, skillFile bool) {
		target := path.Join(selected, name)
		for _, spelling := range []string{name, target, installed + name} {
			if skillFile {
				addOwner(files, spelling, target)
			}
			addOwner(inlineFiles, spelling, target)
		}
	}
	roots := []string{installed}
	checkoutLinks := map[string]bool{}
	declaredRules := map[string][]string{}
	scopeProse := map[string]string{}
	for _, artifact := range artifactRecords(original) {
		if artifact.Kind != "skill" {
			roots = append(roots, artifact.Path, path.Join(selected, artifact.Path))
			if mappingErr == nil {
				addFile(artifact.Path, false)
			}
		}
		if artifact.Kind == "rule" {
			checkoutLinks[artifact.Path] = true
		}
	}
	for _, item := range compat.Lossy {
		if item.Reason == "applyTo-prose" {
			scopeProse[path.Join(selected, strings.TrimSuffix(item.Field, "#applyTo"))] = item.Value
		}
	}
	for _, rule := range original.Artifacts.Rules {
		declaredRules[path.Join(selected, rule.Path)] = rule.Activation.Paths
		if rule.Activation.Mode != manifest.ActivationPaths {
			delete(scopeProse, path.Join(selected, rule.Path))
		}
	}
	for _, skill := range original.Artifacts.Skills {
		relative := skill.Path + "/"
		target := path.Join(selected, skill.Path) + "/"
		roots = append(roots, relative, target)
		// An explicit canonical skill root with a trailing slash has a real
		// native mount (for example, an assertion over all bundled scripts).
		// A partial legacy mount or an arbitrary subdirectory still refuses.
		for _, spelling := range []string{relative, target} {
			addOwner(files, spelling, target)
			addOwner(inlineFiles, spelling, target)
		}
	}
	// First resolve each spelling against all owned targets in the package
	// image. An ignored file is still a candidate and can make a path ambiguous.
	for _, name := range published {
		for _, skill := range original.Artifacts.Skills {
			if strings.HasPrefix(name, skill.Path+"/") {
				addFile(name, true)
				break
			}
		}
	}
	if mappingErr == nil && len(original.Artifacts.Skills) != 0 {
		directories.skills = original.Artifacts.Skills
		directories.published, plan.skillListingFromGit, err = publishableSkillFiles(context.Background(), packageRoot, published)
		if err != nil {
			return plan, err
		}
		// Only a unique skill file can pass the publication check. Keep a
		// blocked alias in files so link lookup cannot fall through to a fragment.
		for spelling, target := range files {
			if inlineFiles[spelling] == "" {
				files[spelling] = ""
				continue
			}
			if strings.HasSuffix(target, "/") { // Canonical skill root, not a file.
				continue
			}
			if _, visible := slices.BinarySearch(directories.published, strings.TrimPrefix(target, selected+"/")); !visible {
				files[spelling] = ""
				delete(inlineFiles, spelling)
			}
		}
	}
	if mappingErr != nil {
		// Mapping may fail before yielding artifacts (for example on a native
		// hook). Source declarations still identify owned references, so check
		// them independently against the snapshotted skill files.
		var specs []tesslplugin.PathSpec
		if sources.Plugin != nil {
			specs = []tesslplugin.PathSpec{sources.Plugin.Rules, sources.Plugin.Skills}
		} else {
			specs = []tesslplugin.PathSpec{sources.Tile.Rules, sources.Tile.Skills}
		}
		for kind, spec := range specs {
			paths := append([]string(nil), spec.List...)
			for _, named := range spec.Named {
				name := named.Path
				if kind == 1 && path.Base(name) == "SKILL.md" {
					name = path.Dir(name)
				}
				paths = append(paths, name)
			}
			if spec.Kind == tesslplugin.PathSpecDirectory {
				directory := path.Join(selected, spec.Directory)
				if state, exists := plan.before[path.Join(directory, "SKILL.md")]; kind == 1 && exists && !state.Directory {
					paths = append(paths, path.Clean(spec.Directory))
				} else {
					for full, state := range plan.before {
						if state.Directory {
							continue
						}
						name := full
						if kind == 1 {
							if path.Base(full) != "SKILL.md" {
								continue
							}
							name = path.Dir(full)
						} else if !strings.HasSuffix(full, ".md") {
							continue
						}
						if path.Dir(name) == directory {
							if selected != "." {
								name = strings.TrimPrefix(name, selected+"/")
							}
							paths = append(paths, name)
						}
					}
				}
			}
			for _, name := range paths {
				roots = append(roots, name, path.Join(selected, name))
				if kind != 1 {
					published = append(published, path.Join(selected, name))
					full := path.Join(selected, name)
					if _, mapped := declaredRules[full]; !mapped {
						declaredRules[full] = nil
					}
					continue
				}
				for full, state := range plan.before {
					if state.Directory || !strings.HasPrefix(full, path.Join(selected, name)+"/") {
						continue
					}
					relative := full
					if selected != "." {
						relative = strings.TrimPrefix(full, selected+"/")
					}
					addFile(relative, true)
					published = append(published, full)
				}
			}
		}
		if sources.Plugin != nil {
			hooks := []map[string][]tesslplugin.HookGroup{sources.Plugin.Hooks}
			for _, events := range sources.Plugin.NativeHooks {
				hooks = append(hooks, events)
			}
			for _, events := range hooks {
				for _, groups := range events {
					for _, group := range groups {
						for _, command := range group.Hooks {
							parsed, err := tesslplugin.ParseHookCommand(command.Command, command.Args)
							// An unparseable command supplies no owned path;
							// its source manifest is already a mapping blocker.
							if err == nil {
								roots = append(roots, parsed.Path, path.Join(selected, parsed.Path))
								published = append(published, path.Join(selected, parsed.Path))
							}
						}
					}
				}
			}
		}
	}
	// A declared artifact can occupy the default suite location in a legacy package.
	var suite string
	if dir, pathErr := original.EvalsPath(); pathErr == nil {
		for component := range strings.SplitSeq(dir, "/") {
			suite, err = nativePathSpelling(packageHandle, path.Join(suite, component))
			if err != nil {
				return plan, err
			}
			if suite == "" || !plan.before[path.Join(selected, suite)].Directory {
				suite = ""
				break
			}
		}
	}
	var exampleChecks func([]byte) (int, bool)
	var automaticChangelog string
	var historicalChangelog exampleHistoricalChangelog
	for _, name := range sortedPaths(plan.before) {
		state := plan.before[name]
		if state.Directory || retired[name] || consumerFile(name) || name == plan.rootIgnore || rootIgnoreMetadata(name, state) || !within(selected, name) || strings.HasPrefix(name, ".github/") {
			continue
		}
		relative := name
		if selected != "." {
			relative = strings.TrimPrefix(name, selected+"/")
		}
		reviewed, ok := replacements[name]
		if suite != "" && within(suite, relative) {
			if ok {
				return plan, invalidInput(name, reviewed.origins[0].field, "remove the replacement to preserve the eval suite verbatim")
			}
			continue
		}
		if !ok {
			reviewed.content = state.Content
		}
		content := reviewed.content
		notice, err := plan.before.distributionNotice(name, selected)
		if err != nil {
			return plan, err
		}
		restriction := editRestriction(name, selected, state, true, retired)
		if notice {
			restriction = "license and notice bytes must stay unchanged"
		}
		checkoutData := false
		switch relative {
		case ".gitignore", "CHANGELOG.md", "README.md", "pyrightconfig.json":
			checkoutData = state.Mode&0o111 == 0 && !slices.Contains(published, relative) && !slices.Contains(published, name)
		}
		// This exact-file alias exists only for a file shipped in a skill.
		python := mappingErr == nil && files[installed+relative] == name &&
			path.Ext(name) == ".py" && !notice && state.Link == ""
		fixture := python && strings.HasPrefix(path.Base(name), "test_")
		changelogEligible := checkoutData && relative == "CHANGELOG.md" && state.Link == ""
		var readmeInstall instructionReplacement
		if selected == "." && name == "README.md" && state.Link == "" {
			readmeInstall = selfInstall
		}
		archives, notes, err := reviewed.changelogArchives(name, state.Content, changelogEligible, plan.Report.SourceVersion)
		if err != nil {
			return plan, err
		}
		plan.Report.Notes = append(plan.Report.Notes, notes...)
		var changelog changelogConversion
		var automatic []automaticArchive
		if changelogEligible {
			changelog = changelogConversion{plan.Report.SourceVersion, installed, files, inlineFiles, plan.changelogCheckoutPaths(), roots}
			automatic = changelog.automaticArchives(state.Content, reviewed, archives)
		}
		var reviewedWrappers []sourceSpan
		inspect := func(content []byte, archived []reviewedChangelogArchive, records []automaticArchive) ([]byte, bool, []error) {
			if changelogEligible {
				next, automatic, wrappers, err := changelog.rewrite(content, archived, records)
				if err != nil {
					return nil, false, []error{err}
				}
				reviewedWrappers = wrappers
				return next, automatic, nil
			}
			var problems []error
			var header, prefix []byte
			globs, rule := declaredRules[name]
			if rule {
				if metadata, body, hasHeader := tesslplugin.SplitRuleFrontmatter(content); hasHeader {
					header, content = content[:len(content)-len(body)], body
					scope, err := rewriteRuleActivation(header, metadata, scopeProse[name], globs, files, roots)
					if err != nil {
						problems = append(problems, err)
					}
					prefix = scope
				}
			}
			checkoutIgnore := relative == ".gitignore" && checkoutData
			pyright := relative == "pyrightconfig.json" && checkoutData
			var checked, controls []sourceSpan
			var quoted []pythonQuotedSpan
			var edits []operandEdit
			var cookie pythonEncoding
			var structuredProblem *sourceProblem
			covered := true
			unsupportedInterpreter := path.Ext(name) == ".py" && !pythonref.SupportedInterpreter(content)
			if pyright {
				edits, checked, structuredProblem = directories.pyrightSelectors(content, roots)
			} else if python && !unsupportedInterpreter {
				cookie = activePythonEncoding(content)
				edits, quoted, controls, structuredProblem, covered = directories.pythonDirectories(content, files, inlineFiles, fixture, !rule, cookie)
				if !fixture && !covered {
					// Unproven source grants no descriptive edit. Keep the existing
					// checks for ordinary Python files without requiring fixture coverage.
					structuredProblem, covered = nil, true
				}
				for _, edit := range edits {
					checked = append(checked, edit.span)
					if edit.comment || edit.docstring {
						if plan.pythonDescriptiveFiles == nil {
							plan.pythonDescriptiveFiles = make(map[string]bool)
						}
						plan.pythonDescriptiveFiles[relative] = true
						entrypoint := path.Join(edit.skillRoot, "SKILL.md")
						plan.pythonDescriptiveFiles[strings.TrimPrefix(entrypoint, selected+"/")] = true
					}
				}
			}
			if structuredProblem != nil {
				structuredProblem.shift(len(header))
				problems = append(problems, structuredProblem)
			}
			if !covered {
				return nil, false, problems // do not run a generic rewrite over unlexed Python
			}
			proposed := state
			proposed.Content = content
			instructions, problem := inspectInstructionsWithInstall(name, proposed, notice, selected == ".", checkoutIgnore, readmeInstall, checked...)
			if problem != nil {
				problem.shift(len(header))
				problems = append(problems, problem)
			}
			rewrite := func(data []byte) ([]byte, error) {
				if unsupportedInterpreter {
					// Keep checking for owned paths, but an unknown interpreter
					// cannot authorize either a Python or a generic path edit.
					return packageref.RewriteFiles(data, nil, roots)
				}
				// Native renderers parse declared rule bodies as Markdown regardless
				// of the source mode. Other Markdown files still use their mode.
				if rule || (state.Mode&0o111 == 0 && strings.EqualFold(path.Ext(name), ".md")) {
					var localLinks map[string]bool
					if relative == "README.md" && checkoutData {
						localLinks = checkoutLinks
					}
					shippedMarkdown := rule || files[installed+relative] == name
					if mappingErr == nil && shippedMarkdown && !notice {
						return directories.rewriteMarkdownPaths(data, prefix, files, roots, inlineFiles, localLinks, semanticScope(name) == "instructions")
					}
					return rewriteMarkdown(data, files, roots, inlineFiles, localLinks)
				}
				return packageref.RewriteFiles(data, files, roots)
			}
			if python && !unsupportedInterpreter && (len(edits) != 0 || len(quoted) != 0 || cookie.end != 0) {
				file := adapter.PackageFile{Path: name, Content: content, Mode: fs.FileMode(state.Mode)}
				next, problem := directories.rewritePythonDirectories(file, edits, quoted, controls, cookie.sourceSpan, files, roots)
				if problem != nil {
					problem.shift(len(header))
					problems = append(problems, problem)
				}
				return slices.Concat(header, prefix, next), false, problems
			}
			check := content
			if pyright {
				check = bytes.Clone(content)
				for _, span := range checked {
					mask(check[span.start:span.end])
				}
				if _, err := packageref.RewriteFiles(check, nil, roots); err != nil {
					problems = append(problems, referenceProblem(err, len(header)))
				}
				next, _ := spliceOperands(content, edits)
				return next, false, problems
			}
			next, err := rewrite(check)
			addRewriteProblem := func(err error) {
				var problem *sourceProblem
				if errors.As(err, &problem) {
					problem.shift(len(header))
				} else {
					problem = referenceProblem(err, len(header))
				}
				problems = append(problems, problem)
			}
			switch {
			case err != nil:
				addRewriteProblem(err)
			case checkoutIgnore:
				if !bytes.Equal(check, next) {
					problems = append(problems, errors.New("owned reference in checkout configuration requires manual migration to preserve path semantics"))
				}
				next = content
			case !bytes.Equal(content, instructions):
				// Reparse the instruction edit only after checking the original
				// reference offsets used for reviewed-input diagnostics.
				next, err = rewrite(instructions)
				if err != nil {
					addRewriteProblem(err)
				}
			}
			return slices.Concat(header, prefix, next), false, problems
		}
		if name == envExample && (tokenName.Match(state.Content) || tokenName.Match(content)) {
			if ok {
				blockExample(&plan, name, 0, "reviewed replacements cannot be combined with proof-based TESSL_TOKEN retirement")
			} else {
				exampleChecks = func(remainder []byte) (int, bool) {
					next, _, problems := inspect(remainder, nil, nil)
					for _, issue := range problems {
						var problem *sourceProblem
						if errors.As(issue, &problem) && len(problem.spans) != 0 {
							return sourceLine(remainder, problem.spans[0].start), false
						}
					}
					return 0, len(problems) == 0 && bytes.Equal(remainder, next)
				}
			}
			continue
		}
		next, autoArchived, problems := inspect(content, archives, automatic)
		if len(problems) != 0 {
			var originalSpans []sourceSpan
			if ok {
				_, _, originalProblems := inspect(state.Content, nil, nil)
				for _, err := range originalProblems {
					var problem *sourceProblem
					if errors.As(err, &problem) && problem.restriction == "" {
						originalSpans = append(originalSpans, problem.spans...)
						originalSpans = append(originalSpans, problem.laterSpans...)
					}
				}
			}
			for _, err := range problems {
				var problem *sourceProblem
				if errors.As(err, &problem) {
					plan.blockText(name, reviewed, problem, restriction, originalSpans)
				} else {
					plan.blockError(name, "", err)
				}
			}
			continue
		}
		if !bytes.Equal(state.Content, next) {
			if notice {
				plan.block(name, "owned reference in license/notice text cannot be rewritten while preserving its bytes")
				continue
			}
			if !utf8.Valid(state.Content) {
				plan.block(name, "owned references in binary content cannot be safely rewritten")
				continue
			}
			plan.change(name, next, state.Mode)
			if len(reviewedWrappers) != 0 {
				historicalChangelog = exampleHistoricalChangelog{name, plan.after[name].Digest, reviewedWrappers}
			}
			if autoArchived {
				automaticChangelog = name
				for _, record := range automatic {
					plan.Report.Notes = append(plan.Report.Notes, fmt.Sprintf("Archived historical Tessl record at %s:%d.", name, record.originalLine))
				}
			}
		}
	}
	for _, hook := range value.Artifacts.Hooks {
		for _, arg := range hook.Args {
			updated, e := packageref.RewriteFiles([]byte(arg), files, roots)
			if e != nil || string(updated) != arg || runtimeSemanticOperation([]byte(arg)) {
				plan.block(path.Join(selected, hook.Path), "hook argument contains an owned or Tessl-dependent path", "native argument-path translation requires manual migration")
			}
		}
	}
	prefixArtifacts(&value, selected)
	value.Source.TesslIdentity = ""
	if mappingErr == nil {
		plan.Report.PublishedFiles, err = manifest.PlannedPackageFilesFS(root.FS(), value)
		if err != nil {
			return plan, err
		}
	} else {
		// Semantic mapping failures leave source declarations available. Use
		// their file inventory to check notices and retired metadata too, without
		// treating an incomplete converted manifest as a valid distribution.
		for _, name := range sortedPaths(plan.before) {
			if plan.before[name].Directory || path.Dir(name) != "." || !manifest.IsRootLicense(name) {
				continue
			}
			if _, err := plan.before.distributionNotice(name, selected); err != nil {
				return plan, err
			}
			published = append(published, name)
		}
		plan.Report.PublishedFiles = published
	}
	sort.Strings(plan.Report.PublishedFiles)
	if err := manifest.ValidateDistributionPaths(plan.Report.PublishedFiles); err != nil {
		return plan, err
	}
	publishedSet := map[string]bool{}
	for _, name := range plan.Report.PublishedFiles {
		publishedSet[name] = true
		if snapshotExclusion(name) != "" {
			plan.recordBlocker(Blocker{Path: name, Reason: "protected consumer state or local environment file is in the published inventory", Remedy: "Reviewed input cannot change distribution ownership; keep this file outside the published artifact tree before converting."})
		}
		if retired[name] {
			plan.block(name, "retired producer metadata is inside a published artifact tree")
		}
	}
	for _, name := range sortedPaths(plan.before) {
		if plan.before[name].Directory {
			continue
		}
		notice, err := plan.before.distributionNotice(name, selected)
		if err != nil {
			return plan, err
		}
		if notice && !publishedSet[name] {
			plan.block(name, "required license/notice file is outside the published inventory", "place it at a supported root license path or inside a declared artifact before clean conversion")
		}
	}
	if err := validateOutputModes(plan.changes); err != nil {
		return plan, err
	}
	for _, name := range sortedPaths(plan.after) {
		state := plan.after[name]
		if !workflowYAML(name) || state.Directory || snapshotExclusion(name) != "" {
			continue
		}
		line, reason := workflowTokenDependency(state.Content)
		// Keep the earlier migration reason for this path, not for other workflows.
		if reason == "" || slices.ContainsFunc(plan.Report.Blockers, func(blocker Blocker) bool {
			return blocker.Path == name
		}) {
			continue
		}
		var lines []int
		if line > 0 {
			if plan.before[name].Digest == state.Digest {
				lines = []int{line}
			} else {
				reason = fmt.Sprintf("planned line %d: %s", line, reason)
			}
		}
		plan.recordBlocker(Blocker{Path: name, Lines: lines, Reason: reason,
			Remedy: "Resolve the surviving workflow dependency, then rerun with --dry-run."})
	}
	if len(plan.Report.Blockers) > 0 {
		return plan, plan.blocked()
	}
	rendered, err := yaml.Marshal(value)
	if err != nil {
		return plan, err
	}
	plan.Report.Notes = append(plan.Report.Notes, ignoreRetirementNotes(compat.Ignored, original.Exclude, published)...)
	// Preserve attribution encoded only in the retired manifests as YAML comments
	// in the distributed root manifest. JSON quoting preserves literal newlines.
	var provenance strings.Builder
	sourceRepository := ""
	if sources.Plugin != nil {
		sourceRepository = sources.Plugin.Repository
	}
	if sourceRepository == "" && sources.Tile != nil {
		sourceRepository = sources.Tile.Repository
	}
	for _, field := range []struct{ name, value string }{{"name", plan.Report.SourcePackage}, {"repository", sourceRepository}} {
		if field.value != "" {
			encoded, e := json.Marshal(field.value)
			if e != nil {
				return plan, e
			}
			fmt.Fprintf(&provenance, "# Original %s: %s\n", field.name, encoded)
		}
	}
	for _, loss := range compat.Lossy {
		if loss.Reason == "provenance" {
			encoded, e := json.Marshal(loss.Value)
			if e != nil {
				return plan, e
			}
			fmt.Fprintf(&provenance, "# Original %s: %s\n", loss.Field, encoded)
		}
	}
	rendered = append([]byte(provenance.String()), rendered...)
	plan.change(manifest.Filename, rendered, 0o644)
	if exampleChecks != nil {
		plan.retireExample(root, exampleChecks, publishedSet, bindings, historicalChangelog, exampleIndex)
		if len(plan.Report.Blockers) > 0 {
			return plan, plan.blocked()
		}
	}
	plan.Report.Artifacts = artifactRecords(value)
	sort.Slice(plan.changes, func(i, j int) bool { return plan.changes[i].Path < plan.changes[j].Path })
	if err := plan.sealReceipt(); err != nil {
		return plan, err
	}
	for i := range plan.Report.Changes {
		change := &plan.Report.Changes[i]
		change.retiredExample = change.Path == envExample && plan.exampleIndexDigest != ""
		change.automaticArchive = change.Path == automaticChangelog
		if _, reviewed := replacements[change.Path]; reviewed || change.retiredExample || change.automaticArchive {
			change.Before, change.After, change.Diff, change.Redacted = "", "", "", true
		}
	}
	// Recheck every input after all parser/inventory reads, before yielding a plan.
	current, err := snapshot(root, selected, nil)
	if err != nil {
		return plan, err
	}
	if !matches(plan.before, current) {
		return plan, refuse("source_changed", boundary, "source changed during planning", "rerun the dry-run")
	}
	return plan, plan.verifyCheckoutProofs(root, current)
}

func resume(root *os.Root, plan Plan, state fileState, excludedSelection bool) (Plan, error) {
	invalidReceipt := refuse("receipt_conflict", ReceiptPath, "invalid receipt", "restore the original receipt or source checkout")
	var header struct {
		SchemaVersion *int           `json:"schemaVersion"`
		InputDigest   jsontext.Value `json:"conversionInputSha256"`
	}
	if err := jsonv2.Unmarshal(state.Content, &header); err != nil || header.SchemaVersion == nil {
		return plan, invalidReceipt
	}
	version := *header.SchemaVersion
	// Released deterministic schema-2 receipts included zero-valued agent
	// options. Accepted receipts are rewritten without rebuilding their evidence.
	var legacy struct {
		receipt
		Options struct {
			Options
			Agent               string `json:"agent"`
			AcceptAgentWidening bool   `json:"acceptAgentWidening"`
		} `json:"options"`
		AgentRuns     []json.RawMessage `json:"agentRuns"`
		PolicyChanges []json.RawMessage `json:"policyChanges"`
	}
	var current receiptV4
	rec := &current.receipt
	var target any
	switch version {
	case 2:
		target = &legacy
	case 3:
		target = rec
	case currentReceiptVersion:
		target = &current
	default:
		const fix = "Restore the original receipt or source checkout."
		cause := fmt.Sprintf("receipt schema version %d is not supported", version)
		current := fmt.Sprintf("current schema version is %d.", currentReceiptVersion)
		failure := refuse("receipt_conflict", ReceiptPath, cause, current+" "+fix)
		failure.TextReason = cause + "\n" + current + "\n" + fix
		return plan, failure
	}
	if err := jsonv2.Unmarshal(state.Content, target, jsonv2.RejectUnknownMembers(true)); err != nil {
		return plan, invalidReceipt
	}
	// Only omission means unbound. A present null or empty digest is invalid.
	if version == currentReceiptVersion && len(header.InputDigest) != 0 && current.InputDigest == "" {
		return plan, invalidReceipt
	}
	if legacy.Options.Agent != "" || legacy.Options.AcceptAgentWidening || len(legacy.AgentRuns) != 0 || len(legacy.PolicyChanges) != 0 {
		return plan, refuse("receipt_conflict", ReceiptPath, "receipt came from the removed agent path", "restart from the original source checkout and migrate the remaining files manually before rerunning deterministic conversion")
	}
	if version == 2 {
		*rec = legacy.receipt
		rec.Options = legacy.Options.Options
	}
	if current.InputDigest != plan.inputDigest {
		if current.InputDigest == "" {
			return plan, refuse("receipt_conflict", ReceiptPath, "receipt has no conversion input binding", "omit --conversion-input or restore the original source for a different migration")
		}
		return plan, refuse("receipt_conflict", ReceiptPath, "conversion input differs", "rerun with the same --conversion-input bytes or restore the original source for a different migration")
	}
	if rec.Options != plan.options || rec.Output == nil || rec.Package == "" || rec.SourcePackage == "" {
		failure := refuse("receipt_conflict", ReceiptPath, "receipt conversion options or required fields differ", "restore the original source for a different migration")
		if rec.Options.Repository != plan.options.Repository && rec.Package != "" && rec.Options.Repository == "https://github.com/"+rec.Package {
			failure.RepositoryMismatch = true
			failure.TextReason = fmt.Sprintf("The Tessl conversion recorded %s. You requested %s. Nothing changed.\nTo check the original conversion, rerun with --repository %s. For a different repository, start from a copy of the original Tessl package.", diagnostic.Token(rec.Options.Repository), diagnostic.Token(plan.options.Repository), diagnostic.Escape(diagnostic.ShellQuote(rec.Options.Repository)))
		}
		return plan, failure
	}
	if excludedSelection {
		selected := plan.options.PackageRoot
		// The option alone is not evidence. Historical conversion retired a
		// source manifest at the selected path and wrote the ACR manifest at root.
		plugin := path.Join(selected, ".tessl-plugin/plugin.json")
		tile := path.Join(selected, "tile.json")
		_, pluginRemains := rec.Output[plugin]
		_, tileRemains := rec.Output[tile]
		hasSource := rec.Source[plugin].regularFingerprint() || rec.Source[tile].regularFingerprint()
		if current.InputDigest != "" || !rec.Output[manifest.Filename].regularFingerprint() || !hasSource || pluginRemains || tileRemains {
			return plan, refuse("receipt_conflict", ReceiptPath, "receipt does not record a historical conversion of the selected producer", "restore the original receipt and source selection")
		}
		if err := verifyHistoricalSelection(root, selected); err != nil {
			return plan, err
		}
	}
	// Upgraded schema-4 receipts remain unbound and retain their old output
	// paths, so replay must verify the same evidence as the original upgrade.
	if current.InputDigest == "" {
		if paths := legacySnapshotPaths(rec.Output); len(paths) != 0 {
			var err error
			plan.before, err = snapshot(root, plan.options.PackageRoot, paths)
			if err != nil {
				return plan, err
			}
		}
	}
	if !matches(rec.Output, receiptFingerprints(plan.before)) {
		return plan, refuse("receipt_conflict", ReceiptPath, "converted output was edited, added or removed", "restore it before rerunning this migration")
	}
	plan.Report.Current = true
	plan.Report.SourcePackage, plan.Report.SourceVersion = rec.SourcePackage, rec.SourceVersion
	plan.Report.Package, plan.Report.Version = rec.Package, rec.Version
	plan.Report.PublishedFiles, plan.Report.Artifacts = rec.PublishedFiles, rec.Artifacts
	if version != currentReceiptVersion {
		rec.SchemaVersion = currentReceiptVersion
		data, err := json.MarshalIndent(current, "", "  ")
		if err != nil {
			return plan, err
		}
		plan.upgradeFrom = version
		plan.receipt = append(data, '\n')
		plan.changes = []Change{makeChange(ReceiptPath, state, plan.receipt, state.Mode, true, false)}
		plan.Report.Changes = append([]Change(nil), plan.changes...)
		plan.Report.Notes = append(plan.Report.Notes, fmt.Sprintf("Would upgrade %s from schema %d to %d.", ReceiptPath, version, currentReceiptVersion))
	}
	return plan, nil
}

func (p *Plan) block(name, reason string, advice ...string) {
	p.addBlocker(adviceBlocker(name, reason, advice...))
}

// blockError keeps the JSON reason err.Error() and the text form of its advice.
func (p *Plan) blockError(name, prefix string, err error) {
	blocker := Blocker{Path: name, Reason: prefix + err.Error()}
	if text := diagnostic.AdviceText(err); text != "" {
		blocker.textReason = diagnostic.Escape(prefix) + text
	}
	p.addBlocker(blocker)
}

// addBlocker attaches the path's default remedy and source lines.
func (p *Plan) addBlocker(blocker Blocker) {
	name := blocker.Path
	remedy := "Reviewed input cannot resolve this structural or metadata issue; address the reported issue separately before converting."
	var lines []int
	if strings.HasPrefix(name, ".github/") {
		remedy = "Reviewed input cannot edit workflow or delivery files; migrate the reported behavior separately."
		data := p.before[name].Content
		_, problem := inspectInstructions(name, fileState{Content: data}, false, false, false, sourceSpan{})
		if problem != nil {
			for _, span := range problem.spans {
				lines = append(lines, sourceLine(data, span.end-1))
			}
			slices.Sort(lines)
			lines = slices.Compact(lines)
		}
	}
	blocker.Lines, blocker.Remedy = lines, remedy
	p.recordBlocker(blocker)
}

// adviceBlocker joins reason and advice with "; " and puts each on its own text line.
func adviceBlocker(name, reason string, advice ...string) Blocker {
	parts := append([]string{reason}, advice...)
	blocker := Blocker{Path: name, Reason: strings.Join(parts, "; ")}
	if len(advice) > 0 {
		for i, part := range parts {
			parts[i] = diagnostic.Escape(part)
		}
		blocker.textReason = strings.Join(parts, "\n")
	}
	return blocker
}

const replacementRemedy = "Record a reviewed replacement in a JSON file outside the checkout, then rerun with --conversion-input PATH --dry-run."

func (p *Plan) blockText(name string, file reviewedFile, problem *sourceProblem, restriction string, originalSpans []sourceSpan) {
	if problem.restriction != "" {
		restriction = problem.restriction
	}
	if strings.EqualFold(path.Ext(name), ".md") {
		if _, body, ok := tesslplugin.SplitRuleFrontmatter(file.content); ok && len(problem.spans) > 0 && problem.spans[0].end <= len(file.content)-len(body) {
			if restriction == "" {
				restriction = "Markdown frontmatter is not editable"
			}
		}
	}
	remedy := replacementRemedy
	if restriction != "" {
		// Reviewed replacements cannot change restricted source locations.
		originalSpans = problem.spans
	}
	lines, fields := file.locations(p.before[name].Content, problem.spans, originalSpans)
	if len(fields) > 0 {
		remedy = "Correct the listed --conversion-input fields"
		if len(lines) > 0 {
			remedy += " and use reviewed replacements for the listed source lines"
		}
		remedy += ", then rerun with --dry-run."
	}
	if restriction != "" {
		remedy = "Reviewed input cannot resolve this because " + restriction + "; address the reported issue separately."
	}
	if problem.remedy != "" {
		remedy = problem.remedy
	}
	reason := problem.reason
	if len(file.origins) != 0 && problem.unlocatedReason != "" {
		reason = problem.unlocatedReason
	}
	p.recordBlocker(Blocker{Path: name, Reason: reason, Lines: lines, InputFields: fields, Remedy: remedy})
}

func (p *Plan) recordBlocker(next Blocker) {
	for _, blocker := range p.Report.Blockers {
		if blocker.Path == next.Path && blocker.Remedy == next.Remedy && slices.Equal(blocker.InputFields, next.InputFields) {
			return
		}
	}
	p.Report.Blockers = append(p.Report.Blockers, next)
}
func (p *Plan) blocked() error {
	sort.SliceStable(p.Report.Blockers, func(i, j int) bool { return p.Report.Blockers[i].Path < p.Report.Blockers[j].Path })
	files := 1
	for i := 1; i < len(p.Report.Blockers); i++ {
		if p.Report.Blockers[i-1].Path != p.Report.Blockers[i].Path {
			files++
		}
	}
	return refuse("unsupported_semantic_conversion", p.Report.Blockers[0].Path, fmt.Sprintf("%d file(s) block conversion", files), "see each file's next action")
}
func (p *Plan) change(name string, data []byte, mode uint32) {
	p.recordChange(name, data, mode, false)
}
func (p *Plan) remove(name string) {
	p.recordChange(name, nil, 0, true)
}
func (p *Plan) recordChange(name string, data []byte, mode uint32, remove bool) {
	before, exists := p.before[name]
	c := makeChange(name, before, data, mode, exists, remove)
	for i, existing := range p.changes {
		if existing.Path == name {
			p.changes[i] = c
			goto updated
		}
	}
	p.changes = append(p.changes, c)
updated:
	if remove {
		delete(p.after, name)
	} else {
		p.after[name] = fileState{Content: data, Mode: mode, Digest: digest(data)}
	}
}
func makeChange(name string, before fileState, data []byte, mode uint32, exists, remove bool) Change {
	operation := "modify"
	if !exists {
		operation = "create"
	}
	if remove {
		operation = "remove"
	}
	return Change{Path: name, Operation: operation, Before: string(before.Content), After: string(data), BeforeMode: before.Mode, AfterMode: mode, Diff: exactDiff(name, string(before.Content), string(data))}
}

func unsupportedFileMode(name, operation string) error {
	return refuse("unsupported_file_mode", name, operation+" requires a fresh regular file at mode 000; ACR cannot preserve access needed for verification at this mode. Retain the original source; this conversion is unsupported")
}

func validateOutputModes(changes []Change) error {
	for _, change := range changes {
		if (change.Operation == "create" || change.Operation == "modify") && change.AfterMode&0o777 == 0 {
			return unsupportedFileMode(change.Path, change.Operation)
		}
	}
	return nil
}
func sortedPaths(t tree) []string {
	names := make([]string, 0, len(t))
	for name := range t {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
func within(selected, name string) bool {
	return selected == "." || strings.HasPrefix(name, selected+"/")
}

func consumerFile(name string) bool {
	switch path.Base(name) {
	case "AGENTS.md", "CLAUDE.md", "tessl.json", "tessl-lock.json", "tessl-package.json", "agents.yaml":
		return !strings.Contains(name, "/skills/") && !strings.HasPrefix(name, "skills/")
	}
	return false
}

// Classify relative to the original source package; metadata retains repository paths.
func distributionNotice(name, selected string, modeOf func(string) (fs.FileMode, error)) (bool, error) {
	relative := name
	if selected != "." && selected != "" {
		relative = strings.TrimPrefix(name, selected+"/")
	}
	if path.Dir(relative) == "." && manifest.IsRootLicense(relative) {
		if modeOf == nil {
			return true, nil
		}
		return manifest.CheckRootLicense(relative, func(string) (fs.FileMode, error) { return modeOf(name) })
	}
	base := strings.ToUpper(path.Base(relative))
	// Protection includes conventional notices even when implicit shipping does not.
	for _, prefix := range []string{"LICENSE", "LICENCE", "COPYING", "UNLICENSE", "NOTICE", "COPYRIGHT", "AUTHORS"} {
		if base == prefix || strings.HasPrefix(base, prefix+".") || strings.HasPrefix(base, prefix+"-") {
			return true, nil
		}
	}
	return false, nil
}

func prefixArtifacts(m *manifest.Manifest, prefix string) {
	for i := range m.Artifacts.Skills {
		m.Artifacts.Skills[i].Path = path.Join(prefix, m.Artifacts.Skills[i].Path)
	}
	for i := range m.Artifacts.Rules {
		m.Artifacts.Rules[i].Path = path.Join(prefix, m.Artifacts.Rules[i].Path)
	}
	for i := range m.Artifacts.Hooks {
		m.Artifacts.Hooks[i].Path = path.Join(prefix, m.Artifacts.Hooks[i].Path)
	}
	for i := range m.Artifacts.Scripts {
		m.Artifacts.Scripts[i].Path = path.Join(prefix, m.Artifacts.Scripts[i].Path)
	}
	// Unanchored patterns match at any depth and need no prefix. A new slice
	// keeps callers' copies of the manifest unprefixed.
	if prefix == "." || m.Exclude == nil {
		return
	}
	// Quote the path prefix so only the carried pattern supplies glob syntax.
	patternPrefix := strings.NewReplacer(`\`, `\\`, `[`, `\[`, `*`, `\*`, `?`, `\?`).Replace(prefix) + "/"
	if strings.HasPrefix(prefix, "!") || strings.HasPrefix(prefix, " ") {
		patternPrefix = `\` + patternPrefix
	}
	exclude := make([]string, len(m.Exclude))
	for i, pattern := range m.Exclude {
		exclude[i] = pattern
		if body, directory := strings.CutSuffix(pattern, "/"); strings.Contains(body, "/") {
			exclude[i] = patternPrefix + strings.TrimPrefix(body, "/")
			if directory {
				exclude[i] += "/"
			}
		}
	}
	m.Exclude = exclude
}
func artifactRecords(m manifest.Manifest) []tesslplugin.ArtifactRecord {
	result := []tesslplugin.ArtifactRecord{}
	for _, v := range m.Artifacts.Rules {
		result = append(result, tesslplugin.ArtifactRecord{ID: v.ID, Kind: "rule", Path: v.Path})
	}
	for _, v := range m.Artifacts.Skills {
		result = append(result, tesslplugin.ArtifactRecord{ID: v.ID, Kind: "skill", Path: v.Path})
	}
	for _, v := range m.Artifacts.Hooks {
		result = append(result, tesslplugin.ArtifactRecord{ID: v.ID, Kind: "hook", Path: v.Path, Event: string(v.Event)})
	}
	return result
}

func ignoreRetirementNotes(ignored []tesslplugin.IgnoredItem, exclude, published []string) []string {
	var notes []string
	for _, item := range ignored {
		if slices.Contains(exclude, item.Path) {
			notes = append(notes, fmt.Sprintf("Retired .%s entry %q is now an exclude pattern in %s.", item.Reason, item.Path, manifest.Filename))
			continue
		}
		var matches []string
		pattern := strings.TrimPrefix(item.Path, "/")
		for _, name := range published {
			matched, err := path.Match(pattern, name)
			if err != nil {
				notes = append(notes, fmt.Sprintf("Retired .%s entry %q cannot be evaluated as a simple glob: %v. Review the complete publishedFiles inventory.", item.Reason, item.Path, err))
				break
			}
			// These are disclosed literal/directory/simple-glob matches, not a
			// reimplementation of Tessl ignore rules (negation and ** included).
			if matched || name == strings.TrimSuffix(pattern, "/") || strings.HasPrefix(name, strings.TrimSuffix(pattern, "/")+"/") {
				matches = append(matches, name)
			}
		}
		notes = append(notes, fmt.Sprintf("Retired .%s entry %q no longer filters publication. Literal, directory or simple-glob matches in publishedFiles: %v. Review the complete inventory for other ignore syntax.", item.Reason, item.Path, matches))
	}
	return notes
}

func (plan *Plan) sealReceipt() error {
	if err := validateOutputModes(plan.changes); err != nil {
		return err
	}
	rec := receiptV4{
		receipt: receipt{
			SchemaVersion: currentReceiptVersion, Options: plan.options, SourcePackage: plan.Report.SourcePackage, SourceVersion: plan.Report.SourceVersion,
			Package: plan.Report.Package, Version: plan.Report.Version, PublishedFiles: plan.Report.PublishedFiles, Artifacts: plan.Report.Artifacts,
			Source: receiptFingerprints(plan.before), Output: receiptFingerprints(plan.after),
		},
		InputDigest: plan.inputDigest,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	plan.receipt = append(data, '\n')
	sort.Slice(plan.changes, func(i, j int) bool { return plan.changes[i].Path < plan.changes[j].Path })
	plan.Report.Changes = append([]Change(nil), plan.changes...)
	plan.Report.Changes = append(plan.Report.Changes, makeChange(ReceiptPath, fileState{}, plan.receipt, 0o600, false, false))
	return nil
}
