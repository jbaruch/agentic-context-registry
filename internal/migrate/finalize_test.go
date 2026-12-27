package migrate

import (
	"os"
	"path/filepath"
	"testing"
)

// planNativeFixture writes one installed Tessl package, one per-agent native
// link with the stored target under test, and returns the plan planning
// builds from the bytes it reads.
func planNativeFixture(t *testing.T, target string, extra func(t *testing.T, root string)) FinalizePlan {
	t.Helper()
	root := t.TempDir()
	writeFile(t, root, "tessl.json", []byte("{}\n"), 0o644)
	writeFile(t, root, ".tessl/plugins/example/orphan/skills/review/SKILL.md", []byte("# Review\n"), 0o644)
	if extra != nil {
		extra(t, root)
	}
	if err := os.MkdirAll(filepath.Join(root, ".claude", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, ".claude", "skills", "tessl__review")); err != nil {
		t.Fatal(err)
	}
	inventory := Report{Packages: []PackageReport{{
		Name:          "example/orphan",
		TesslIdentity: "example/orphan",
		Artifacts: []ArtifactReport{{
			ID: "review", Kind: kindSkill, Classification: classMigratable,
			Natives: []string{".claude/skills/tessl__review"},
		}},
	}}}
	plan, err := PlanFinalization(openSnapshot(t, root), inventory, AcceptedSet{}, nil, nil)
	if err != nil {
		t.Fatalf("plan finalization: %v", err)
	}
	return plan
}

func plannedEdit(plan FinalizePlan, filename string) (FinalizeEdit, bool) {
	for _, edit := range plan.Edits {
		if edit.Path == filename {
			return edit, true
		}
	}
	return FinalizeEdit{}, false
}

func TestNativeRuleMustMatchInstalledCopyAtPlanning(t *testing.T) {
	const identity = "example/orphan"
	const native = ".cursor/rules/tessl__rule__example__orphan__always.mdc"
	const source = "# Always\n"
	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{identity: "legacy"})
	writePluginJSON(t, root, identity, map[string]any{"name": identity, "rules": []string{"rules"}})
	writeRuleFile(t, root, identity, "always", "", source)
	writeCursorMDC(t, root, identity, "always", []byte(source))
	snapshot := openSnapshot(t, root)
	inventory, err := Inventory(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	installs := loadTestInstalls(t, root)
	plan, err := PlanFinalization(snapshot, inventory, AcceptedSet{}, installs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if edit, ok := plannedEdit(plan, native); !ok || edit.Operation != "delete" {
		t.Fatalf("missing installed Cursor rule removal: %+v", plan)
	}
	// A change confined to the wrapper passes the rule body drift check.
	writeFile(t, root, native, []byte("---\nalwaysApply: false\n---\n\n"+source), 0o644)
	plan, err = PlanFinalization(snapshot, inventory, AcceptedSet{}, installs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if edit, ok := plannedEdit(plan, native); ok {
		t.Fatalf("planned removal of a replaced native rule: %+v", edit)
	}
}

// TestPlanningRetiresOnlyAProvenNativeDestination is the pure half of N2. The
// matching basename is the name Tessl writes; the destination the link
// actually stores is the evidence, and planning reads it from the same bytes
// the transaction accepts as its before-image.
func TestPlanningRetiresOnlyAProvenNativeDestination(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name   string
		target string
		extra  func(t *testing.T, root string)
		owned  bool
	}{
		{
			name:   "the canonical link into this package's plugin tree",
			target: "../../.tessl/plugins/example/orphan/skills/review",
			owned:  true,
		},
		{
			name:   "a relative repoint at a user tree",
			target: "../../team/skills/review",
			extra: func(t *testing.T, root string) {
				writeFile(t, root, "team/skills/review/SKILL.md", []byte("# Team survives\n"), 0o644)
			},
		},
		{
			name:   "an absolute destination the pure layer cannot place",
			target: "/tmp/somewhere/skills/review",
		},
		{
			name:   "a destination inside another package's plugin tree",
			target: "../../.tessl/plugins/example/other/skills/review",
			extra: func(t *testing.T, root string) {
				writeFile(t, root, ".tessl/plugins/example/other/skills/review/SKILL.md", []byte("# Other\n"), 0o644)
			},
		},
		{
			name:   "a stored shortcut/.. the kernel follows somewhere else",
			target: "../../shortcut/../.tessl/plugins/example/orphan/skills/review",
			extra: func(t *testing.T, root string) {
				writeFile(t, root, "team/stage/keep.md", []byte("staged\n"), 0o644)
				if err := os.Symlink("team/stage", filepath.Join(root, "shortcut")); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			plan := planNativeFixture(t, testCase.target, testCase.extra)
			edit, planned := plannedEdit(plan, ".claude/skills/tessl__review")
			if testCase.owned {
				if !planned || edit.Operation != "delete" || edit.LinkTarget != testCase.target {
					t.Fatalf("edit = %+v, planned=%t; want a delete bound to %q", edit, planned, testCase.target)
				}
				if len(plan.Unowned) != 0 {
					t.Fatalf("a proven destination was recorded as unowned: %#v", plan.Unowned)
				}
				return
			}
			if planned {
				t.Fatalf("an unproven destination was scheduled for deletion: %+v", edit)
			}
			if len(plan.Unowned) != 1 || plan.Unowned[0].Path != ".claude/skills/tessl__review" ||
				plan.Unowned[0].Target != testCase.target || plan.Unowned[0].Reason != reasonNativeUnowned {
				t.Fatalf("unowned = %#v", plan.Unowned)
			}
			retained := false
			for _, record := range plan.Retained {
				if record.Path == ".claude/skills/tessl__review" && record.Reason == reasonNativeUnowned {
					retained = true
				}
			}
			if !retained {
				t.Fatalf("retained = %#v", plan.Retained)
			}
		})
	}
}
