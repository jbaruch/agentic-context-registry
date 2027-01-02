// Package opencode realizes rules, skills and hooks for OpenCode.
//
// OpenCode runs hooks as JavaScript plugins. Each package hook becomes one
// generated plugin under .opencode/plugins that hands the event to the hook's
// own command through the shared runtime in .opencode/hooks/acr-hook.js.
package opencode

import (
	"context"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const (
	adapterID      = "opencode"
	adapterVersion = "1.0.0"
	// SkillsRoot is OpenCode's own project skill tree.
	SkillsRoot = ".opencode/skills"
)

// Adapter projects OpenCode's native files and links to the selected skill
// tree. OpenCode also discovers .claude/skills and .agents/skills, so when
// another agent or the shared surface writes one of those trees, Skills names
// it and this adapter writes no copy of its own.
type Adapter struct {
	Skills string
}

// New returns the OpenCode adapter that writes its own skill tree.
func New() Adapter { return Adapter{Skills: SkillsRoot} }

// SkillsRoot is the tree an OpenCode-owned instruction block links skills to.
func (candidate Adapter) SkillsRoot() string { return candidate.Skills }

func (Adapter) Descriptor() adapter.Descriptor {
	return adapter.Descriptor{ID: adapterID, Version: adapterVersion, Boundary: adapter.CurrentBoundaryVersion}
}

// Detect reports the project config files OpenCode reads. The skill and
// instruction trees are not evidence: other agents share them.
func (Adapter) Detect(_ context.Context, request adapter.DetectRequest) (adapter.Detection, error) {
	evidence, err := adapter.ExistingEvidence(request.Project, []string{
		"opencode.json", "opencode.jsonc", ".opencode/opencode.json", ".opencode/opencode.jsonc",
	}, nil)
	if err != nil {
		return adapter.Detection{}, err
	}
	return adapter.Detection{Detected: len(evidence) != 0, Evidence: evidence}, nil
}

func (Adapter) SupportedArtifacts() []adapter.ArtifactKind {
	return []adapter.ArtifactKind{adapter.ArtifactHook, adapter.ArtifactRule, adapter.ArtifactSkill}
}

// SupportedEvents lists every hook event except session-end, which OpenCode
// never emits.
func (Adapter) SupportedEvents() []manifest.HookEvent { return slices.Clone(supportedEvents) }

func (candidate Adapter) Plan(_ context.Context, request adapter.PlanRequest) (adapter.NativePlan, error) {
	files, err := candidate.skillFiles(request.Packages)
	if err != nil {
		return adapter.NativePlan{}, err
	}
	items := make([]adapter.PlanItem, 0, len(files))
	for _, file := range files {
		items = append(items, adapter.PlanItem{Owner: file.Owner, Target: file.Target, Kind: adapter.OutputGeneratedFile, Mode: file.Mode})
	}
	plan := adapter.NativePlan{Adapter: candidate.Descriptor(), Items: items}
	err = planHooks(&plan, request.Packages)
	return plan, err
}

func (candidate Adapter) Render(_ context.Context, request adapter.RenderRequest) ([]adapter.Output, error) {
	files, err := candidate.skillFiles(request.Packages)
	if err != nil {
		return nil, err
	}
	outputs := make([]adapter.Output, 0, len(files))
	for _, file := range files {
		outputs = append(outputs, adapter.Output{
			Target: file.Target, Mode: file.Mode, Kind: adapter.OutputGeneratedFile,
			File: &adapter.GeneratedFile{Owner: file.Owner, Content: file.Content},
		})
	}
	hooks, err := renderHooks(request.Packages)
	return append(outputs, hooks...), err
}

func (Adapter) Validate(_ context.Context, request adapter.ValidateRequest) error {
	if err := adapter.ValidateFileProjection(request, SkillsRoot); err != nil {
		return err
	}
	return validateHooks(request)
}

func (candidate Adapter) skillFiles(packages []adapter.Package) ([]adapter.SkillFile, error) {
	if candidate.Skills != SkillsRoot {
		return nil, nil
	}
	return adapter.ProjectSkillFiles(packages, SkillsRoot)
}
