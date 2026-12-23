package adapter

import (
	"io/fs"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// SortedPackages returns a stable-sorted copy of packages ordered by Source.
func SortedPackages(packages []Package) []Package {
	result := append([]Package(nil), packages...)
	sort.SliceStable(result, func(left, right int) bool { return result[left].Source < result[right].Source })
	return result
}

// SortedScripts returns a stable-sorted copy of script artifacts ordered by ID.
func SortedScripts(values []manifest.ScriptArtifact) []manifest.ScriptArtifact {
	result := append([]manifest.ScriptArtifact(nil), values...)
	sort.SliceStable(result, func(left, right int) bool { return result[left].ID < result[right].ID })
	return result
}

// SortedHooks returns a stable-sorted copy of hook artifacts ordered by ID.
func SortedHooks(values []manifest.HookArtifact) []manifest.HookArtifact {
	result := append([]manifest.HookArtifact(nil), values...)
	sort.SliceStable(result, func(left, right int) bool { return result[left].ID < result[right].ID })
	return result
}

// PlanItemKey returns the stable ordering key for a plan item.
func PlanItemKey(item PlanItem) string {
	return strings.Join([]string{item.Target, string(item.Kind), item.Owner.Source, item.Owner.ArtifactID, item.Owner.SourcePath, string(item.Owner.Event)}, "\x00")
}

// GeneratedOutput constructs an Output for a generated file.
func GeneratedOutput(target string, mode fs.FileMode, owner OwnerRef, content []byte) Output {
	return Output{Target: target, Mode: mode, Kind: OutputGeneratedFile, File: &GeneratedFile{Owner: owner, Content: content}}
}

// OutputOwnerKey returns the stable secondary ordering key for an Output within
// the same target, used to break ties when two outputs share a Target.
func OutputOwnerKey(output Output) string {
	if output.File != nil {
		return output.File.Owner.Source + "\x00" + output.File.Owner.ArtifactID + "\x00" + output.File.Owner.SourcePath
	}
	return output.Target
}

// CandidateByPath returns the first CandidateFile whose Path matches target.
func CandidateByPath(files []CandidateFile, target string) (CandidateFile, bool) {
	for _, file := range files {
		if file.Path == target {
			return file, true
		}
	}
	return CandidateFile{}, false
}

// PlannedHook returns the owner's hook declaration from the request packages,
// or the zero declaration when no package declares it.
func PlannedHook(request ValidateRequest, owner OwnerRef) manifest.HookArtifact {
	for _, pkg := range request.Packages {
		if pkg.Source != owner.Source {
			continue
		}
		for _, hook := range pkg.Manifest.Artifacts.Hooks {
			if hook.ID == owner.ArtifactID {
				return hook
			}
		}
	}
	return manifest.HookArtifact{}
}

// PlannedConfigMergeOwners returns the OwnerRefs of plan items that target the
// given path with kind OutputConfigMerge. It serves the claudecode and codex
// adapters. Cursor's plannedHookOwners is kept adapter-local because it
// collects ALL plan-item owners without filtering by target or kind.
func PlannedConfigMergeOwners(plan NativePlan, target string) []OwnerRef {
	var result []OwnerRef
	for _, item := range plan.Items {
		if item.Target == target && item.Kind == OutputConfigMerge {
			result = append(result, item.Owner)
		}
	}
	return result
}
