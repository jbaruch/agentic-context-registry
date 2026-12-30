package adapter

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// CodeUnsupportedAdapterCapability is UnsupportedError's stable,
// machine-readable code.
const CodeUnsupportedAdapterCapability = "unsupported_adapter_capability"

// CodeHookSkipped identifies a hook whose event has no native equivalent.
const CodeHookSkipped = "adapter_hook_skipped"

const CodeSkillLayout = "skill_layout"

// IsBuiltinFreshnessHook distinguishes the synthetic advisory from package hooks.
func IsBuiltinFreshnessHook(source, id, path string) bool {
	return source == builtinFreshnessSource && id == builtinFreshnessID && path == "internal/freshness/session-start.sh"
}

const (
	builtinFreshnessSource = "github:jbaruch/agentic-context-registry"
	builtinFreshnessID     = "freshness-session-start"
)

// UnsupportedCombination names one (adapter, source, artifact, event)
// pairing a selected adapter cannot realize. Event is empty for non-hook
// artifact classes.
type UnsupportedCombination struct {
	Remedy     string             `json:"-"`
	Code       string             `json:"code"`
	AdapterID  string             `json:"adapter"`
	Source     string             `json:"source"`
	ArtifactID string             `json:"artifactId"`
	Kind       ArtifactKind       `json:"kind"`
	Event      manifest.HookEvent `json:"event,omitempty"`
}

// UnsupportedError reports every unsupported combination found during the
// coordinator's capability preflight, before any adapter's Plan runs.
type UnsupportedError struct {
	Combinations []UnsupportedCombination
	// Guidance supplies the remedy for a selection conflict.
	Guidance string

	Skills             int
	SelectionNote      string
	Choices            []string
	WouldEnableSharing bool
}

func (err *UnsupportedError) Error() string {
	return CodeUnsupportedAdapterCapability + ": " + err.TextMessage()
}
func (err *UnsupportedError) TextMessage() string {
	// Only the size stops Antigravity; the per-rule count would repeat it.
	if IsAntigravitySizeNote(err.SelectionNote) && !slices.ContainsFunc(err.Combinations, func(c UnsupportedCombination) bool {
		return c.Code != string(ConflictAntigravityRuleContent)
	}) {
		return strings.Join(append([]string{err.SelectionNote}, err.Choices...), "\n")
	}
	type group struct {
		counts   map[ArtifactKind]int
		sources  map[string]bool
		events   map[manifest.HookEvent]bool
		remedies map[ArtifactKind][]string
	}
	groups := map[string]*group{}
	for _, c := range err.Combinations {
		g := groups[c.AdapterID]
		if g == nil {
			g = &group{map[ArtifactKind]int{}, map[string]bool{}, map[manifest.HookEvent]bool{}, map[ArtifactKind][]string{}}
			groups[c.AdapterID] = g
		}
		if c.Remedy != "" && !slices.Contains(g.remedies[c.Kind], c.Remedy) {
			g.remedies[c.Kind] = append(g.remedies[c.Kind], c.Remedy)
		}
		g.counts[c.Kind]++
		g.sources[strings.TrimPrefix(c.Source, "github:")] = true
		if c.Event != "" {
			g.events[c.Event] = true
		}
	}
	var lines []string
	var steps diagnostic.Steps
	for _, id := range slices.Sorted(maps.Keys(groups)) {
		g := groups[id]
		var kinds []string
		for _, kind := range slices.Sorted(maps.Keys(g.counts)) {
			n := g.counts[kind]
			label := fmt.Sprintf("%d %s", n, kind)
			if n != 1 {
				label += "s"
			}
			if kind == ArtifactHook && len(g.events) > 0 {
				var events []string
				for _, event := range slices.Sorted(maps.Keys(g.events)) {
					events = append(events, string(event))
				}
				label += " (" + strings.Join(events, ", ") + ")"
			}
			kinds = append(kinds, label)
			// A specific remedy can keep every agent, so it precedes any choices.
			if remedies := g.remedies[kind]; len(remedies) > 0 {
				steps.Add(remedies...)
				continue
			}
			if len(err.Choices) > 0 {
				continue
			}
			step := err.Guidance
			if id == "antigravity" && step == "" {
				switch kind {
				case ArtifactRule:
					step = "Select a compatible companion agent for Antigravity."
				case ArtifactScript:
					step = "Antigravity needs a companion agent that delivers standalone scripts (Codex, Claude Code or Cursor)."
				case ArtifactSkill:
					step = "Include the skill in a directory Antigravity loads."
				}
			}
			if step == "" {
				step = "Remove the unsupported selection or artifact."
			}
			steps.Add(step)
		}
		lines = append(lines, diagnostic.Textf("%s cannot load %s from %s.", id, strings.Join(kinds, ", "), strings.Join(slices.Sorted(maps.Keys(g.sources)), ", ")))
	}
	if err.Skills > 0 {
		label := "skills"
		if err.Skills == 1 {
			label = "skill"
		}
		status := fmt.Sprintf("%d %s pending for Antigravity.", err.Skills, label)
		if err.WouldEnableSharing && len(err.Choices) > 0 {
			status += " To allow Antigravity to share plugin skills, pass --shared-skills."
		}
		lines = append(lines, status)
	}
	for _, step := range steps {
		lines = append(lines, "  - "+diagnostic.Escape(step))
	}
	if err.SelectionNote != "" {
		lines = append(lines, err.SelectionNote)
	}
	lines = append(lines, err.Choices...)
	return strings.Join(lines, "\n")
}

// unsupportedCombinations checks every (adapter, source, artifact ID,
// artifact kind, hook event) implied by packages against every adapter's
// SupportedArtifacts and SupportedEvents, returning every miss in
// deterministic order. It performs no I/O and calls no adapter method.
func unsupportedCombinations(adapters []Adapter, packages []Package) []UnsupportedCombination {
	var found []UnsupportedCombination
	for _, candidate := range adapters {
		descriptor := candidate.Descriptor()
		artifacts := artifactSet(candidate.SupportedArtifacts())
		events := eventSet(candidate.SupportedEvents())
		for _, pkg := range packages {
			for _, rule := range pkg.Manifest.Artifacts.Rules {
				if !artifacts[ArtifactRule] {
					found = append(found, UnsupportedCombination{AdapterID: descriptor.ID, Source: pkg.Source, ArtifactID: rule.ID, Kind: ArtifactRule})
				}
			}
			for _, skill := range pkg.Manifest.Artifacts.Skills {
				if !artifacts[ArtifactSkill] {
					found = append(found, UnsupportedCombination{AdapterID: descriptor.ID, Source: pkg.Source, ArtifactID: skill.ID, Kind: ArtifactSkill})
				}
			}
			for _, script := range pkg.Manifest.Artifacts.Scripts {
				if !artifacts[ArtifactScript] {
					found = append(found, UnsupportedCombination{AdapterID: descriptor.ID, Source: pkg.Source, ArtifactID: script.ID, Kind: ArtifactScript})
				}
			}
			for _, hook := range pkg.Manifest.Artifacts.Hooks {
				if !artifacts[ArtifactHook] || !events[hook.Event] ||
					(descriptor.ID == "grok" || descriptor.ID == "copilot") && IsBuiltinFreshnessHook(pkg.Source, hook.ID, hook.Path) {
					found = append(found, UnsupportedCombination{AdapterID: descriptor.ID, Source: pkg.Source, ArtifactID: hook.ID, Kind: ArtifactHook, Event: hook.Event})
				}
			}
		}
	}
	sort.Slice(found, func(left, right int) bool {
		return combinationKey(found[left]) < combinationKey(found[right])
	})
	return found
}

func combinationKey(combination UnsupportedCombination) string {
	return strings.Join([]string{
		combination.AdapterID, combination.Source, combination.ArtifactID,
		string(combination.Kind), string(combination.Event),
	}, "\x00")
}

func artifactSet(kinds []ArtifactKind) map[ArtifactKind]bool {
	set := make(map[ArtifactKind]bool, len(kinds))
	for _, kind := range kinds {
		set[kind] = true
	}
	return set
}

func eventSet(events []manifest.HookEvent) map[manifest.HookEvent]bool {
	set := make(map[manifest.HookEvent]bool, len(events))
	for _, event := range events {
		set[event] = true
	}
	return set
}

func sortedAndUnique[T ~string](values []T) bool {
	for index := 1; index < len(values); index++ {
		if values[index-1] >= values[index] {
			return false
		}
	}
	return true
}
