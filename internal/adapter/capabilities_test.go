package adapter

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestUnsupportedCombinationsReportsEveryMiss(t *testing.T) {
	t.Parallel()

	full := stubAdapter{
		descriptor: testDescriptor("full", "1.0.0"),
		artifacts:  []ArtifactKind{ArtifactHook, ArtifactRule, ArtifactScript, ArtifactSkill},
		events:     []manifest.HookEvent{manifest.HookPostToolUse, manifest.HookPreToolUse, manifest.HookSessionEnd, manifest.HookSessionStart, manifest.HookStop, manifest.HookUserPromptSubmit},
	}
	rulesOnly := stubAdapter{
		descriptor: testDescriptor("rules-only", "1.0.0"),
		artifacts:  []ArtifactKind{ArtifactRule},
	}
	pkg := Package{Source: "github:owner/pkg", Manifest: manifest.Manifest{
		Artifacts: manifest.Artifacts{
			Rules: []manifest.RuleArtifact{{ID: "rule-a"}},
			Hooks: []manifest.HookArtifact{{ID: "hook-a", Event: manifest.HookSessionEnd}},
		},
	}}

	combinations := unsupportedCombinations([]Adapter{full, rulesOnly}, []Package{pkg})
	if len(combinations) != 1 {
		t.Fatalf("unsupportedCombinations() = %#v, want exactly one miss", combinations)
	}
	got := combinations[0]
	want := UnsupportedCombination{AdapterID: "rules-only", Source: "github:owner/pkg", ArtifactID: "hook-a", Kind: ArtifactHook, Event: manifest.HookSessionEnd}
	if got != want {
		t.Fatalf("unsupportedCombinations()[0] = %#v, want %#v", got, want)
	}
}

func TestCapabilitySummary(t *testing.T) {
	var many []UnsupportedCombination
	for i := 0; i < 42; i++ {
		kind, source := ArtifactRule, "github:jbaruch/coding-policy"
		if i >= 35 {
			kind, source = ArtifactSkill, "github:jbaruch/software-factory"
		}
		many = append(many, UnsupportedCombination{AdapterID: "antigravity", Kind: kind, Source: source, ArtifactID: fmt.Sprintf("artifact-%d", i)})
	}
	hook := UnsupportedCombination{AdapterID: "cursor", Kind: ArtifactHook, Source: "github:owner/plugin", ArtifactID: "guard", Event: manifest.HookStop}
	for _, tc := range []struct {
		name         string
		combinations []UnsupportedCombination
		want         string
	}{
		{"owner report", many, `antigravity cannot load 35 rules, 7 skills from jbaruch/coding-policy, jbaruch/software-factory.
  - Run acr init --agent antigravity --agent codex --non-interactive
  - Or, with Claude instructions importing root AGENTS.md, run acr init --agent antigravity --agent claude-code --non-interactive
  - Run acr realize without --agent to configure shared skills.`},
		{"hook event", []UnsupportedCombination{hook}, `cursor cannot load 1 hook (stop) from owner/plugin.
  - Remove the unsupported selection or artifact.`},
		{"two adapters", []UnsupportedCombination{hook, {AdapterID: "codex", Kind: ArtifactRule, Source: "github:owner/other"}}, `codex cannot load 1 rule from owner/other.
cursor cannot load 1 hook (stop) from owner/plugin.
  - Remove the unsupported selection or artifact.`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (&UnsupportedError{Combinations: tc.combinations, Agents: []string{"antigravity"}}).TextMessage(); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNativeErrorKeepsMessageAndSplitsText(t *testing.T) {
	t.Parallel()

	err := NativeError(CodeInvalidNativeEvent, "hook %q is invalid\nrename the hook", "bad\nname")
	var native *NativeValidationError
	if !errors.As(err, &native) || native.Message != `hook "bad\nname" is invalid; rename the hook` {
		t.Fatalf("Message = %q", native.Message)
	}
	if got, want := native.TextMessage(), CodeInvalidNativeEvent+`: hook "bad\nname" is invalid`+"\nrename the hook"; got != want {
		t.Fatalf("TextMessage() = %q, want %q", got, want)
	}
}

func TestUnsupportedCombinationsSortedDeterministically(t *testing.T) {
	t.Parallel()

	adapterA := stubAdapter{descriptor: testDescriptor("adapter-a", "1.0.0")}
	adapterB := stubAdapter{descriptor: testDescriptor("adapter-b", "1.0.0")}
	pkg := Package{Source: "github:owner/pkg", Manifest: manifest.Manifest{
		Artifacts: manifest.Artifacts{Rules: []manifest.RuleArtifact{{ID: "rule-b"}, {ID: "rule-a"}}},
	}}

	first := unsupportedCombinations([]Adapter{adapterB, adapterA}, []Package{pkg})
	second := unsupportedCombinations([]Adapter{adapterA, adapterB}, []Package{pkg})
	if len(first) != 4 {
		t.Fatalf("unsupportedCombinations() len = %d, want 4", len(first))
	}
	for index := range first {
		if first[index] != second[index] {
			t.Fatalf("unsupportedCombinations() order depends on adapter input order: %#v vs %#v", first, second)
		}
	}
	if first[0].AdapterID != "adapter-a" || first[1].AdapterID != "adapter-a" || first[2].AdapterID != "adapter-b" {
		t.Fatalf("unsupportedCombinations() not sorted by adapter ID: %#v", first)
	}
}
