package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Selection is the answered init selection.
type Selection struct {
	Expected  *Snapshot // Project settings displayed by the interactive editor.
	Agents    []string
	Freshness string
	Track     bool
	// SharedSkills records the stored layout or an explicit opt-in during init.
	SharedSkills bool
}

// Result reports what the project declares after Apply.
type Result struct {
	Changed           bool       `json:"changed"`
	Agents            []string   `json:"agents"`
	Freshness         string     `json:"freshness"`
	TrackRealized     bool       `json:"track_realized,omitempty"`
	InstructionHosts  []string   `json:"instructionHosts,omitempty"`
	HasLockedPackages bool       `json:"-"`
	SharingNotice     cli.Notice `json:"-"`
	InstructionNotice string     `json:"-"`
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
func Apply(ctx context.Context, root string, selection Selection, dryRun bool) (Result, error) {
	return apply(ctx, root, selection, dryRun, false, nil)
}

// Initialize also migrates tracked project instructions on explicit init.
func Initialize(ctx context.Context, root string, selection Selection, dryRun bool, checks ...CapabilityCheck) (Result, error) {
	var check CapabilityCheck
	if len(checks) > 0 {
		check = checks[0]
	}
	return apply(ctx, root, selection, dryRun, true, check)
}

type CapabilityCheck func(context.Context, *os.Root, *dependency.State, []byte, []string) error

func apply(ctx context.Context, root string, selection Selection, dryRun, initializing bool, check CapabilityCheck) (result Result, err error) {
	readRoot, err := realize.OpenProjectRoot(root)
	if err != nil {
		return Result{}, err
	}
	defer readRoot.Close()
	agents := append([]string(nil), selection.Agents...)
	sort.Strings(agents)
	var sharingNotice cli.Notice
	var checked []realize.StateFile
	var checkedMigration instructionMigration
	var before []realize.StateFile
	plan := func(root *os.Root) (dependency.State, Result, instructionMigration, error) {
		state, files, err := dependency.LoadRootStateFiles(root)
		if err != nil {
			return dependency.State{}, Result{}, instructionMigration{}, err
		}
		if expected := selection.Expected; expected != nil && (files[0].BeforeExists != expected.Exists || !bytes.Equal(files[0].BeforeContent, expected.Content)) {
			return dependency.State{}, Result{}, instructionMigration{}, errors.New("agents.yaml changed while choosing agents. Retry acr init")
		}
		before = files
		project := state.Project
		var migration instructionMigration
		if initializing && !(selection.Track || project.TrackRealized) {
			migration, err = planInstructionMigration(ctx, root, state)
			if err != nil {
				return dependency.State{}, Result{}, instructionMigration{}, err
			}
		}
		if initializing && selection.SharedSkills {
			state.Project.SharedSkills = true
			state.Project.SchemaVersion = max(state.Project.SchemaVersion, dependency.SharedSkillsSchemaVersion)
		}
		if check != nil {
			if checked == nil {
				checked, checkedMigration = files, migration
				state.Project.Agents = agents
				state.Project.Freshness = selection.Freshness
				state.Project.TrackRealized = project.TrackRealized || selection.Track
				if err := check(ctx, root, &state, migration.prose, migration.hosts); err != nil {
					return dependency.State{}, Result{}, instructionMigration{}, err
				}
				agents = state.Project.Agents
			} else if !reflect.DeepEqual(checked, files) || !reflect.DeepEqual(checkedMigration, migration) {
				return dependency.State{}, Result{}, instructionMigration{}, errors.New("project state changed during setup preflight. Retry acr init")
			}
		}
		if state.Project.SharedSkills && !project.SharedSkills {
			sharingNotice, err = dependency.SharedSkillsNotice(files[0].BeforeContent, dryRun)
			if err != nil {
				return dependency.State{}, Result{}, instructionMigration{}, err
			}
		}
		result := Result{
			InstructionHosts:  migration.hosts,
			InstructionNotice: migration.notice,
			SharingNotice:     sharingNotice,
			HasLockedPackages: len(state.Lock.Dependencies) > 0,
			Changed:           sharingNotice.Code != "" || !reflect.DeepEqual(project.Agents, agents) || project.Freshness != selection.Freshness || selection.Track && !project.TrackRealized,
			Agents:            agents,
			Freshness:         selection.Freshness,
			TrackRealized:     selection.Track || project.TrackRealized,
		}
		return state, result, migration, err
	}
	_, result, migration, err := plan(readRoot)
	if err != nil || dryRun || !result.Changed && len(migration.hosts) == 0 {
		result.Changed = result.Changed || len(migration.hosts) != 0
		return result, err
	}
	project, release, err := realize.ClaimSetupMutation(ctx, root, selection.Track)
	if err != nil {
		return Result{}, err
	}
	sourceCreated := false
	defer func() {
		err = errors.Join(err, release())
		if err != nil && sourceCreated {
			err = instructionSourceCreatedError(err)
		}
	}()
	// Realization may have changed the stored state before we claimed it.
	state, result, migration, err := plan(project)
	if err != nil {
		return Result{}, err
	}
	if len(migration.hosts) != 0 {
		if err := migration.create(project); err != nil {
			return Result{}, err
		}
		sourceCreated = true
	}
	if !result.Changed {
		result.Changed = len(migration.hosts) != 0
		return result, nil
	}
	state.Project.Agents = agents
	if sharingNotice.Code != "" {
		state.Project.SharedSkills = true
		state.Project.SchemaVersion = max(state.Project.SchemaVersion, dependency.SharedSkillsSchemaVersion)
	}
	state.Project.Freshness = selection.Freshness
	if selection.Track {
		state.Project.EnableTrackedRealization()
	}
	if err := dependency.WriteSetupState(project, before, state); err != nil {
		return Result{}, err
	}
	return result, nil
}

// Snapshot is the agents.yaml before-image a proposal was built from.
type Snapshot struct {
	Exists  bool
	Content []byte
}

// StoredSnapshot returns the stored selection and the exact agents.yaml
// before-image it was decoded from, so a proposal and the compare-and-set in
// SelectAgents rest on one read. The error names the state file that failed.
func StoredSnapshot(root string) (Selection, Snapshot, error) {
	state, files, err := dependency.LoadStateFiles(root)
	if err != nil {
		return Selection{}, Snapshot{}, err
	}
	var snapshot Snapshot
	for _, file := range files {
		if file.Path == dependency.ProjectFilename {
			snapshot = Snapshot{Exists: file.BeforeExists, Content: file.BeforeContent}
		}
	}
	project := state.Project
	return Selection{Agents: append([]string(nil), project.Agents...), Freshness: project.Freshness, Track: project.TrackRealized, SharedSkills: project.SharedSkills}, snapshot, nil
}

// Selected is what SelectAgents did. Stored is the agents stored when it
// returned. Written reports that it replaced them. Conflicts is the refusal
// that stopped the write when the live instruction layout rejects the
// selection.
type Selected struct {
	Stored    []string
	Written   bool
	Conflicts []adapter.SelectionConflict
}

// SelectAgents replaces only the stored agents, and only while agents.yaml
// still holds exactly the before-image snapshot (a deleted file included) and layout accepts the selection
// under the setup claim, so any change another acr init or an editor made
// meanwhile is kept and a selection realization would refuse is never written.
func SelectAgents(ctx context.Context, root string, snapshot Snapshot, agents []string, layout Layout) (selected Selected, err error) {
	project, release, err := realize.ClaimSetupMutation(ctx, root, false)
	if err != nil {
		return Selected{}, err
	}
	defer func() { err = errors.Join(err, release()) }()
	state, before, err := dependency.LoadRootStateFiles(project)
	if err != nil {
		return Selected{}, err
	}
	current, err := project.ReadFile(dependency.ProjectFilename)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Selected{}, err
	}
	if exists != snapshot.Exists || !bytes.Equal(current, snapshot.Content) {
		return Selected{Stored: state.Project.Agents}, nil
	}
	if conflicts := layout.Conflicts(agents); len(conflicts) != 0 {
		return Selected{Stored: state.Project.Agents, Conflicts: conflicts}, nil
	}
	state.Project.Agents = append([]string(nil), agents...)
	if err := dependency.WriteSetupState(project, before, state); err != nil {
		return Selected{}, err
	}
	return Selected{Stored: state.Project.Agents, Written: true}, nil
}
