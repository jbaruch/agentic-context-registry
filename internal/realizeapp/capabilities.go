package realizeapp

import (
	"context"
	"errors"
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

type HostChoice func(context.Context, Choice, []SelectionOption) (string, error)

func WithHostChoice(ctx context.Context, ask HostChoice) context.Context {
	return context.WithValue(ctx, hostChoiceKey{}, ask)
}

func checkInstallCapabilities(ctx context.Context, root *os.Root, project *dependency.Project, packages []adapter.Package) error {
	return checkProjectCapabilities(ctx, root, project, packages, cli.CommandInstall)
}

func checkProjectCapabilities(ctx context.Context, root *os.Root, project *dependency.Project, packages []adapter.Package, command cli.Command) error {
	originalSharing := project.SharedSkills
	var skills int
	for _, pkg := range packages {
		skills += len(pkg.Manifest.Artifacts.Skills)
	}
	autoShare := skills > 0 && slices.Contains(project.Agents, "antigravity")
	project.SharedSkills = originalSharing || autoShare
	refused, err := selectionRefusal(ctx, root, *project, packages)
	if err != nil {
		return err
	}
	if len(refused.Combinations) > 0 {
		choice, options, err := selectionOptions(ctx, root, *project, packages, refused, originalSharing, command)
		if err != nil {
			return err
		}
		if ask, _ := ctx.Value(hostChoiceKey{}).(HostChoice); ask != nil && len(options) > 0 {
			name, err := ask(ctx, choice, options)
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
			refused.WouldEnableSharing = !originalSharing && choice == RuleConsumer && slices.ContainsFunc(options, func(o SelectionOption) bool { return o.shared })
			refused.Choices = selectionCommands(ctx, choice, options)
			return capabilityError(ctx, refused, command, true)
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

func selectionOptions(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, refused *adapter.UnsupportedError, sharing bool, command cli.Command) (Choice, []SelectionOption, error) {
	choice, names := recoveryChoices(project.Agents, packages, refused)
	skills := slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Skills) > 0 })
	var options []SelectionOption
	for _, name := range names {
		option, err := closestSelection(ctx, root, project, packages, choice, name, sharing, skills)
		if err != nil {
			return choice, nil, err
		}
		if option == nil {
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
	return choice, options, nil
}

func selectionCommands(ctx context.Context, choice Choice, options []SelectionOption) []string {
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
		commands = append(commands, label+cli.RecoveryCommand(ctx, cli.CommandInit, option.Agents))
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
func closestSelection(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, choice Choice, name string, sharing, skills bool) (*SelectionOption, error) {
	agents := slices.Clone(project.Agents)
	if choice == RuleConsumer {
		agents = slices.DeleteFunc(agents, func(id string) bool { return id != name && (id == "cursor" || id == "antigravity") })
	} else if !slices.Contains(agents, name) {
		agents = append(agents, name)
	}
	queue := [][]string{agents}
	seen := map[string]bool{}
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
		refused, err := selectionRefusal(ctx, root, project, packages)
		if err != nil {
			return nil, err
		}
		if len(refused.Combinations) == 0 {
			return &SelectionOption{Name: name, Agents: ids, shared: project.SharedSkills}, nil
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
	return nil, nil
}

// selectionRefusal validates a proposed selection without prompting or changing it.
func selectionRefusal(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package) (*adapter.UnsupportedError, error) {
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
	if err := checkRuleLayout(ctx, root, project, packages, &refused); err != nil {
		return nil, err
	}
	return &refused, nil
}

func checkRuleLayout(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, refused *adapter.UnsupportedError) error {
	ids := project.Agents
	if !slices.ContainsFunc(packages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Rules) > 0 }) || !slices.Contains(ids, "antigravity") && !slices.Contains(ids, "grok") && !slices.Contains(ids, "copilot") {
		return nil
	}
	var err error
	var source []byte
	if !project.TrackRealized {
		source, err = adapter.ProjectInstructionSource(ctx, root)
		if err != nil {
			return err
		}
	}
	conflicts, err := adapter.RuleHostConflicts(adapter.SnapshotFromRoot(root), ids, preserve.NewCompiler(), source)
	if err != nil {
		return err
	}
	visible := adapter.Selection{Agents: ids, Rules: true}
	if visible.Refuses(adapter.ConflictCursorRules) {
		conflicts = append(conflicts, adapter.SelectionConflict{Kind: adapter.ConflictCursorRules, Agents: []string{"cursor"}})
	}
	for _, conflict := range conflicts {
		remedy := ""
		switch conflict.Kind {
		case adapter.ConflictAntigravityRuleHost:
			remedy = "Configure the selected rule host to write root AGENTS.md. For Claude Code, import @AGENTS.md from CLAUDE.md."
		case adapter.ConflictAntigravityRuleContent:
			remedy = "Shorten root AGENTS.md to 24,000 bytes and replace inline includes with ordinary links."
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
func CheckInitCapabilities(ctx context.Context, root *os.Root, state *dependency.State, resolver *dependency.Resolver) error {
	// These adapters accept every artifact and hook event and impose no
	// cross-agent discovery limits of their own. Setup can stay offline.
	if !slices.ContainsFunc(state.Project.Agents, func(id string) bool {
		return id != "codex" && id != "claude-code" && id != "cursor"
	}) {
		return nil
	}
	packages, err := resolver.CapabilityPackages(ctx, root, state.Lock.Dependencies)
	if err != nil {
		return err
	}
	return checkProjectCapabilities(ctx, root, &state.Project, packages, cli.CommandInit)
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
