package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/antigravity"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func hasCarriedAntigravity(carried realize.Ledger) bool {
	for _, target := range carried.Targets {
		for _, entry := range target.Entries {
			if entry.Adapter == "antigravity" {
				return true
			}
		}
	}
	return false
}

// When Antigravity is selected, delegated rules must be produced in this run.
// Carried ownership can cause duplicate delivery but cannot prove current delivery.
func verifyAntigravitySurfaces(packages []adapter.Package, intents []realize.Intent, scoped, carried realize.Ledger, snapshot adapter.Snapshot, selected []string, temporarySelection bool, projectDirectory string, override []string) error {
	sharedRoot := adapter.AntigravityRuleFile
	if slices.ContainsFunc(packages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Rules) != 0 }) {
		var err error
		sharedRoot, err = adapter.SharedRuleRoot(snapshot)
		if err != nil {
			return err
		}
	}
	selectedAntigravity := slices.Contains(selected, "antigravity")
	// A companion-only run need not produce artifacts for Antigravity, but
	// must keep delivering rules whose root host this run owns.
	var scopedRootEntries []realize.Entry
	if !selectedAntigravity {
		if i := slices.IndexFunc(scoped.Targets, func(target realize.Target) bool { return target.Path == sharedRoot }); i >= 0 {
			scopedRootEntries = scoped.Targets[i].Entries
		}
	}
	hosts := map[string][]string{}
	skills := map[string][]byte{}
	rootRules := map[string]bool{}
	cursorRules := map[string]bool{}
	var plannedRoot *realize.Intent
	var cursorHooks, claudeHooks, nativeAntigravity bool
	observe := func(target string, entries []realize.Entry, planned bool) {
		for _, e := range entries {
			if planned && e.Adapter == "antigravity" {
				nativeAntigravity = true
			}
			switch {
			case e.ArtifactKind == realize.ArtifactManagedBlock:
				if planned {
					hosts[e.Source] = append(hosts[e.Source], target)
				}
				if target == sharedRoot {
					rootRules[e.Source] = true
				}
			case strings.HasPrefix(target, ".cursor/rules/"):
				cursorRules[e.Source] = true
			case e.Source == freshness.Source && e.ArtifactID == freshness.ArtifactID && e.SourcePath == freshness.SourcePath:
				// The built-in hook shares a project lock and throttle across adapters.
			case strings.HasPrefix(target, ".cursor/hooks/acr__") && e.ArtifactKind == realize.ArtifactFile:
				cursorHooks = true
			case target == ".claude/settings.json" && e.ArtifactKind == realize.ArtifactStructuredEntry:
				claudeHooks = true
			}
		}
	}
	for _, i := range intents {
		if i.Action == realize.ActionRemove {
			continue
		}
		observe(i.Path, i.Entries, true)
		if i.Path == sharedRoot {
			plannedRoot = &i
		}
		if tree := path.Dir(path.Dir(i.Path)); path.Base(i.Path) == "SKILL.md" && (tree == realize.SharedSurfaceRoot && i.Owner == realize.OwnerCoordinator || tree == antigravity.SkillsRoot) {
			skills[path.Join(path.Base(path.Dir(i.Path)), "SKILL.md")] = i.Content
		}
	}
	for _, t := range carried.Targets {
		observe(t.Path, t.Entries, false)
	}
	for _, p := range packages {
		if selectedAntigravity {
			for _, skill := range p.Manifest.Artifacts.Skills {
				name, err := adapter.NativeArtifactName(p.Source, skill.ID)
				if err != nil {
					return err
				}
				sourcePath := path.Join(skill.Path, "SKILL.md")
				content, found := skills[path.Join(name, "SKILL.md")]
				if !found {
					return antigravitySkillError{fmt.Errorf("Antigravity cannot load %s skill %q: include %s with name and description", p.Source, skill.ID, sourcePath)}
				}
				header, _, err := adapter.ParseFrontmatter(content, sourcePath)
				if err != nil {
					return diagnostic.WithAdvice(antigravitySkillError{fmt.Errorf("Antigravity cannot load skill from %s: %w", p.Source, err)}, fmt.Sprintf("fix the YAML frontmatter in %s", sourcePath))
				}
				for _, field := range []string{"name", "description"} {
					value, ok := header[field].(string)
					if !ok || strings.TrimSpace(value) == "" {
						return antigravitySkillError{fmt.Errorf("Antigravity cannot load skill from %s: set %s in %s to a nonempty YAML string", p.Source, field, sourcePath)}
					}
				}
			}
		}
		needsRoot := selectedAntigravity || slices.ContainsFunc(scopedRootEntries, func(entry realize.Entry) bool {
			return entry.ArtifactKind == realize.ArtifactManagedBlock && entry.Source == p.Source
		})
		if needsRoot && len(p.Manifest.Artifacts.Rules) > 0 && !slices.Contains(hosts[p.Source], sharedRoot) {
			return diagnostic.WithAdvice(fmt.Errorf("Antigravity rules from %s are planned in %q", p.Source, hosts[p.Source]), "run "+cli.ProjectCommand(projectDirectory, "acr", "realize")+" without --agent to refresh the owner of root AGENTS.md")
		}
		artifacts := p.Manifest.Artifacts
		if temporarySelection && !nativeAntigravity && len(artifacts.Rules)+len(artifacts.Skills)+len(artifacts.Scripts) > 0 {
			return &temporaryAntigravityError{projectDirectory: projectDirectory}
		}
	}
	if len(rootRules) != 0 {
		var content []byte
		if plannedRoot != nil {
			content = plannedRoot.Content
		} else {
			file, err := snapshot.ReadFile(sharedRoot)
			if err != nil {
				return fmt.Errorf("inspect Antigravity rule host AGENTS.md: %w", err)
			}
			content = file.Content
		}
		if err := adapter.VerifyAntigravityRuleContent(content); err != nil {
			return diagnostic.WithAdvice(err, "preview the repaired rule host with "+cli.AgentProjectCommand(projectDirectory, override, "realize", "--dry-run"))
		}
	}
	for _, source := range slices.Sorted(maps.Keys(rootRules)) {
		if cursorRules[source] {
			return diagnostic.WithAdvice(fmt.Errorf("Cursor would load %s rules from AGENTS.md and .cursor/rules", source), "run "+cli.ProjectCommand(projectDirectory, "acr", "realize")+" without --agent")
		}
	}
	// Joint rendering guards the Claude command under Cursor. A retained
	// binding may predate that guard and needs a full render.
	if cursorHooks && claudeHooks && !(slices.Contains(selected, "cursor") && slices.Contains(selected, "claude-code")) {
		return diagnostic.WithAdvice(fmt.Errorf("Cursor would read both .cursor/hooks.json and Claude imports from .claude/settings.json"), "run "+cli.ProjectCommand(projectDirectory, "acr", "realize")+" to refresh both hook bindings")
	}
	return nil
}

// ErrAntigravitySkill marks a refusal of a selection with Antigravity: a
// package skill without the descriptor Antigravity loads.
var ErrAntigravitySkill = errors.New("Antigravity cannot load a package skill")

type antigravitySkillError struct{ error }

func (err antigravitySkillError) Unwrap() []error { return []error{err.error, ErrAntigravitySkill} }

const antigravityCause = "temporary Antigravity selection has no native output to record its delegated artifacts."

func (err *temporaryAntigravityError) fix() string {
	return "Add antigravity to agents.yaml and run " + cli.ProjectCommand(err.projectDirectory, "acr", "realize") + " without --agent"
}

type temporaryAntigravityError struct{ projectDirectory string }

func (err *temporaryAntigravityError) Error() string { return antigravityCause + " " + err.fix() }
func (err *temporaryAntigravityError) TextMessage() string {
	return antigravityCause + "\n" + err.fix()
}

// FirstInstallRuleRoot compiles the project and package blocks for a candidate
// selection before setup asks the operator or commits the selection.
func FirstInstallRuleRoot(ctx context.Context, project adapter.Snapshot, selection adapter.Selection, source []byte, pkg dependency.SetupPackage) ([]byte, error) {
	layout, shared := ProjectSkillLayout(ctx, selection.Agents, selection.SharedSkills, len(pkg.Manifest.Artifacts.Skills) > 0)
	content, err := proposedRuleRoot(ctx, project, selection.Agents, layout, source, pkg)
	if err != nil || !shared || adapter.VerifyAntigravityRuleContent(content) == nil {
		return content, err
	}
	// Realization falls back to native folders when shared skill paths alone overflow.
	native, err := proposedRuleRoot(ctx, project, selection.Agents, adapter.Selection{Agents: selection.Agents}.SkillLayout(ctx), source, pkg)
	if err != nil || adapter.VerifyAntigravityRuleContent(native) != nil {
		return content, err
	}
	return native, nil
}

func proposedRuleRoot(ctx context.Context, project adapter.Snapshot, agents []string, layout adapter.SkillLayout, source []byte, pkg dependency.SetupPackage) ([]byte, error) {
	adapters, _, err := selectAdapters(agents, layout)
	if err != nil {
		return nil, err
	}
	coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), adapters...)
	if err != nil {
		return nil, err
	}
	coordinator.ProjectInstructions = source
	return coordinator.ProposedRuleRoot(ctx, project, adapter.Package{Source: pkg.Source, Manifest: pkg.Manifest, Root: os.DirFS(pkg.Root)})
}
