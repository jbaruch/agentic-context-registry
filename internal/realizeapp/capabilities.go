package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type hostChoiceKey struct{}
type sharingConfirmationKey struct{}

func WithSharingConfirmation(ctx context.Context, confirm func(context.Context) error) context.Context {
	return context.WithValue(ctx, sharingConfirmationKey{}, confirm)
}

type initMigrationKey struct{}

type initMigration struct {
	source []byte
	hosts  []string
}

type Choice string

const (
	RuleHost     Choice = "rule-host"
	ScriptHost   Choice = "script-host"
	RuleConsumer Choice = "rule-consumer"
)

func consumerConflict(agents []string, packages []adapter.Package) bool {
	return slices.Contains(agents, "cursor") && slices.Contains(agents, "antigravity") &&
		slices.ContainsFunc(packages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Rules) != 0 })
}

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
		choice, options, err := selectionOptions(ctx, root, *project, packages, refused, originalSharing, command)
		if err != nil {
			return realizationError(ctx, err, command)
		}
		if ask, _ := ctx.Value(hostChoiceKey{}).(HostChoice); ask != nil && len(options) > 0 {
			name, err := ask(ctx, choice, options, refused.SelectionNote)
			if err != nil {
				return err
			}
			for _, option := range options {
				if option.Name == name {
					project.Agents, project.SharedSkills = option.Agents, option.shared
					refused = nil
					break
				}
			}
		}
		if refused != nil {
			if autoShare {
				refused.Skills = skills
			}
			refused.WouldEnableSharing = !originalSharing && slices.ContainsFunc(options, func(o SelectionOption) bool { return o.shared })
			refused.Choices = selectionCommands(ctx, choice, options, refused.WouldEnableSharing)
			return capabilityError(ctx, refused, command, true)
		}
	}
	// A refused install can send the user to init before its skills enter the lock.
	confirm, _ := ctx.Value(sharingConfirmationKey{}).(func(context.Context) error)
	if command == cli.CommandInit && confirm != nil && skills == 0 && slices.Contains(project.Agents, "antigravity") {
		project.SharedSkills = true
	}
	if project.SharedSkills {
		project.SchemaVersion = max(project.SchemaVersion, dependency.SharedSkillsSchemaVersion)
		if skills > 0 && (!originalSharing || command == cli.CommandInstall) {
			if err := checkNewSharedTrees(root, packages, originalSharing); err != nil {
				return err
			}
		}
		if !originalSharing {
			if confirm != nil {
				return confirm(ctx)
			}
			project := cli.RecoveryProject(ctx, root.Name())
			return cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("Antigravity needs sharedSkills enabled to load plugin skills from .agents/skills. Nothing was written. Review sharing with\n%s\nTo opt in explicitly, pass --shared-skills.", cli.ProjectCommand(project, "acr", "init"))
		}
	}
	return nil
}

func selectionOptions(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, refused *adapter.UnsupportedError, sharing bool, command cli.Command) (Choice, []SelectionOption, error) {
	choice, names := recoveryChoices(project.Agents, packages, refused)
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
			if note != "" {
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

func selectionCommands(ctx context.Context, choice Choice, options []SelectionOption, enableSharing bool) []string {
	var commands []string
	for _, option := range options {
		label := "  - Run "
		switch {
		case choice == RuleConsumer && option.Name == "cursor":
			label = "Keep Cursor: "
		case choice == RuleConsumer:
			label = "Keep Antigravity: "
		case len(commands) > 0:
			label = "  - Or run "
		}
		command := cli.InitRecoveryCommand(ctx, option.Agents, enableSharing && option.shared)
		commands = append(commands, label+command)
	}
	return commands
}

func recoveryChoices(agents []string, packages []adapter.Package, refused *adapter.UnsupportedError) (Choice, []string) {
	if consumerConflict(agents, packages) {
		return RuleConsumer, []string{"cursor", "antigravity"}
	}
	for _, kind := range []adapter.ArtifactKind{adapter.ArtifactRule, adapter.ArtifactScript} {
		for _, c := range refused.Combinations {
			if c.AdapterID == "antigravity" && c.Kind == kind && c.Remedy == "" {
				if kind == adapter.ArtifactRule {
					return RuleHost, adapter.CompanionAgents(kind)
				}
				return ScriptHost, adapter.CompanionAgents(kind)
			}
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
		project.SharedSkills = sharing || skills && slices.Contains(ids, "antigravity")
		refused, err := selectionRefusal(ctx, root, project, packages, true)
		if err != nil {
			return nil, "", err
		}
		if len(refused.Combinations) == 0 {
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
				if err := verifyAntigravitySurfaces(packages, intents, previous, realize.Ledger{}, snapshot, ids, false); err != nil {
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
