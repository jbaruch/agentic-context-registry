package realizeapp

import (
	"context"
	"errors"
	"os"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
)

type hostChoiceKey struct{}

// HostChoice asks which companion agent should deliver an unsupported artifact.
type HostChoice func(context.Context, adapter.ArtifactKind, []string) (string, error)

func WithHostChoice(ctx context.Context, ask HostChoice) context.Context {
	return context.WithValue(ctx, hostChoiceKey{}, ask)
}

func resolveSelection(ctx context.Context, project *dependency.Project, packages []adapter.Package) error {
	if !slices.Contains(project.Agents, "antigravity") {
		return nil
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
	for _, c := range refusal.Combinations {
		if c.AdapterID != "antigravity" {
			continue
		}
		switch c.Kind {
		case adapter.ArtifactSkill:
			project.SharedSkills = true
			project.SchemaVersion = max(project.SchemaVersion, dependency.SharedSkillsSchemaVersion)
		case adapter.ArtifactRule:
			needRule = true
		case adapter.ArtifactScript:
			needScript = true
		}
	}
	ask, _ := ctx.Value(hostChoiceKey{}).(HostChoice)
	if ask == nil || !(needRule || needScript) {
		return nil
	}
	kind := adapter.ArtifactScript
	if needRule {
		kind = adapter.ArtifactRule
	}
	options := adapter.CompanionAgents(kind)
	agent, err := ask(ctx, kind, options)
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
	if err := resolveSelection(ctx, project, packages); err != nil {
		return err
	}
	visible := adapter.Selection{Agents: project.Agents, SharedSkills: project.SharedSkills}
	adapters, ids, err := selectAdapters(project.Agents, project.SharedSkills, visible)
	if err != nil {
		return err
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
			return check
		}
		for _, combo := range refusal.Combinations {
			combo.Remedy = refusal.Guidance
			refused.Combinations = append(refused.Combinations, combo)
		}
	}
	if err := checkRuleLayout(ctx, root, *project, packages, &refused); err != nil {
		return err
	}
	if len(refused.Combinations) > 0 {
		return capabilityError(&refused, command, true)
	}
	return nil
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
