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

// CodeSkillLayout explains skill discovery across trees and compatibility settings.
const CodeSkillLayout = "skill_layout"

// IsBuiltinFreshnessHook distinguishes the synthetic advisory from package hooks.
func IsBuiltinFreshnessHook(source, id, path string) bool {
	return source == "github:jbaruch/agentic-context-registry" &&
		id == "freshness-session-start" && path == "internal/freshness/session-start.sh"
}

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

func (err *UnsupportedError) Error() string       { return err.message("; ", fmt.Sprintf) }
func (err *UnsupportedError) TextMessage() string { return err.message("\n", diagnostic.Textf) }
func (err *UnsupportedError) message(separator string, sprintf func(string, ...any) string) string {
	parts := make([]string, 0, len(err.Combinations))
	for _, combination := range err.Combinations {
		if combination.Event != "" {
			parts = append(parts, sprintf("%s: adapter %q cannot realize %s %q event %q from %s",
				CodeUnsupportedAdapterCapability, combination.AdapterID, combination.Kind, combination.ArtifactID, combination.Event, combination.Source))
			continue
		}
		guidance := ""
		if combination.AdapterID == "antigravity" {
			switch combination.Kind {
			case ArtifactRule:
				guidance = separator + "select Codex or Cursor with a root AGENTS.md host, or configure Claude to share that host"
			case ArtifactScript:
				guidance = separator + "also select Claude Code, Codex or Cursor to deliver scripts"
			}
		}
		parts = append(parts, sprintf("%s: adapter %q cannot realize %s %q from %s",
			CodeUnsupportedAdapterCapability, combination.AdapterID, combination.Kind, combination.ArtifactID, combination.Source)+guidance)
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
			if len(err.Choices) > 0 {
				continue
			}
			if remedies := g.remedies[kind]; len(remedies) > 0 {
				steps.Add(remedies...)
				continue
			}
			step := err.Guidance
			if id == "antigravity" && step == "" {
				switch kind {
				case ArtifactRule, ArtifactScript:
					step = "Select a compatible companion agent for Antigravity."
				case ArtifactSkill:
					step = "Run acr realize without --agent to configure shared skills."
				}
			}
			if step == "" {
				step = "Remove the unsupported selection or artifact."
			}
			steps.Add(step)
		}
		format := "%s cannot load %s from %s."
		if len(err.Choices) > 0 && id == "cursor" {
			format = "%s would load %s from %s twice."
		}
		lines = append(lines, diagnostic.Textf(format, id, strings.Join(kinds, ", "), strings.Join(slices.Sorted(maps.Keys(g.sources)), ", ")))
	}
	if err.Skills > 0 {
		label := "skills"
		if err.Skills == 1 {
			label = "skill"
		}
		status := fmt.Sprintf("%d %s pending for Antigravity.", err.Skills, label)
		if err.WouldEnableSharing && len(err.Choices) > 0 {
			status += " Keeping Antigravity enables shared skills."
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

func CompanionAgents(kind ArtifactKind) []string {
	if kind == ArtifactScript {
		return []string{"codex", "claude-code", "cursor"}
	}
	return []string{"codex", "claude-code"}
}
