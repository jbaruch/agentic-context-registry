package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type hostChoiceKey struct{}

type initMigrationKey struct{}

type initMigration struct {
	source []byte
	hosts  []string
}

type Choice string

const (
	ScriptHost   Choice = "script-host"
	RuleConsumer Choice = "rule-consumer"
)

// SelectionOption is the complete configuration approved by the capability preflight.
type SelectionOption struct {
	Name   string
	Agents []string
	shared bool
}

type HostChoice func(context.Context, Choice, []SelectionOption, string) (string, error)

func WithHostChoice(ctx context.Context, ask HostChoice) context.Context {
	return context.WithValue(ctx, hostChoiceKey{}, ask)
}

func checkProjectCapabilities(ctx context.Context, root *os.Root, project *dependency.Project, packages []adapter.Package, command cli.Command) error {
	ctx = adapter.WithSkillSettings(ctx)
	originalSharing := project.SharedSkills
	var skills int
	for _, pkg := range packages {
		skills += len(pkg.Manifest.Artifacts.Skills)
	}
	needsSkills := skills > 0 && slices.Contains(project.Agents, "antigravity")
	layout, refused, err := fittingSelection(ctx, root, project, packages, originalSharing, skills > 0, len(packages) != 0 && (command == cli.CommandInit || command == cli.CommandUpdate || needsSkills))
	if err != nil {
		return realizationError(ctx, err, cli.Invocation{Command: command, ProjectDirectory: root.Name()})
	}
	if len(refused.Combinations) > 0 {
		choice, options, err := selectionOptions(ctx, root, *project, packages, refused, originalSharing, command)
		if err != nil {
			return realizationError(ctx, err, cli.Invocation{Command: command, ProjectDirectory: root.Name()})
		}
		if ask, _ := ctx.Value(hostChoiceKey{}).(HostChoice); ask != nil && len(options) > 0 {
			name, err := ask(ctx, choice, options, refused.SelectionNote)
			if err != nil {
				return err
			}
			for _, option := range options {
				if option.Name == name {
					project.Agents, project.SharedSkills = option.Agents, option.shared
					layout = (adapter.Selection{Agents: option.Agents, SharedSkills: option.shared}).SkillLayout(ctx)
					refused = nil
					break
				}
			}
		}
		if refused != nil {
			if needsSkills && slices.ContainsFunc(refused.Combinations, func(c adapter.UnsupportedCombination) bool {
				return c.AdapterID == "antigravity" && (c.Kind == adapter.ArtifactSkill || c.Kind == adapter.ArtifactScript)
			}) {
				refused.Skills = skills
			}
			refused.WouldEnableSharing = !originalSharing && choice == RuleConsumer && slices.ContainsFunc(options, func(o SelectionOption) bool { return o.shared })
			refused.Choices = selectionCommands(ctx, choice, options)
			return capabilityError(ctx, refused, command, nil, true)
		}
	}
	if skills > 0 && slices.Contains(project.Agents, "grok") {
		if err := planGrokSkills(slices.Clone(packages), layout); err != nil {
			return err
		}
	}
	if project.SharedSkills {
		project.SchemaVersion = max(project.SchemaVersion, dependency.SharedSkillsSchemaVersion)
		if skills > 0 && (!originalSharing || command == cli.CommandInstall) {
			return checkNewSharedTrees(root, packages, originalSharing)
		}
	}
	return nil
}

// fittingSelection validates project.Agents with the layout ProjectSkillLayout
// prefers. Shared folders are only preferred for Antigravity, and their longer
// skill paths in root rules must not refuse a selection the native folders fit.
func fittingSelection(ctx context.Context, root *os.Root, project *dependency.Project, packages []adapter.Package, sharing, skills, candidate bool) (adapter.SkillLayout, *adapter.UnsupportedError, error) {
	layout, shared := ProjectSkillLayout(ctx, project.Agents, sharing, skills)
	project.SharedSkills = shared
	refused, err := selectionRefusal(ctx, root, *project, packages, layout, candidate)
	if err != nil || len(refused.Combinations) == 0 || sharing || !shared {
		return layout, refused, err
	}
	native := adapter.Selection{Agents: project.Agents}.SkillLayout(ctx)
	nativeProject := *project
	nativeProject.SharedSkills = false
	nativeRefused, err := selectionRefusal(ctx, root, nativeProject, packages, native, candidate)
	if err != nil || len(nativeRefused.Combinations) != 0 {
		return layout, refused, err
	}
	project.SharedSkills = false
	return native, nativeRefused, nil
}

// ProjectSkillLayout selects the shared or native folders for a full project selection.
func ProjectSkillLayout(ctx context.Context, agents []string, shared, skills bool) (adapter.SkillLayout, bool) {
	preferShared := skills && slices.Contains(agents, "antigravity")
	selection := adapter.Selection{Agents: agents, SharedSkills: shared || preferShared}
	layout := selection.SkillLayout(ctx)
	if (!shared && preferShared && !layout.SingleDelivery()) || (shared && skills && len(layout.DuplicateSkills()) > 0) {
		selection.SharedSkills = false
		layout = selection.SkillLayout(ctx)
	}
	return layout, selection.SharedSkills
}

func selectionOptions(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, refused *adapter.UnsupportedError, sharing bool, command cli.Command) (Choice, []SelectionOption, error) {
	choice, names := recoveryChoices(project.Agents, refused)
	skills := slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Skills) > 0 })
	var options []SelectionOption
	var unrenderable error
	for _, name := range names {
		option, note, err := closestSelection(ctx, root, project, packages, choice, name, sharing, skills)
		if err != nil {
			var render *selectionRenderError
			if !errors.As(err, &render) || ctx.Err() != nil {
				return choice, nil, err
			}
			unrenderable = errors.Join(unrenderable, fmt.Errorf("cannot render %s selection: %w", name, err))
			continue
		}
		if option == nil {
			if note != "" && refused.SelectionNote == "" {
				refused.SelectionNote = note
			}
			continue
		}
		if option.shared && skills && (!sharing || command == cli.CommandInstall) {
			if err := checkNewSharedTrees(root, packages, sharing); err != nil {
				var conflict *cli.Error
				if errors.As(err, &conflict) && conflict.Code == "realization_conflict" {
					continue
				}
				return choice, nil, err
			}
		}
		options = append(options, *option)
	}
	if len(options) == 0 && unrenderable != nil {
		return choice, nil, unrenderable
	}
	return choice, options, nil
}

type selectionRenderError struct{ error }

func (err *selectionRenderError) Unwrap() error { return err.error }

func selectionCommands(ctx context.Context, choice Choice, options []SelectionOption) []string {
	var commands []string
	for _, option := range options {
		label := "  - Run "
		switch {
		case choice == RuleConsumer && option.Name == "cursor":
			label = "Remove Antigravity: "
		case choice == RuleConsumer:
			label = "Remove Cursor: "
		case len(commands) > 0:
			label = "  - Or run "
		}
		command := cli.RecoveryCommand(ctx, cli.CommandInit, option.Agents)
		commands = append(commands, label+command)
	}
	return commands
}

func recoveryChoices(agents []string, refused *adapter.UnsupportedError) (Choice, []string) {
	if slices.Contains(agents, "cursor") && slices.Contains(agents, "antigravity") && slices.ContainsFunc(refused.Combinations, func(c adapter.UnsupportedCombination) bool {
		return c.Code == string(adapter.ConflictAntigravityRuleContent) || c.Code == string(adapter.ConflictRootRuleHost)
	}) {
		return RuleConsumer, []string{"cursor", "antigravity"}
	}
	for _, c := range refused.Combinations {
		if c.AdapterID == "antigravity" && c.Kind == adapter.ArtifactScript && c.Remedy == "" {
			return ScriptHost, adapter.CompanionAgents(adapter.ArtifactScript)
		}
	}
	return "", nil
}

// Search by edit count. For equally close selections, retain existing agents
// and prefer removing an adapter that reported a conflict.
func closestSelection(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, choice Choice, name string, sharing, skills bool) (*SelectionOption, string, error) {
	agents := slices.Clone(project.Agents)
	if choice == RuleConsumer {
		agents = slices.DeleteFunc(agents, func(id string) bool { return id != name && (id == "cursor" || id == "antigravity") })
	} else if !slices.Contains(agents, name) {
		agents = append(agents, name)
	}
	queue := [][]string{agents}
	seen := map[string]bool{}
	var note string
	for len(queue) > 0 {
		ids := queue[0]
		queue = queue[1:]
		slices.Sort(ids)
		key := strings.Join(ids, ",")
		if seen[key] {
			continue
		}
		seen[key] = true
		project.Agents = ids
		layout, refused, err := fittingSelection(ctx, root, &project, packages, sharing, skills, true)
		if err != nil {
			return nil, "", err
		}
		if len(refused.Combinations) == 0 {
			if skills && slices.Contains(ids, "grok") {
				if err := planGrokSkills(slices.Clone(packages), layout); err != nil {
					var collision *cli.Error
					if !errors.As(err, &collision) || (collision.Code != "realization_failed" && collision.Code != "realization_conflict") {
						return nil, "", err
					}
					queue = append(queue, slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "grok" }))
					continue
				}
			}
			return &SelectionOption{Name: name, Agents: ids, shared: project.SharedSkills}, "", nil
		}
		if refused.SelectionNote != "" && note == "" {
			note = refused.SelectionNote
		}
		if choice == RuleConsumer && name == "antigravity" {
			for _, host := range adapter.CompanionAgents(adapter.ArtifactRule) {
				if !slices.Contains(ids, host) {
					queue = append(queue, append(slices.Clone(ids), host))
				}
			}
		}
		var other [][]string
		for i, id := range ids {
			if id == name || id == "antigravity" {
				continue
			}
			smaller := slices.Delete(slices.Clone(ids), i, i+1)
			if slices.ContainsFunc(refused.Combinations, func(c adapter.UnsupportedCombination) bool { return c.AdapterID == id }) {
				queue = append(queue, smaller)
			} else {
				other = append(other, smaller)
			}
		}
		queue = append(queue, other...)
	}
	return nil, note, nil
}

// selectionRefusal validates a proposed selection without prompting or changing it.
func selectionRefusal(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, layout adapter.SkillLayout, candidate bool) (*adapter.UnsupportedError, error) {
	visible := adapter.Selection{Agents: project.Agents, SharedSkills: project.SharedSkills}
	adapters, ids, err := selectAdapters(project.Agents, layout)
	if err != nil {
		return nil, err
	}
	var refused adapter.UnsupportedError
	for _, conflict := range layout.DuplicateSkills() {
		for _, pkg := range packages {
			for _, skill := range pkg.Manifest.Artifacts.Skills {
				refused.Combinations = append(refused.Combinations, adapter.UnsupportedCombination{AdapterID: conflict.Agents[0], Source: pkg.Source, ArtifactID: skill.ID, Kind: adapter.ArtifactSkill, Remedy: conflict.Detail})
			}
		}
	}

	policy, _ := freshness.Resolve(project.Freshness, "", false)
	withFreshness := packages
	if hook, present := freshness.HookPackage(policy); present {
		withFreshness = append(slices.Clone(packages), hook)
	}
	_, capErr := adapter.CheckCapabilities(adapters, withFreshness)
	for _, check := range []error{capErr, refuseCopilotOverlap(visible, ids, ids, true, packages)} {
		if check == nil {
			continue
		}
		var refusal *adapter.UnsupportedError
		if !errors.As(check, &refusal) {
			return nil, check
		}
		for _, combo := range refusal.Combinations {
			combo.Remedy = refusal.Guidance
			refused.Combinations = append(refused.Combinations, combo)
		}
	}
	if err := checkSelectionLayout(ctx, root, project, packages, withFreshness, adapters, layout, candidate, &refused); err != nil {
		return nil, err
	}
	return &refused, nil
}

func checkSelectionLayout(ctx context.Context, root *os.Root, project dependency.Project, packages, withFreshness []adapter.Package, adapters []adapter.Adapter, layout adapter.SkillLayout, candidate bool, refused *adapter.UnsupportedError) error {
	ids := project.Agents
	rules := slices.ContainsFunc(packages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Rules) > 0 })
	checkHosts := rules && (candidate || slices.ContainsFunc(ids, adapter.ReadsSharedRootRules))
	if !candidate && !checkHosts {
		return nil
	}
	var err error
	var source []byte
	snapshot := adapter.SnapshotFromRoot(root)
	if migration, ok := ctx.Value(initMigrationKey{}).(initMigration); ok {
		source = migration.source
		snapshot = adapter.SnapshotAfterMigration(root, migration.hosts)
	} else if !project.TrackRealized {
		source, err = loadProjectInstructions(ctx, root, ids)
		if err != nil {
			return err
		}
	}
	compiler := preserve.NewCompiler()
	var conflicts []adapter.SelectionConflict
	if checkHosts {
		conflicts, err = adapter.RuleHostConflicts(snapshot, ids, compiler, source, nil)
		if err != nil {
			return err
		}
		// This preflight can render the complete file, including the package
		// rules. Report its final size even when the root alone is oversized.
		conflicts = slices.DeleteFunc(conflicts, func(c adapter.SelectionConflict) bool { return c.Kind == adapter.ConflictAntigravityRuleContent })
	}
	if len(conflicts) == 0 && len(refused.Combinations) == 0 && (candidate || slices.Contains(ids, "antigravity")) {
		state, _, err := dependency.LoadRootStateFiles(root)
		if err != nil {
			return err
		}
		previous, err := realize.DecodeLedger(state.Lock.Realization)
		if err != nil {
			return err
		}
		evidence, err := readCheckoutEvidence(ctx, root, previous, realize.ModeDryRun, nil)
		if err != nil {
			return err
		}
		if _, _, err := configureNativeHooks(ctx, root, adapters, ids, packages); err != nil {
			return err
		}
		coordinator, err := adapter.NewCoordinator(compiler, adapters...)
		if err != nil {
			return err
		}
		coordinator.SeeAgents(ids, ids, realize.Ledger{}, layout)
		coordinator.ProjectInstructions = source
		intents, err := coordinator.Realize(ctx, snapshot, withFreshness, evidence.comparison, priorConfigOptions(previous))
		if err != nil {
			return &selectionRenderError{err}
		}
		if slices.Contains(ids, "antigravity") {
			for _, intent := range intents {
				if rules && intent.Path == adapter.AntigravityRuleFile && adapter.VerifyAntigravityRuleContent(intent.Content) != nil {
					if size := len(intent.Content); size > adapter.AntigravityRuleFileLimit {
						refused.SelectionNote = antigravitySizeNote(size)
					}
					conflicts = append(conflicts, adapter.SelectionConflict{Kind: adapter.ConflictAntigravityRuleContent, Agents: []string{"antigravity"}})
				}
			}
			if len(conflicts) == 0 {
				if project.SharedSkills {
					shared, err := adapter.SharedSkillIntents(packages)
					if err != nil {
						return &selectionRenderError{err}
					}
					intents = append(intents, shared...)
				}
				if err := verifyAntigravitySurfaces(packages, intents, previous, realize.Ledger{}, snapshot, ids, false, root.Name(), nil); err != nil {
					return &selectionRenderError{err}
				}
			}
		}
	}
	for _, conflict := range conflicts {
		remedy := ""
		switch conflict.Kind {
		case adapter.ConflictRootRuleHost:
			remedy = conflict.Detail
		case adapter.ConflictAntigravityRuleContent:
			remedy = "Shorten the package rules or root instructions so the rendered AGENTS.md fits in 24,000 bytes, and replace inline includes with ordinary links."
		default:
			remedy = "Select one instruction host this agent loads, or have the other instruction hosts import it."
		}
		for _, pkg := range packages {
			for _, rule := range pkg.Manifest.Artifacts.Rules {
				refused.Combinations = append(refused.Combinations, adapter.UnsupportedCombination{Code: string(conflict.Kind), Remedy: remedy, AdapterID: conflict.Agents[0], Source: pkg.Source, ArtifactID: rule.ID, Kind: adapter.ArtifactRule})
			}
		}
	}
	return nil
}

func antigravitySizeNote(size int) string {
	return fmt.Sprintf("AGENTS.md with package rules comes to %s bytes; Antigravity reads %s.", groupDigits(size), groupDigits(adapter.AntigravityRuleFileLimit))
}

func groupDigits(n int) string {
	digits := strconv.Itoa(n)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}
	return digits
}

// CheckInitCapabilities checks the locked manifests against the proposed setup selection.
func CheckInitCapabilities(ctx context.Context, root *os.Root, state *dependency.State, resolver *dependency.Resolver, prose []byte, hosts []string) error {
	// These adapters accept every artifact and hook event and impose no
	// cross-agent discovery limits of their own. Setup can stay offline.
	if !slices.ContainsFunc(state.Project.Agents, func(id string) bool {
		return id != "codex" && id != "claude-code" && id != "cursor"
	}) {
		return nil
	}
	if len(hosts) > 0 {
		ctx = context.WithValue(ctx, initMigrationKey{}, initMigration{source: prose, hosts: hosts})
	}
	return resolver.CheckCapabilityPackages(ctx, root, state, cli.CommandInit, checkProjectCapabilities)
}

// Before selecting a newly enabled shared tree, refuse an occupied destination.
// The realization planner independently checks ownership at apply time.
func checkNewSharedTrees(root *os.Root, packages []adapter.Package, alreadySharing bool) error {
	state, _, err := dependency.LoadRootStateFiles(root)
	if err != nil {
		return err
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return err
	}
	owned := map[string]bool{}
	for _, target := range ledger.Targets {
		if target.Owner == realize.OwnerCoordinator {
			owned[target.Path] = true
		}
	}
	for _, pkg := range packages {
		if alreadySharing && slices.ContainsFunc(state.Lock.Dependencies, func(d dependency.LockedDependency) bool { return d.Source == pkg.Source }) {
			continue
		}
		targets, err := adapter.SharedSkillTargets(pkg)
		if err != nil {
			return err
		}
		for _, file := range targets {
			if owned[file] {
				continue
			}
			if err := realize.ValidateParentDirectories(root, file); err != nil {
				return err
			}
			if _, err := root.Lstat(file); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			return cli.Error{ExitCode: cli.ExitConflict, Code: "realization_conflict", Actionable: true}.WithMessage("ACR does not own %s. Move it out of the shared skill tree and retry. Nothing was written.", file)
		}
	}
	return nil
}
