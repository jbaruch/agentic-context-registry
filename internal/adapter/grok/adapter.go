// Package grok realizes rules, skills and supported hooks for the Grok CLI.
package grok

import (
	"context"
	"maps"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const (
	adapterID      = "grok"
	adapterVersion = "1.2.0"
	// SkillsRoot is Grok's own skill tree.
	SkillsRoot = adapter.GrokSkillsRoot
	// configPath is the project marker grok inspect reported as a config layer.
	configPath = ".grok/config.toml"
)

// Adapter renders Grok CLI rules and skills. Skills is the one skill tree
// Grok shows. Grok also loads .claude/skills, .cursor/skills and
// .agents/skills, and grok 1.0.92 inspect listed an ACR skill once per tree,
// so when another agent writes one of those trees Skills names it and this
// adapter writes no copy of its own.
type Adapter struct {
	Skills string
	// GitPrefix is nil without a verified POSIX Git layout. An empty string
	// denotes the Git root, otherwise the prefix includes a trailing slash.
	GitPrefix *string
}

// New returns the Grok adapter that writes its own skill tree.
func New() Adapter { return Adapter{Skills: SkillsRoot} }

// SkillsRoot is the tree a Grok-owned instruction block links skills to.
func (candidate Adapter) SkillsRoot() string { return candidate.Skills }

func (Adapter) Descriptor() adapter.Descriptor {
	return adapter.Descriptor{ID: adapterID, Version: adapterVersion, Boundary: adapter.CurrentBoundaryVersion}
}

func (Adapter) Detect(_ context.Context, request adapter.DetectRequest) (adapter.Detection, error) {
	evidence, err := adapter.ExistingEvidence(request.Project, []string{configPath}, nil)
	if err != nil {
		return adapter.Detection{}, err
	}
	return adapter.Detection{Detected: len(evidence) != 0, Evidence: evidence}, nil
}

func (Adapter) SupportedArtifacts() []adapter.ArtifactKind {
	return []adapter.ArtifactKind{adapter.ArtifactHook, adapter.ArtifactRule, adapter.ArtifactSkill}
}

func (candidate Adapter) SupportedEvents() []manifest.HookEvent {
	if candidate.GitPrefix == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(nativeEvents))
}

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
	err = candidate.planHooks(&plan, request.Packages)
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
	hooks, err := candidate.renderHooks(request.Packages)
	return append(outputs, hooks...), err
}

func (candidate Adapter) Validate(_ context.Context, request adapter.ValidateRequest) error {
	if err := adapter.ValidateFileProjection(request, SkillsRoot); err != nil {
		return err
	}
	return candidate.validateHooks(request)
}

func (candidate Adapter) skillFiles(packages []adapter.Package) ([]adapter.SkillFile, error) {
	if candidate.Skills != SkillsRoot {
		return nil, nil
	}
	return adapter.ProjectSkillFiles(packages, SkillsRoot)
}
