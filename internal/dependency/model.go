// Package dependency resolves project package declarations into immutable locks.
package dependency

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"go.yaml.in/yaml/v4"
)

const (
	// ProjectFilename stores requested dependency policies.
	ProjectFilename = "agents.yaml"
	// LockFilename stores immutable dependency resolutions.
	LockFilename = ".agents/registry.lock"
	// CurrentSchemaVersion is the newest schema version common to both files.
	CurrentSchemaVersion = 5
	// MinimumSchemaVersion is the oldest project and lock schema version
	// LoadState upgrades in memory.
	MinimumSchemaVersion = 1
	// BaselineSchemaVersion is written when state uses no newer feature.
	BaselineSchemaVersion = 2
	// HoldSchemaVersion is the first schema version that carries rollback
	// holds. Older versions have no place to record a barrier.
	HoldSchemaVersion = 2
	// VendorSchemaVersion is the first version that records vendor sources.
	VendorSchemaVersion = 3
	// SharedSkillsSchemaVersion is the first version that declares the shared
	// skill surface.
	SharedSkillsSchemaVersion = 4
	// LocalSchemaVersion records machine-authorized local directories.
	LocalSchemaVersion = 5
	// RealizationHashLockSchemaVersion is the first lock version that stores
	// the digest for offline verification of a complete tracked realization.
	RealizationHashLockSchemaVersion = 6
	// Project-only adapter versions: the lock does not store adapter selections.
	antigravitySchemaVersion = 6
	grokSchemaVersion        = 7
	// TrackedRealizationSchemaVersion makes older clients refuse the opt-in
	// instead of treating it as an unknown key and writing exclusions.
	TrackedRealizationSchemaVersion = 8
	// SelectedSourceProjectSchemaVersion and SelectedSourceLockSchemaVersion
	// introduce github:owner/repository#plugin in their respective formats.
	SelectedSourceProjectSchemaVersion = 9
	SelectedSourceLockSchemaVersion    = 7
	// NPMProjectSchemaVersion and NPMLockSchemaVersion introduce npm sources.
	NPMProjectSchemaVersion      = 10
	NPMLockSchemaVersion         = 8
	SkillsSHProjectSchemaVersion = 11
	SkillsSHLockSchemaVersion    = 9
	TesslProjectSchemaVersion    = 12
	copilotSchemaVersion         = 13
	TesslLockSchemaVersion       = 10
	RequestedLocal               = "local"
)

// Project describes user-requested dependency policy. SharedSkills opts the
// project into the coordinator-owned .agents/skills surface. Extra
// top-level fields are preserved so other project configuration owners can
// extend agents.yaml.
type Project struct {
	SchemaVersion int            `yaml:"schemaVersion" json:"schemaVersion"`
	Agents        []string       `yaml:"agents,omitempty" json:"agents,omitempty"`
	Freshness     string         `yaml:"freshness,omitempty" json:"freshness,omitempty"`
	SharedSkills  bool           `yaml:"sharedSkills,omitempty" json:"sharedSkills,omitempty"`
	TrackRealized bool           `yaml:"track_realized,omitempty" json:"track_realized,omitempty"`
	Dependencies  []Declaration  `yaml:"dependencies,omitempty" json:"dependencies,omitempty"`
	Extra         map[string]any `yaml:",inline" json:"-"`
}

// EnableTrackedRealization records the opt-in and stamps its project format.
func (project *Project) EnableTrackedRealization() {
	project.TrackRealized = true
	project.SchemaVersion = max(project.SchemaVersion, TrackedRealizationSchemaVersion)
}

// Declaration records one requested dependency policy. A non-nil Hold
// keeps Requested at latest while ACR resolves the held known-good reference.
type Declaration struct {
	Source    string         `yaml:"source" json:"source"`
	Requested string         `yaml:"requested" json:"requested"`
	Path      string         `yaml:"path,omitempty" json:"path,omitempty"`
	Hold      *Hold          `yaml:"hold,omitempty" json:"hold,omitempty"`
	Extra     map[string]any `yaml:",inline" json:"-"`
}

// Lockfile records immutable resolutions separately from requested policy.
// Extra top-level fields are preserved for realization ownership metadata.
type Lockfile struct {
	SchemaVersion   int                `yaml:"schemaVersion" json:"schemaVersion"`
	Dependencies    []LockedDependency `yaml:"dependencies,omitempty" json:"dependencies,omitempty"`
	Realization     map[string]any     `yaml:"realization,omitempty" json:"realization,omitempty"`
	RealizationHash string             `yaml:"realizationHash,omitempty" json:"realizationHash,omitempty"`
	Extra           map[string]any     `yaml:",inline" json:"-"`
}

// UnmarshalYAML rejects a digest under an older on-disk stamp before migration
// can normalize the version. An explicit blank or null is not an omitted key.
func (lock *Lockfile) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.MappingNode && len(node.Content) > 0 {
		lock.SchemaVersion = BaselineSchemaVersion
	}
	type wireLock Lockfile
	if err := node.Decode((*wireLock)(lock)); err != nil {
		return err
	}
	if lock.RealizationHash == "" {
		var fields struct {
			RealizationHash yaml.Node `yaml:"realizationHash"`
		}
		if err := node.Decode(&fields); err != nil {
			return err
		}
		if fields.RealizationHash.IsZero() {
			return nil
		}
	}
	if lock.SchemaVersion < RealizationHashLockSchemaVersion {
		// A lock with a newer source must name the higher floor in its recovery guidance.
		if err := lock.checkSourceVersion(); err != nil {
			return err
		}
		return realizationHashVersionError{version: lock.SchemaVersion}
	}
	if lock.RealizationHash == "" {
		return diagnostic.WithAdvice(fmt.Errorf("invalid %s realizationHash", LockFilename), "remove the empty field before recording a new full realization")
	}
	return nil
}

type realizationHashVersionError struct{ version int }

func (err realizationHashVersionError) Error() string       { return err.message(false) }
func (err realizationHashVersionError) TextMessage() string { return err.message(true) }

func (err realizationHashVersionError) message(human bool) string {
	return diagnostic.Messagef(human, "%s records realizationHash under schemaVersion %d\n"+
		"set schemaVersion %d so older ACR versions refuse the lock",
		LockFilename, err.version, RealizationHashLockSchemaVersion)
}

// LockedDependency is one reproducible package resolution.
type LockedDependency struct {
	Source         string         `yaml:"source" json:"source"`
	Requested      string         `yaml:"requested" json:"requested"`
	Path           string         `yaml:"path,omitempty" json:"path,omitempty"`
	Kind           ResolutionKind `yaml:"kind" json:"kind"`
	ReleaseID      int64          `yaml:"releaseId,omitempty" json:"releaseId,omitempty"`
	Tag            string         `yaml:"tag,omitempty" json:"tag,omitempty"`
	Commit         string         `yaml:"commit,omitempty" json:"commit,omitempty"`
	PackageVersion string         `yaml:"packageVersion,omitempty" json:"packageVersion,omitempty"`
	ContentHash    string         `yaml:"contentHash" json:"contentHash"`
	Hold           *LockHold      `yaml:"hold,omitempty" json:"hold,omitempty"`
	Extra          map[string]any `yaml:",inline" json:"-"`
}

// A decimal with an exponent outside float64 can resolve to !!str in go-yaml.
// Match the token itself before a number can be mistaken for a commit.
var plainDecimal = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)

// Check closed registry rows before decoding their scalars into Go strings.
// Decoding the mapping also checks fields inherited through YAML merges.
func checkRegistryFields(node *yaml.Node, lock bool) error {
	var identity struct {
		Source string `yaml:"source"`
	}
	if err := node.Decode(&identity); err != nil {
		return err
	}
	scheme, _, _ := strings.Cut(identity.Source, ":")
	if scheme != "skills-sh" && scheme != "tessl" {
		return nil
	}
	allowed := []string{"source", "requested"}
	if scheme == "tessl" {
		allowed = append(allowed, "hold")
	}
	if lock {
		allowed = append(allowed, "kind", "contentHash")
		if scheme == "skills-sh" {
			allowed = append(allowed, "commit")
		} else {
			allowed = append(allowed, "packageVersion")
		}
	}
	var fields map[string]yaml.Node
	if err := node.Decode(&fields); err != nil {
		return err
	}
	for field, value := range fields {
		if !slices.Contains(allowed, field) {
			return diagnostic.WithAdvice(fmt.Errorf("%s source %q cannot contain field %q", scheme, identity.Source, field), "remove it")
		}
		if value.Kind == yaml.AliasNode {
			value = *value.Alias
		}
		if field == "hold" {
			if err := checkTesslHoldFields(value, lock); err != nil {
				return fmt.Errorf("Tessl source %q: %w", identity.Source, err)
			}
			continue
		}
		if value.ShortTag() != "!!str" || value.Style == 0 && plainDecimal.MatchString(value.Value) {
			return diagnostic.WithAdvice(fmt.Errorf("%s source %q requires a string for %q", scheme, identity.Source, field), "quote the value")
		}
	}
	return nil
}

func checkTesslHoldFields(node yaml.Node, lock bool) error {
	if node.Kind != yaml.MappingNode {
		return diagnostic.WithAdvice(errors.New("hold must be a mapping"), "omit hold for an unheld dependency")
	}
	allowed := []string{"pin", "rejected", "reason"}
	if lock {
		allowed = []string{"rejectedTag"}
	}
	var fields map[string]yaml.Node
	if err := node.Decode(&fields); err != nil {
		return err
	}
	for field, value := range fields {
		if !slices.Contains(allowed, field) {
			return diagnostic.WithAdvice(fmt.Errorf("unknown hold field %q", field), "remove it")
		}
		if value.Kind == yaml.AliasNode {
			value = *value.Alias
		}
		if value.ShortTag() != "!!str" {
			return diagnostic.WithAdvice(fmt.Errorf("hold.%s must be a string", field), "quote the value")
		}
	}
	return nil
}

func (decl *Declaration) UnmarshalYAML(node *yaml.Node) error {
	type wire Declaration
	if err := checkRegistryFields(node, false); err != nil {
		return err
	}
	return node.Decode((*wire)(decl))
}

func (locked *LockedDependency) UnmarshalYAML(node *yaml.Node) error {
	type wire LockedDependency
	if err := checkRegistryFields(node, true); err != nil {
		return err
	}
	return node.Decode((*wire)(locked))
}

// The YAML encoder can emit an out-of-range number as plain text even when
// its Go value is a string. Quote numeric pins so a saved row reloads exactly.
func marshalSkillsSHRow(source string, row any) (any, error) {
	if !strings.HasPrefix(source, "skills-sh:") {
		return row, nil
	}
	var node yaml.Node
	if err := node.Encode(row); err != nil {
		return nil, err
	}
	for i := 1; i < len(node.Content); i += 2 {
		value := node.Content[i]
		if plainDecimal.MatchString(value.Value) {
			value.Style = yaml.DoubleQuotedStyle
		}
	}
	return &node, nil
}

func (decl Declaration) MarshalYAML() (any, error) {
	type wire Declaration
	return marshalSkillsSHRow(decl.Source, wire(decl))
}

func (locked LockedDependency) MarshalYAML() (any, error) {
	type wire LockedDependency
	return marshalSkillsSHRow(locked.Source, wire(locked))
}

// Reference names the resolution an operator reads as this dependency's
// version: the local path, package version, release tag, or pinned commit.
func (locked LockedDependency) Reference() string {
	if locked.Kind == ResolutionLocal {
		return "local " + locked.Path
	}
	if locked.Kind == ResolutionVendor || locked.Kind == ResolutionVersion {
		return locked.PackageVersion
	}
	if locked.Tag != "" {
		return locked.Tag
	}
	return locked.Commit
}

// ResolutionKind describes the immutable identity stored on a lock row.
type ResolutionKind string

const (
	ResolutionRelease ResolutionKind = "release"
	ResolutionCommit  ResolutionKind = "commit"
	ResolutionVersion ResolutionKind = "version"
	ResolutionVendor  ResolutionKind = "vendor"
	ResolutionLocal   ResolutionKind = "local"
)

// State is the complete dependency state for one project.
type State struct {
	// UpgradeFrom is the on-disk project stamp when a write must repair it.
	UpgradeFrom int `json:"-"`
	Project     Project
	Lock        Lockfile
}

type stateFileWriter func(*os.Root, string, []byte, os.FileMode) (bool, error)

type fileSnapshot struct {
	exists   bool
	contents []byte
	mode     os.FileMode
}

// ProjectDecodeError identifies the live agents.yaml rejected by setup or recovery.
type ProjectDecodeError struct {
	contents []byte
	err      error
}

func (err *ProjectDecodeError) Error() string { return err.err.Error() }
func (err *ProjectDecodeError) Unwrap() error { return err.err }

func (err *ProjectDecodeError) Is(target error) bool {
	other, ok := target.(*ProjectDecodeError)
	return ok && bytes.Equal(err.contents, other.contents)
}

// CoveredAgents includes configured agents and owners of existing outputs.
func (state State) CoveredAgents() ([]string, bool, error) {
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return nil, false, err
	}
	agents, shared := OutputOwners(ledger)
	agents = append(agents, state.Project.Agents...)
	slices.Sort(agents)
	return slices.Compact(agents), shared, nil
}

// OutputOwners returns the unique agents and shared surface recorded in a realization ledger.
func OutputOwners(ledger realize.Ledger) ([]string, bool) {
	var agents []string
	shared := false
	for _, target := range ledger.Targets {
		if target.Owner == realize.OwnerCoordinator {
			shared = true
			continue
		}
		for _, entry := range target.Entries {
			if !slices.Contains(agents, entry.Adapter) {
				agents = append(agents, entry.Adapter)
			}
		}
	}
	return agents, shared
}

// LockDecodeError carries the exact live lock snapshot rejected by the decoder.
type LockDecodeError struct {
	Contents []byte
	Err      error
}

func (err *LockDecodeError) Error() string { return err.Err.Error() }
func (err *LockDecodeError) Unwrap() error { return err.Err }

func (err *LockDecodeError) TextMessage() string {
	// YAML keeps the constructor cause inside its positioned error list.
	load, ok := err.Err.(*yaml.LoadErrors)
	if !ok || len(load.Errors) != 1 {
		return ""
	}
	cause, ok := errors.Unwrap(load.Errors[0]).(realizationHashVersionError)
	if !ok {
		return ""
	}
	prefix, ok := strings.CutSuffix(err.Error(), cause.Error())
	if !ok {
		return ""
	}
	return diagnostic.Escape(prefix) + cause.TextMessage()
}

// LoadState reads agents.yaml and .agents/registry.lock. Missing files produce
// empty versioned state; malformed or unsafe files fail with recovery guidance.
func LoadState(root string) (State, error) {
	state, _, err := LoadStateFiles(root)
	return state, err
}

// ErrMissingProjectWithLock identifies a lost declaration file beside a surviving lock.
var ErrMissingProjectWithLock = errors.New("agents.yaml is missing beside .agents/registry.lock; restore agents.yaml from version control or backup")

// missingProjectError refuses before any write. The project path names the
// Git restore when HEAD still holds agents.yaml.
func missingProjectError(project string) error {
	next, args := "Restore %s from backup.", []any{ProjectFilename}
	if _, err := realize.RunInspectionGit(context.Background(), project, "git show", "show", "HEAD:./"+ProjectFilename); err == nil {
		next, args = "To restore it, run\n%s", []any{cli.GitCommand(project, "restore", "--source=HEAD", "--", ProjectFilename)}
	}
	return cli.Error{Code: cli.CodeProjectStateConflict, ExitCode: cli.ExitOperational, Actionable: true, Cause: ErrMissingProjectWithLock}.
		WithMessage("%s is missing beside %s. Nothing was written.\n"+next, append([]any{ProjectFilename, LockFilename}, args...)...)
}

// LoadStateFiles returns decoded state and the exact before-images it decoded.
// Callers attach desired bytes while retaining these transaction preconditions.
func LoadStateFiles(root string) (State, []realize.StateFile, error) {
	return loadCheckoutStateFiles(root, false)
}

// LoadStateForEdit plans known project upgrades against the original before-images.
func LoadStateForEdit(root string) (State, []realize.StateFile, error) {
	return loadCheckoutStateFiles(root, true)
}

func loadCheckoutStateFiles(root string, edit bool) (State, []realize.StateFile, error) {
	projectRoot, err := openStateRoot(root)
	if err != nil {
		return State{}, nil, err
	}
	defer projectRoot.Close()
	return loadRootStateFiles(projectRoot, true, nil, edit)
}

func openStateRoot(root string) (*os.Root, error) {
	project, err := os.OpenRoot(root)
	if err != nil {
		return nil, realize.WrapProjectAccessError("open project directory to load dependency state", err)
	}
	return project, nil
}

// LoadProject reads agents.yaml alone so callers can inspect the selection
// even when the dependency lock is invalid.
func LoadProject(root string) (Project, error) {
	projectRoot, err := openStateRoot(root)
	if err != nil {
		return Project{}, err
	}
	defer projectRoot.Close()
	state, _, err := loadRootStateFiles(projectRoot, false, nil, false)
	return state.Project, err
}

// MissingProjectLock detects a configured checkout before reading or changing its state.
func MissingProjectLock(root *os.Root) bool {
	if _, err := root.Lstat(LockFilename); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_, err := root.Stat(ProjectFilename)
	return err == nil
}

// CheckMissingProjectLock lets a pending rollback restore the lock or declarations first.
func CheckMissingProjectLock(root *os.Root, platform string) error {
	if !MissingProjectLock(root) {
		return nil
	}
	images, _, err := realize.RootRecoveryBeforeImages(root, ProjectFilename, LockFilename)
	if err != nil || len(images) != 0 {
		return err
	}
	// Report a declaration the command cannot read before the lock it lacks.
	state, _, err := LoadRootStateFiles(root)
	if err != nil {
		return err
	}
	// A layout this host can never run gets the platform refusal, not a
	// recovery for a lock it could not use anyway.
	if err := CheckWindowsProjectState(state); err != nil {
		return err
	}
	return MissingLockError(root.Name(), platform)
}

// MissingLockError gives the recovery command for a configured checkout.
func MissingLockError(project, platform string) *cli.Error {
	failure := cli.Error{Code: "realization_failed", ExitCode: cli.ExitOperational, Actionable: true}
	if platform == "windows" {
		return failure.WithMessage("%s is missing. Restore it from a backup or rebuild it on a supported Unix host.", LockFilename)
	}
	state, _, err := LoadStateForEdit(project)
	if err != nil {
		return failure.WithMessage("%s is missing. Restore it from a backup. ACR could not read the declared packages: %v", LockFilename, err)
	}
	commands := state.Project.SchemaUpgradeCommands(project)
	failure.Message = LockFilename + " is missing. Restore it from a backup if you have one. Otherwise, to resolve the declared packages (latest may select newer versions), run\n" + strings.Join(commands, "\n")
	return &failure
}

// LoadRootStateFiles reads state and its before-images from the selected checkout.
func LoadRootStateFiles(projectRoot *os.Root) (State, []realize.StateFile, error) {
	return loadRootStateFiles(projectRoot, true, nil, false)
}

// LoadRootStateForEdit is LoadStateForEdit bound to an open checkout.
func LoadRootStateForEdit(projectRoot *os.Root) (State, []realize.StateFile, error) {
	return loadRootStateFiles(projectRoot, true, nil, true)
}

// LockMatchesRollbackProject reports whether a verified agents.yaml before-image
// and the live lock still form a usable pair in an interrupted state write.
func LockMatchesRollbackProject(root *os.Root) bool {
	images, _, err := realize.RootRecoveryBeforeImages(root, ProjectFilename)
	if err != nil || images[ProjectFilename] == nil {
		return false
	}
	_, files, err := loadRootStateFiles(root, true, images[ProjectFilename], false)
	return err == nil && files[1].BeforeExists
}

// LockImageFits reports whether contents decode as a lock that agrees with
// project, pins source and records generated files, so restoring it would let
// that source be removed.
func LockImageFits(project Project, contents []byte, source string) bool {
	lock := Lockfile{}
	if yaml.Unmarshal(contents, &lock) != nil || migrateState(&project, &lock) != nil || validateState(project, lock) != nil {
		return false
	}
	return lock.Realization != nil && slices.ContainsFunc(lock.Dependencies, func(locked LockedDependency) bool { return locked.Source == source })
}

func loadRootStateFiles(projectRoot *os.Root, includeLock bool, projectImage []byte, edit bool) (State, []realize.StateFile, error) {
	project := Project{SchemaVersion: BaselineSchemaVersion}
	lock := Lockfile{SchemaVersion: BaselineSchemaVersion}
	var files []realize.StateFile
	for _, item := range []struct {
		path        string
		target      any
		description string
	}{
		{ProjectFilename, &project, "project file"},
		{LockFilename, &lock, "lockfile"},
	} {
		if item.path == LockFilename {
			if !includeLock {
				continue
			}
			if _, err := validateStateDirectory(projectRoot); err != nil {
				return State{}, nil, fmt.Errorf("load %s: %w", LockFilename, err)
			}
		}
		var before fileSnapshot
		var err error
		if item.path == ProjectFilename && projectImage != nil {
			before = fileSnapshot{exists: true, contents: projectImage}
		} else {
			before, err = snapshotFile(projectRoot, item.path)
		}
		if err == nil && before.exists {
			if item.path == LockFilename {
				// YAML skips the decoder for null and absent documents. Only a
				// decoded lock mapping may supply the legacy default version.
				lock.SchemaVersion = 0
			}
			err = yaml.Unmarshal(before.contents, item.target)
			if err != nil {
				if item.path == ProjectFilename {
					err = &ProjectDecodeError{contents: before.contents, err: err}
				} else {
					err = &LockDecodeError{Contents: before.contents, Err: err}
				}
			}
		}
		if err != nil {
			return State{}, nil, diagnostic.WithAdvice(fmt.Errorf("load %s: %w", item.path, err), fmt.Sprintf("fix or remove the invalid %s and retry", item.description))
		}
		files = append(files, realize.StateFile{Path: item.path, BeforeExists: before.exists,
			BeforeContent: before.contents, BeforeMode: uint32(before.mode.Perm())})
	}
	// Plan the edit in memory. Keep the original bytes for the checked write.
	if err := checkSchemaVersion(ProjectFilename, project.SchemaVersion, copilotSchemaVersion); err != nil {
		return State{}, nil, err
	}
	var upgradeFrom int
	declared, feature := requiredProjectSchema(project)
	required := projectSchemaFloor(project, declared)
	// A plain v1 file already receives the baseline upgrade on its next write.
	if project.SchemaVersion < required && (required > BaselineSchemaVersion || feature != "") {
		upgradeFrom = project.SchemaVersion
		if edit {
			project.SchemaVersion = required
		}
	}
	failure := func(err error) error {
		if upgradeFrom != 0 && !edit {
			err = diagnostic.WithAdvice(err, fmt.Sprintf("upgrade agents.yaml to schemaVersion %d with", required))
			for _, command := range project.SchemaUpgradeCommands(projectRoot.Name()) {
				err = diagnostic.WithAdvice(err, command)
			}
			return err
		}
		return err
	}
	if err := validateProjectState(projectRoot.Name(), project, lock); err != nil {
		if !files[0].BeforeExists && len(lock.Dependencies) != 0 {
			return State{}, nil, missingProjectError(projectRoot.Name())
		}
		return State{}, nil, failure(err)
	}
	if required, agentID := requiredAdapterSchema(project.Agents); project.SchemaVersion < required {
		return State{}, nil, failure(diagnostic.WithAdvice(fmt.Errorf("%s selects %s under schemaVersion %d", ProjectFilename, agentID, project.SchemaVersion), fmt.Sprintf("set schemaVersion %d in %s", required, ProjectFilename)))
	}
	if err := migrateState(&project, &lock); err != nil {
		return State{}, nil, failure(err)
	}
	sortState(&project, &lock)
	return State{Project: project, Lock: lock, UpgradeFrom: upgradeFrom}, files, nil
}

// WriteState writes stable YAML for both requested and locked dependency state.
func WriteState(root string, state State) error {
	return writeStateWith(root, state, writeStateFile)
}

func writeStateFile(root *os.Root, filename string, contents []byte, mode os.FileMode) (bool, error) {
	err := writeFileAtomic(root, filename, contents, mode)
	return err == nil, err
}

// MarshalState validates, normalizes, sorts, and encodes both state files.
// It is used by the realization engine to journal state before the first
// native output is changed.
func MarshalState(state State) ([]byte, []byte, error) {
	if err := migrateState(&state.Project, &state.Lock); err != nil {
		return nil, nil, err
	}
	if err := validateState(state.Project, state.Lock); err != nil {
		return nil, nil, err
	}
	sortState(&state.Project, &state.Lock)
	projectData, err := yaml.Marshal(state.Project)
	if err != nil {
		return nil, nil, diagnostic.WithAdvice(fmt.Errorf("encode %s: %w", ProjectFilename, err), "report the invalid project state")
	}
	lockData, err := yaml.Marshal(state.Lock)
	if err != nil {
		return nil, nil, diagnostic.WithAdvice(fmt.Errorf("encode %s: %w", LockFilename, err), "report the invalid lock state")
	}
	return projectData, lockData, nil
}

func writeStateWith(root string, state State, writer stateFileWriter) (err error) {
	project, err := realize.ClaimProject(root)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, project.Close()) }()
	return writeClaimedState(project.Root(), state, writer)
}

// WriteSetupState commits the exact pair used to approve a setup change under the setup claim.
func WriteSetupState(project *os.Root, before []realize.StateFile, state State) error {
	files, err := prepareStateWrites(before, state)
	if err != nil {
		return err
	}
	return writeRootStateWith(project, files[0].Content, files[1].Content, before, writeStateFile)
}

func writeClaimedState(project *os.Root, state State, writer stateFileWriter) error {
	projectData, lockData, err := MarshalState(state)
	if err != nil {
		return err
	}
	if err := realize.VerifyProjectRoot(project); err != nil {
		return err
	}
	return writeRootStateWith(project, projectData, lockData, nil, writer)
}

func writeRootStateWith(projectRoot *os.Root, projectData, lockData []byte, expected []realize.StateFile, writer stateFileWriter) error {
	agentsDirectoryExisted, err := validateStateDirectory(projectRoot)
	if err != nil {
		return err
	}
	projectBefore, err := snapshotFile(projectRoot, ProjectFilename)
	if err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("snapshot %s: %w", ProjectFilename, err), "keep the project state stable and retry")
	}
	lockBefore, err := snapshotFile(projectRoot, LockFilename)
	if err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("snapshot %s: %w", LockFilename, err), "keep the project state stable and retry")
	}
	if expected != nil {
		for i, current := range []fileSnapshot{projectBefore, lockBefore} {
			if !matchesStateFile(expected[i], current) {
				return stateChanged(expected[i].Path)
			}
		}
	}
	projectReplaced, err := writer(projectRoot, ProjectFilename, projectData, 0o644)
	if err != nil {
		return rollbackWriteError(projectRoot, ProjectFilename, err, projectBefore, lockBefore, projectReplaced, false, agentsDirectoryExisted)
	}
	lockReplaced, err := writer(projectRoot, LockFilename, lockData, 0o644)
	if err != nil {
		return rollbackWriteError(projectRoot, LockFilename, err, projectBefore, lockBefore, projectReplaced, lockReplaced, agentsDirectoryExisted)
	}
	return nil
}

func readRegularFile(root *os.Root, filename string) ([]byte, os.FileMode, error) {
	info, err := root.Lstat(filename)
	if err != nil {
		return nil, 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s must be a regular file, not a symlink or special file", filename)
	}
	file, err := root.Open(filename)
	if err != nil {
		return nil, 0, err
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("inspect opened file: %w", err)
	}
	currentInfo, err := root.Lstat(filename)
	if err != nil {
		return nil, 0, fmt.Errorf("inspect file after opening: %w", err)
	}
	if currentInfo.Mode()&os.ModeSymlink != 0 || !currentInfo.Mode().IsRegular() || !os.SameFile(openedInfo, currentInfo) {
		return nil, 0, diagnostic.WithAdvice(fmt.Errorf("%s changed while being opened", filename), "retry with a stable regular file")
	}
	contents, err := io.ReadAll(io.LimitReader(file, (8<<20)+1))
	if err != nil {
		return nil, 0, fmt.Errorf("read file: %w", err)
	}
	if len(contents) > 8<<20 {
		return nil, 0, diagnostic.WithAdvice(fmt.Errorf("state file exceeds 8 MiB"), "remove unexpected content and retry")
	}
	return contents, info.Mode().Perm(), nil
}

func writeFileAtomic(root *os.Root, filename string, contents []byte, mode os.FileMode) error {
	directory := path.Dir(filename)
	if directory != "." {
		if info, err := root.Lstat(directory); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return fmt.Errorf("parent %q must be a directory, not a symlink or special file", directory)
			}
		} else if errors.Is(err, os.ErrNotExist) {
			if err := root.MkdirAll(directory, 0o755); err != nil {
				return fmt.Errorf("create parent directory: %w", err)
			}
		} else {
			return fmt.Errorf("inspect parent directory: %w", err)
		}
	}
	if info, err := root.Lstat(filename); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("destination %q must be a regular file, not a symlink or special file", filename)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect destination: %w", err)
	}
	temporaryName, err := temporaryStateName(directory)
	if err != nil {
		return err
	}
	temporary, err := root.OpenFile(temporaryName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	defer root.Remove(temporaryName)
	if err := temporary.Chmod(mode.Perm()); err != nil {
		temporary.Close()
		return fmt.Errorf("set temporary file permissions: %w", err)
	}
	written, err := temporary.Write(contents)
	if err != nil {
		temporary.Close()
		return fmt.Errorf("write temporary file: %w", err)
	}
	if written != len(contents) {
		temporary.Close()
		return fmt.Errorf("write temporary file: %w", io.ErrShortWrite)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err := root.Rename(temporaryName, filename); err != nil {
		return fmt.Errorf("replace destination: %w", err)
	}
	return nil
}

func validateStateDirectory(root *os.Root) (bool, error) {
	info, err := root.Lstat(".agents")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, diagnostic.WithAdvice(fmt.Errorf("inspect .agents: %w", err), "verify the project state directory and retry")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, diagnostic.WithAdvice(fmt.Errorf(".agents must be a directory, not a symlink or special file"), "replace it with a directory and retry")
	}
	return true, nil
}

func snapshotFile(root *os.Root, filename string) (fileSnapshot, error) {
	contents, mode, err := readRegularFile(root, filename)
	if errors.Is(err, os.ErrNotExist) {
		return fileSnapshot{}, nil
	}
	if err != nil {
		return fileSnapshot{}, err
	}
	return fileSnapshot{exists: true, contents: contents, mode: mode}, nil
}

func rollbackWriteError(root *os.Root, failedFile string, writeErr error, projectBefore, lockBefore fileSnapshot, projectReplaced, lockReplaced, agentsDirectoryExisted bool) error {
	var rollbackErrors []error
	if lockReplaced {
		if err := restoreFile(root, LockFilename, lockBefore); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore %s: %w", LockFilename, err))
		}
	}
	if projectReplaced {
		if err := restoreFile(root, ProjectFilename, projectBefore); err != nil {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("restore %s: %w", ProjectFilename, err))
		}
	}
	if !agentsDirectoryExisted {
		if err := root.Remove(".agents"); err != nil && !errors.Is(err, os.ErrNotExist) {
			rollbackErrors = append(rollbackErrors, fmt.Errorf("remove newly created .agents directory: %w", err))
		}
	}
	if len(rollbackErrors) != 0 {
		return diagnostic.WithAdvice(diagnostic.WithAdvice(fmt.Errorf("write %s: %w", failedFile, writeErr), fmt.Sprintf("rollback also failed: %v", errors.Join(rollbackErrors...))), fmt.Sprintf("restore %s and %s from version control before retrying", ProjectFilename, LockFilename))
	}
	return diagnostic.WithAdvice(fmt.Errorf("write %s: %w", failedFile, writeErr), "both state files were restored, so verify the project directory is writable and retry")
}

func restoreFile(root *os.Root, filename string, snapshot fileSnapshot) error {
	if snapshot.exists {
		return writeFileAtomic(root, filename, snapshot.contents, snapshot.mode)
	}
	if err := root.Remove(filename); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func temporaryStateName(directory string) (string, error) {
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate temporary file name: %w", err)
	}
	return path.Join(directory, ".acr-state-"+hex.EncodeToString(random[:])), nil
}

func resolvedReference(declaration Declaration) string {
	if declaration.Hold != nil {
		return declaration.Hold.Pin
	}
	return declaration.Requested
}

func validateState(project Project, lock Lockfile) error {
	return validateProjectState("", project, lock)
}

func validateProjectState(directory string, project Project, lock Lockfile) error {
	if err := checkSchemaVersion(ProjectFilename, project.SchemaVersion, copilotSchemaVersion); err != nil {
		return err
	}
	if err := checkSchemaVersion(LockFilename, lock.SchemaVersion, TesslLockSchemaVersion); err != nil {
		return err
	}
	if required, feature := requiredProjectSchema(project); required >= SelectedSourceProjectSchemaVersion && project.SchemaVersion < required {
		return sourceVersionError(ProjectFilename, feature, project.SchemaVersion, required)
	}
	if err := lock.checkSourceVersion(); err != nil {
		return err
	}
	if project.TrackRealized && project.SchemaVersion < TrackedRealizationSchemaVersion {
		return diagnostic.WithAdvice(fmt.Errorf("%s opts into track_realized under schemaVersion %d", ProjectFilename, project.SchemaVersion), fmt.Sprintf("set schemaVersion %d so older ACR versions refuse the file", TrackedRealizationSchemaVersion))
	}
	if lock.RealizationHash != "" {
		if !contentHashPattern.MatchString(lock.RealizationHash) {
			return diagnostic.WithAdvice(fmt.Errorf("invalid %s realizationHash", LockFilename), "remove the invalid field before recording a new full realization")
		}
		if len(lock.Realization) == 0 {
			return diagnostic.WithAdvice(fmt.Errorf("%s realizationHash requires realization", LockFilename), "restore the reviewed lock or remove the hash and record a new full realization")
		}
	}
	declarations := make(map[string]Declaration, len(project.Dependencies))
	if err := validateProjectFields(project, declarations); err != nil {
		return diagnostic.WithContext(ProjectFilename, err)
	}
	if err := validateLockedDependencies(directory, lock, declarations); err != nil {
		return diagnostic.WithContext(LockFilename, err)
	}
	return nil
}

func validateProjectFields(project Project, declarations map[string]Declaration) error {
	seenAgents := make(map[string]struct{}, len(project.Agents))
	for index, agentID := range project.Agents {
		switch agentID {
		case "claude-code", "codex", "cursor", "antigravity", "grok", "copilot":
		default:
			return diagnostic.WithAdvice(fmt.Errorf("agents[%d] has unsupported adapter %q", index, agentID), "use claude-code, codex, cursor, antigravity, grok, or copilot")
		}
		if _, exists := seenAgents[agentID]; exists {
			return diagnostic.WithAdvice(fmt.Errorf("agent adapter %q is selected more than once", agentID), "keep one entry")
		}
		seenAgents[agentID] = struct{}{}
	}
	switch project.Freshness {
	case "", "outdated", "install", "none":
	default:
		return diagnostic.WithAdvice(fmt.Errorf("freshness has unsupported policy %q", project.Freshness), "use outdated, install, or none")
	}
	for index, declaration := range project.Dependencies {
		scheme, err := SourceScheme(declaration.Source)
		if err != nil {
			return fmt.Errorf("dependencies[%d].source: %w", index, err)
		}
		if err := validateRequestedForScheme(scheme, declaration.Requested); err != nil {
			return fmt.Errorf("dependencies[%d].requested: %w", index, err)
		}
		if declaration.Requested == RequestedLocal && strings.Contains(declaration.Source, "#") {
			return diagnostic.WithAdvice(fmt.Errorf("dependencies[%d].source: local dependencies cannot select a GitHub plugin", index), "install the plugin's local directory instead")
		}
		if err := validateLocalPath(declaration.Requested, declaration.Path); err != nil {
			return fmt.Errorf("dependencies[%d].path: %w", index, err)
		}
		if err := validateHold(declaration.Hold, declaration.Requested, scheme); err != nil {
			return fmt.Errorf("dependencies[%d]: %w", index, err)
		}
		if scheme == SchemeSkillsSH && (declaration.Hold != nil || declaration.Path != "" || len(declaration.Extra) != 0) {
			return fmt.Errorf("skills-sh declaration %q supports only source and requested", declaration.Source)
		}
		if scheme == SchemeTessl && (declaration.Path != "" || len(declaration.Extra) != 0) {
			return fmt.Errorf("Tessl declaration %q supports only source, requested, and hold", declaration.Source)
		}
		if scheme == SchemeNPM {
			for _, field := range []string{"artifacts", "replaces"} {
				if _, present := declaration.Extra[field]; present {
					return diagnostic.WithAdvice(fmt.Errorf("npm dependency %s does not support %s", declaration.Source, field), "remove the field to install its whole skill set")
				}
			}
		}
		if _, exists := declarations[declaration.Source]; exists {
			return diagnostic.WithAdvice(fmt.Errorf("dependency %q is declared more than once", declaration.Source), "keep one requested policy")
		}
		declarations[declaration.Source] = declaration
	}
	return nil
}

func validateLockedDependencies(directory string, lock Lockfile, declarations map[string]Declaration) error {
	seenLocks := make(map[string]struct{}, len(lock.Dependencies))
	for index, dependency := range lock.Dependencies {
		scheme, err := SourceScheme(dependency.Source)
		if err != nil {
			return fmt.Errorf("locked dependencies[%d].source: %w", index, err)
		}
		if _, exists := seenLocks[dependency.Source]; exists {
			return diagnostic.WithAdvice(fmt.Errorf("dependency %q is locked more than once", dependency.Source), fmt.Sprintf("regenerate %s", LockFilename))
		}
		seenLocks[dependency.Source] = struct{}{}
		declaration, declared := declarations[dependency.Source]
		if !declared {
			return diagnostic.WithAdvice(fmt.Errorf("locked dependency %q is not declared in %s", dependency.Source, ProjectFilename), "restore the matching declaration in agents.yaml or restore the matching lock from backup")
		}
		if dependency.Path != declaration.Path {
			return diagnostic.WithAdvice(fmt.Errorf("locked path for %s differs from its declaration", dependency.Source), "run explicit path install to refresh")
		}
		if dependency.Requested != declaration.Requested {
			return diagnostic.WithAdvice(fmt.Errorf("locked dependency %q requests %q but %s requests %q", dependency.Source, dependency.Requested, ProjectFilename, declaration.Requested), "restore the matching project and lock revisions, then apply the intended change with `"+cli.ProjectCommand(directory, "acr", "install")+"`")
		}
		if scheme == SchemeSkillsSH {
			if err := validateSkillsSHResolution(dependency); err != nil {
				return err
			}
			continue
		}
		if scheme == SchemeTessl {
			if err := validateTesslResolution(dependency); err != nil {
				return err
			}
			if err := validateLockHold(directory, dependency.Source, declaration.Hold, dependency.Hold); err != nil {
				return err
			}
			if declaration.Hold != nil && (dependency.Hold == nil || dependency.PackageVersion != declaration.Hold.Pin) {
				return diagnostic.WithAdvice(fmt.Errorf("locked Tessl package %q does not match its declared hold", dependency.Source), "restore the reviewed lock or remove its row and explicitly reinstall")
			}
			continue
		}
		if validateRequestedForScheme(scheme, dependency.Requested) != nil || dependency.PackageVersion == "" || !contentHashPattern.MatchString(dependency.ContentHash) {
			return diagnostic.WithAdvice(fmt.Errorf("locked dependency %q is incomplete", dependency.Source), "restore the reviewed lock or remove this invalid row before reinstalling the package")
		}
		if err := validateLockHold(directory, dependency.Source, declaration.Hold, dependency.Hold); err != nil {
			return err
		}
		// A held dependency requests latest but resolves its known-good pin, so
		// the release/commit consistency rules key off the pin, not the request.
		resolved := resolvedReference(declaration)
		if dependency.Requested == RequestedLocal && dependency.Kind != ResolutionLocal {
			return fmt.Errorf("local dependency %s must have kind local", dependency.Source)
		}
		switch dependency.Kind {
		case ResolutionVersion:
			if scheme != SchemeNPM {
				return diagnostic.WithAdvice(fmt.Errorf("locked version %q must use an npm source", dependency.Source), "restore the reviewed lock or remove this invalid row before reinstalling the package")
			}
			if err := validateNPMResolution(dependency, resolved); err != nil {
				return err
			}
		case ResolutionLocal:
			if scheme != SchemeGitHub || dependency.Requested != RequestedLocal || dependency.Path == "" || dependency.ReleaseID != 0 || dependency.Tag != "" || dependency.Commit != "" || dependency.Hold != nil {
				return diagnostic.WithAdvice(fmt.Errorf("locked local %q has inconsistent metadata", dependency.Source), "run explicit path install to refresh")
			}
		case ResolutionRelease:
			if scheme != SchemeGitHub || !fullCommitPattern.MatchString(dependency.Commit) || dependency.ReleaseID <= 0 || dependency.Tag == "" || isCommitRequest(resolved) || resolved != "latest" && dependency.Tag != resolved {
				return diagnostic.WithAdvice(fmt.Errorf("locked release %q has inconsistent release metadata or requested policy", dependency.Source), "restore the reviewed lock or remove this invalid row before reinstalling the package")
			}
		case ResolutionCommit:
			if scheme != SchemeGitHub || !fullCommitPattern.MatchString(dependency.Commit) || dependency.ReleaseID != 0 || dependency.Tag != "" || !isCommitRequest(resolved) || !strings.HasPrefix(dependency.Commit, strings.ToLower(resolved)) {
				return diagnostic.WithAdvice(fmt.Errorf("locked commit %q has inconsistent commit metadata or requested policy", dependency.Source), "restore the reviewed lock or remove this invalid row before reinstalling the package")
			}
		case ResolutionVendor:
			if scheme != SchemeVendor || dependency.Requested != "vendored" || dependency.ReleaseID != 0 || dependency.Tag != "" || dependency.Commit != "" || dependency.Hold != nil {
				return diagnostic.WithAdvice(fmt.Errorf("locked vendor %q has inconsistent vendor metadata", dependency.Source), "restore the reviewed vendor lock before repeating the migration")
			}
		default:
			return diagnostic.WithAdvice(fmt.Errorf("locked dependency %q has unsupported kind %q", dependency.Source, dependency.Kind), "restore the reviewed lock or use the ACR version that wrote it")
		}
	}
	return nil
}

func validateRequestedForScheme(scheme Scheme, requested string) error {
	switch scheme {
	case SchemeTessl:
		if requested != "latest" && !packageref.TesslVersion.MatchString(requested) {
			return errors.New("Tessl requires latest or an exact semantic version, for example tessl:workspace/package@1.2.3")
		}
		return nil
	case SchemeSkillsSH:
		if requested != "latest" && !fullCommitPattern.MatchString(requested) {
			return errors.New("skills-sh requested must be latest or a full lowercase commit")
		}
		return nil
	case SchemeNPM:
		if requested != "latest" && !isNPMVersion(requested) {
			return errors.New("npm requested version must be latest or an exact stable version such as 1.2.3")
		}
		return nil
	case SchemeVendor:
		if requested != "vendored" {
			return errors.New("vendored dependencies must use requested: vendored")
		}
		return nil
	case SchemeGitHub:
		if requested == RequestedLocal {
			return nil
		}
		if requested == "vendored" {
			return errors.New("GitHub dependencies cannot use requested: vendored")
		}
		return validateRequested(requested)
	default:
		return fmt.Errorf("unsupported source scheme %q", scheme)
	}
}

func validateSkillsSHResolution(lock LockedDependency) error {
	if !packageref.SkillsSHSource.MatchString(lock.Source) || lock.Kind != ResolutionCommit || !fullCommitPattern.MatchString(lock.Commit) ||
		lock.Requested != "latest" && lock.Requested != lock.Commit || !contentHashPattern.MatchString(lock.ContentHash) ||
		lock.PackageVersion != "" || lock.ReleaseID != 0 || lock.Tag != "" || lock.Path != "" || lock.Hold != nil || len(lock.Extra) != 0 {
		return diagnostic.WithAdvice(fmt.Errorf("locked skills-sh dependency %q has inconsistent commit metadata or requested policy", lock.Source), "restore the reviewed lock or remove this invalid row before reinstalling the package")
	}
	return nil
}

func validateNPMResolution(lock LockedDependency, resolved string) error {
	if lock.Kind != ResolutionVersion || !isNPMVersion(lock.PackageVersion) ||
		!contentHashPattern.MatchString(lock.ContentHash) || resolved != "latest" && resolved != lock.PackageVersion ||
		lock.Commit != "" || lock.Tag != "" || lock.ReleaseID != 0 || lock.Path != "" ||
		lock.Hold != nil && (!isNPMVersion(lock.Hold.RejectedTag) || lock.Hold.RejectedReleaseID != 0 || lock.Hold.RejectedCommit != "") {
		return diagnostic.WithAdvice(fmt.Errorf("locked npm package %q has inconsistent version metadata or requested policy", lock.Source), "restore the reviewed lock or remove this invalid row before reinstalling the package")
	}
	return nil
}

func (lock Lockfile) checkSourceVersion() error {
	ledger, err := realize.DecodeLedger(lock.Realization)
	if err != nil {
		return fmt.Errorf("invalid %s realization ledger: %w", LockFilename, err)
	}
	if required, feature := requiredLockSchema(lock, ledger.SchemaVersion); required >= SelectedSourceLockSchemaVersion && lock.SchemaVersion < required {
		return sourceVersionError(LockFilename, feature, lock.SchemaVersion, required)
	}
	return nil
}

func sourceVersionError(filename, feature string, version, required int) error {
	return diagnostic.WithAdvice(fmt.Errorf("%s records %s under schemaVersion %d", filename, feature, version), fmt.Sprintf("set schemaVersion %d so older ACR versions refuse the file", required))
}

func sortState(project *Project, lock *Lockfile) {
	sort.Strings(project.Agents)
	sort.SliceStable(project.Dependencies, func(left, right int) bool {
		return project.Dependencies[left].Source < project.Dependencies[right].Source
	})
	sort.SliceStable(lock.Dependencies, func(left, right int) bool {
		return lock.Dependencies[left].Source < lock.Dependencies[right].Source
	})
}

func findDeclaration(declarations []Declaration, source string) (int, bool) {
	for index := range declarations {
		if declarations[index].Source == source {
			return index, true
		}
	}
	return 0, false
}

func findLock(dependencies []LockedDependency, source string) (int, bool) {
	for index := range dependencies {
		if dependencies[index].Source == source {
			return index, true
		}
	}
	return 0, false
}
