package migrate

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestPackageRootSkillNeedsManualMigration(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, declaration, markdown string
		tile                        bool
	}{
		{name: "tile root file", declaration: "skills/../SKILL.md", markdown: "regular", tile: true},
		{name: "plugin root directory", declaration: ".", markdown: "regular"},
		{name: "missing markdown", declaration: "."},
		{name: "symlink markdown", declaration: ".", markdown: "symlink"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const identity = "finsi/codex-review"
			root := t.TempDir()
			writeTesslJSON(t, root, map[string]string{identity: "0.1.2"})
			if tc.tile {
				writeTileJSON(t, root, identity, map[string]any{
					"skills": map[string]any{"codex-review": map[string]string{"path": tc.declaration}},
				})
			} else {
				writePluginJSON(t, root, identity, map[string]any{"skills": []string{tc.declaration}})
			}
			switch tc.markdown {
			case "regular":
				writeFile(t, root, pluginPath(identity, "SKILL.md"), []byte("# Review\n"), 0o644)
			case "symlink":
				writeFile(t, root, pluginPath(identity, "other.md"), []byte("# Review\n"), 0o644)
				if err := os.Symlink("other.md", filepath.Join(root, pluginPath(identity, "SKILL.md"))); err != nil {
					t.Fatal(err)
				}
			}
			report, err := Inventory(openSnapshot(t, root))
			if tc.markdown != "regular" {
				const want = `declared skill path "." is not a package-relative POSIX path`
				if err == nil || err.Error() != want {
					t.Fatalf("Inventory() error = %v, want %q", err, want)
				}
				return
			}
			if err != nil || len(report.Packages) != 1 || report.Packages[0].Reason != ReasonRootSkill {
				t.Fatalf("root skill should need manual migration: report=%+v err=%v", report, err)
			}
			if class := artifactClass(t, report, identity, kindSkill, "codex-review"); class != classUnsupported {
				t.Fatalf("root skill classification = %q, want unsupported", class)
			}
		})
	}
}

func TestInvalidTileSkillPathsKeepExistingError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, declaration, invalid string
		tile                       bool
	}{
		{name: "tile empty", invalid: ".", tile: true},
		{name: "tile NUL", declaration: "bad\x00/..", invalid: ".", tile: true},
		{name: "tile backslash", declaration: "bad\\path/..", invalid: ".", tile: true},
		{name: "tile escape", declaration: "../SKILL.md", invalid: "..", tile: true},
		{name: "tile absolute", declaration: "/SKILL.md", invalid: "/", tile: true},
		{name: "plugin whitespace", declaration: " "},
		{name: "plugin backslash", declaration: "bad\\path/.."},
		{name: "plugin escape", declaration: "../SKILL.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const identity = "finsi/codex-review"
			root := t.TempDir()
			writeTesslJSON(t, root, map[string]string{identity: "0.1.2"})
			if tc.tile {
				writeTileJSON(t, root, identity, map[string]any{
					"skills": map[string]any{"codex-review": map[string]string{"path": tc.declaration}},
				})
			} else {
				writePluginJSON(t, root, identity, map[string]any{"skills": []string{tc.declaration}})
			}
			// An invalid declaration must not fall back to the real root skill.
			writeFile(t, root, pluginPath(identity, "SKILL.md"), []byte("# Review\n"), 0o644)
			_, err := Inventory(openSnapshot(t, root))
			if err == nil {
				t.Fatal("inventory accepted an invalid declaration")
			}
			if tc.tile {
				want := fmt.Sprintf("declared skill path %q is not a package-relative POSIX path", tc.invalid)
				if err.Error() != want {
					t.Fatalf("error = %v, want %q", err, want)
				}
			}
		})
	}
}

func TestEffectiveDigestIndependentOfNativePath(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
	seedAlpha(t, root, alphaPlugin(false, []string{"skills/review-change"}, ""))
	writeCursorMDC(t, root, "example/alpha", "always-rule", ruleSource(t, root, "example/alpha", "always-rule"))
	writeRulesMD(t, root, []string{"example/alpha/rules/always-rule.md"})
	writeNativeSkills(t, root, ".claude/skills", "example/alpha", "review-change", false)
	writeNativeSkills(t, root, ".codex/skills", "example/alpha", "review-change", false)
	writeNativeSkills(t, root, ".agents/skills", "example/alpha", "review-change", true)

	install := installByIdentity(t, loadTestInstalls(t, root), "example/alpha")
	snapshot := openSnapshot(t, root)
	rules, err := NormalizeRules(snapshot, install)
	if err != nil {
		t.Fatal(err)
	}
	skills, err := NormalizeSkills(snapshot, install)
	if err != nil {
		t.Fatal(err)
	}
	rule := ruleByID(t, rules, "always-rule")
	if rule.Digest == "" || len(rule.Natives) != 1 {
		t.Fatalf("rule digest/natives = %+v", rule)
	}
	skill := skills[0]
	if skill.Digest == "" {
		t.Fatalf("skill digest missing: %+v", skill)
	}
	if len(skill.Natives) != 3 {
		t.Fatalf("skill natives = %v, want three agent paths", skill.Natives)
	}
	claudeFiles, escaped, err := readSkillTree(snapshot, ".claude/skills/tessl__review-change")
	if err != nil || escaped {
		t.Fatalf("claude native tree: escaped=%v err=%v", escaped, err)
	}
	codexFiles, escaped, err := readSkillTree(snapshot, ".codex/skills/tessl__review-change")
	if err != nil || escaped {
		t.Fatalf("codex native tree: escaped=%v err=%v", escaped, err)
	}
	claudeDigest := skillDigest(".claude/skills/tessl__review-change", claudeFiles)
	codexDigest := skillDigest(".codex/skills/tessl__review-change", codexFiles)
	if claudeDigest != codexDigest {
		t.Fatalf("two native spellings of one body yielded %s and %s", claudeDigest, codexDigest)
	}
	if skill.Digest != claudeDigest {
		t.Fatalf("plugin digest %s != native digest %s", skill.Digest, claudeDigest)
	}
}

func TestDeclaredSkillWithoutReadableMarkdown(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		seed func(t *testing.T, root string)
	}{
		{
			name: "absentBesideSiblingFile",
			seed: func(t *testing.T, root string) {
				writeFile(t, root, pluginPath("example/alpha", "skills/broken/reference.md"), []byte("reference\n"), 0o644)
			},
		},
		{
			name: "absentBesideSubdirectory",
			seed: func(t *testing.T, root string) {
				writeFile(t, root, pluginPath("example/alpha", "skills/broken/references/table.md"), []byte("table\n"), 0o644)
			},
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
			seedAlpha(t, root, alphaPlugin(false, []string{"skills/review-change", "skills/broken"}, ""))
			test.seed(t, root)

			report := inventoryProject(t, root)
			if class := artifactClass(t, report, "example/alpha", kindSkill, "broken"); class != classAmbiguous {
				t.Fatalf("declared skill without readable SKILL.md = %s, want ambiguous", class)
			}
			if _, ok := findArtifact(report, "example/alpha", kindSkill, "references"); ok {
				t.Fatal("subdirectory without SKILL.md must not become a phantom skill")
			}
			skill := skillByID(t, normalizeTestSkills(t, root, "example/alpha"), "broken")
			if skill.Reason != reasonMissingSkill {
				t.Fatalf("skill = %+v, want reason %s", skill, reasonMissingSkill)
			}
		})
	}
}

func TestSkillContainerExpandsChildSkills(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
	writePluginJSON(t, root, "example/alpha", map[string]any{
		"name":    "example/alpha",
		"version": "1.0.0",
		"rules":   []string{},
		"skills":  []string{"skills"},
	})
	writeSkillTree(t, root, "example/alpha", "review-change", map[string]string{"SKILL.md": "# Review\n"})
	writeSkillTree(t, root, "example/alpha", "other-skill", map[string]string{"SKILL.md": "# Other\n"})

	report := inventoryProject(t, root)
	if class := artifactClass(t, report, "example/alpha", kindSkill, "review-change"); class != classMigratable {
		t.Fatalf("container child review-change = %s, want migratable", class)
	}
	if class := artifactClass(t, report, "example/alpha", kindSkill, "other-skill"); class != classMigratable {
		t.Fatalf("container child other-skill = %s, want migratable", class)
	}
	if _, ok := findArtifact(report, "example/alpha", kindSkill, "skills"); ok {
		t.Fatal("genuine container directory must not become a skill artifact")
	}
}

func skillByID(t *testing.T, skills []NormalizedSkill, id string) NormalizedSkill {
	t.Helper()
	for _, skill := range skills {
		if skill.ID == id {
			return skill
		}
	}
	t.Fatalf("missing skill %s in %#v", id, skills)
	return NormalizedSkill{}
}

func normalizeTestSkills(t *testing.T, root, identity string) []NormalizedSkill {
	t.Helper()
	install := installByIdentity(t, loadTestInstalls(t, root), identity)
	skills, err := NormalizeSkills(openSnapshot(t, root), install)
	if err != nil {
		t.Fatal(err)
	}
	return skills
}
