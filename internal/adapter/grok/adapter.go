// Package grok realizes rules, skills and supported hooks for the Grok CLI.
package grok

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

const (
	adapterID      = "grok"
	adapterVersion = "1.1.0"
	// SkillsRoot is Grok's own skill tree.
	SkillsRoot = ".grok/skills"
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
	return []manifest.HookEvent{manifest.HookPreToolUse, manifest.HookSessionStart}
}

func (candidate Adapter) Plan(_ context.Context, request adapter.PlanRequest) (adapter.NativePlan, error) {
	files, err := candidate.skillFiles(request.Packages)
	if err != nil {
		return adapter.NativePlan{}, err
	}
	items := make([]adapter.PlanItem, 0, len(files))
	for _, file := range files {
		items = append(items, adapter.PlanItem{Owner: file.owner, Target: file.target, Kind: adapter.OutputGeneratedFile, Mode: file.mode})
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
			Target: file.target, Mode: file.mode, Kind: adapter.OutputGeneratedFile,
			File: &adapter.GeneratedFile{Owner: file.owner, Content: file.content},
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

type skillFile struct {
	owner   adapter.OwnerRef
	target  string
	mode    fs.FileMode
	content []byte
}

// skillFiles is the one skill projection Plan and Render both emit.
func (candidate Adapter) skillFiles(packages []adapter.Package) ([]skillFile, error) {
	var files []skillFile
	if candidate.Skills != SkillsRoot {
		return nil, nil
	}
	for _, pkg := range sortedPackages(packages) {
		references, err := adapter.PackageSkillReferences(pkg, SkillsRoot)
		if err != nil {
			return nil, err
		}
		skills := append([]manifest.SkillArtifact(nil), pkg.Manifest.Artifacts.Skills...)
		sort.SliceStable(skills, func(left, right int) bool { return skills[left].ID < skills[right].ID })
		for _, skill := range skills {
			name, err := adapter.NativeArtifactName(pkg.Source, skill.ID)
			if err != nil {
				return nil, err
			}
			tree, err := adapter.ReadPackageTree(pkg, skill.Path)
			if err != nil {
				return nil, fmt.Errorf("read skill %q from %s: %w", skill.ID, pkg.Source, err)
			}
			for _, file := range tree {
				relative := strings.TrimPrefix(strings.TrimPrefix(file.Path, skill.Path), "/")
				mode := fs.FileMode(0o644)
				if file.Mode.Perm()&0o111 != 0 {
					mode = 0o755
				}
				files = append(files, skillFile{
					owner:   adapter.OwnerRef{Source: pkg.Source, ArtifactID: skill.ID, SourcePath: file.Path, Kind: adapter.ArtifactSkill},
					target:  path.Join(SkillsRoot, name, relative),
					mode:    mode,
					content: adapter.RebasePackageFileReferences(file, references),
				})
			}
		}
	}
	return files, nil
}

func sortedPackages(packages []adapter.Package) []adapter.Package {
	result := append([]adapter.Package(nil), packages...)
	sort.SliceStable(result, func(left, right int) bool { return result[left].Source < result[right].Source })
	return result
}
