package producerconvert

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	managedSkill           = "skills/check/SKILL.md"
	managedScript          = "skills/check/read.py"
	managedWarning         = "Do not save observations in the installed metadata. `tessl install` overwrites that copy.\n"
	managedRouting         = "Use them in this session and submit durable corrections upstream.\n"
	managedWarningReviewed = "Do not save observations in the package-managed copy. Local edits are not a durable record.\n"
	managedHint            = "\"Restore the shipped default (tessl install legacy/orbit), or pass --metadata.\""
	managedHintReviewed    = "\"If the shipped default is missing, restore the package-managed copy. Pass --metadata to use a different file.\""
)

func TestManagedMetadataReviewedInputPreservesWarningRoutingAndOverride(t *testing.T) {
	for _, sibling := range []bool{false, true} {
		name := "reviewed excerpts"
		if sibling {
			name = "unreviewed sibling commands"
		}
		t.Run(name, func(t *testing.T) {
			root, opts := selfInstallFixture(t, ".")
			skillSuffix, scriptSuffix := "", ""
			if sibling {
				skillSuffix = "\n```sh\ntessl install legacy/orbit\n```\n"
				scriptSuffix = "# Unreviewed example: tessl install other/orbit\n"
			}
			skill := "# Check\n\n" + managedWarning + managedRouting + skillSuffix
			const scriptStart = "#!/usr/bin/env python3\nif missing:\n    raise FileNotFoundError(\n        "
			const scriptEnd = ")\n"
			script := scriptStart + managedHint + scriptEnd + scriptSuffix
			put(t, root, managedSkill, skill, 0o644)
			put(t, root, managedScript, script, 0o755)
			put(t, root, "skills/check/default.json", "{}\n", 0o644)
			before := treeAt(t, root)
			opts.DryRun = true
			baseline, err := Convert(opts)
			skillLines, scriptLines := []int{3}, []int{4}
			if sibling {
				skillLines, scriptLines = append(skillLines, 7), append(scriptLines, 5)
			}
			assertManagedMetadataBlockers(t, baseline, err, skillLines, scriptLines)

			type replacement struct {
				Before string `json:"before"`
				After  string `json:"after"`
			}
			type edit struct {
				Path    string        `json:"path"`
				SHA256  string        `json:"sha256"`
				Replace []replacement `json:"replace"`
			}
			data, err := json.Marshal(map[string][]edit{"edits": {
				{managedSkill, strings.TrimPrefix(before[managedSkill].Digest, "sha256:"), []replacement{{managedWarning, managedWarningReviewed}}},
				{managedScript, strings.TrimPrefix(before[managedScript].Digest, "sha256:"), []replacement{{managedHint, managedHintReviewed}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			scratch := t.TempDir()
			put(t, scratch, "conversion.json", string(data), 0o600)
			opts.ConversionInput = filepath.Join(scratch, "conversion.json")
			plan, err := Prepare(opts)
			if plan.Report.Wrote || !reflect.DeepEqual(treeAt(t, root), before) {
				t.Fatal("dry-run changed the source")
			}
			if sibling {
				assertManagedMetadataBlockers(t, plan.Report, err, []int{7}, []int{5})
				return
			}
			if err != nil || len(plan.Report.Blockers) != 0 {
				t.Fatalf("reviewed conversion refused: %+v, %v", plan.Report.Blockers, err)
			}
			for file, want := range map[string]string{
				managedSkill:                "# Check\n\n" + managedWarningReviewed + managedRouting,
				managedScript:               scriptStart + managedHintReviewed + scriptEnd,
				"skills/check/default.json": "{}\n",
			} {
				got := plan.after[file]
				if string(got.Content) != want || got.Mode != before[file].Mode {
					t.Errorf("%s = %q mode %#o, want %q mode %#o", file, got.Content, got.Mode, want, before[file].Mode)
				}
			}

			// The same excerpt in a changed file is not the reviewed source.
			put(t, root, managedSkill, skill+"New, unreviewed context.\n", 0o644)
			changed := treeAt(t, root)
			report, err := Convert(opts)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "invalid_options" || refusal.Path != managedSkill ||
				refusal.InputField != "edits[0].sha256" || report.Wrote || !reflect.DeepEqual(treeAt(t, root), changed) {
				t.Fatalf("review was not bound to the original file: %+v, %v", report, err)
			}
		})
	}
}

func TestManagedMetadataDoesNotInferOwnershipFromRecoveryText(t *testing.T) {
	root, opts := selfInstallFixture(t, ".")
	put(t, root, ".tessl-plugin/plugin.json", `{"name":"other/orbit","version":"1.2.3","skills":["skills/check"]}`, 0o644)
	put(t, root, managedSkill, "# Check\n\n"+managedWarning+managedRouting, 0o644)
	put(t, root, managedScript, "raise FileNotFoundError("+managedHint+")\n", 0o644)
	before := treeAt(t, root)
	opts.DryRun = true
	report, err := Convert(opts)
	assertManagedMetadataBlockers(t, report, err, []int{3}, []int{1})
	if !reflect.DeepEqual(treeAt(t, root), before) {
		t.Fatal("unproven identity changed the source")
	}
}

func assertManagedMetadataBlockers(t *testing.T, report Report, err error, skill, script []int) {
	t.Helper()
	var refusal *Error
	if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || report.Wrote || len(report.Blockers) != 2 {
		t.Fatalf("expected two refusal paths, got %+v, %v", report.Blockers, err)
	}
	for _, blocker := range report.Blockers {
		want := map[string][]int{managedSkill: skill, managedScript: script}[blocker.Path]
		if !slices.Equal(blocker.Lines, want) || len(blocker.InputFields) != 0 ||
			!strings.Contains(blocker.Reason, "Tessl install leaves source identity, version selection and materialization unresolved") {
			t.Errorf("unexpected blocker for %s: %+v, want lines %v", blocker.Path, blocker, want)
		}
	}
}
