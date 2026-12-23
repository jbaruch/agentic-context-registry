package migrate

import (
	"testing"
	"testing/fstest"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestWrapperDifferenceIsNotEffectiveDiff(t *testing.T) {
	pkg := adapter.Package{
		Root: fstest.MapFS{
			"rules/always.md": {Data: []byte("---\nalwaysApply: true\n---\nSame body\n")},
			"hooks/start.sh":  {Data: []byte("#!/bin/sh\necho ready\n"), Mode: 0o755},
		},
		Manifest: manifest.Manifest{SchemaVersion: manifest.SchemaVersionV1, Artifacts: manifest.Artifacts{
			Rules: []manifest.RuleArtifact{{ID: "always", Path: "rules/always.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}},
			Hooks: []manifest.HookArtifact{{ID: "start", Path: "hooks/start.sh", Event: manifest.HookSessionStart, Args: []string{"--check"}}},
		}},
	}
	acr, err := FromPackage("example/pkg", pkg)
	if err != nil {
		t.Fatal(err)
	}
	tessl := EffectiveSet{
		{EffectiveKey: EffectiveKey{Package: "example/pkg", Kind: kindRule, ID: "always"}, Digest: contentDigest([]byte("Same body\n")), Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}},
		{EffectiveKey: EffectiveKey{Package: "example/pkg", Kind: kindHook, ID: `session-start "hooks/start.sh" ["--check"]`}, Digest: hookDigest([]byte("#!/bin/sh\necho ready\n"), []string{"--check"}), Event: manifest.HookSessionStart},
	}
	if diffs := CompareEffective(tessl, acr); len(diffs) != 0 {
		t.Fatalf("wrapper-only differences = %#v, want none", diffs)
	}
	pkg.Manifest.SchemaVersion = manifest.CurrentSchemaVersion
	pkg.Manifest.OS = []string{"darwin", "linux"}
	restricted, err := FromPackage("example/pkg", pkg)
	if err != nil {
		t.Fatal(err)
	}
	if diffs := CompareEffective(acr, restricted); len(diffs) != 0 {
		t.Fatalf("v2 OS allowlist changed effective identity: %#v", diffs)
	}
}

// A Tessl tree never held the files an ACR package excludes, so excluded
// files in the GitHub source tree must not change the skill's identity.
func TestExcludedSkillFilesAreNotEffectiveDiff(t *testing.T) {
	skill := manifest.Artifacts{Skills: []manifest.SkillArtifact{{ID: "review", Path: "skills/review"}}}
	tessl, err := FromPackage("example/pkg", adapter.Package{
		Root:     fstest.MapFS{"skills/review/SKILL.md": {Data: []byte("# Review\n")}},
		Manifest: manifest.Manifest{SchemaVersion: manifest.SchemaVersionV1, Artifacts: skill},
	})
	if err != nil {
		t.Fatal(err)
	}
	acr, err := FromPackage("example/pkg", adapter.Package{
		Root: fstest.MapFS{
			"skills/review/SKILL.md":             {Data: []byte("# Review\n")},
			"skills/review/tests/test_review.py": {Data: []byte("def test(): pass\n")},
		},
		Manifest: manifest.Manifest{SchemaVersion: manifest.SchemaVersionExclude, Exclude: []string{"tests/"}, Artifacts: skill},
	})
	if err != nil {
		t.Fatal(err)
	}
	if diffs := CompareEffective(tessl, acr); len(diffs) != 0 {
		t.Fatalf("excluded files changed effective identity: %#v", diffs)
	}
}

func TestCompareEffectiveExhaustiveReasons(t *testing.T) {
	key := func(id string) EffectiveKey { return EffectiveKey{Package: "example/pkg", Kind: kindRule, ID: id} }
	tessl := EffectiveSet{
		{EffectiveKey: key("activation"), Digest: "same", Activation: manifest.RuleActivation{Mode: manifest.ActivationPaths, Paths: []string{"a"}}},
		{EffectiveKey: key("body"), Digest: "old"},
		{EffectiveKey: key("event"), Digest: "same", Event: manifest.HookSessionStart},
		{EffectiveKey: key("lossy"), Digest: "same", Lossy: []string{"description"}},
		{EffectiveKey: key("missing-acr"), Digest: "same"},
	}
	acr := EffectiveSet{
		{EffectiveKey: key("activation"), Digest: "same", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}},
		{EffectiveKey: key("body"), Digest: "new"},
		{EffectiveKey: key("event"), Digest: "same", Event: manifest.HookStop},
		{EffectiveKey: key("lossy"), Digest: "same"},
		{EffectiveKey: key("missing-tessl"), Digest: "same"},
	}
	diffs := CompareEffective(tessl, acr)
	want := map[string]string{
		"activation":    DiffActivation,
		"body":          DiffBody,
		"event":         DiffEvent,
		"lossy":         DiffLossy,
		"missing-acr":   DiffMissingInACR,
		"missing-tessl": DiffMissingInTessl,
	}
	if len(diffs) != len(want) {
		t.Fatalf("diffs = %#v", diffs)
	}
	for _, diff := range diffs {
		if diff.Reason != want[diff.ID] {
			t.Errorf("%s reason = %q, want %q", diff.ID, diff.Reason, want[diff.ID])
		}
	}
}
