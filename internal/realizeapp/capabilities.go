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
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type selectionChoiceKey struct{}
type installCompilerKey struct{}
type refusalOnlyKey struct{}

func projectCompiler(ctx context.Context) *preserve.Compiler {
	invocation, _ := ctx.Value(installCompilerKey{}).(cli.Invocation)
	return &preserve.Compiler{CompareUnowned: invocation.Command != "", RebuildMissingConfig: invocation.Command == cli.CommandInstall}
}

type initMigrationKey struct{}

type initMigration struct {
	source []byte
	hosts  []string
}

// SelectionOption is the complete configuration approved by the capability preflight.
type SelectionOption struct {
	Removed []string
	Agents  []string
	shared  bool
}

type SelectionChoice func(context.Context, []SelectionOption, string) (*SelectionOption, error)

func WithSelectionChoice(ctx context.Context, ask SelectionChoice) context.Context {
	return context.WithValue(ctx, selectionChoiceKey{}, ask)
}

// preflightError reports a capability refusal. The preflight runs before the
// command saves anything, so blocked files can say nothing was written unless
// an interrupted transaction was rolled back first.
func preflightError(ctx context.Context, err error, command cli.Command, root string) error {
	if files, ok := errors.AsType[adapter.BlockedOutputs](err); ok && !cli.NoticeReported(ctx, "transaction_rolled_back") {
		return blockedFailure(files, "Nothing was written.", cli.ProjectCommand(cli.RecoveryProject(ctx, root), "acr", "install"))
	}
	return realizationError(ctx, err, cli.Invocation{Command: command, ProjectDirectory: root})
}

// WithRefusalOnly reports a refusal without asking for or searching
// alternative selections, for callers that only need to know whether one fits.
func WithRefusalOnly(ctx context.Context) context.Context {
	return context.WithValue(WithSelectionChoice(ctx, nil), refusalOnlyKey{}, true)
}

func checkProjectCapabilities(ctx context.Context, root *os.Root, project *dependency.Project, packages []adapter.Package, command cli.Command) error {
	ctx = skillSettings(ctx, project.TrackRealized)
	originalSharing := project.SharedSkills
	var skills int
	for _, pkg := range packages {
		skills += len(pkg.Manifest.Artifacts.Skills)
	}
	needsSkills := skills > 0 && slices.Contains(project.Agents, "antigravity")
	layout, refused, err := fittingSelection(ctx, root, project, packages, originalSharing, skills > 0, len(packages) != 0 && (command == cli.CommandInit || command == cli.CommandUpdate || needsSkills))
	// Install reports live blockers after saving the dependencies needed by the retry.
	install, _ := ctx.Value(installCompilerKey{}).(cli.Invocation)
	if _, blocked := errors.AsType[adapter.BlockedOutputs](err); blocked && command == cli.CommandInstall && !install.LockOnly && (install.Source != "" || install.LocalPath != "") {
		err = nil
	}
	if err != nil {
		return preflightError(ctx, err, command, root.Name())
	}
	if len(refused.Combinations) > 0 {
		var options []SelectionOption
		if ctx.Value(refusalOnlyKey{}) == nil {
			options, err = selectionOptions(ctx, root, *project, packages, refused, originalSharing, command)
			if err != nil {
				return preflightError(ctx, err, command, root.Name())
			}
		}
		if ask, _ := ctx.Value(selectionChoiceKey{}).(SelectionChoice); ask != nil && len(options) > 0 {
			option, err := ask(ctx, options, refused.TextMessage())
			if err != nil {
				return err
			}
			project.Agents, project.SharedSkills = option.Agents, option.shared
			layout = (adapter.Selection{Agents: option.Agents, SharedSkills: option.shared}).SkillLayout(ctx)
		} else {
			if needsSkills && slices.ContainsFunc(refused.Combinations, func(c adapter.UnsupportedCombination) bool {
				return c.AdapterID == "antigravity" && (c.Kind == adapter.ArtifactSkill || c.Kind == adapter.ArtifactScript)
			}) {
				refused.Skills = skills
			}
			refused.WouldEnableSharing = !originalSharing && slices.ContainsFunc(options, func(o SelectionOption) bool { return o.shared })
			refused.Choices = SelectionCommands(ctx, options)
			failure := capabilityError(ctx, refused, command, nil, true)
			if cli.IsFirstInstall(ctx) && len(options) > 0 && slices.ContainsFunc(refused.Combinations, func(c adapter.UnsupportedCombination) bool {
				switch adapter.ConflictKind(c.Code) {
				case adapter.ConflictRootRuleHost, adapter.ConflictGrokRuleHost, adapter.ConflictCopilotRuleHost:
					return true
				}
				return c.AdapterID == "grok" && c.Kind == adapter.ArtifactSkill
			}) {
				failure.ExitCode, failure.Code = cli.ExitUsage, "usage"
			}
			return failure
		}
	}
	if skills > 0 && slices.Contains(project.Agents, "grok") {
		if err := planGrokSkills(slices.Clone(packages), layout); err != nil {
			return err
		}
	}
	if project.SharedSkills {
		project.SchemaVersion = max(project.SchemaVersion, dependency.SharedSkillsSchemaVersion)
		if skills > 0 && !originalSharing && command != cli.CommandInstall {
			if err := checkNewSharedTrees(root, packages); err != nil {
				return err
			}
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
	if err != nil || len(refused.Combinations) == 0 || !shared {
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

// skillSettings reads this machine's skill settings, or assumes the defaults
// for a project whose realized files are committed.
func skillSettings(ctx context.Context, tracked bool) context.Context {
	if tracked {
		return adapter.WithDefaultSkillSettings(ctx)
	}
	return adapter.WithSkillSettings(ctx)
}

// ProjectSkillLayout selects the shared or native folders for a full project
// selection. The committed sharedSkills choice assumes the default settings.
func ProjectSkillLayout(ctx context.Context, agents []string, shared, skills bool) (adapter.SkillLayout, bool) {
	preferShared := skills && slices.Contains(agents, "antigravity")
	selection := adapter.Selection{Agents: agents, SharedSkills: shared || preferShared}
	layout := selection.SkillLayout(adapter.WithDefaultSkillSettings(ctx))
	if (!shared && preferShared && !layout.SingleDelivery()) || (shared && skills && len(layout.DuplicateSkills()) > 0) {
		selection.SharedSkills = false
	}
	return selection.SkillLayout(ctx), selection.SharedSkills
}

func selectionOptions(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, refused *adapter.UnsupportedError, sharing bool, command cli.Command) ([]SelectionOption, error) {
	skills := slices.ContainsFunc(packages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Skills) > 0 })
	requested := project.Agents
	// An alternative's reason must not replace the requested selection's own.
	own := refused.SelectionNote
	defer func() { refused.SelectionNote = own }()
	validate := func(ids []string) (valid, shared bool, err error) {
		project.Agents = ids
		valid, err = validSelection(ctx, root, &project, packages, refused, sharing, skills, command)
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

// validSelection reports whether realization accepts project.Agents with the
// layout it would choose, recording why not in refused.SelectionNote.
func validSelection(ctx context.Context, root *os.Root, project *dependency.Project, packages []adapter.Package, refused *adapter.UnsupportedError, sharing, skills bool, command cli.Command) (bool, error) {
	layout, check, err := fittingSelection(ctx, root, project, packages, sharing, skills, true)
	grok := false
	if err == nil && len(check.Combinations) == 0 && skills && slices.Contains(project.Agents, "grok") {
		err, grok = planGrokSkills(slices.Clone(packages), layout), true
	}
	if err == nil && len(check.Combinations) == 0 && project.SharedSkills && skills && !sharing && command != cli.CommandInstall {
		err, grok = checkNewSharedTrees(root, packages), false
	}
	var render *selectionRenderError
	if errors.As(err, &render) && ctx.Err() == nil {
		refused.SelectionNote = diagnostic.Escape(render.Error())
		return false, nil
	}
	// Grok skill name collisions fail realization of this selection only.
	var conflict *cli.Error
	if errors.As(err, &conflict) && (conflict.Code == "realization_conflict" || grok && conflict.Code == "realization_failed") {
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

// VerifiedRemovals keeps the requested agents together except for the fewest
// removals: one, or two when every single removal still fails, as when two
// agents each hold a separate conflict. The caller validates the resulting
// selection for its operation.
func VerifiedRemovals(requested []string, preferred string, validate func([]string) (valid, shared bool, err error)) ([]SelectionOption, error) {
	if len(requested) < 2 {
		return nil, nil
	}
	var singles, pairs [][]string
	for i, agent := range requested {
		singles = append(singles, []string{agent})
		for _, other := range requested[i+1:] {
			pairs = append(pairs, []string{agent, other})
		}
	}
	options, err := removals(requested, preferred, singles, validate)
	if err != nil || len(options) > 0 || len(requested) < 3 {
		return options, err
	}
	return removals(requested, preferred, pairs, validate)
}

func removals(requested []string, preferred string, candidates [][]string, validate func([]string) (valid, shared bool, err error)) ([]SelectionOption, error) {
	var options []SelectionOption
	for _, removed := range candidates {
		ids := slices.DeleteFunc(slices.Clone(requested), func(id string) bool { return slices.Contains(removed, id) })
		valid, shared, err := validate(ids)
		if err != nil {
			return nil, err
		}
		if !valid {
			continue
		}
		options = append(options, SelectionOption{Removed: removed, Agents: ids, shared: shared})
		// Preselect the option that drops the reader reporting the conflict.
		if slices.Contains(removed, preferred) {
			last := len(options) - 1
			options[0], options[last] = options[last], options[0]
		}
	}
	return options, nil
}

type selectionRenderError struct{ error }

func (err *selectionRenderError) Unwrap() error { return err.error }

// SelectionCommands renders each validated selection with its original command options.
func SelectionCommands(ctx context.Context, options []SelectionOption) []string {
	var commands []string
	for _, option := range options {
		command := cli.SetupRecoveryCommand(ctx, option.Agents)
		label := "Retry with"
		if len(option.Removed) != 0 {
			label = "Remove " + strings.Join(option.Removed, " and ")
		}
		commands = append(commands, label+": "+command)
	}
	return commands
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
	err = checkSelectionLayout(ctx, root, project, packages, withFreshness, adapters, layout, candidate, &refused)
	return &refused, err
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
	compiler := projectCompiler(ctx)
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
		state, _, err := dependency.LoadRootStateForEdit(root)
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
		if _, _, err := configureNativeHooks(ctx, root, adapters, ids, withFreshness); err != nil {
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
						refused.SelectionNote = adapter.AntigravitySizeNote(size)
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
				if err := verifyAntigravitySurfaces(packages, intents, previous, realize.Ledger{}, snapshot, ids, false, root.Name(), cli.ProjectCommand(root.Name(), "acr", "realize", "--dry-run")); err != nil {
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
			// The size note already says why; only an inline include has a fix here.
			if !adapter.IsAntigravitySizeNote(refused.SelectionNote) {
				remedy = "Replace inline includes in AGENTS.md with ordinary links."
			}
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

// Check the same ownership evidence before enabling a shared tree or offering it as a remedy.
func checkNewSharedTrees(root *os.Root, packages []adapter.Package) error {
	state, _, err := dependency.LoadRootStateForEdit(root)
	if err != nil {
		return err
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return err
	}
	intents, err := adapter.SharedSkillIntents(packages)
	if err != nil {
		return err
	}
	return checkUnownedIntents(root, ledger, adapter.BlockedOutputs{}, intents)
}
