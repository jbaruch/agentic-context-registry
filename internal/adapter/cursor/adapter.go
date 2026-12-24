// Package cursor implements the Cursor native adapter.
package cursor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// SkillsRoot is the native project skill directory.
const SkillsRoot = ".cursor/skills"

const (
	adapterID      = "cursor"
	adapterVersion = "1.2.0"
	hooksPath      = ".cursor/hooks.json"
)

var versionOwner = adapter.OwnerRef{
	Source:     "github:jbaruch/agentic-context-registry",
	ArtifactID: "cursor-hooks-schema",
	SourcePath: "internal/adapter/cursor/render.go",
	Kind:       adapter.ArtifactHook,
}

// Adapter renders Cursor native layouts.
type Adapter struct {
	// StandDown names the other selected hosts that also run
	// .cursor/hooks.json hooks and dispatch their own native copy.
	StandDown []string
	// GrokUsesClaudeFreshness selects the Claude Code advisory under Grok.
	GrokUsesClaudeFreshness bool
	// Skills names another realized tree Cursor loads package skills from,
	// so it writes no .cursor/skills copy. Empty writes .cursor/skills.
	Skills string
	// RootRules reports that root AGENTS.md, which Cursor loads, carries the
	// package rules, so it writes no .cursor/rules copy.
	// https://docs.grok.com/build/agents-window/rules
	RootRules bool
}

// SkillsRoot is the tree Cursor loads package skills from.
func (candidate Adapter) SkillsRoot() string {
	if candidate.Skills == "" {
		return SkillsRoot
	}
	return candidate.Skills
}

// WithRootRules returns the adapter for a realization whose package rules
// land in root AGENTS.md.
func (candidate Adapter) WithRootRules() adapter.Adapter {
	candidate.RootRules = true
	return candidate
}

// New returns the Cursor adapter.
func New() Adapter { return Adapter{} }

func (Adapter) Descriptor() adapter.Descriptor {
	return adapter.Descriptor{ID: adapterID, Version: adapterVersion, Boundary: adapter.CurrentBoundaryVersion}
}

func (Adapter) Detect(_ context.Context, request adapter.DetectRequest) (adapter.Detection, error) {
	evidence, err := adapter.ExistingEvidence(request.Project,
		[]string{hooksPath, ".cursor/mcp.json"}, []string{SkillsRoot})
	if err != nil {
		return adapter.Detection{}, err
	}
	if snapshot, ok := request.Project.(adapter.DirectorySnapshot); ok {
		entries, readErr := snapshot.ReadDir(".cursor/rules")
		if readErr == nil {
			for _, entry := range entries {
				if entry.Mode.IsRegular() && strings.HasSuffix(entry.Path, ".mdc") {
					evidence = append(evidence, entry.Path)
				}
			}
		} else if !errors.Is(readErr, fs.ErrNotExist) {
			return adapter.Detection{}, fmt.Errorf("inspect detection evidence %q: %w", ".cursor/rules", readErr)
		}
	}
	sort.Strings(evidence)
	return adapter.Detection{Detected: len(evidence) != 0, Evidence: evidence}, nil
}

func (Adapter) SupportedArtifacts() []adapter.ArtifactKind {
	return []adapter.ArtifactKind{adapter.ArtifactHook, adapter.ArtifactRule, adapter.ArtifactScript, adapter.ArtifactSkill}
}

func (Adapter) SupportedEvents() []manifest.HookEvent { return adapter.SortedEvents() }

func (candidate Adapter) Plan(_ context.Context, request adapter.PlanRequest) (adapter.NativePlan, error) {
	items, hookCount, err := candidate.planGeneratedFiles(request.Packages)
	if err != nil {
		return adapter.NativePlan{}, err
	}
	if hookCount != 0 {
		items = append(items, adapter.PlanItem{Owner: adapter.HookTranslatorOwner, Target: ".cursor/hooks/" + adapter.HookTranslatorBasename, Kind: adapter.OutputGeneratedFile, Mode: 0o755})
		ownsVersion, err := adapter.OwnJSONHookVersion(request.Project, request.Previous, adapterID, hooksPath, versionOwner)
		if err != nil {
			return adapter.NativePlan{}, err
		}
		if ownsVersion {
			items = append(items, adapter.PlanItem{Owner: versionOwner, Target: hooksPath, Kind: adapter.OutputConfigMerge, Mode: 0o644})
		}
	}
	sort.SliceStable(items, func(left, right int) bool {
		return adapter.PlanItemKey(items[left]) < adapter.PlanItemKey(items[right])
	})
	return adapter.NativePlan{Adapter: candidate.Descriptor(), Items: items}, nil
}

func (candidate Adapter) planGeneratedFiles(packages []adapter.Package) ([]adapter.PlanItem, int, error) {
	var items []adapter.PlanItem
	hookCount := 0
	for _, pkg := range adapter.SortedPackages(packages) {
		rules, skills := candidate.artifacts(pkg)
		for _, rule := range rules {
			name, err := adapter.NativeArtifactFilename(pkg.Source, rule.ID, ".mdc")
			if err != nil {
				return nil, 0, err
			}
			items = append(items, adapter.PlanItem{
				Owner:  adapter.OwnerRef{Source: pkg.Source, ArtifactID: rule.ID, SourcePath: rule.Path, Kind: adapter.ArtifactRule},
				Target: path.Join(".cursor/rules", name), Kind: adapter.OutputGeneratedFile, Mode: 0o644,
			})
		}
		for _, skill := range skills {
			name, err := adapter.NativeArtifactName(pkg.Source, skill.ID)
			if err != nil {
				return nil, 0, err
			}
			files, err := adapter.ReadPackageTree(pkg, skill.Path)
			if err != nil {
				return nil, 0, fmt.Errorf("read skill %q from %s: %w", skill.ID, pkg.Source, err)
			}
			for _, file := range files {
				relative := strings.TrimPrefix(strings.TrimPrefix(file.Path, skill.Path), "/")
				mode := fs.FileMode(0o644)
				if file.Mode.Perm()&0o111 != 0 {
					mode = 0o755
				}
				items = append(items, adapter.PlanItem{
					Owner:  adapter.OwnerRef{Source: pkg.Source, ArtifactID: skill.ID, SourcePath: file.Path, Kind: adapter.ArtifactSkill},
					Target: path.Join(SkillsRoot, name, relative), Kind: adapter.OutputGeneratedFile, Mode: mode,
				})
			}
		}
		for _, script := range adapter.SortedScripts(pkg.Manifest.Artifacts.Scripts) {
			name, err := adapter.NativeArtifactName(pkg.Source, script.ID)
			if err != nil {
				return nil, 0, err
			}
			items = append(items, adapter.PlanItem{
				Owner:  adapter.OwnerRef{Source: pkg.Source, ArtifactID: script.ID, SourcePath: script.Path, Kind: adapter.ArtifactScript},
				Target: path.Join(".cursor/scripts", name, adapter.SourceBasename(script.Path)), Kind: adapter.OutputGeneratedFile, Mode: 0o755,
			})
		}
		for _, hook := range adapter.SortedHooks(pkg.Manifest.Artifacts.Hooks) {
			name, err := adapter.NativeArtifactName(pkg.Source, hook.ID)
			if err != nil {
				return nil, 0, err
			}
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: hook.ID, SourcePath: hook.Path, Kind: adapter.ArtifactHook, Event: hook.Event}
			items = append(items,
				adapter.PlanItem{Owner: owner, Target: path.Join(".cursor/hooks", name, adapter.SourceBasename(hook.Path)), Kind: adapter.OutputGeneratedFile, Mode: 0o755},
				adapter.PlanItem{Owner: owner, Target: hooksPath, Kind: adapter.OutputConfigMerge, Mode: 0o644},
			)
			hookCount++
		}
	}
	return items, hookCount, nil
}

func nativeEvent(event manifest.HookEvent) (string, bool) {
	values := map[manifest.HookEvent]string{
		manifest.HookSessionStart: "sessionStart", manifest.HookSessionEnd: "sessionEnd",
		manifest.HookUserPromptSubmit: "beforeSubmitPrompt", manifest.HookPreToolUse: "preToolUse",
		manifest.HookPostToolUse: "postToolUse", manifest.HookStop: "stop",
	}
	value, ok := values[event]
	return value, ok
}

func sortedRules(values []manifest.RuleArtifact) []manifest.RuleArtifact {
	result := append([]manifest.RuleArtifact(nil), values...)
	sort.SliceStable(result, func(left, right int) bool { return result[left].ID < result[right].ID })
	return result
}
