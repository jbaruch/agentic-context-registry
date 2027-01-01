package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"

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
	// SharedSkills is the stored shared skill layout. Stored reports it and
	// Apply preserves it.
	SharedSkills bool
}

// Result reports what the project declares after initialization.
type Result struct {
	Changed           bool       `json:"changed"`
	Agents            []string   `json:"agents"`
	Freshness         string     `json:"freshness"`
	TrackRealized     bool       `json:"track_realized,omitempty"`
	InstructionHosts  []string   `json:"instructionHosts,omitempty"`
	HasLockedPackages bool       `json:"-"`
	Previous          []string   `json:"-"`
	SharingNotice     cli.Notice `json:"-"`
	InstructionNotice string     `json:"-"`

	Project dependency.Project  `json:"-"`
	Lock    dependency.Lockfile `json:"-"`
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
	state, _, err := dependency.LoadStateForEdit(root)
	if err != nil {
		return Selection{}, err
	}
	return Selection{Agents: append([]string(nil), state.Project.Agents...), Freshness: state.Project.Freshness, Track: state.Project.TrackRealized, SharedSkills: state.Project.SharedSkills}, nil
}

type CapabilityCheck func(context.Context, *os.Root, *dependency.State, []byte, []string) error

// Initialize saves the selection and migrates tracked project instructions.
// A dry run reports the planned changes without writing them.
func Initialize(ctx context.Context, root string, selection Selection, dryRun bool, check CapabilityCheck) (result Result, err error) {
	readRoot, err := realize.OpenProjectRoot(root)
	if err != nil {
		return Result{}, err
	}
	defer readRoot.Close()
	agents := append([]string(nil), selection.Agents...)
	sort.Strings(agents)
	var sharingNotice cli.Notice
	var sharedSkills bool
	var checked []realize.StateFile
	var checkedMigration instructionMigration
	var before []realize.StateFile
	plan := func(root *os.Root) (dependency.State, Result, instructionMigration, error) {
		state, files, err := dependency.LoadRootStateForEdit(root)
		if err != nil {
			return dependency.State{}, Result{}, instructionMigration{}, err
		}
		if expected := selection.Expected; expected != nil && (files[0].BeforeExists != expected.Exists || !bytes.Equal(files[0].BeforeContent, expected.Content)) {
			return dependency.State{}, Result{}, instructionMigration{}, errors.New("agents.yaml changed while choosing agents. Retry acr init")
		}
		before = files
		project := state.Project
		var migration instructionMigration
		if !(selection.Track || project.TrackRealized) {
			migration, err = planInstructionMigration(ctx, root, state)
			if err != nil {
				return dependency.State{}, Result{}, instructionMigration{}, err
			}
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
				sharedSkills = state.Project.SharedSkills
				agents = state.Project.Agents
			} else if !reflect.DeepEqual(checked, files) || !reflect.DeepEqual(checkedMigration, migration) {
				return dependency.State{}, Result{}, instructionMigration{}, errors.New("project state changed during setup preflight. Retry acr init")
			}
			// The layout check runs once, so later passes reuse its decision.
			state.Project.SharedSkills = sharedSkills
		}
		if state.Project.SharedSkills != project.SharedSkills {
			sharingNotice, err = dependency.SharedSkillsNotice(files[0].BeforeContent, state.Project.SharedSkills, dryRun)
			if err != nil {
				return dependency.State{}, Result{}, instructionMigration{}, err
			}
		}
		result := Result{
			InstructionHosts:  migration.hosts,
			InstructionNotice: migration.notice,
			SharingNotice:     sharingNotice,
			Project:           project,
			Lock:              state.Lock,
			HasLockedPackages: len(state.Lock.Dependencies) > 0,
			Changed:           state.UpgradeFrom != 0 || sharingNotice.Code != "" || !reflect.DeepEqual(project.Agents, agents) || project.Freshness != selection.Freshness || selection.Track && !project.TrackRealized,
			Agents:            agents,
			Previous:          project.Agents,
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

// StoredSnapshot returns the selection and its agents.yaml bytes together
// so Initialize can detect edits made while the user chose agents.
func StoredSnapshot(root string) (Selection, Snapshot, error) {
	state, files, err := dependency.LoadStateForEdit(root)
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
