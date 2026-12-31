package migrateapp

import (
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestFinalizationReplacementNamesTheSameArtifactKind(t *testing.T) {
	file := func(path string) realize.Target {
		return realize.Target{Path: path, Entries: []realize.Entry{{ArtifactID: "review", ArtifactKind: realize.ArtifactFile}}}
	}
	ledger := realize.Ledger{Targets: []realize.Target{
		file(".cursor/rules/acr__example__alpha__review.mdc"),
		file(".agents/skills/acr__example__alpha__review/SKILL.md"),
		file(".cursor/rules/acr__example__beta__review.mdc"),
		file(".cursor/rules/acr____tessl__example__delta__review.mdc"),
		file(".cursor/rules/acr____tessl__example__gamma__review.mdc"),
		file(".cursor/skills/acr__example__alpha__review/SKILL.md"),
	}}
	plan := migrate.FinalizePlan{Edits: []migrate.FinalizeEdit{
		{Path: ".cursor/skills/tessl__review", Kind: "skill", ID: "review"},
		{Path: ".cursor/rules/tessl__rule__example__alpha__review.mdc", Kind: "rule", ID: "review"},
		{Path: ".cursor/rules/tessl__rule__example__beta__review.mdc", Kind: "rule", ID: "review"},
		{Path: ".cursor/rules/tessl__rule__example__gamma__review.mdc", Kind: "rule", ID: "review"},
		{Path: ".github/skills/tessl__review", Kind: "skill", ID: "review"},
	}}
	removed, _ := finalizationRecords(plan, ledger)
	want := []string{".cursor/skills/acr__example__alpha__review", ".cursor/rules/acr__example__alpha__review.mdc",
		".cursor/rules/acr__example__beta__review.mdc", ".cursor/rules/acr____tessl__example__gamma__review.mdc",
		".agents/skills/acr__example__alpha__review"}
	for index, record := range removed {
		if record.Replacement != want[index] {
			t.Errorf("%s replacement = %q, want %q", record.Path, record.Replacement, want[index])
		}
	}
	// Without a native file or a root package block, nothing carries the rule.
	removed, _ = finalizationRecords(plan, realize.Ledger{})
	if removed[1].Replacement != "" {
		t.Errorf("rule replacement without a host = %q", removed[1].Replacement)
	}
}
