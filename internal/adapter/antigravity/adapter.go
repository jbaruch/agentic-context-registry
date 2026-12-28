// Package antigravity delivers native command hooks, skills and root AGENTS.md rules.
package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const (
	id          = "antigravity"
	configPath  = ".agent/hooks.json"
	runtimePath = ".agent/hooks/" + adapter.HookTranslatorBasename
	// SkillsRoot is Antigravity's own skill tree, which no other agent loads.
	SkillsRoot = ".agent/skills"
)

var events = map[manifest.HookEvent]string{
	manifest.HookPreToolUse: "PreToolUse", manifest.HookPostToolUse: "PostToolUse",
	manifest.HookSessionStart: "SessionStart", manifest.HookStop: "Stop",
}

var workspaceDirs = []string{".agents", ".agent", "_agents", "_agent"}

// Adapter takes its delegated capabilities from the current realization.
type Adapter struct {
	Scripts bool
	// Skills names another realized tree Antigravity loads package skills
	// from, so it writes no .agent/skills copy. Empty writes .agent/skills.
	Skills string
}

func (a Adapter) SkillsRoot() string {
	if a.Skills != "" {
		return a.Skills
	}
	return SkillsRoot
}

func (a Adapter) skillFiles(packages []adapter.Package) ([]adapter.SkillFile, error) {
	if a.Skills != "" && a.Skills != SkillsRoot {
		return nil, nil
	}
	return adapter.ProjectSkillFiles(packages, SkillsRoot)
}

func (Adapter) Descriptor() adapter.Descriptor {
	return adapter.Descriptor{ID: id, Version: "1.1.0", Boundary: adapter.CurrentBoundaryVersion}
}

func (Adapter) Detect(_ context.Context, request adapter.DetectRequest) (adapter.Detection, error) {
	roots := slices.Clone(workspaceDirs)
	project, listable := request.Project.(adapter.DirectorySnapshot)
	if listable {
		entries, err := project.ReadDir(".")
		if err != nil {
			return adapter.Detection{}, fmt.Errorf("inspect Antigravity workspace roots: %w", err)
		}
		// A root or evidence leaf that is a symlink or the wrong type holds no
		// evidence of its own and is not followed.
		roots = slices.DeleteFunc(roots, func(root string) bool {
			entry, ok := listed(entries, root)
			return ok && !entry.Mode.IsDir()
		})
	}
	var files []string
	var dirs []string
	for _, root := range roots {
		leaves := []string{root + "/rules", root + "/workflows"}
		if root != ".agents" {
			leaves = append(leaves, root+"/skills")
		}
		if !listable {
			files = append(files, root+"/hooks.json")
			dirs = append(dirs, leaves...)
			continue
		}
		entries, err := project.ReadDir(root)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return adapter.Detection{}, fmt.Errorf("inspect Antigravity workspace root %s: %w", root, err)
		}
		if entry, ok := listed(entries, root+"/hooks.json"); ok && entry.Mode.IsRegular() {
			files = append(files, root+"/hooks.json")
		}
		for _, leaf := range leaves {
			if entry, ok := listed(entries, leaf); ok && entry.Mode.IsDir() {
				dirs = append(dirs, leaf)
			}
		}
	}
	evidence, err := adapter.ExistingEvidence(request.Project, files, dirs)
	if err != nil {
		return adapter.Detection{}, err
	}
	// GEMINI.md is a shared Gemini-family signal. Only a regular file is
	// evidence here. Ignore aliases without following their destinations.
	instructions := []string{"GEMINI.md"}
	for _, root := range roots {
		instructions = append(instructions, root+"/GEMINI.md")
	}
	for _, name := range instructions {
		file, err := request.Project.ReadFile(name)
		var irregular *adapter.NonRegularFileError
		switch {
		case err == nil && file.Mode.IsRegular():
			evidence = append(evidence, name)
		case err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.As(err, &irregular):
			return adapter.Detection{}, fmt.Errorf("inspect %s: %w", name, err)
		}
	}
	slices.Sort(evidence)
	return adapter.Detection{Detected: len(evidence) > 0, Evidence: evidence}, nil
}

// listed finds name in a directory listing, falling back to the spelling a
// case-insensitive volume reports.
func listed(entries []adapter.ObservedEntry, name string) (adapter.ObservedEntry, bool) {
	index := slices.IndexFunc(entries, func(entry adapter.ObservedEntry) bool { return entry.Path == name })
	if index < 0 {
		index = slices.IndexFunc(entries, func(entry adapter.ObservedEntry) bool { return strings.EqualFold(entry.Path, name) })
	}
	if index < 0 {
		return adapter.ObservedEntry{}, false
	}
	return entries[index], true
}

func (a Adapter) SupportedArtifacts() []adapter.ArtifactKind {
	kinds := []adapter.ArtifactKind{adapter.ArtifactHook, adapter.ArtifactRule}
	if a.Scripts {
		kinds = append(kinds, adapter.ArtifactScript)
	}
	return append(kinds, adapter.ArtifactSkill)
}

func (Adapter) SupportedEvents() []manifest.HookEvent { return slices.Sorted(maps.Keys(events)) }

type projection struct {
	pkg          adapter.Package
	owner        adapter.OwnerRef
	name, target string
	tool         string
	args         []string
}

func hooks(packages []adapter.Package) ([]projection, error) {
	var result []projection
	for _, pkg := range packages {
		for _, h := range pkg.Manifest.Artifacts.Hooks {
			if _, ok := events[h.Event]; !ok {
				continue
			}
			name, err := adapter.NativeArtifactName(pkg.Source, h.ID)
			if err != nil {
				return nil, err
			}
			for index, arg := range h.Args {
				if strings.ContainsRune(arg, 0) || !utf8.ValidString(arg) {
					return nil, diagnostic.WithAdvice(fmt.Errorf("Antigravity hook %q from %s: args[%d] must be valid UTF-8 without NUL for native command execution", h.ID, pkg.Source, index), "edit args in agent-plugin.yaml")
				}
			}
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: h.ID, SourcePath: h.Path, Kind: adapter.ArtifactHook, Event: h.Event}
			result = append(result, projection{pkg: pkg, owner: owner, name: name, target: path.Join(".agent/hooks", name, adapter.SourceBasename(h.Path)), args: h.Args, tool: h.Tool})
		}
	}
	slices.SortFunc(result, func(a, b projection) int { return strings.Compare(a.name, b.name) })
	return result, nil
}

func (h projection) config() ([]byte, error) {
	cdFailure := adapter.HookFailureCommand(id, h.owner.Event, fmt.Sprintf("ACR hook %s (%s): cannot enter project root; run from the .agent hooks directory.", h.target, h.owner.Event))
	command := "CDPATH= cd .. || {\n" + cdFailure + "\n}\n" + adapter.TranslatedHookCommand(runtimePath, id, h.owner.Event, h.target, h.args)
	handlers := []map[string]any{{"type": "command", "command": command, "timeout": adapter.HookTimeoutSeconds(id, h.owner.Event)}}
	if h.owner.Event == manifest.HookPreToolUse || h.owner.Event == manifest.HookPostToolUse {
		handlers = []map[string]any{{"matcher": adapter.HookToolMatcher(id, h.tool), "hooks": handlers}}
	}
	return json.Marshal(map[string]any{events[h.owner.Event]: handlers})
}

func (a Adapter) Plan(_ context.Context, req adapter.PlanRequest) (adapter.NativePlan, error) {
	plan := adapter.NativePlan{Adapter: a.Descriptor()}
	hs, err := hooks(req.Packages)
	if err != nil {
		return plan, err
	}
	if len(hs) > 0 {
		for _, dir := range workspaceDirs {
			alias := dir + "/hooks.json"
			if alias == configPath {
				continue
			}
			file, err := req.Project.ReadFile(alias)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return plan, fmt.Errorf("inspect Antigravity hook config %s: %w", alias, err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(file.Content, &fields); err != nil {
				return plan, diagnostic.WithAdvice(fmt.Errorf("Antigravity hook config %s: %w", alias, err), "use a JSON object or null and rerun "+adapter.RealizeCommand(req.Project, "--dry-run"))
			}
			for _, h := range hs {
				if _, exists := fields[h.name]; exists {
					return plan, diagnostic.WithAdvice(fmt.Errorf("Antigravity hook %q in %s conflicts with the managed hook in %s", h.name, alias, configPath), fmt.Sprintf("rename the user hook in %s and rerun %s", alias, adapter.RealizeCommand(req.Project, "--dry-run")))
				}
			}
		}
	}
	skills, err := a.skillFiles(req.Packages)
	if err != nil {
		return plan, err
	}
	for _, file := range skills {
		plan.Items = append(plan.Items, adapter.PlanItem{Owner: file.Owner, Target: file.Target, Mode: file.Mode, Kind: adapter.OutputGeneratedFile})
	}
	for _, h := range hs {
		plan.Items = append(plan.Items, adapter.PlanItem{Owner: h.owner, Target: h.target, Mode: 0o755, Kind: adapter.OutputGeneratedFile}, adapter.PlanItem{Owner: h.owner, Target: configPath, Mode: 0o644, Kind: adapter.OutputConfigMerge})
	}
	if len(hs) > 0 {
		plan.Items = append(plan.Items, adapter.PlanItem{Owner: adapter.HookTranslatorOwner, Target: runtimePath, Mode: 0o755, Kind: adapter.OutputGeneratedFile})
	}
	return plan, nil
}

func (a Adapter) Render(_ context.Context, req adapter.RenderRequest) ([]adapter.Output, error) {
	skills, err := a.skillFiles(req.Packages)
	if err != nil {
		return nil, err
	}
	var outputs []adapter.Output
	for _, file := range skills {
		outputs = append(outputs, adapter.GeneratedOutput(file.Target, file.Mode, file.Owner, file.Content))
	}
	hs, err := hooks(req.Packages)
	if err != nil || len(hs) == 0 {
		return outputs, err
	}
	config := &adapter.ConfigMerge{Format: adapter.ConfigJSON}
	generated := func(target string, owner adapter.OwnerRef, content []byte) adapter.Output {
		return adapter.Output{Target: target, Kind: adapter.OutputGeneratedFile, Mode: 0o755, File: &adapter.GeneratedFile{Owner: owner, Content: content}}
	}
	for _, h := range hs {
		file, err := adapter.ReadPackageFile(h.pkg, h.owner.SourcePath)
		if err != nil {
			return nil, err
		}
		encoded, err := h.config()
		if err != nil {
			return nil, err
		}
		config.Entries = append(config.Entries, adapter.ConfigEntry{Owner: h.owner, Kind: adapter.ConfigField, Key: h.name, EncodedValue: encoded})
		outputs = append(outputs, generated(h.target, h.owner, file.Content))
	}
	return append(outputs, generated(runtimePath, adapter.HookTranslatorOwner, adapter.AntigravityHookTranslator()), adapter.Output{Target: configPath, Kind: adapter.OutputConfigMerge, Mode: 0o644, Config: config}), nil
}

func (Adapter) Validate(_ context.Context, req adapter.ValidateRequest) error {
	if err := adapter.ValidateFileProjection(req, SkillsRoot); err != nil {
		return err
	}
	hs, err := hooks(req.Packages)
	if err != nil || len(hs) == 0 {
		return err
	}
	for _, file := range req.Files {
		if file.Path != configPath {
			continue
		}
		if err := adapter.ValidateUniqueJSONMembers(file.Content); err != nil {
			return err
		}
		// Keep the original bytes: re-encoding loses number spelling and member order.
		var native map[string]json.RawMessage
		if err := json.Unmarshal(file.Content, &native); err != nil {
			return err
		}
		// UseNumber admits numbers in user fields that a float64 cannot hold.
		decoder := json.NewDecoder(bytes.NewReader(file.Content))
		decoder.UseNumber()
		var members map[string]any
		if err := decoder.Decode(&members); err != nil {
			return err
		}
		for _, name := range slices.Sorted(maps.Keys(native)) {
			if first, second := repeatedMember(members[name], hookMembers); second != "" {
				return adapter.NativeError(adapter.CodeDuplicateConfigEntry, "%s: hook %q repeats one member as %q and %q, and Antigravity ignores letter case. Keep one spelling, then run %s", configPath, name, first, second, adapter.RealizeCommand(req.Project, "--dry-run"))
			}
			if err := validateNativeHook(native[name]); err != nil {
				return adapter.NativeError(adapter.CodeInvalidNativeEvent, "%s: Antigravity skips the entire file when hook %q is malformed: %v. Fix that hook or move it out of this file, then run %s", configPath, name, err, adapter.RealizeCommand(req.Project, "--dry-run"))
			}
		}
		for _, h := range hs {
			var field any
			if content, ok := native[h.name]; ok {
				if err := json.Unmarshal(content, &field); err != nil {
					return err
				}
			}
			actual, err := json.Marshal(field)
			if err != nil {
				return err
			}
			expected, err := h.config()
			if err != nil {
				return err
			}
			if !bytes.Equal(actual, expected) {
				return adapter.NativeError(adapter.CodeInvalidNativeEvent, "%s: expected the planned %s handler for %q", configPath, events[h.owner.Event], h.name)
			}
		}
		return nil
	}
	return adapter.NativeError(adapter.CodeInvalidNativeEvent, "missing %s", configPath)
}
