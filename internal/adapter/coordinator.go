package adapter

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Coordinator is a library that resolves a fixed set of adapters against
// resolved packages into a realize.Intent set, without ever calling
// realize.Engine itself. Selecting which adapters a project targets, and
// persisting that selection, is outside #10's scope.
type Coordinator struct {
	ProjectInstructions []byte
	CompareUnowned      bool
	adapters            []Adapter
	compiler            SharedCompiler
	visible             []string
	configured          []string
	carried             realize.Ledger
	skillLayout         SkillLayout
}

// NewCoordinator validates adapters via Register and returns a Coordinator
// that compiles their output through compiler. compiler may be nil: outputs
// requiring it fail closed rather than silently skip preservation.
func NewCoordinator(compiler SharedCompiler, adapters ...Adapter) (*Coordinator, error) {
	registered, err := Register(adapters...)
	if err != nil {
		return nil, err
	}
	return &Coordinator{adapters: registered, compiler: compiler}, nil
}

// SeeAgents names the agents whose outputs the project keeps beyond the
// coordinator's adapters: configured agents and agents an --agent subset
// leaves in place. Grok and Copilot read their instruction files, so rule hosts are
// planned and refused across them; only the coordinator's adapters write.
func (coordinator *Coordinator) SeeAgents(agents, configured []string, carried realize.Ledger, layout SkillLayout) {
	coordinator.visible = agents
	coordinator.configured = configured
	coordinator.carried = carried
	coordinator.skillLayout = layout
}

type adapterRun struct {
	adapter    Adapter
	descriptor Descriptor
	plan       NativePlan
	outputs    []Output
}

// Realize runs the full adapter boundary: a global capability preflight,
// each adapter's Plan and Render, the trusted compile into realize.Intent,
// and each adapter's Validate over its own compiled candidates. It returns
// intents only when every stage succeeds; the caller must never invoke
// realize.Engine.Run(ModeApply, ...) when Realize returns an error.
//
// targetOptions is variadic so every existing caller keeps compiling
// unchanged: omit it for the default (no per-target overrides), or pass
// exactly one map keyed by native target path to request, for example,
// a config format for a target with no current contributor. See TargetOptions. Passing more than one map is
// rejected with an error before any adapter runs, rather than silently
// discarding every map after the first.
//
// Realize drops any SharedCompilation.Notices a compiler returned; use
// RealizeWithNotices to receive them.
func (coordinator *Coordinator) Realize(ctx context.Context, project Snapshot, packages []Package, previous realize.Ledger, targetOptions ...map[string]TargetOptions) ([]realize.Intent, error) {
	intents, _, err := coordinator.RealizeWithNotices(ctx, project, packages, previous, targetOptions...)
	return intents, err
}

// RealizeWithNotices behaves exactly like Realize, additionally returning
// every SharedCompilation.Notices value gathered across all compiled
// targets, in target-path order — for example, #6's
// shared_file_requires_commit promotion notice.
func (coordinator *Coordinator) RealizeWithNotices(ctx context.Context, project Snapshot, packages []Package, previous realize.Ledger, targetOptions ...map[string]TargetOptions) ([]realize.Intent, []Notice, error) {
	return coordinator.realize(ctx, project, packages, previous, false, targetOptions...)
}

// RenderForPublication validates adapter layout in a disposable project after
// the publication gate checks the archive for a supported consumer target.
// It does not check the publisher's OS or execute hooks. Use Realize for
// consumer projects.
func (coordinator *Coordinator) RenderForPublication(ctx context.Context, project Snapshot, packages []Package, previous realize.Ledger, targetOptions ...map[string]TargetOptions) ([]realize.Intent, []Notice, error) {
	return coordinator.realize(ctx, project, packages, previous, true, targetOptions...)
}

func (coordinator *Coordinator) realize(ctx context.Context, project Snapshot, packages []Package, previous realize.Ledger, publicationLayout bool, targetOptions ...map[string]TargetOptions) ([]realize.Intent, []Notice, error) {
	if _, err := resolveTargetOptions(targetOptions); err != nil {
		return nil, nil, err
	}
	if !publicationLayout {
		if err := CheckPackageCompatibility(packages, runtime.GOOS); err != nil {
			return nil, nil, err
		}
	}
	skipped, err := CheckCapabilities(coordinator.adapters, packages)
	if err != nil {
		return nil, nil, err
	}
	ruleBundles, err := coordinator.buildRuleBundles(ctx, project, packages)
	if err != nil {
		return nil, nil, diagnostic.WithContext("plan shared instruction hosts", err)
	}

	extra := ProjectionConflicts{Paths: make(map[string]string)}
	observed := project
	if coordinator.CompareUnowned {
		observed = projectionSnapshot{project, &extra}
	}
	runs := make([]adapterRun, 0, len(coordinator.adapters))
	var blocked blockedFiles
	for _, candidate := range coordinator.adapters {
		descriptor := candidate.Descriptor()
		bundle := ruleBundles[descriptor.ID]
		if reader, ok := candidate.(interface{ WithRootRules() Adapter }); ok && bundle.cursorReadsRoot {
			candidate = reader.WithRootRules()
		}
		plan, err := candidate.Plan(ctx, PlanRequest{Project: observed, Packages: packages, Previous: previous})
		if err != nil {
			err = fmt.Errorf("adapter %q plan: %w", descriptor.ID, err)
			if blocked.add(err) {
				continue
			}
			return nil, nil, err
		}
		outputs, err := candidate.Render(ctx, RenderRequest{Packages: packages, Plan: plan})
		if err != nil {
			return nil, nil, fmt.Errorf("adapter %q render: %w", descriptor.ID, err)
		}
		plan.Items = append(plan.Items, bundle.items...)
		outputs = append(outputs, bundle.outputs...)
		if err := verifyPlanRenderCorrespondence(descriptor, plan, outputs); err != nil {
			return nil, nil, fmt.Errorf("adapter %q: %w", descriptor.ID, err)
		}
		runs = append(runs, adapterRun{adapter: candidate, descriptor: descriptor, plan: plan, outputs: outputs})
	}

	sources := make([]adapterRender, len(runs))
	for index, run := range runs {
		sources[index] = adapterRender{Descriptor: run.descriptor, Outputs: run.outputs}
	}
	intents, notices, err := compileOutputsAndNotices(ctx, observed, previous, coordinator.compiler, sources, targetOptions...)
	if blocked.add(err) || blocked.err != nil {
		return nil, nil, blocked.err
	}
	if err != nil {
		return nil, nil, err
	}
	byPath := make(map[string]realize.Intent, len(intents))
	for _, intent := range intents {
		byPath[intent.Path] = intent
	}

	for _, run := range runs {
		candidates := make([]CandidateFile, 0, len(run.plan.Items))
		for _, item := range run.plan.Items {
			intent, ok := byPath[item.Target]
			if !ok {
				return nil, nil, fmt.Errorf("adapter %q planned target %q was never compiled", run.descriptor.ID, item.Target)
			}
			candidates = append(candidates, CandidateFile{
				Path: intent.Path, Content: intent.Content, Mode: fs.FileMode(intent.Mode), Ownership: intent.Ownership,
			})
		}
		if err := run.adapter.Validate(ctx, ValidateRequest{Project: project, Packages: packages, Plan: run.plan, Files: candidates, Previous: previous}); err != nil {
			failure := fmt.Errorf("adapter %q validate: %w", run.descriptor.ID, err)
			files, ok := errors.AsType[*ProjectionConflicts](err)
			if !ok {
				return nil, nil, failure
			}
			if extra.error == nil {
				extra.error = failure
			}
			maps.Copy(extra.Paths, files.Paths)
		}
	}

	if extra.error != nil {
		extra.Intents = intents
		return nil, nil, &extra
	}
	sort.Slice(intents, func(left, right int) bool { return intents[left].Path < intents[right].Path })
	return intents, append(notices, skipped...), nil
}

// CheckPackageCompatibility checks consumer applicability before native planning.
func CheckPackageCompatibility(packages []Package, targetOS string) error {
	for _, pkg := range packages {
		if pkg.Manifest.SchemaVersion == manifest.SchemaVersionV1 && targetOS != "windows" {
			continue
		}
		if err := manifest.CheckCompatibility(pkg.Manifest, pkg.Source, targetOS); err != nil {
			return err
		}
	}
	return nil
}

// contribution is one (target, kind, mode, owner) tuple an adapter's plan
// promises or its render delivers.
type contribution struct {
	Target string
	Kind   OutputKind
	Mode   fs.FileMode
	Owner  OwnerRef
}

func contributionKey(c contribution) string {
	return strings.Join([]string{
		c.Target, string(c.Kind), fmt.Sprintf("%o", c.Mode),
		c.Owner.Source, c.Owner.ArtifactID, c.Owner.SourcePath, string(c.Owner.Kind), string(c.Owner.Event),
	}, "\x00")
}

func planContributions(plan NativePlan) []contribution {
	contributions := make([]contribution, 0, len(plan.Items))
	for _, item := range plan.Items {
		contributions = append(contributions, contribution{Target: item.Target, Kind: item.Kind, Mode: item.Mode, Owner: item.Owner})
	}
	return contributions
}

func renderContributions(outputs []Output) []contribution {
	var contributions []contribution
	for _, output := range outputs {
		switch output.Kind {
		case OutputGeneratedFile:
			if output.File == nil {
				continue // malformed shape; compileOutputs reports this with a clearer message
			}
			contributions = append(contributions, contribution{Target: output.Target, Kind: output.Kind, Mode: output.Mode, Owner: output.File.Owner})
		case OutputMarkdownInclude:
			for _, insertion := range output.Markdown {
				contributions = append(contributions, contribution{Target: output.Target, Kind: output.Kind, Mode: output.Mode, Owner: insertion.Owner})
			}
		case OutputConfigMerge:
			if output.Config == nil {
				continue
			}
			for _, entry := range output.Config.Entries {
				contributions = append(contributions, contribution{Target: output.Target, Kind: output.Kind, Mode: output.Mode, Owner: entry.Owner})
			}
		default:
			contributions = append(contributions, contribution{Target: output.Target, Kind: output.Kind, Mode: output.Mode})
		}
	}
	return contributions
}

// verifyPlanRenderCorrespondence enforces an exact, per-adapter
// correspondence between what an adapter's Plan promised and what its
// Render actually delivered: every (target, kind, mode, owner) tuple in the
// plan must appear exactly as often in the render, and vice versa. Without
// this, an adapter's Plan with no items could render an arbitrary valid
// output that still gets compiled with no candidate ever reaching its own
// Validate, and another adapter's unrelated output could silently mask a
// planned-but-never-rendered target.
func verifyPlanRenderCorrespondence(descriptor Descriptor, plan NativePlan, outputs []Output) error {
	if plan.Adapter != descriptor {
		return fmt.Errorf("plan stamped for descriptor %+v does not match the registered descriptor %+v", plan.Adapter, descriptor)
	}
	plannedCount := make(map[string]int)
	for _, c := range planContributions(plan) {
		plannedCount[contributionKey(c)]++
	}
	renderedCount := make(map[string]int)
	for _, c := range renderContributions(outputs) {
		renderedCount[contributionKey(c)]++
	}

	var missing, extra []string
	for key, count := range plannedCount {
		if renderedCount[key] < count {
			missing = append(missing, key)
		}
	}
	for key, count := range renderedCount {
		if plannedCount[key] < count {
			extra = append(extra, key)
		}
	}
	if len(missing) == 0 && len(extra) == 0 {
		return nil
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return fmt.Errorf("rendered output does not exactly match the plan; missing %d planned contribution(s), %d unplanned extra contribution(s)", len(missing), len(extra))
}

// updateCheckNotice says in plain words that agent runs no session-start
// update check, and which companion would give it one.
func updateCheckNotice(agent string, loadsHooks bool, companions string) string {
	if !loadsHooks {
		return agent + " runs no project hooks here, so it will not check for package updates at session start."
	}
	return agent + " checks for package updates at session start only when " + companions + " also selected."
}

// CheckCapabilities checks selected adapters without planning native outputs.
func CheckCapabilities(adapters []Adapter, packages []Package) ([]Notice, error) {
	selected := func(id string) bool {
		return slices.ContainsFunc(adapters, func(candidate Adapter) bool { return candidate.Descriptor().ID == id })
	}
	// An agent that runs no project hooks here cannot run a companion's copy either.
	loadsHooks := func(id string) bool {
		return slices.ContainsFunc(adapters, func(candidate Adapter) bool {
			return candidate.Descriptor().ID == id && len(candidate.SupportedEvents()) != 0
		})
	}
	claudeHooks := selected("claude-code")
	var skipped []Notice
	var combinations []UnsupportedCombination
	for _, c := range unsupportedCombinations(adapters, packages) {
		freshness := c.Kind == ArtifactHook && c.Source == builtinFreshnessSource && c.ArtifactID == builtinFreshnessID
		switch {
		case c.AdapterID == "copilot" && c.Kind == ArtifactHook:
			if claudeHooks {
				continue
			}
			notice := Notice{Code: CodeHookSkipped, Message: fmt.Sprintf("Copilot skipped %s hook %q (%s): ACR writes no Copilot hook for the built-in freshness advisory or outside a Linux or macOS Git root.", c.Source, c.ArtifactID, c.Event)}
			if freshness {
				notice.TextMessage = updateCheckNotice("Copilot", loadsHooks("copilot"), "Claude Code is")
			}
			skipped = append(skipped, notice)
		case c.AdapterID == "grok" && c.Kind == ArtifactHook:
			// Grok runs Claude Code's or Cursor's copy of the update check.
			if freshness && loadsHooks("grok") && (claudeHooks || selected("cursor")) {
				continue
			}
			notice := Notice{Code: CodeHookSkipped, Message: fmt.Sprintf("Grok skipped %s hook %q (%s): ACR writes no Grok hook for the built-in freshness advisory or outside a POSIX Git checkout.", c.Source, c.ArtifactID, c.Event)}
			if freshness {
				notice.TextMessage = updateCheckNotice("Grok", loadsHooks("grok"), "Claude Code or Cursor is")
			}
			skipped = append(skipped, notice)
		case c.AdapterID == "antigravity" && (c.Event == manifest.HookSessionEnd || c.Event == manifest.HookUserPromptSubmit):
			skipped = append(skipped, Notice{Code: CodeHookSkipped, Message: fmt.Sprintf("Antigravity skipped %s hook %q (%s) because the event has no native equivalent.", c.Source, c.ArtifactID, c.Event)})
		default:
			combinations = append(combinations, c)
		}
	}
	if len(combinations) != 0 {
		return nil, &UnsupportedError{Combinations: combinations}
	}
	return skipped, nil
}
