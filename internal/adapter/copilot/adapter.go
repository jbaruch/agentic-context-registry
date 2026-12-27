// Package copilot realizes rules, skills and supported hooks for the GitHub Copilot CLI.
package copilot

import (
	"context"
	"maps"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const (
	adapterID      = "copilot"
	adapterVersion = "1.0.0"
	// SkillsRoot is Copilot's own skill tree.
	SkillsRoot = ".github/skills"
)

// Adapter projects Copilot's native files and links to the selected skill tree.
type Adapter struct {
	Skills  string
	GitRoot bool
}

// New returns the Copilot adapter that writes its own skill tree.
func New() Adapter { return Adapter{Skills: SkillsRoot} }

// SkillsRoot is the tree a Copilot-owned instruction block links skills to.
func (candidate Adapter) SkillsRoot() string { return candidate.Skills }

func (Adapter) Descriptor() adapter.Descriptor {
	return adapter.Descriptor{ID: adapterID, Version: adapterVersion, Boundary: adapter.CurrentBoundaryVersion}
}

func (Adapter) Detect(_ context.Context, request adapter.DetectRequest) (adapter.Detection, error) {
	evidence, err := adapter.ExistingEvidence(request.Project, []string{".github/copilot/settings.json", ".github/copilot/settings.local.json"}, nil)
	if err != nil {
		return adapter.Detection{}, err
	}
	return adapter.Detection{Detected: len(evidence) != 0, Evidence: evidence}, nil
}

func (Adapter) SupportedArtifacts() []adapter.ArtifactKind {
	return []adapter.ArtifactKind{adapter.ArtifactHook, adapter.ArtifactRule, adapter.ArtifactSkill}
}

func (candidate Adapter) SupportedEvents() []manifest.HookEvent {
	if !candidate.GitRoot {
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
	hooks, err := candidate.renderHooks(request.Packages)
	if err != nil {
		return adapter.NativePlan{}, err
	}
	for _, output := range hooks {
		if output.File != nil {
			plan.Items = append(plan.Items, adapter.PlanItem{Owner: output.File.Owner, Target: output.Target, Kind: output.Kind, Mode: output.Mode})
			continue
		}
		ownsVersion, err := adapter.OwnJSONHookVersion(request.Project, request.Previous, adapterID, HooksConfig, adapter.CopilotHookVersionOwner)
		if err != nil {
			return adapter.NativePlan{}, err
		}
		if ownsVersion {
			plan.Items = append(plan.Items, adapter.PlanItem{Owner: adapter.CopilotHookVersionOwner, Target: output.Target, Kind: output.Kind, Mode: output.Mode})
		}
		for _, entry := range output.Config.Entries {
			plan.Items = append(plan.Items, adapter.PlanItem{Owner: entry.Owner, Target: output.Target, Kind: output.Kind, Mode: output.Mode})
		}
	}
	return plan, nil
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
	if err != nil || len(hooks) == 0 {
		return outputs, err
	}
	if slices.ContainsFunc(request.Plan.Items, func(item adapter.PlanItem) bool { return item.Owner == adapter.CopilotHookVersionOwner }) {
		config := hooks[len(hooks)-1].Config
		config.Entries = append(config.Entries, adapter.ConfigEntry{Owner: adapter.CopilotHookVersionOwner, Kind: adapter.ConfigField, Key: "version", EncodedValue: []byte("1")})
	}
	return append(outputs, hooks...), nil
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
