package realize

import (
	"os/exec"
	"strings"
	"testing"
)

func TestMergeLedgersCombinesDisjointTargetsAndRejectsDuplicates(t *testing.T) {
	t.Parallel()

	base := testLedger(testTarget("base.md", "base\n", OwnershipGenerated))
	carried := testLedger(testTarget("carried.md", "carried\n", OwnershipGenerated))

	merged, err := MergeLedgers(base, carried)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Targets) != 2 || merged.Targets[0].Path != "base.md" || merged.Targets[1].Path != "carried.md" {
		t.Fatalf("MergeLedgers() = %#v, want both targets in canonical order", merged)
	}
	// Neither input owns a coordinator target, so the merge stays readable by
	// an ACR that predates the shared surface.
	if merged.SchemaVersion != BaselineLedgerSchemaVersion {
		t.Fatalf("merged schemaVersion = %d, want %d", merged.SchemaVersion, BaselineLedgerSchemaVersion)
	}

	if _, err := MergeLedgers(base, base); err == nil || !strings.Contains(err.Error(), "base.md") {
		t.Fatalf("MergeLedgers(duplicate) error = %v, want the repeated path named", err)
	}
}

// TestRetainedTargetsKeepTheirGitExclusions runs against a real initialized
// repository rather than a fake inspector: the exclusion block is only written
// when Git inspection is live, so a fake would let a scoped ledger silently
// un-exclude the omitted agent's outputs and still pass.
func TestRetainedTargetsKeepTheirGitExclusions(t *testing.T) {
	t.Parallel()
	requireGit(t)

	root := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	retained := testLedger(testTarget("other-agent/rule.md", "managed\n", OwnershipGenerated))

	empty := testLedger()
	selected := testIntent("selected/rule.md", "managed\n", OwnershipGenerated)
	other := testIntent("other-agent/rule.md", "managed\n", OwnershipGenerated)
	for _, fixture := range []struct {
		name              string
		current, retained Ledger
		intents           []Intent
		want              string
	}{
		{"disjoint target", empty, retained, []Intent{selected}, ""},
		{"adapter overlap", empty, retained, []Intent{other}, "adapter intent"},
		{"ledger overlap", retained, retained, nil, "compared ownership ledger"},
		{"invalid ledger", empty, Ledger{}, []Intent{selected}, "retained ownership ledger is invalid"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			plan, err := NewPlanner().Plan(root, fixture.current, fixture.intents, fixture.retained)
			if fixture.want != "" {
				if err == nil || !strings.Contains(err.Error(), fixture.want) {
					t.Fatalf("Plan() = %v, want %q", err, fixture.want)
				}
				return
			}

			if err != nil {
				t.Fatal(err)
			}
			if len(plan.NextLedger.Targets) != 1 || plan.NextLedger.Targets[0].Path != "selected/rule.md" {
				t.Fatalf("retained target entered the next ledger: %#v", plan.NextLedger)
			}
			if hasOperation(plan, OperationRemove, "other-agent/rule.md") {
				t.Fatalf("retained target was planned for removal: %#v", plan.Operations)
			}
			if err := applyJournaledTestPlan(root, plan, func(Ledger) error { return nil }); err != nil {
				t.Fatal(err)
			}
			exclusions := readFile(t, root, gitExcludePath)
			if !strings.Contains(exclusions, "/other-agent/rule.md") || !strings.Contains(exclusions, "/selected/rule.md") {
				t.Fatalf("Git exclusions = %q, want both the selected and the retained target", exclusions)
			}
		})
	}
}
