// Package claudecode implements the Claude Code native adapter.
package claudecode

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

const (
	adapterID      = "claude-code"
	adapterVersion = "1.0.5"
	settingsPath   = ".claude/settings.json"
)

// Adapter renders Claude Code native layouts.
type Adapter struct{}

// New returns the Claude Code adapter.
func New() Adapter { return Adapter{} }

func (Adapter) Descriptor() adapter.Descriptor {
	return adapter.Descriptor{ID: adapterID, Version: adapterVersion, Boundary: adapter.CurrentBoundaryVersion}
}

func (Adapter) Detect(_ context.Context, request adapter.DetectRequest) (adapter.Detection, error) {
	evidence, err := adapter.ExistingEvidence(request.Project,
		[]string{".claude/CLAUDE.md", settingsPath, "CLAUDE.md"}, []string{".claude/skills"})
	if err != nil {
		return adapter.Detection{}, err
	}
	// Claude Code worktree setups symlink settings.local.json. Existence in any
	// form is evidence; the file is never read, so its type cannot fail detection.
	if directories, ok := request.Project.(adapter.DirectorySnapshot); ok {
		entries, err := directories.ReadDir(".claude")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return adapter.Detection{}, fmt.Errorf("inspect detection evidence %q: %w", ".claude", err)
		}
		for _, entry := range entries {
			if entry.Path == ".claude/settings.local.json" {
				evidence = append(evidence, entry.Path)
				sort.Strings(evidence)
			}
		}
	}
	return adapter.Detection{Detected: len(evidence) != 0, Evidence: evidence}, nil
}

func (Adapter) SupportedArtifacts() []adapter.ArtifactKind {
	return []adapter.ArtifactKind{adapter.ArtifactHook, adapter.ArtifactRule, adapter.ArtifactScript, adapter.ArtifactSkill}
}

func (Adapter) SupportedEvents() []manifest.HookEvent { return adapter.SortedEvents() }

func (candidate Adapter) Plan(_ context.Context, request adapter.PlanRequest) (adapter.NativePlan, error) {
	items, err := planGeneratedFiles(request.Packages)
	if err != nil {
		return adapter.NativePlan{}, err
	}
	return adapter.NativePlan{Adapter: candidate.Descriptor(), Items: items}, nil
}

func planGeneratedFiles(packages []adapter.Package) ([]adapter.PlanItem, error) {
	var items []adapter.PlanItem
	for _, pkg := range adapter.SortedPackages(packages) {
		skills := append([]manifest.SkillArtifact(nil), pkg.Manifest.Artifacts.Skills...)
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
					Target: path.Join(".claude/skills", name, relative), Kind: adapter.OutputGeneratedFile, Mode: mode,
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
				Target: path.Join(".claude/scripts", name, adapter.SourceBasename(script.Path)), Kind: adapter.OutputGeneratedFile, Mode: 0o755,
			})
		}
		for _, hook := range adapter.SortedHooks(pkg.Manifest.Artifacts.Hooks) {
			name, err := adapter.NativeArtifactName(pkg.Source, hook.ID)
			if err != nil {
				return nil, err
			}
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: hook.ID, SourcePath: hook.Path, Kind: adapter.ArtifactHook, Event: hook.Event}
			items = append(items,
				adapter.PlanItem{Owner: owner, Target: path.Join(".claude/hooks", name, adapter.SourceBasename(hook.Path)), Kind: adapter.OutputGeneratedFile, Mode: 0o755},
				adapter.PlanItem{Owner: owner, Target: settingsPath, Kind: adapter.OutputConfigMerge, Mode: 0o644},
			)
		}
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
