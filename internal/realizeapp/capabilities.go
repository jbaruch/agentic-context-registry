package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type selectionChoiceKey struct{}
type sharingConfirmationKey struct{}

func WithSharingConfirmation(ctx context.Context, confirm func(context.Context) error) context.Context {
	return context.WithValue(ctx, sharingConfirmationKey{}, confirm)
}

type initMigrationKey struct{}

type initMigration struct {
	source []byte
	hosts  []string
}

// SelectionOption is the complete configuration approved by the capability preflight.
type SelectionOption struct {
	Removed string
	Agents  []string
	shared  bool
}

type SelectionChoice func(context.Context, []SelectionOption, string) (*SelectionOption, error)

func WithSelectionChoice(ctx context.Context, ask SelectionChoice) context.Context {
	return context.WithValue(ctx, selectionChoiceKey{}, ask)
}

func checkProjectCapabilities(ctx context.Context, root *os.Root, project *dependency.Project, packages []adapter.Package, command cli.Command) error {
	originalSharing := project.SharedSkills
	var skills int
	for _, pkg := range packages {
		skills += len(pkg.Manifest.Artifacts.Skills)
	}
	autoShare := skills > 0 && slices.Contains(project.Agents, "antigravity")
	project.SharedSkills = originalSharing || autoShare
	refused, err := selectionRefusal(ctx, root, *project, packages, len(packages) != 0 && (command == cli.CommandInit || command == cli.CommandUpdate || autoShare))
	if err != nil {
		return realizationError(ctx, err, command)
	}
	if len(refused.Combinations) > 0 {
		options, err := selectionOptions(ctx, root, *project, packages, refused, originalSharing)
		if err != nil {
			return realizationError(ctx, err, command)
		}
		if ask, _ := ctx.Value(selectionChoiceKey{}).(SelectionChoice); ask != nil && len(options) > 0 {
			option, err := ask(ctx, options, refused.TextMessage())
			if err != nil {
				return err
			}
			project.Agents, project.SharedSkills = option.Agents, option.shared
		} else {
			if autoShare {
				refused.Skills = skills
			}
			refused.WouldEnableSharing = !originalSharing && slices.ContainsFunc(options, func(o SelectionOption) bool { return o.shared })
			refused.Choices = SelectionCommands(ctx, options, refused.WouldEnableSharing)
			failure := capabilityError(ctx, refused, command, true)
			if cli.IsFirstInstall(ctx) && len(options) > 0 && slices.ContainsFunc(refused.Combinations, func(c adapter.UnsupportedCombination) bool {
				switch adapter.ConflictKind(c.Code) {
				case adapter.ConflictAntigravityRuleHost, adapter.ConflictGrokRuleHost, adapter.ConflictCopilotRuleHost:
					return true
				}
				return (c.AdapterID == "grok" || c.AdapterID == "copilot") && c.Kind == adapter.ArtifactSkill
			}) {
				failure.ExitCode, failure.Code = cli.ExitUsage, "usage"
			}
			return failure
		}
	}
	if project.SharedSkills {
		project.SchemaVersion = max(project.SchemaVersion, dependency.SharedSkillsSchemaVersion)
		if !originalSharing {
			if confirm, _ := ctx.Value(sharingConfirmationKey{}).(func(context.Context) error); confirm != nil {
				return confirm(ctx)
			}
			recovery := cli.SetupRecoveryCommand(ctx, project.Agents, true)
			if retry := cli.AfterSetupCommand(ctx, command); retry != "" {
				recovery += "\nThen retry: " + retry
			}
			return &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true, Message: "Antigravity needs sharedSkills enabled to load plugin skills. Nothing was written. To share plugin skills with agents that read .agents/skills, run\n" + recovery}
		}
	}
	return nil
}

func selectionOptions(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, refused *adapter.UnsupportedError, sharing bool) ([]SelectionOption, error) {
	skills := slices.ContainsFunc(packages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Skills) > 0 })
	requested := project.Agents
	validate := func(ids []string) (valid, shared bool, err error) {
		project.Agents = ids
		project.SharedSkills = sharing || skills && slices.Contains(project.Agents, "antigravity")
		valid, err = validSelection(ctx, root, project, packages, refused)
		return valid, project.SharedSkills, err
	}
	options, err := VerifiedRemovals(requested, refused.Combinations[0].AdapterID, validate)
	if err != nil || len(options) > 0 || !cli.IsFirstInstall(ctx) {
		return options, err
	}
	// Antigravity needs a companion to deliver standalone scripts.
	if !slices.ContainsFunc(refused.Combinations, func(c adapter.UnsupportedCombination) bool {
		return c.AdapterID == "antigravity" && c.Kind == adapter.ArtifactScript
	}) {
		return nil, nil
	}
	ids := []string{"antigravity", "codex"}
	valid, shared, err := validate(ids)
	if err != nil || !valid {
		return nil, err
	}
	return []SelectionOption{{Agents: ids, shared: shared}}, nil
}

func validSelection(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, refused *adapter.UnsupportedError) (bool, error) {
	check, err := selectionRefusal(ctx, root, project, packages, true)
	var render *selectionRenderError
	if errors.As(err, &render) && ctx.Err() == nil {
		refused.SelectionNote = diagnostic.Escape(render.Error())
		return false, nil
	}
	var conflict *cli.Error
	if errors.As(err, &conflict) && conflict.Code == "realization_conflict" {
		refused.SelectionNote = conflict.Message
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(check.Combinations) != 0 {
		if check.SelectionNote != "" {
			refused.SelectionNote = check.SelectionNote
		}
		return false, nil
	}
	return true, nil
}

// VerifiedRemovals keeps the requested agents together except for a single
// removal. The caller validates the resulting selection for its operation.
func VerifiedRemovals(requested []string, preferred string, validate func([]string) (valid, shared bool, err error)) ([]SelectionOption, error) {
	if len(requested) < 2 {
		return nil, nil
	}
	var options []SelectionOption
	for i, removed := range requested {
		ids := slices.Delete(slices.Clone(requested), i, i+1)
		valid, shared, err := validate(ids)
		if err != nil {
			return nil, err
		}
		if !valid {
			continue
		}
		options = append(options, SelectionOption{Removed: removed, Agents: ids, shared: shared})
		// Preselect the option that drops the reader reporting the conflict.
		if removed == preferred {
			last := len(options) - 1
			options[0], options[last] = options[last], options[0]
		}
	}
	return options, nil
}

type selectionRenderError struct{ error }

func (err *selectionRenderError) Unwrap() error { return err.error }

// SelectionCommands renders each validated selection with its original command options.
func SelectionCommands(ctx context.Context, options []SelectionOption, enableSharing bool) []string {
	var commands []string
	for _, option := range options {
		command := cli.SetupRecoveryCommand(ctx, option.Agents, enableSharing && option.shared)
		label := "Retry with"
		if option.Removed != "" {
			label = "Remove " + option.Removed
		}
		commands = append(commands, label+": "+command)
	}
	return commands
}

// selectionRefusal validates a proposed selection without prompting or changing it.
func selectionRefusal(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, candidate bool) (*adapter.UnsupportedError, error) {
	visible := adapter.Selection{Agents: project.Agents, SharedSkills: project.SharedSkills}
	adapters, ids, err := selectAdapters(project.Agents, project.SharedSkills, visible)
	if err != nil {
		return nil, err
	}
	var refused adapter.UnsupportedError

	policy, _ := freshness.Resolve(project.Freshness, "", false)
	withFreshness := packages
	if hook, present := freshness.HookPackage(policy); present {
		withFreshness = append(slices.Clone(packages), hook)
	}
	_, capErr := adapter.CheckCapabilities(adapters, withFreshness)
	for _, check := range []error{capErr, refuseGrokOverlap(visible, packages), refuseCopilotOverlap(visible, ids, ids, true, packages)} {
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
	if err := checkSelectionLayout(ctx, root, project, packages, withFreshness, adapters, candidate, &refused); err != nil {
		return nil, err
	}
	if len(refused.Combinations) == 0 && project.SharedSkills && slices.ContainsFunc(packages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Skills) > 0 }) {
		if err := checkNewSharedTrees(root, packages); err != nil {
			return nil, err
		}
	}
	return &refused, nil
}

func checkSelectionLayout(ctx context.Context, root *os.Root, project dependency.Project, packages, withFreshness []adapter.Package, adapters []adapter.Adapter, candidate bool, refused *adapter.UnsupportedError) error {
	ids := project.Agents
	rules := slices.ContainsFunc(packages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Rules) > 0 })
	checkHosts := rules && slices.ContainsFunc(ids, func(id string) bool { return id == "antigravity" || id == "grok" || id == "copilot" })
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
		conflicts, err = adapter.RuleHostConflicts(snapshot, ids, compiler, source)
		if err != nil {
			return err
		}
		// This preflight can render the complete file, including the package
		// rules. Report its final size even when the root alone is oversized.
		conflicts = slices.DeleteFunc(conflicts, func(c adapter.SelectionConflict) bool { return c.Kind == adapter.ConflictAntigravityRuleContent })
		if (adapter.Selection{Agents: ids, Rules: true}).Refuses(adapter.ConflictCursorRules) {
			conflicts = append(conflicts, adapter.SelectionConflict{Kind: adapter.ConflictCursorRules, Agents: []string{"cursor"}})
		}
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
		evidence, err := readCheckoutEvidence(ctx, root, previous, realize.ModeDryRun)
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
		coordinator.SeeAgents(ids, ids)
		coordinator.ProjectInstructions = source
		intents, err := coordinator.Realize(ctx, snapshot, withFreshness, evidence.comparison, priorConfigOptions(previous))
		if err != nil {
			return &selectionRenderError{err}
		}
		if slices.Contains(ids, "antigravity") {
			for _, intent := range intents {
				if rules && intent.Path == adapter.AntigravityRuleFile && adapter.VerifyAntigravityRuleContent(intent.Content) != nil {
					if size := len(intent.Content); size > adapter.AntigravityRuleFileLimit {
						refused.SelectionNote = fmt.Sprintf("Antigravity would truncate AGENTS.md (%d bytes, limit %d bytes).", size, adapter.AntigravityRuleFileLimit)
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
				if err := verifyAntigravitySurfaces(root.Name(), packages, intents, previous, realize.Ledger{}, snapshot, ids, false); err != nil {
					return &selectionRenderError{err}
				}
			}
		}
	}
	for _, conflict := range conflicts {
		remedy := ""
		switch conflict.Kind {
		case adapter.ConflictAntigravityRuleHost:
			remedy = "Configure the selected rule host to write root AGENTS.md. For Claude Code, import @AGENTS.md from CLAUDE.md."
		case adapter.ConflictAntigravityRuleContent:
			remedy = "Shorten the package rules or root instructions so the rendered AGENTS.md fits in 24,000 bytes, and replace inline includes with ordinary links."
		case adapter.ConflictCursorRules:
			remedy = "Select either Cursor or Antigravity. Cursor loads package rules twice when it also reads them from root AGENTS.md."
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

// CheckInitCapabilities checks the locked manifests against the proposed setup selection.
func CheckInitCapabilities(ctx context.Context, root *os.Root, state *dependency.State, resolver *dependency.Resolver, prose []byte, hosts []string) error {
	// These adapters accept every artifact and hook event and impose no
	// cross-agent discovery limits of their own. Setup can stay offline
	// unless it turns on the shared skill tree, whose destinations need checking.
	if !slices.ContainsFunc(state.Project.Agents, func(id string) bool {
		return id != "codex" && id != "claude-code" && id != "cursor"
	}) {
		if !state.Project.SharedSkills {
			return nil
		}
		stored, _, err := dependency.LoadRootStateFiles(root)
		if err != nil || stored.Project.SharedSkills {
			return err
		}
	}
	if len(hosts) > 0 {
		ctx = context.WithValue(ctx, initMigrationKey{}, initMigration{source: prose, hosts: hosts})
	}
	return resolver.CheckCapabilityPackages(ctx, root, state, cli.CommandInit, checkProjectCapabilities)
}

// Before selecting a newly enabled shared tree, refuse an occupied destination.
// The realization planner independently checks ownership at apply time.
func checkNewSharedTrees(root *os.Root, packages []adapter.Package) error {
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
		if state.Project.SharedSkills && slices.ContainsFunc(state.Lock.Dependencies, func(d dependency.LockedDependency) bool { return d.Source == pkg.Source }) {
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
