// Package codex implements the Codex native adapter.
package codex

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// SkillsRoot is the native project skill directory.
const SkillsRoot = ".codex/skills"

const (
	adapterID      = "codex"
	adapterVersion = "1.1.1"
	configPath     = ".codex/config.toml"
)

// Adapter renders Codex native layouts.
type Adapter struct {
	// Skills names another realized tree Codex loads package skills from,
	// so it writes no .codex/skills copy. Empty writes .codex/skills.
	Skills string
}

// SkillsRoot is the tree Codex loads package skills from and a Codex-owned
// instruction block links them to.
func (candidate Adapter) SkillsRoot() string {
	if candidate.Skills == "" {
		return SkillsRoot
	}
	return candidate.Skills
}

// New returns the Codex adapter.
func New() Adapter { return Adapter{} }

func (Adapter) Descriptor() adapter.Descriptor {
	return adapter.Descriptor{ID: adapterID, Version: adapterVersion, Boundary: adapter.CurrentBoundaryVersion}
}

func (Adapter) Detect(_ context.Context, request adapter.DetectRequest) (adapter.Detection, error) {
	evidence, err := adapter.ExistingEvidence(request.Project,
		[]string{configPath, "AGENTS.md", "AGENTS.override.md"}, []string{SkillsRoot})
	if err != nil {
		return adapter.Detection{}, err
	}
	return adapter.Detection{Detected: len(evidence) != 0, Evidence: evidence}, nil
}

func (Adapter) SupportedArtifacts() []adapter.ArtifactKind {
	return []adapter.ArtifactKind{adapter.ArtifactHook, adapter.ArtifactRule, adapter.ArtifactScript, adapter.ArtifactSkill}
}

func (Adapter) SupportedEvents() []manifest.HookEvent { return adapter.SortedEvents() }

func (candidate Adapter) Plan(_ context.Context, request adapter.PlanRequest) (adapter.NativePlan, error) {
	items, err := planGeneratedFiles(request.Packages, candidate.SkillsRoot() == SkillsRoot)
	if err != nil {
		return adapter.NativePlan{}, err
	}
	return adapter.NativePlan{Adapter: candidate.Descriptor(), Items: items}, nil
}

func planGeneratedFiles(packages []adapter.Package, writeSkills bool) ([]adapter.PlanItem, error) {
	var items []adapter.PlanItem
	var windowsHooks bool
	for _, pkg := range adapter.SortedPackages(packages) {
		var skills []manifest.SkillArtifact
		if writeSkills {
			skills = append(skills, pkg.Manifest.Artifacts.Skills...)
		}
		sort.SliceStable(skills, func(left, right int) bool { return skills[left].ID < skills[right].ID })
		for _, skill := range skills {
			name, err := adapter.NativeArtifactName(pkg.Source, skill.ID)
			if err != nil {
				return nil, err
			}
			files, err := adapter.ReadPackageTree(pkg, skill.Path)
			if err != nil {
				return nil, fmt.Errorf("read skill %q from %s: %w", skill.ID, pkg.Source, err)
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
				return nil, err
			}
			items = append(items, adapter.PlanItem{
				Owner:  adapter.OwnerRef{Source: pkg.Source, ArtifactID: script.ID, SourcePath: script.Path, Kind: adapter.ArtifactScript},
				Target: path.Join(".codex/scripts", name, adapter.SourceBasename(script.Path)), Kind: adapter.OutputGeneratedFile, Mode: 0o755,
			})
		}
		for _, hook := range adapter.SortedHooks(pkg.Manifest.Artifacts.Hooks) {
			windowsHooks = windowsHooks || manifest.SupportsWindowsCodexHook(pkg.Manifest, hook.Event, hook.Path)
			name, err := adapter.NativeArtifactName(pkg.Source, hook.ID)
			if err != nil {
				return nil, err
			}
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: hook.ID, SourcePath: hook.Path, Kind: adapter.ArtifactHook, Event: hook.Event}
			items = append(items,
				adapter.PlanItem{Owner: owner, Target: path.Join(".codex/hooks", name, adapter.SourceBasename(hook.Path)), Kind: adapter.OutputGeneratedFile, Mode: 0o755},
				adapter.PlanItem{Owner: owner, Target: configPath, Kind: adapter.OutputConfigMerge, Mode: 0o644},
			)
		}
	}
	for _, item := range items {
		if item.Kind == adapter.OutputConfigMerge {
			items = append(items, adapter.PlanItem{Owner: adapter.HookTranslatorOwner, Target: ".codex/hooks/" + adapter.HookTranslatorBasename, Kind: adapter.OutputGeneratedFile, Mode: 0o755})
			break
		}
	}
	if windowsHooks {
		items = append(items, adapter.PlanItem{Owner: adapter.WindowsHookTranslatorOwner, Target: windowsRuntimePath, Kind: adapter.OutputGeneratedFile, Mode: 0o755})
	}
	sort.SliceStable(items, func(left, right int) bool {
		return adapter.PlanItemKey(items[left]) < adapter.PlanItemKey(items[right])
	})
	return items, nil
}

func nativeEvent(event manifest.HookEvent) (string, bool) {
	values := map[manifest.HookEvent]string{
		manifest.HookSessionStart: "SessionStart", manifest.HookSessionEnd: "SessionEnd",
		manifest.HookUserPromptSubmit: "UserPromptSubmit", manifest.HookPreToolUse: "PreToolUse",
		manifest.HookPostToolUse: "PostToolUse", manifest.HookStop: "Stop",
	}
	value, ok := values[event]
	return value, ok
}
