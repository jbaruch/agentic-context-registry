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
type sharingPermissionKey struct{}

// WithSharingPermission authorizes replacing an explicit sharing opt-out.
func WithSharingPermission(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharingPermissionKey{}, true)
}

type Choice string

const (
	RuleHost     Choice = "rule-host"
	ScriptHost   Choice = "script-host"
	SharedSkills Choice = "shared-skills"
	RuleConsumer Choice = "rule-consumer"
)

func keepConsumer(agents []string, keep string) []string {
	drop := "antigravity"
	if keep == "antigravity" {
		drop = "cursor"
	}
	ids := slices.DeleteFunc(slices.Clone(agents), func(id string) bool { return id == drop })
	if keep == "antigravity" && !slices.Contains(ids, "codex") {
		ids = append(ids, "codex")
	}
	slices.Sort(ids)
	return ids
}

func consumerConflict(agents []string, packages []adapter.Package) bool {
	return slices.Contains(agents, "cursor") && slices.Contains(agents, "antigravity") &&
		slices.ContainsFunc(packages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Rules) != 0 })
}

// HostChoice asks which companion agent should deliver an unsupported artifact.
type HostChoice func(context.Context, Choice, []string) (string, error)

func WithHostChoice(ctx context.Context, ask HostChoice) context.Context {
	return context.WithValue(ctx, hostChoiceKey{}, ask)
}

func resolveSelection(ctx context.Context, project *dependency.Project, packages []adapter.Package) error {
	if !slices.Contains(project.Agents, "antigravity") {
		return nil
	}
	ask, _ := ctx.Value(hostChoiceKey{}).(HostChoice)
	if ask != nil && consumerConflict(project.Agents, packages) {
		keep, err := ask(ctx, RuleConsumer, []string{"cursor", "antigravity"})
		if err != nil {
			return err
		}
		if keep == "cursor" || keep == "antigravity" {
			project.Agents = keepConsumer(project.Agents, keep)
			if keep == "cursor" {
				return nil
			}
		}
	}
	visible := adapter.Selection{Agents: project.Agents, SharedSkills: project.SharedSkills}
	adapters, _, err := selectAdapters(project.Agents, project.SharedSkills, visible)
	if err != nil {
		return err
	}
	_, err = adapter.CheckCapabilities(adapters, packages)
	var refusal *adapter.UnsupportedError
	if !errors.As(err, &refusal) {
		return err
	}
	var needRule, needScript bool
	var skills int
	for _, c := range refusal.Combinations {
		if c.AdapterID != "antigravity" {
			continue
		}
		switch c.Kind {
		case adapter.ArtifactSkill:
			skills++
		case adapter.ArtifactRule:
			needRule = true
		case adapter.ArtifactScript:
			needScript = true
		}
	}
	if skills > 0 {
		allowed, _ := ctx.Value(sharingPermissionKey{}).(bool)
		if project.SharingDisabled() && !allowed {
			if ask != nil && !consumerConflict(project.Agents, packages) {
				answer, err := ask(ctx, SharedSkills, []string{"keep", "enable"})
				if err != nil {
					return err
				}
				allowed = answer == "enable"
			}
			if !allowed {
				return nil
			} // The grouped refusal includes the opt-in flag.
		}
		project.SharedSkills = true
		project.SchemaVersion = max(project.SchemaVersion, dependency.SharedSkillsSchemaVersion)
	}
	if ask == nil || !(needRule || needScript) {
		return nil
	}
	kind := adapter.ArtifactScript
	if needRule {
		kind = adapter.ArtifactRule
	}
	options := adapter.CompanionAgents(kind)
	choice := ScriptHost
	if needRule {
		choice = RuleHost
	}
	agent, err := ask(ctx, choice, options)
	if err != nil {
		return err
	}
	if slices.Contains(options, agent) {
		project.Agents = slices.Sorted(slices.Values(append(slices.Clone(project.Agents), agent)))
	}
	return nil
}

func checkInstallCapabilities(ctx context.Context, root *os.Root, project *dependency.Project, packages []adapter.Package) error {
	return checkProjectCapabilities(ctx, root, project, packages, cli.CommandInstall)
}

func checkProjectCapabilities(ctx context.Context, root *os.Root, project *dependency.Project, packages []adapter.Package, command cli.Command) error {
	originalSharing := project.SharedSkills
	disabled := project.SharingDisabled()
	if err := resolveSelection(ctx, project, packages); err != nil {
		return err
	}
	refused, err := selectionRefusal(ctx, root, *project, packages, disabled)
	if err != nil {
		return err
	}
	if len(refused.Combinations) > 0 {
		if slices.Contains(project.Agents, "antigravity") {
			for _, pkg := range packages {
				refused.Skills += len(pkg.Manifest.Artifacts.Skills)
			}

			refused.EnableSharing = disabled
			refused.WouldEnableSharing = !originalSharing
			if consumerConflict(project.Agents, packages) {
				for _, keep := range []string{"cursor", "antigravity"} {
					option, err := consumerCommand(ctx, root, *project, packages, keep, originalSharing, disabled)
					if err != nil {
						return err
					}
					if option != "" {
						refused.Choices = append(refused.Choices, option)
					}
				}
			}
		}
		return capabilityError(refused, command, true)
	}
	if project.SharedSkills && (!originalSharing || command == cli.CommandInstall) && slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Skills) > 0 }) {
		return checkNewSharedTrees(root, packages, originalSharing)
	}
	return nil
}

// Preserve every compatible companion. When another selected agent also
// conflicts, try the minimum selection that delivers the requested rules.
func consumerCommand(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, keep string, sharing, disabled bool) (string, error) {
	project.SharedSkills = sharing || keep == "antigravity"
	for _, selection := range [][]string{project.Agents, {"cursor", "antigravity"}} {
		project.Agents = keepConsumer(selection, keep)
		refused, err := selectionRefusal(ctx, root, project, packages, false)
		if err != nil {
			return "", err
		}
		if len(refused.Combinations) != 0 {
			continue
		}
		label := "Keep Cursor: "
		optIn := ""
		if keep == "antigravity" {
			label = "Keep Antigravity: "
			if disabled {
				optIn = " --enable-shared-skills"
			}
		}
		return label + "acr init --agent " + strings.Join(project.Agents, " --agent ") + " --non-interactive" + optIn, nil
	}
	return "", nil
}

// selectionRefusal validates a proposed selection without prompting or changing it.
func selectionRefusal(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, disabled bool) (*adapter.UnsupportedError, error) {
	visible := adapter.Selection{Agents: project.Agents, SharedSkills: project.SharedSkills}
	adapters, ids, err := selectAdapters(project.Agents, project.SharedSkills, visible)
	if err != nil {
		return nil, err
	}
	var refused adapter.UnsupportedError
	refused.Agents = ids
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
			if disabled && combo.AdapterID == "antigravity" && combo.Kind == adapter.ArtifactSkill {
				combo.Remedy = "Sharing is explicitly disabled in agents.yaml. To enable it, add --enable-shared-skills to this command."
			}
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
