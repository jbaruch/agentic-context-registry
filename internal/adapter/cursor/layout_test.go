package cursor_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/cursor"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Cursor loads root AGENTS.md, so it writes no .cursor/rules copy of package
// rules that land there, and no .cursor/skills copy when it reuses a tree.
func TestCursorReadsSharedRulesAndSkills(t *testing.T) {
	pkg := adapter.Package{Source: "github:sample/native", Root: fstest.MapFS{
		"rules/guide.md":         &fstest.MapFile{Data: []byte("Use skills/review/SKILL.md\n")},
		"skills/review/SKILL.md": &fstest.MapFile{Data: []byte("# Review\n")},
	}}
	pkg.Manifest.Artifacts.Rules = []manifest.RuleArtifact{{ID: "guide", Path: "rules/guide.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}}
	pkg.Manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "review", Path: "skills/review"}}
	for _, tc := range []struct {
		name              string
		project           fstest.MapFS
		adapters          []adapter.Adapter
		rule              string
		source            string
		nativeRule, skill bool
	}{
		{name: "cursor alone", nativeRule: true, adapters: []adapter.Adapter{cursor.New()}, rule: ".cursor/skills/acr__sample__native__review/SKILL.md", skill: true},
		{name: "cursor with project source", source: "Project instructions", nativeRule: true, adapters: []adapter.Adapter{cursor.New()}, rule: ".cursor/skills/acr__sample__native__review/SKILL.md", skill: true},
		{name: "codex reads only its override", project: fstest.MapFS{"AGENTS.override.md": {Data: []byte("notes\n")}}, nativeRule: true, adapters: []adapter.Adapter{codex.New(), cursor.New()}, rule: ".cursor/skills/acr__sample__native__review/SKILL.md", skill: true},
		{name: "codex hosts root AGENTS.md", adapters: []adapter.Adapter{codex.New(), cursor.New()}, skill: true},
		{
			name: "claude imports root AGENTS.md", project: fstest.MapFS{"CLAUDE.md": {Data: []byte("@AGENTS.md\n")}, "AGENTS.md": {Data: []byte("notes\n")}},
			adapters: []adapter.Adapter{claudecode.New(), cursor.New()}, skill: true,
		},
		{
			name: "standalone CLAUDE.md", nativeRule: true, project: fstest.MapFS{"CLAUDE.md": {Data: []byte("notes\n")}},
			adapters: []adapter.Adapter{claudecode.New(), cursor.Adapter{Skills: ".claude/skills"}}, rule: ".claude/skills/acr__sample__native__review/SKILL.md",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.project == nil {
				tc.project = fstest.MapFS{}
			}
			coord, err := adapter.NewCoordinator(preserve.NewCompiler(), tc.adapters...)
			if err != nil {
				t.Fatal(err)
			}
			coord.ProjectInstructions = []byte(tc.source)
			intents, err := coord.Realize(context.Background(), adapter.NewFSSnapshot(tc.project), []adapter.Package{pkg}, realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion})
			if err != nil {
				t.Fatal(err)
			}
			var paths []string
			for _, intent := range intents {
				paths = append(paths, intent.Path)
				if intent.Path == "AGENTS.md" && tc.source != "" {
					if !strings.Contains(string(intent.Content), tc.source) || strings.Contains(string(intent.Content), "Use ") {
						t.Fatalf("project instructions = %q", intent.Content)
					}
					continue
				}
				if (intent.Path == "AGENTS.md" || strings.HasSuffix(intent.Path, ".mdc")) && !strings.Contains(string(intent.Content), "Use "+tc.rule) {
					t.Fatalf("rule links %q, want %s", intent.Content, tc.rule)
				}
			}
			if got := slices.Contains(paths, ".cursor/rules/acr__sample__native__guide.mdc"); got != tc.nativeRule || slices.Contains(paths, "AGENTS.md") != (!tc.nativeRule || tc.source != "") {
				t.Fatalf("Cursor rule written = %t in %v", got, paths)
			}
			if got := slices.Contains(paths, ".cursor/skills/acr__sample__native__review/SKILL.md"); got != tc.skill {
				t.Fatalf("Cursor skill written = %t in %v", got, paths)
			}
		})
	}
}
