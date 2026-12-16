//go:build !windows

package realize_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const alphaRule = vendorRoot + "alpha/rules/rule-alpha.md"
const operatorEdit = "operator edit\n"

func TestLegacyVendorRetirementOnlyRunsUnderProjectClaim(t *testing.T) {
	root := vendorMigrationFixture(t)
	if _, err := runVendorMigration(root, false); err != nil {
		t.Fatal(err)
	}
	const staged = ".agents/.acr-vendor-3158729610"
	copyVendorFixture(t, filepath.Join(root, ".tessl/plugins/zeta/bravo"), filepath.Join(root, staged))
	if err := os.Chmod(filepath.Join(root, staged), 0o700); err != nil {
		t.Fatal(err)
	}
	// The original apply has not yet taken the journal claim, but the rival
	// cannot enter or retire this vendor tree while the project is claimed.
	var rival migrate.MigrationReport
	var rivalErr error
	realize.OnApplyClaim(t, func() {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			rival, rivalErr = runVendorMigrationContext(ctx, root, false)
		})
	})
	report, err := runVendorMigration(root, false)
	var busy *realize.TransactionBusyError
	if !errors.As(rivalErr, &busy) || rival.Wrote {
		t.Fatalf("rival apply wrote=%t error=%v", rival.Wrote, rivalErr)
	}
	if err != nil || !report.Wrote || !hasVendorNote(report, legacyRetirementNote, staged) {
		t.Fatalf("apply wrote=%t notes=%+v error=%v", report.Wrote, report.Notes, err)
	}
	assertVendorPathExists(t, root, staged, false)
	assertVendorMigrationConverged(t, root, false)
}

func TestVendorPromotionReconciliationConverges(t *testing.T) {
	remove := func(t *testing.T, root string, names ...string) {
		t.Helper()
		for _, name := range names {
			if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Run("edited tree moved aside", func(t *testing.T) {
		root := vendorMigrationFixture(t)
		killVendorMigration(t, root, vendorRoot+"alpha")
		writeVendorFixture(t, root, alphaRule, operatorEdit, 0o644)
		assertVendorRecoveryConflict(t, root)
		if err := os.Rename(filepath.Join(root, vendorRoot+"alpha"), filepath.Join(root, "kept")); err != nil {
			t.Fatal(err)
		}
		retryVendorMigration(t, root)
		assertVendorContents(t, root, "kept/rules/rule-alpha.md", operatorEdit)
	})
	for _, point := range []string{vendorRoot + "alpha", vendorRoot + "charlie", "agents.yaml"} {
		t.Run("promoted trees deleted after "+point, func(t *testing.T) {
			root := vendorMigrationFixture(t)
			killVendorMigration(t, root, point)
			for _, name := range vendorPackages {
				remove(t, root, vendorRoot+name)
			}
			if err := realize.RecoverTransactions(t.Context(), root); err != nil {
				t.Fatal(err)
			}
			assertVendorClaimReleased(t, root, true)
			for _, name := range []string{"agents.yaml", ".agents/registry.lock"} {
				assertVendorPathExists(t, root, name, false)
			}
			retryVendorMigration(t, root)
		})
	}
	t.Run("identical bytes restored", func(t *testing.T) {
		root := vendorMigrationFixture(t)
		killVendorMigration(t, root, vendorRoot+"alpha")
		// Keep the promoted inode allocated so the copy cannot reuse it.
		if err := os.Rename(filepath.Join(root, vendorRoot+"alpha"), filepath.Join(root, "kept")); err != nil {
			t.Fatal(err)
		}
		copyVendorFixture(t, filepath.Join(root, "kept"), filepath.Join(root, vendorRoot+"alpha"))
		assertVendorRecoveryConflict(t, root)
		remove(t, root, vendorRoot+"alpha")
		retryVendorMigration(t, root)
	})
	t.Run("copied project", func(t *testing.T) {
		original := vendorMigrationFixture(t)
		killVendorMigration(t, original, vendorRoot+"alpha")
		root := filepath.Join(t.TempDir(), "copy")
		// The original stays allocated, so every copied tree has a new identity.
		if output, err := exec.Command("cp", "-a", original, root).CombinedOutput(); err != nil {
			t.Fatalf("copy project: %v\n%s", err, output)
		}
		assertVendorRecoveryConflict(t, root)
		remove(t, root, vendorRoot+"alpha")
		stages, err := filepath.Glob(filepath.Join(root, transactionRoot, "*", "vendor-*"))
		if err != nil || len(stages) != 2 {
			t.Fatalf("staged copies = %v, %v", stages, err)
		}
		for _, stage := range stages {
			assertVendorRecoveryConflict(t, root)
			if err := os.RemoveAll(stage); err != nil {
				t.Fatal(err)
			}
		}
		retryVendorMigration(t, root)
	})
	for _, fixture := range []struct {
		name string
		move bool
	}{
		{"edited preserved copy", false},
		{"edited preserved copy moved away", true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			root := vendorMigrationFixture(t)
			killVendorMigration(t, root, vendorRoot+"bravo")
			original, err := os.Stat(filepath.Join(root, vendorRoot+"alpha"))
			if err != nil {
				t.Fatal(err)
			}
			killVendorMigration(t, root, "rollback-vendor")
			assertVendorPathExists(t, root, vendorRoot+"alpha", false)
			assertVendorPathExists(t, root, vendorRoot+"bravo", true)
			kept := preservedVendorTree(t, root, "vendor-000000")
			writeVendorFixture(t, root, kept+"/rules/rule-alpha.md", operatorEdit, 0o644)
			if fixture.move {
				if err := os.Rename(filepath.Join(root, kept), filepath.Join(root, "kept")); err != nil {
					t.Fatal(err)
				}
				kept = "kept"
			}
			retryVendorMigration(t, root)
			assertVendorContents(t, root, kept+"/rules/rule-alpha.md", operatorEdit)
			info, err := os.Stat(filepath.Join(root, kept))
			if err != nil || !os.SameFile(original, info) {
				t.Fatalf("retry changed preserved vendor identity: %v", err)
			}
		})
	}
	t.Run("legacy staging deleted", func(t *testing.T) {
		root := vendorMigrationFixture(t)
		const staged = ".agents/.acr-vendor-3158729610"
		copyVendorFixture(t, filepath.Join(root, ".tessl/plugins/zeta/bravo"), filepath.Join(root, staged))
		if err := os.Chmod(filepath.Join(root, staged), 0o700); err != nil {
			t.Fatal(err)
		}
		killVendorMigration(t, root, vendorRoot+"charlie")
		remove(t, root, staged)
		retryVendorMigration(t, root)
	})
	t.Run("identical package arrives before its promotion", func(t *testing.T) {
		root := vendorMigrationFixture(t)
		killVendorMigration(t, root, vendorRoot+"alpha")
		source := filepath.Join(root, ".tessl/plugins/zeta/bravo")
		copyVendorFixture(t, source, filepath.Join(root, vendorRoot+"bravo"))
		destination := filepath.Join(root, vendorRoot+"bravo")
		before, err := os.Stat(destination)
		if err != nil {
			t.Fatal(err)
		}
		if report, err := runVendorMigration(root, false); err != nil || !report.Wrote {
			t.Fatalf("retry wrote=%t, error=%v", report.Wrote, err)
		}
		after, err := os.Stat(destination)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("pre-existing package replaced: %v", err)
		}
		assertVendorMigrationConverged(t, root, true)
	})
}

func TestVendorRetirementEditConverges(t *testing.T) {
	// The rename hook fires after bravo's promotion, before alpha has moved, and
	// again immediately after alpha has moved to its preserved location.
	for _, point := range []string{vendorRoot + "bravo", vendorRoot + "alpha"} {
		t.Run("during apply at "+point, func(t *testing.T) {
			root := supersededVendorFixture(t)
			before, err := os.ReadFile(filepath.Join(root, ".agents/registry.lock"))
			if err != nil {
				t.Fatal(err)
			}
			edited := false
			realize.OnVendorMigrationRename(t, func(target string) {
				if target != point || edited {
					return
				}
				edited = true
				name := alphaRule
				if point == vendorRoot+"alpha" {
					name = preservedVendorTree(t, root, "vendor-000002") + "/rules/rule-alpha.md"
				}
				writeVendorFixture(t, root, name, operatorEdit, 0o644)
			})
			_, err = runMixedVendorMigration(t, root)
			var incomplete *realize.IncompleteRecoveryError
			if !edited || err == nil || errors.As(err, &incomplete) {
				t.Fatalf("apply with edited retirement: edited=%t, error=%v", edited, err)
			}
			assertVendorContents(t, root, alphaRule, operatorEdit)
			assertVendorContents(t, root, ".agents/registry.lock", string(before))
			assertVendorPathExists(t, root, vendorRoot+"bravo", false)
			assertVendorPathExists(t, root, transactionRoot, false)
			assertEditedRetirementConverges(t, root, false)
		})
		t.Run("after SIGKILL at "+point, func(t *testing.T) {
			root := supersededVendorFixture(t)
			killVendorMigration(t, root, "mixed:"+point)
			name := alphaRule
			if point == vendorRoot+"alpha" {
				name = preservedVendorTree(t, root, "vendor-000002") + "/rules/rule-alpha.md"
			}
			writeVendorFixture(t, root, name, operatorEdit, 0o644)
			assertEditedRetirementConverges(t, root, true)
		})
	}
	t.Run("edited tree moved aside before recovery", func(t *testing.T) {
		root := supersededVendorFixture(t)
		killVendorMigration(t, root, "mixed:"+vendorRoot+"bravo")
		writeVendorFixture(t, root, alphaRule, operatorEdit, 0o644)
		if err := os.Rename(filepath.Join(root, vendorRoot+"alpha"), filepath.Join(root, "aside")); err != nil {
			t.Fatal(err)
		}
		// The lock still declares alpha, so absence is not its before-state.
		assertVendorRecoveryConflict(t, root)
		if err := os.Rename(filepath.Join(root, "aside"), filepath.Join(root, vendorRoot+"alpha")); err != nil {
			t.Fatal(err)
		}
		assertEditedRetirementConverges(t, root, true)
	})
	t.Run("workspace deleted after retirement moved", func(t *testing.T) {
		root := supersededVendorFixture(t)
		killVendorMigration(t, root, "mixed:"+vendorRoot+"alpha")
		if err := os.RemoveAll(filepath.Join(root, vendorRoot)); err != nil {
			t.Fatal(err)
		}
		if err := realize.RecoverTransactions(t.Context(), root); err != nil {
			t.Fatal(err)
		}
		assertVendorPathExists(t, root, vendorRoot+"alpha", true)
		if report, err := runMixedVendorMigration(t, root); err != nil || !report.Wrote {
			t.Fatalf("retry wrote=%t, error=%v", report.Wrote, err)
		}
		assertMixedVendorMigrationConverged(t, root, true)
	})
	for _, point := range []string{vendorRoot + "alpha", "retire"} {
		t.Run("unchanged retirement at "+point, func(t *testing.T) {
			root := supersededVendorFixture(t)
			original, err := os.Stat(filepath.Join(root, vendorRoot+"alpha"))
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(root, ".agents/registry.lock"))
			if err != nil {
				t.Fatal(err)
			}
			killVendorMigration(t, root, "mixed:"+point)
			assertVendorPathExists(t, root, vendorRoot+"alpha", false)
			assertVendorPathExists(t, root, vendorRoot+"bravo", true)
			if point != "retire" {
				if err := realize.RecoverTransactions(t.Context(), root); err != nil {
					t.Fatal(err)
				}
				assertVendorContents(t, root, ".agents/registry.lock", string(before))
				assertVendorPathExists(t, root, vendorRoot+"bravo", false)
				restored, err := os.Stat(filepath.Join(root, vendorRoot+"alpha"))
				if err != nil || !os.SameFile(original, restored) {
					t.Fatalf("superseded vendor inode was not restored: %v", err)
				}
			}
			report, err := runMixedVendorMigration(t, root)
			if err != nil || report.Wrote != (point != "retire") || len(report.Lock.Dependencies) != 3 || report.Lock.Dependencies[0].Source != "github:zeta/alpha" {
				t.Fatalf("combined retry wrote=%t, locks=%v, error=%v", report.Wrote, report.Lock.Dependencies, err)
			}
			assertVendorPathExists(t, root, vendorRoot+"alpha", false)
			assertVendorClaimReleased(t, root, true)
			for _, name := range []string{"bravo", "charlie"} {
				assertVendorPathExists(t, root, vendorRoot+name, true)
			}
			if report, err := runMixedVendorMigration(t, root); err != nil || report.Wrote {
				t.Fatalf("converged combined retry wrote=%t, error=%v", report.Wrote, err)
			}
		})
	}
}

// A retry refuses to retire the edit. Moving it aside and restoring the locked
// bytes, at any inode, then lets the migration finish.
func assertEditedRetirementConverges(t *testing.T, root string, borrowedClaim bool) {
	t.Helper()
	_, err := runMixedVendorMigration(t, root)
	if err == nil || !strings.Contains(err.Error(), "content hash mismatch for vendor:zeta/alpha") {
		t.Fatalf("retry over edited superseded tree: %v", err)
	}
	assertVendorContents(t, root, alphaRule, operatorEdit)
	assertVendorClaimReleased(t, root, borrowedClaim)
	if err := os.Rename(filepath.Join(root, vendorRoot+"alpha"), filepath.Join(root, "kept")); err != nil {
		t.Fatal(err)
	}
	copyVendorFixture(t, filepath.Join(root, "kept"), filepath.Join(root, vendorRoot+"alpha"))
	writeVendorFixture(t, root, alphaRule, "Rule for alpha.\n", 0o644)
	if report, err := runMixedVendorMigration(t, root); err != nil || !report.Wrote {
		t.Fatalf("retry after reconciliation wrote=%t, error=%v", report.Wrote, err)
	}
	assertMixedVendorMigrationConverged(t, root, borrowedClaim)
	assertVendorContents(t, root, "kept/rules/rule-alpha.md", operatorEdit)
}

func assertMixedVendorMigrationConverged(t *testing.T, root string, borrowedClaim bool) {
	t.Helper()
	state, err := dependency.LoadState(root)
	if err != nil || len(state.Lock.Dependencies) != len(vendorPackages) || state.Lock.Dependencies[0].Source != "github:zeta/alpha" {
		t.Fatalf("mixed migration lock = %v, %v", state.Lock.Dependencies, err)
	}
	assertVendorPathExists(t, root, vendorRoot+"alpha", false)
	for index, name := range []string{"bravo", "charlie"} {
		locked := state.Lock.Dependencies[index+1]
		hash, err := dependency.HashVendorTree(filepath.Join(root, vendorRoot+name))
		if err != nil || locked.Source != "vendor:zeta/"+name || locked.ContentHash != hash {
			t.Fatalf("vendor %s lock %v does not match live hash %q: %v", name, locked, hash, err)
		}
	}
	if report, err := runMixedVendorMigration(t, root); err != nil || report.Wrote {
		t.Fatalf("converged retry wrote=%t, error=%v", report.Wrote, err)
	}
	assertVendorClaimReleased(t, root, borrowedClaim)
}

func retryVendorMigration(t *testing.T, root string) {
	t.Helper()
	if report, err := runVendorMigration(root, false); err != nil || !report.Wrote {
		t.Fatalf("retry wrote=%t, error=%v", report.Wrote, err)
	}
	assertVendorMigrationConverged(t, root, true)
}

func assertVendorRecoveryConflict(t *testing.T, root string) {
	t.Helper()
	var conflict *realize.RecoveryConflictError
	if err := realize.RecoverTransactions(t.Context(), root); !errors.As(err, &conflict) {
		t.Fatalf("recovery = %v, want recovery conflict", err)
	}
	assertVendorPathExists(t, root, transactionRoot, true)
}

func preservedVendorTree(t *testing.T, root, slot string) string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(root, ".agents/.acr-recovered-vendors-*", slot))
	if err != nil || len(found) != 1 {
		t.Fatalf("preserved vendor tree = %v, %v", found, err)
	}
	relative, err := filepath.Rel(root, found[0])
	if err != nil {
		t.Fatal(err)
	}
	return filepath.ToSlash(relative)
}
