package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Selection is the answered init selection.
type Selection struct {
	Agents    []string
	Freshness string
	Track     bool
	// SharedSkills is the stored shared skill layout. Stored reports it and
	// Apply never writes it.
	SharedSkills bool
}

// Result reports what the project declares after Apply.
type Result struct {
	Changed       bool     `json:"changed"`
	Agents        []string `json:"agents"`
	Freshness     string   `json:"freshness"`
	TrackRealized bool     `json:"track_realized,omitempty"`
}

// Configured reports whether the project already has an agents.yaml. Absence,
// not an empty agents list, is what makes a project unconfigured: a project
// that deliberately selected nothing must not be asked again on every install.
// Anything present but not a regular file is left for LoadState to refuse.
func Configured(root string) (bool, error) {
	info, err := os.Lstat(filepath.Join(root, dependency.ProjectFilename))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

// Stored returns the selections the project already records. A project with no
// agents.yaml reports an empty selection.
func Stored(root string) (Selection, error) {
	state, err := dependency.LoadState(root)
	if err != nil {
		return Selection{}, err
	}
	return Selection{Agents: append([]string(nil), state.Project.Agents...), Freshness: state.Project.Freshness, Track: state.Project.TrackRealized, SharedSkills: state.Project.SharedSkills}, nil
}

// Apply writes selection through the ordinary dependency-state transaction, so
// every other field — dependencies, holds, and unknown top-level keys other
// owners add — is preserved. Re-applying the same selection reports no change
// and writes nothing, and a dry run never writes.
func Apply(ctx context.Context, root string, selection Selection, dryRun bool) (result Result, err error) {
	state, err := dependency.LoadState(root)
	if err != nil {
		return Result{}, err
	}
	agents := append([]string(nil), selection.Agents...)
	sort.Strings(agents)
	selectionResult := func(project dependency.Project) Result {
		return Result{
			Changed:       !reflect.DeepEqual(project.Agents, agents) || project.Freshness != selection.Freshness || selection.Track && !project.TrackRealized,
			Agents:        agents,
			Freshness:     selection.Freshness,
			TrackRealized: selection.Track || project.TrackRealized,
		}
	}
	result = selectionResult(state.Project)
	if !result.Changed || dryRun {
		return result, nil
	}
	project, release, err := realize.ClaimSetupMutation(ctx, root, selection.Track)
	if err != nil {
		return Result{}, err
	}
	defer func() { err = errors.Join(err, release()) }()
	// Realization may have changed the stored state before we claimed it.
	state, _, err = dependency.LoadRootStateFiles(project)
	if err != nil {
		return Result{}, err
	}
	result = selectionResult(state.Project)
	if !result.Changed {
		return result, nil
	}
	state.Project.Agents = agents
	state.Project.Freshness = selection.Freshness
	if selection.Track {
		state.Project.EnableTrackedRealization()
	}
	if err := dependency.WriteRootState(project, state); err != nil {
		return Result{}, err
	}
	return result, nil
}
