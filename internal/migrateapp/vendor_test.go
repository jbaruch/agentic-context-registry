package migrateapp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func installVendorForTest(root string, plan migrate.VendorPlan) error {
	ledger := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}
	_, err := realize.NewEngine().ApplyStateFilesWithVendorTrees(context.Background(), root, ledger, ledger, nil, func(realize.Ledger) ([]realize.StateFile, error) {
		return nil, nil
	}, func() (realize.VendorTreeChanges, error) {
		installs, err := planVendorInstalls(root, []migrate.VendorPlan{plan})
		return realize.VendorTreeChanges{Installs: installs}, err
	})
	return err
}

func TestVendorUnmappedProducesLockedLocalDep(t *testing.T) {
	t.Parallel()
	root := writeUnmappedConsumer(t)
	service := newService(vendorPanicRemote{})
	report, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Wrote || len(report.Vendored) != 1 {
		t.Fatalf("report = %#v", report)
	}
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Lock.Dependencies) != 1 {
		t.Fatalf("locks = %#v", state.Lock.Dependencies)
	}
	locked := state.Lock.Dependencies[0]
	if locked.Source != "vendor:example/orphan" || locked.Requested != "vendored" || locked.Kind != dependency.ResolutionVendor || locked.Commit != "" {
		t.Fatalf("vendor lock = %#v", locked)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents/vendor/example/orphan/rules/always.md")); err != nil {
		t.Fatal(err)
	}
	second, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.Wrote {
		t.Fatalf("second migration wrote: %#v", second)
	}
}

func TestVendoredManifestIsStableAcrossMigrationRealizeAndCheck(t *testing.T) {
	root := writeUnmappedConsumer(t)
	packageRoot := filepath.Join(root, ".tessl/plugins/example/orphan")
	if err := os.MkdirAll(filepath.Join(packageRoot, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageRoot, "rules/Error_Handling.md"), []byte("---\nalwaysApply: false\napplyTo: internal/**/*.go — Go source\n---\n\nHandle errors.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageRoot, "hooks/check.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pluginJSON := []byte(`{"name":"example/orphan","version":"legacy","rules":["rules"],"skills":["skills"],"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/check.sh","--fast"]}]}]}}`)
	if err := os.WriteFile(filepath.Join(packageRoot, ".tessl-plugin/plugin.json"), pluginJSON, 0o644); err != nil {
		t.Fatal(err)
	}

	snapshot, err := adapter.NewRootSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := snapshot.Close(); err != nil {
			t.Errorf("close snapshot: %v", err)
		}
	})
	installs, err := migrate.LoadInstalls(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if len(installs) != 1 {
		t.Fatalf("installs = %#v", installs)
	}
	planned, err := migrate.PlanVendor(snapshot, installs[0])
	if err != nil {
		t.Fatal(err)
	}

	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Lock.Dependencies) != 1 {
		t.Fatalf("locks = %#v", state.Lock.Dependencies)
	}
	materialized, cleanup, err := dependency.NewResolver(vendorPanicRemote{}).MaterializeLockedAt(context.Background(), root, state.Lock.Dependencies[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(planned.Manifest, materialized.Manifest) {
		t.Fatalf("migration manifest = %#v, materialized manifest = %#v", planned.Manifest, materialized.Manifest)
	}
	if len(materialized.Manifest.Artifacts.Hooks) != 1 || materialized.Manifest.Artifacts.Hooks[0].ID != "check" || !reflect.DeepEqual(materialized.Manifest.Artifacts.Hooks[0].Args, []string{"--fast"}) {
		t.Fatalf("hooks = %#v", materialized.Manifest.Artifacts.Hooks)
	}
	foundScopedRule := false
	for _, rule := range materialized.Manifest.Artifacts.Rules {
		if rule.ID == "error-handling" && rule.Activation.Mode == "paths" && reflect.DeepEqual(rule.Activation.Paths, []string{"internal/**/*.go"}) {
			foundScopedRule = true
		}
	}
	if !foundScopedRule {
		t.Fatalf("rules = %#v", materialized.Manifest.Artifacts.Rules)
	}
	result, err := service.realizer.Run(context.Background(), root, nil, realize.ModeApply)
	if err != nil {
		t.Fatal(err)
	}
	if result.Plan.HasChanges() {
		t.Fatalf("second realization changed output: %#v", result.Plan)
	}
	if _, err := service.realizer.Run(context.Background(), root, nil, realize.ModeCheck); err != nil {
		t.Fatalf("check after vendoring: %v", err)
	}
}

func TestVendorDryRunWritesNothing(t *testing.T) {
	t.Parallel()
	root := writeUnmappedConsumer(t)
	before := hashTree(t, root)
	report, err := newService(vendorPanicRemote{}).Migrate(context.Background(), root, Options{VendorUnmapped: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Wrote || len(report.Vendored) != 1 {
		t.Fatalf("report = %#v", report)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("dry-run changed project: before=%v after=%v", before, after)
	}
}

func TestVendorCollisionRefusesBeforeWriting(t *testing.T) {
	t.Parallel()
	root := writeUnmappedConsumer(t)
	packageRoot := filepath.Join(root, ".tessl/plugins/example/orphan")
	for _, name := range []string{"Error_Handling.md", "error-handling.md"} {
		if err := os.WriteFile(filepath.Join(packageRoot, "rules", name), []byte("Handle errors.\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	before := hashTree(t, root)

	_, err := newService(vendorPanicRemote{}).Migrate(context.Background(), root, Options{VendorUnmapped: true})
	var migrationErr *Error
	if !errors.As(err, &migrationErr) || migrationErr.Code != string(manifest.CodeDuplicateArtifactID) {
		t.Fatalf("collision error = %#v, want %s", err, manifest.CodeDuplicateArtifactID)
	}
	if migrationErr.Cause == nil || migrationErr.Message != `validate vendored package "example/orphan": manifest validation failed: duplicate_artifact_id at artifacts.rules[2].id: artifact ID "error-handling" maps both source paths "rules/Error_Handling.md" and "rules/error-handling.md"; rename one file upstream or map the package; fix the reported problem in the source package, ask its publisher if needed, reinstall or update through Tessl, then rerun migration; alternatively, map the package to a published ACR source with --map FROM=github:owner/repository[@TAG]` {
		t.Fatalf("collision diagnostic lost its explanation or original cause: %s", migrationErr.Message)
	}
	for _, text := range []string{"rules/Error_Handling.md", "rules/error-handling.md", "rename one file upstream or map the package"} {
		if !strings.Contains(migrationErr.Cause.Error(), text) {
			t.Fatalf("collision cause = %q, want %q", migrationErr.Cause, text)
		}
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("collision changed project: before=%v after=%v", before, after)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".agents")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("collision created .agents: %v", statErr)
	}

	clean := t.TempDir()
	if stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "realize", "--project", clean, "--agent", "codex", "--json"); exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("clean realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "check", "--project", clean, "--agent", "codex", "--json")
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("clean check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
}

func TestManyDuplicateDeclarationsThroughVendorMigration(t *testing.T) {
	const remedy = "fix the reported problem in the source package, ask its publisher if needed, reinstall or update through Tessl, then rerun migration; alternatively, map the package to a published ACR source with --map FROM=github:owner/repository[@TAG]"
	const message = `validate vendored package "example/orphan": manifest validation failed: duplicate_artifact_id at artifacts.rules[1].id: artifact ID "a" maps both source paths "rules/a.md" and "rules/a.md"; rename one file upstream or map the package; and 9999 more; ` + remedy
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("dry=%t", dryRun), func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			packageRoot := filepath.Join(root, ".tessl/plugins/example/orphan")
			if err := os.WriteFile(filepath.Join(packageRoot, "rules/a.md"), []byte("Always.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			rules := make([]string, 10001)
			for i := range rules {
				rules[i] = "rules/a.md"
			}
			writeJSON(t, packageRoot, ".tessl-plugin/plugin.json", map[string]any{"name": "example/orphan", "version": "legacy", "rules": rules})
			before := hashTreeWithModes(t, root)
			service := newService(vendorPanicRemote{})
			_, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true, DryRun: dryRun})
			var validation *manifest.ValidationErrors
			if !errors.As(err, &validation) || len(validation.Issues) != 10000 {
				t.Fatal("vendor validation lost the complete typed issues")
			}
			for i, issue := range validation.Issues {
				if issue.Code != manifest.CodeDuplicateArtifactID || issue.Field != fmt.Sprintf("artifacts.rules[%d].id", i+1) || issue.Message != `artifact ID "a" maps both source paths "rules/a.md" and "rules/a.md"; rename one file upstream or map the package` {
					t.Fatalf("vendor issue %d changed", i)
				}
			}
			app := &Application{service: service, fallback: cli.UnavailableApplication{}}
			args := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--vendor-unmapped"}
			if dryRun {
				args = append(args, "--dry-run")
			}
			assertMigrationFailureOutput(t, app, args, "duplicate_artifact_id", message, remedy, cli.ExitOperational)
			if !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatal("duplicate declarations changed consumer or Tessl files")
			}
		})
	}
}

func TestVendorHookOutsideGrammarRefusesBeforeWriting(t *testing.T) {
	t.Parallel()
	root := writeUnmappedConsumer(t)
	packageRoot := filepath.Join(root, ".tessl/plugins/example/orphan")
	pluginJSON := []byte(`{"name":"example/orphan","version":"legacy","rules":["rules"],"skills":["skills"],"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"sh","args":["${TESSL_PLUGIN_DIR}/hooks/check.sh"]}]}]}}`)
	if err := os.WriteFile(filepath.Join(packageRoot, ".tessl-plugin/plugin.json"), pluginJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(packageRoot, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageRoot, "hooks/check.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)

	_, err := newService(vendorPanicRemote{}).Migrate(context.Background(), root, Options{VendorUnmapped: true})
	if err == nil || !strings.Contains(err.Error(), "outside the closed Tessl grammar; use bash with ${TESSL_PLUGIN_DIR}/ or drop the hook") {
		t.Fatalf("hook grammar error = %v", err)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("hook refusal changed project: before=%v after=%v", before, after)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".agents")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("hook refusal created .agents: %v", statErr)
	}
}

func TestHookDirectoryPathIsUnsupportedAndVendorRefused(t *testing.T) {
	testUnsupportedHookPathAndVendorRefusal(t, "rules", "rules", `"rules" must be a regular file`)
}

func TestHookDotPathIsUnsupportedAndVendorRefused(t *testing.T) {
	testUnsupportedHookPathAndVendorRefusal(t, ".", "bash", "outside the closed Tessl grammar; use bash with ${TESSL_PLUGIN_DIR}/ or drop the hook")
}

func testUnsupportedHookPathAndVendorRefusal(t *testing.T, hookPath, hookID, refusal string) {
	t.Helper()
	root := writeUnmappedConsumer(t)
	packageRoot := filepath.Join(root, ".tessl/plugins/example/orphan")
	pluginJSON := []byte(fmt.Sprintf(`{"name":"example/orphan","version":"legacy","rules":["rules"],"skills":["skills"],"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/%s"]}]}]}}`, hookPath))
	if err := os.WriteFile(filepath.Join(packageRoot, ".tessl-plugin/plugin.json"), pluginJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)

	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl", "--dry-run", "--json", "--project", root)
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("inventory exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	report := decodeReport(t, stdout)
	found := false
	for _, pkg := range report.Packages {
		for _, artifact := range pkg.Artifacts {
			if artifact.Kind == "hook" && artifact.ID == hookID && artifact.Classification == "unsupported" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("hook %q was not reported unsupported: %#v", hookPath, report.Packages)
	}

	_, err := newService(vendorPanicRemote{}).Migrate(context.Background(), root, Options{VendorUnmapped: true})
	wantDiagnostic := `validate vendored package "example/orphan": manifest validation failed: invalid_artifact_type at artifacts.hooks[0].path: "rules" must be a regular file; fix the reported problem in the source package, ask its publisher if needed, reinstall or update through Tessl, then rerun migration; alternatively, map the package to a published ACR source with --map FROM=github:owner/repository[@TAG]`
	if hookPath == "." {
		wantDiagnostic = `hook "." command "bash ." is outside the closed Tessl grammar; use bash with ${TESSL_PLUGIN_DIR}/ or drop the hook; fix the reported problem in the source package, ask its publisher if needed, reinstall or update through Tessl, then rerun migration; alternatively, map the package to a published ACR source with --map FROM=github:owner/repository[@TAG]`
	}
	diagnostic := err
	var migrationErr *Error
	if errors.As(err, &migrationErr) {
		diagnostic = migrationErr.Cause
		if diagnostic == nil || migrationErr.Message != wantDiagnostic {
			t.Fatal("vendor hook diagnostic lost its bounded display or original cause")
		}
	}
	if diagnostic == nil || !strings.Contains(diagnostic.Error(), refusal) {
		t.Fatalf("vendor hook refusal = %v, want %q", err, refusal)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("hook refusal changed project: before=%v after=%v", before, after)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".agents")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("hook refusal created .agents: %v", statErr)
	}
}

func TestResolveStatePropagatesSourceSchemeFailure(t *testing.T) {
	t.Parallel()
	_, _, err := newService(vendorPanicRemote{}).resolveState(context.Background(), dependency.State{}, []migrate.Mapping{{From: "example/orphan", Source: "malformed"}}, nil)
	if err == nil || !strings.Contains(err.Error(), `invalid source "malformed"`) {
		t.Fatalf("source scheme error = %v", err)
	}
}

func TestMapSupersedesVendor(t *testing.T) {
	t.Parallel()
	root := writeUnmappedConsumer(t)
	if _, err := newService(vendorPanicRemote{}).Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	remote := &integrationGitHub{release: dependency.Release{ID: 7, Tag: "v1.0.0"}, commit: strings.Repeat("7", 40), archive: orphanPackageArchive(t)}
	mappings, err := migrate.ParseInlineMappings([]string{"example/orphan=github:example/orphan@latest"})
	if err != nil {
		t.Fatal(err)
	}
	report, err := newService(remote).Migrate(context.Background(), root, Options{CLIMappings: mappings})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Wrote || len(report.Lock.Dependencies) != 1 || report.Lock.Dependencies[0].Source != "github:example/orphan" {
		t.Fatalf("supersede report = %#v", report)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents/vendor/example/orphan")); !os.IsNotExist(err) {
		t.Fatalf("vendor tree remains after supersede: %v", err)
	}
}

func TestSupersededVendorChangedBeforeRemovalOutput(t *testing.T) {
	root := writeUnmappedConsumer(t)
	initial, err := newService(vendorPanicRemote{}).Migrate(context.Background(), root, Options{VendorUnmapped: true})
	if err != nil {
		t.Fatal(err)
	}
	const source = "vendor:example/orphan"
	const destination = ".agents/vendor/example/orphan"
	// The old tree has already passed locked materialization. Introduce an
	// edit before the second hash, which gates removal of the equivalent tree.
	writeEdit := func() {
		writeFile(t, root, destination+"/notes.txt", []byte("Local notes.\n"), 0o644)
	}
	writeEdit()
	found, err := dependency.HashVendorTree(filepath.Join(root, destination))
	if err != nil {
		t.Fatal(err)
	}
	before := hashTreeWithModes(t, root)
	if err := os.Remove(filepath.Join(root, destination, "notes.txt")); err != nil {
		t.Fatal(err)
	}
	original := hashVendorTree
	t.Cleanup(func() { hashVendorTree = original })
	hashVendorTree = func(path string) (string, error) {
		writeEdit()
		return original(path)
	}
	remote := &integrationGitHub{release: dependency.Release{ID: 7, Tag: "v1.0.0"}, commit: strings.Repeat("7", 40), archive: orphanPackageArchive(t)}
	app := &Application{service: newService(remote), fallback: cli.UnavailableApplication{}}
	const remedy = `save your edits to ".agents/vendor/example/orphan" elsewhere, restore the exact vendor tree recorded in the lock, then rerun 'acr migrate tessl' with the same options`
	message := fmt.Sprintf("refuse to remove modified %s: expected %s, found %s; %s", source, initial.Lock.Dependencies[0].ContentHash, found, remedy)
	args := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--map", "example/orphan=github:example/orphan@latest", "--json"}
	stdout, stderr, exit := runCLI(t, app, args...)
	want := fmt.Sprintf("{\"ok\":false,\"command\":\"migrate\",\"error\":{\"code\":%q,\"message\":%q,\"remedy\":%q}}\n", cli.CodeVendorCollision, message, remedy)
	if exit != cli.ExitConflict || stdout != "" || stderr != want {
		t.Fatalf("supersede conflict: exit=%d, stdout=%q, stderr=%q", exit, stdout, stderr)
	}
	if after := hashTreeWithModes(t, root); !mapsEqual(before, after) {
		t.Fatal("supersede refusal did not preserve the edited tree and project state")
	}
}

func TestMapSupersedeRemovalFailureRestoresPreviousState(t *testing.T) {
	for _, test := range []struct {
		name       string
		absent     bool
		appendRule bool
		edit       string
	}{
		{name: "unchanged-ignore"},
		{name: "initially-absent", absent: true},
		{name: "append-ignore-rule", appendRule: true},
		{name: "ignore-edit-at-failure", edit: ".agents/.gitignore"},
		{name: "receipt-edit-at-failure", edit: ".agents/.acr-applied.json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			if _, err := newService(vendorPanicRemote{}).Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
				t.Fatal(err)
			}
			names := []string{".agents/.acr-applied.json", ".agents/.gitignore"}
			initialIgnore, err := os.Stat(filepath.Join(root, names[1]))
			if err != nil {
				t.Fatal(err)
			}
			if test.absent {
				for _, name := range names {
					if err := os.Remove(filepath.Join(root, name)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.appendRule {
				writeFile(t, root, names[1], []byte("operator-cache"), 0o600)
			}
			before := hashTreeWithModes(t, root)
			for _, name := range names {
				delete(before, name)
			}
			remote := &integrationGitHub{release: dependency.Release{ID: 7, Tag: "v1.0.0"}, commit: strings.Repeat("7", 40), archive: orphanPackageArchive(t)}
			mappings, err := migrate.ParseInlineMappings([]string{"example/orphan=github:example/orphan@latest"})
			if err != nil {
				t.Fatal(err)
			}
			injected := errors.New("injected superseded vendor removal failure")
			service := newService(remote)
			removeVendors := service.removeVendors
			forwardInfo := make(map[string]os.FileInfo)
			forwardContent := make(map[string]string)
			service.removeVendors = func(string, []vendorSupersede) error {
				if test.edit != "" {
					writeFile(t, root, test.edit, []byte("operator edit\n"), 0o600)
				}
				for _, name := range names {
					info, err := os.Stat(filepath.Join(root, name))
					if err != nil {
						t.Fatal(err)
					}
					forwardInfo[name] = info
					content, err := os.ReadFile(filepath.Join(root, name))
					if err != nil {
						t.Fatal(err)
					}
					forwardContent[name] = string(content)
				}
				return injected
			}
			_, err = service.Migrate(context.Background(), root, Options{CLIMappings: mappings})
			if !errors.Is(err, injected) || err.Error() != injected.Error() {
				t.Fatalf("supersede removal/restoration error = %v", err)
			}
			after := hashTreeWithModes(t, root)
			for _, name := range names {
				delete(after, name)
			}
			if !mapsEqual(before, after) {
				t.Fatalf("failed supersede changed product state: before=%v after=%v", before, after)
			}
			assertAuxiliaries := func() {
				t.Helper()
				for _, name := range names {
					info, err := os.Stat(filepath.Join(root, name))
					if err != nil {
						t.Fatal(err)
					}
					content, err := os.ReadFile(filepath.Join(root, name))
					if err != nil {
						t.Fatal(err)
					}
					want := forwardInfo[name]
					if !os.SameFile(info, want) || info.Mode() != want.Mode() || !info.ModTime().Equal(want.ModTime()) || string(content) != forwardContent[name] {
						t.Fatalf("restoration wrote auxiliary %s", name)
					}
				}
			}
			assertAuxiliaries()
			if test.name == "unchanged-ignore" && !os.SameFile(initialIgnore, forwardInfo[names[1]]) {
				t.Fatal("forward realization replaced an unchanged ignore file")
			}
			if test.appendRule && (forwardContent[names[1]] != "operator-cache\n/.acr-applied.json\n" || forwardInfo[names[1]].Mode().Perm() != 0o600) {
				t.Fatal("forward realization did not preserve ignore content and mode")
			}
			state, err := dependency.LoadState(root)
			if err != nil || len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Source != "vendor:example/orphan" {
				t.Fatalf("failed supersede state = %#v, %v", state, err)
			}
			if result, err := service.realizer.Run(context.Background(), root, nil, realize.ModeCheck); err != nil || result.Plan.HasChanges() {
				t.Fatalf("check with leftover evidence = %v", err)
			}
			assertAuxiliaries()
			if result, err := service.realizer.Run(context.Background(), root, nil, realize.ModeApply); err != nil || result.Plan.HasChanges() {
				t.Fatalf("realize with leftover evidence = %v", err)
			}
			service.removeVendors = removeVendors
			report, err := service.Migrate(context.Background(), root, Options{CLIMappings: mappings})
			if err != nil || len(report.Lock.Dependencies) != 1 || report.Lock.Dependencies[0].Source != "github:example/orphan" {
				t.Fatalf("retry supersede = %#v, %v", report, err)
			}
		})
	}
}

func TestMapSupersedesVendorMismatchKeepsLocalSource(t *testing.T) {
	t.Parallel()
	root := writeUnmappedConsumer(t)
	if _, err := newService(vendorPanicRemote{}).Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	remote := &integrationGitHub{release: dependency.Release{ID: 9, Tag: "v1.0.0"}, commit: strings.Repeat("9", 40), archive: orphanPackageArchiveWithRule(t, "Different.\n")}
	mappings, err := migrate.ParseInlineMappings([]string{"example/orphan=github:example/orphan@latest"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = newService(remote).Migrate(context.Background(), root, Options{CLIMappings: mappings})
	var migrationErr *Error
	if !errors.As(err, &migrationErr) || migrationErr.Code != "effective_mismatch" {
		t.Fatalf("mismatch error = %v", err)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("mismatch changed vendor project: before=%v after=%v", before, after)
	}
}

func TestSupersedeRejectsMalformedOldVendorSourceBeforeRemoval(t *testing.T) {
	root := t.TempDir()
	sentinel := filepath.Join(root, ".agents/vendor/sentinel")
	if err := os.MkdirAll(filepath.Dir(sentinel), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sentinel, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const oldSource = "vendor:../escape"
	const newSource = "github:example/orphan"
	existing := dependency.State{Lock: dependency.Lockfile{Dependencies: []dependency.LockedDependency{{Source: oldSource, Kind: dependency.ResolutionVendor}}}}
	desired := dependency.State{Lock: dependency.Lockfile{Dependencies: []dependency.LockedDependency{{Source: newSource, Kind: dependency.ResolutionRelease}}}}
	_, err := newService(vendorPanicRemote{}).validateSupersedes(context.Background(), root, existing, desired, []migrate.Mapping{{From: "../escape", Source: newSource}}, false)
	if err == nil || !strings.Contains(err.Error(), "parse superseded vendor source") {
		t.Fatalf("malformed vendor error = %v", err)
	}
	content, readErr := os.ReadFile(sentinel)
	if readErr != nil || string(content) != "keep\n" {
		t.Fatalf("vendor sentinel = %q, %v", content, readErr)
	}
}

func TestSupersedeSummarizesEffectiveDiffs(t *testing.T) {
	for _, count := range []int{1, 10000} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			packageRoot := filepath.Join(root, ".tessl/plugins/example/orphan")
			if err := os.Remove(filepath.Join(packageRoot, ".tessl-plugin/plugin.json")); err != nil {
				t.Fatal(err)
			}
			rules := map[string]any{}
			var document strings.Builder
			document.WriteString("schemaVersion: 1\nname: example/orphan\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/orphan\nartifacts:\n  rules:\n")
			for i := 0; i < count; i++ {
				id := "a"
				if i != 0 {
					id = fmt.Sprintf("a%05d", i)
				}
				rules[id] = map[string]string{"rules": "rules/a.md"}
				fmt.Fprintf(&document, "    - id: %s\n      path: rules/a.md\n      activation:\n        mode: always\n", id)
			}
			document.WriteString("  skills:\n    - id: review\n      path: skills/review\n")
			writeJSON(t, packageRoot, "tile.json", map[string]any{"name": "example/orphan", "version": "legacy", "rules": rules, "skills": map[string]any{"review": map[string]string{"path": "skills/review/SKILL.md"}}})
			if err := os.WriteFile(filepath.Join(packageRoot, "rules/a.md"), []byte("Always.\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			plans, err := newService(vendorPanicRemote{}).planVendors(root, []migrate.Mapping{{From: "example/orphan", Source: "vendor:example/orphan"}})
			if err != nil || len(plans) != 1 {
				t.Fatalf("plan vendor fixture: %v", err)
			}
			plan := plans[0]
			if err := installVendorForTest(root, plan); err != nil {
				t.Fatal(err)
			}
			state := dependency.State{
				Project: dependency.Project{SchemaVersion: dependency.VendorSchemaVersion, Dependencies: []dependency.Declaration{{Source: plan.Source, Requested: "vendored"}}},
				Lock:    dependency.Lockfile{SchemaVersion: dependency.VendorSchemaVersion, Dependencies: []dependency.LockedDependency{{Source: plan.Source, Requested: "vendored", Kind: dependency.ResolutionVendor, PackageVersion: plan.Version, ContentHash: plan.ContentHash}}},
			}
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			archive := hostileArchive(t, "example/orphan", map[string]string{"agent-plugin.yaml": document.String(), "rules/a.md": "Different.\n", "skills/review/SKILL.md": "# Review\n"})
			app := &Application{service: newService(&integrationGitHub{release: dependency.Release{ID: 9, Tag: "v1.0.0"}, commit: strings.Repeat("9", 40), archive: archive}), fallback: cli.UnavailableApplication{}}
			before := hashTreeWithModes(t, root)
			message := `"github:example/orphan" cannot supersede "vendor:example/orphan" because effective artifacts differ: "example/orphan" "rule" "a": body`
			if count > 1 {
				message += "; and 9999 more"
			}
			message += "; resolve the conflicting managed content, then retry the command"
			for _, dryRun := range []bool{true, false} {
				args := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--map", "example/orphan=github:example/orphan@latest"}
				if dryRun {
					args = append(args, "--dry-run")
				}
				assertMigrationFailureOutput(t, app, args, "effective_mismatch", message, "", cli.ExitConflict)
				if !mapsEqual(before, hashTreeWithModes(t, root)) {
					t.Fatal("effective mismatch changed the vendor tree or consumer")
				}
			}
		})
	}
}

func TestMapWinsOverVendorUnmapped(t *testing.T) {
	t.Parallel()
	root := writeUnmappedConsumer(t)
	remote := &integrationGitHub{release: dependency.Release{ID: 8, Tag: "v1.0.0"}, commit: strings.Repeat("8", 40), archive: orphanPackageArchive(t)}
	mappings, err := migrate.ParseInlineMappings([]string{"example/orphan=github:example/orphan@latest"})
	if err != nil {
		t.Fatal(err)
	}
	report, err := newService(remote).Migrate(context.Background(), root, Options{CLIMappings: mappings, VendorUnmapped: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Vendored) != 0 {
		t.Fatalf("explicit mapping also planned a vendor: %#v", report.Vendored)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents/vendor/example/orphan")); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote vendor tree: %v", err)
	}
}

func TestFinalizeRemovesOnlyTesslOwned(t *testing.T) {
	root := writeUnmappedConsumer(t)
	unmanaged := filepath.Join(root, "notes.md")
	if err := os.WriteFile(unmanaged, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	gitCommitFixture(t, root)
	beforeDryRun := hashTree(t, root)
	dryRun, err := service.Migrate(context.Background(), root, Options{Finalize: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dryRun.Wrote || len(dryRun.Removed) == 0 {
		t.Fatalf("finalize dry-run = %#v", dryRun)
	}
	if afterDryRun := hashTree(t, root); !mapsEqual(beforeDryRun, afterDryRun) {
		t.Fatalf("finalize dry-run wrote files: before=%v after=%v", beforeDryRun, afterDryRun)
	}
	report, err := service.Migrate(context.Background(), root, Options{Finalize: true})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Wrote || len(report.Removed) == 0 {
		t.Fatalf("finalize report = %#v", report)
	}
	if _, err := os.Stat(filepath.Join(root, "tessl.json")); !os.IsNotExist(err) {
		t.Fatalf("tessl.json remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".tessl")); !os.IsNotExist(err) {
		t.Fatalf(".tessl remains: %v", err)
	}
	if content, err := os.ReadFile(unmanaged); err != nil || string(content) != "keep me\n" {
		t.Fatalf("unmanaged file changed: %q, %v", content, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agents/vendor/example/orphan/rules/always.md")); err != nil {
		t.Fatalf("vendor tree removed: %v", err)
	}
	if _, err := service.realizer.Run(context.Background(), root, nil, realize.ModeCheck); err != nil {
		t.Fatalf("check after finalize: %v", err)
	}
	second, err := service.Migrate(context.Background(), root, Options{Finalize: true})
	if err != nil {
		t.Fatal(err)
	}
	if second.Wrote || len(second.Removed) != 0 {
		t.Fatalf("second finalize = %#v", second)
	}
}

func TestFinalizeRefusesWhenGitCannotExecute(t *testing.T) {
	root := writeUnmappedConsumer(t)
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	t.Setenv("PATH", "")
	_, err := service.Migrate(context.Background(), root, Options{Finalize: true})
	if err == nil || !strings.Contains(err.Error(), "inspect Git work tree") {
		t.Fatalf("git execution error = %v", err)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("failed Git check changed project: before=%v after=%v", before, after)
	}
}

func TestSurvivingAgentsIgnorePropagatesReadFailure(t *testing.T) {
	root := t.TempDir()
	original := readFinalizationFile
	readFinalizationFile = func(filename string) ([]byte, error) {
		return nil, &os.PathError{Op: "read", Path: filename, Err: fs.ErrPermission}
	}
	t.Cleanup(func() { readFinalizationFile = original })
	_, err := survivingAgentsIgnore(root)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("gitignore read error = %v", err)
	}
}

func TestStaleReferenceScanPropagatesTrackedReadFailure(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("skipping permission test when running as root")
	}
	root := t.TempDir()
	tracked := filepath.Join(root, "notes.md")
	if err := os.WriteFile(tracked, []byte("references .tessl/state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCommitFixture(t, root)
	if err := os.Chmod(tracked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(tracked, 0o644); err != nil {
			t.Errorf("restore permissions on %q to 0644: %v", tracked, err)
		}
	})
	_, err := findStaleReferences(root, nil)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("tracked read error = %v", err)
	}
}

func TestStaleReferenceScanSkipsTrackedLargeFile(t *testing.T) {
	root := t.TempDir()
	// A file larger than 32 MiB that contains a stale reference in its first line;
	// the scan must skip it rather than aborting finalization.
	large := make([]byte, 33<<20)
	copy(large, []byte("references .tessl/state\n"))
	if err := os.WriteFile(filepath.Join(root, "large.bin"), large, 0o644); err != nil {
		t.Fatal(err)
	}
	// A normal file that also contains a stale reference — it must still be found.
	if err := os.WriteFile(filepath.Join(root, "normal.md"), []byte("references .tessl/state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCommitFixture(t, root)
	stale, err := findStaleReferences(root, nil)
	if err != nil {
		t.Fatalf("large tracked file aborted scan: %v", err)
	}
	for _, ref := range stale {
		if ref.Path == "large.bin" {
			t.Fatalf("large binary file was not skipped: %#v", ref)
		}
	}
	found := false
	for _, ref := range stale {
		if ref.Path == "normal.md" {
			found = true
		}
	}
	if !found {
		t.Fatalf("normal stale reference was not reported; got %#v", stale)
	}
}

func TestStaleReferenceScanAcceptsOrdinaryLongLines(t *testing.T) {
	root := t.TempDir()
	prefix := `{"description":"` + strings.Repeat("x", 32<<20)
	withReference := prefix + ` .tessl/plugins/example-agent"}`
	writeProjectFile(t, root, "matching.json", withReference+"\n")
	writeProjectFile(t, root, "ordinary.json", prefix+`"}`+"\n")
	gitCommitFixture(t, root)

	got, err := findStaleReferences(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d stale references, want one", len(got))
	}
	if got[0].Path != "matching.json" || got[0].Line != 1 || got[0].Text != withReference {
		t.Fatalf("got %q line %d (%d bytes), want matching.json line 1 with exact text (%d bytes)",
			got[0].Path, got[0].Line, len(got[0].Text), len(withReference))
	}
}

func TestStaleReferenceScanPreservesFragmentBoundariesAndMatchRules(t *testing.T) {
	root := t.TempDir()
	const old = "tessl__example/long-package-name"
	const other = "tessl__example/second"
	markerSplit := strings.Repeat("x", staleScanFragmentSize-len(".te")) + ".tessl/state\r"
	replacementSplit := other + " and " + strings.Repeat("x", staleScanFragmentSize-len(other+" and ")-len(old)+3) + old + "\r"
	excluded := ".tessl/state " + strings.Repeat("x", staleScanFragmentSize-len(".tessl/state tessl mcp")) + "tessl mcp start"
	last := "notes about " + other
	writeProjectFile(t, root, "notes.md", strings.Join([]string{markerSplit, replacementSplit, excluded, ".te", "ssl/state", last}, "\n"))
	gitCommitFixture(t, root)

	got, err := findStaleReferences(root, []migrate.RemovalRecord{
		{ID: "example/long-package-name", Replacement: "acr__a"},
		{ID: "example/second", Replacement: "acr__z"},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []migrate.StaleReference{
		{Path: "notes.md", Line: 1, Text: markerSplit},
		{Path: "notes.md", Line: 2, Text: replacementSplit, Replacement: "acr__a"},
		{Path: "notes.md", Line: 6, Text: last, Replacement: "acr__z"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %d references, want %d with exact lines, text and replacements", len(got), len(want))
	}
}

func TestStaleReferenceScanDiscardsMatchesAfterLateNUL(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "binary.bin", ".tessl/state\n"+strings.Repeat("x", staleScanFragmentSize)+"\x00")
	writeProjectFile(t, root, "ordinary.md", ".tessl/state\n")
	gitCommitFixture(t, root)

	got, err := findStaleReferences(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []migrate.StaleReference{{Path: "ordinary.md", Line: 1, Text: ".tessl/state"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want only the nonbinary file's match", got)
	}
}

type staleReadFault struct{ err error }

func (fault staleReadFault) Read([]byte) (int, error) { return 0, fault.err }

func TestStaleReferenceScanDrainsAfterLateNULAndReturnsReadError(t *testing.T) {
	content := strings.NewReader(".tessl/state\n" + strings.Repeat("x", staleScanFragmentSize) + "\x00\n")
	readErr := errors.New("injected read failure")
	got, err := scanTrackedFile("notes.bin", nil, func(_ string, consume func(io.ReadSeeker) error) (bool, error) {
		return false, consume(struct {
			io.Reader
			io.Seeker
		}{io.MultiReader(content, staleReadFault{readErr}), content})
	})
	if got != nil || !errors.Is(err, readErr) {
		t.Fatalf("binary scan returned %d matches, error %v, want read error", len(got), err)
	}
}

type staleReadWithFault struct {
	io.ReadSeeker
	fault error
}

func (reader staleReadWithFault) Read(p []byte) (int, error) {
	n, err := reader.ReadSeeker.Read(p)
	if n > 0 && err == nil {
		return n, reader.fault
	}
	return n, err
}

func TestStaleReferenceScanPreservesPendingBinaryReadError(t *testing.T) {
	content := strings.NewReader(".tessl/state\n\x00\ntrailing bytes")
	readErr := errors.New("injected read failure alongside data")
	got, err := scanTrackedFile("notes.bin", nil, func(_ string, consume func(io.ReadSeeker) error) (bool, error) {
		return false, consume(staleReadWithFault{content, readErr})
	})
	if got != nil || !errors.Is(err, readErr) || !strings.Contains(err.Error(), `read tracked file "notes.bin" for stale-reference report`) {
		t.Fatalf("binary scan returned %d matches, error %v, want tracked-file diagnostic wrapping %v", len(got), err, readErr)
	}
}

func TestStaleReferenceScanPropagatesCloseFault(t *testing.T) {
	for _, disappear := range []bool{false, true} {
		t.Run(fmt.Sprintf("disappearance=%t", disappear), func(t *testing.T) {
			root := t.TempDir()
			const path = "notes.bin"
			writeProjectFile(t, root, path, ".tessl/state\n"+strings.Repeat("x", staleScanFragmentSize)+"\x00")
			snapshot, err := adapter.NewRootSnapshot(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := snapshot.Close(); err != nil {
					t.Error(err)
				}
			})

			closeErr := errors.New("injected close failure")
			got, err := scanTrackedFile(path, nil, func(path string, consume func(io.ReadSeeker) error) (bool, error) {
				skip, consumeErr := snapshot.ReadRegularFile(path, func(file io.ReadSeeker) error {
					if err := consume(file); err != nil {
						return err
					}
					if disappear {
						return os.Remove(filepath.Join(root, path))
					}
					return nil
				})
				// Fault the close result at the migration boundary. The adapter tests
				// independently inject the same fault into the actual handle close.
				return skip, errors.Join(consumeErr, closeErr)
			})
			if got != nil || !errors.Is(err, closeErr) || errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("binary scan returned %d matches, error %v, want close error", len(got), err)
			}
			if disappear && !strings.Contains(err.Error(), `"notes.bin" was removed while being read`) {
				t.Fatalf("scan error = %v, want retry joined with close error", err)
			}
		})
	}
}

func TestStaleReferenceScanSkipsRemovedTrackedFile(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root, "missing.md", ".tessl/state\n")
	writeProjectFile(t, root, "ordinary.md", ".tessl/state\n")
	gitCommitFixture(t, root)
	if err := os.Remove(filepath.Join(root, "missing.md")); err != nil {
		t.Fatal(err)
	}
	got, err := findStaleReferences(root, nil)
	if err != nil || len(got) != 1 || got[0].Path != "ordinary.md" {
		t.Fatalf("scan returned %#v, %v, want only the present file's match", got, err)
	}
}

func TestFinalizeScanErrorPreventsApply(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("skipping permission test when running as root")
	}
	root := writeCodexRuleConsumerWithGit(t, "")
	const relative = "notes.md"
	writeFile(t, root, relative, []byte(".tessl/state\n"), 0o644)
	ctx := context.Background()
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(ctx, root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	generated := readProjectFile(t, root, "AGENTS.md")
	writeProjectFile(t, root, "AGENTS.md", generated+"## Agent Rules <!-- tessl-managed -->\n\n@.tessl/RULES.md follow the [instructions](.tessl/RULES.md)\n")
	if _, err := service.Migrate(ctx, root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	// Leave the shared host untracked so demoting it also plans an exclusion edit.
	runGitFixture(t, root, "add", "tessl.json", ".tessl", ".agents", "agents.yaml", relative)
	runGitFixture(t, root, "commit", "-qm", "recovery inputs")

	before := hashTreeWithModes(t, root)
	const exclude = ".git/info/exclude"
	excludePath := filepath.Join(root, exclude)
	excludeBefore, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	excludeInfo, err := os.Stat(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	staged, edited := false, false
	setFinalizationHooks(t, realize.FileTransactionHooks{
		TransactionID: func() (string, error) {
			staged = true
			return "finalize-scan-permission", nil
		},
		BeforeEdit: func(int, realize.FileTransactionEdit) error {
			edited = true
			return nil
		},
	})
	preview, err := service.Migrate(ctx, root, Options{Finalize: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !preview.FinalizationReady || preview.Wrote || len(preview.Removed) == 0 ||
		len(preview.Reanchored) != 1 || preview.Reanchored[0].Path != "AGENTS.md" ||
		len(preview.StaleReferences) != 1 || preview.StaleReferences[0].Path != relative {
		t.Fatalf("readable preview did not plan a removal and reanchor or report the reference: ready=%t, wrote=%t, removed=%d, reanchored=%v, references=%v", preview.FinalizationReady, preview.Wrote, len(preview.Removed), preview.Reanchored, preview.StaleReferences)
	}
	if !hasNote(preview.Notes, "git-exclusion") {
		t.Fatalf("readable preview did not plan a Git exclusion edit: %v", preview.Notes)
	}

	t.Run("unreadable", func(t *testing.T) {
		filename := filepath.Join(root, relative)
		if err := os.Chmod(filename, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(filename, 0o644); err != nil {
				t.Errorf("restore permissions on %s: %v", relative, err)
			}
		})
		const diagnostic = `read tracked file "notes.md" for stale-reference report`
		const blockerCode = "stale-reference-scan-failed"
		const remedy = "resolve the reported read or stability problem, then retry 'acr migrate tessl --finalize --dry-run' with the same options"
		_, scanErr := service.Migrate(ctx, root, Options{Finalize: true})
		if !errors.Is(scanErr, fs.ErrPermission) || !strings.Contains(scanErr.Error(), diagnostic) {
			t.Errorf("finalization error = %v, want original scan permission failure", scanErr)
		}
		app := &Application{service: service}
		for _, mode := range []string{"preview", "apply"} {
			for _, format := range []string{"text", "json"} {
				t.Run(mode+"/"+format, func(t *testing.T) {
					args := []string{"migrate", "tessl", "--project", root, "--finalize", "--non-interactive"}
					dryRun := mode == "preview"
					if dryRun {
						args = append(args, "--dry-run")
					}
					if format == "json" {
						args = append(args, "--json")
					}
					stdout, stderr, exit := runCLI(t, app, args...)
					if exit != cli.ExitOperational || stdout != "" {
						t.Fatalf("exit=%d, stdout=%.300q, stderr=%.500q", exit, stdout, stderr)
					}
					if format == "text" {
						message, report, _ := strings.Cut(stderr, "\n")
						if !strings.Contains(message, diagnostic) ||
							!strings.HasPrefix(report, "Tessl finalization refused. Stale-reference scan did not complete. No finalization edits were applied.\n") ||
							!strings.Contains(report, blockerCode) || !strings.Contains(report, "remedy: "+remedy) ||
							strings.Contains(report, "Removed:") || strings.Contains(report, "Removed (rollback)") ||
							strings.Contains(report, "Stale tracked references") || strings.Contains(report, "finalization updates the local Git exclusion block") {
							t.Fatalf("inaccurate text refusal report: %.1500s", stderr)
						}
						return
					}
					var failure struct {
						OK     *bool                   `json:"ok"`
						Error  cli.Error               `json:"error"`
						Result migrate.MigrationReport `json:"result"`
					}
					if err := json.Unmarshal([]byte(stderr), &failure); err != nil {
						t.Fatalf("decode CLI error: %v: %.500q", err, stderr)
					}
					if failure.OK == nil || *failure.OK || failure.Error.Code != "migrate_failed" || !strings.Contains(failure.Error.Message, diagnostic) {
						t.Fatalf("inaccurate JSON error: %.500s", stderr)
					}
					report := failure.Result
					if report.SchemaVersion != migrate.MigrationReportSchemaVersion || report.Mode != "finalize" || report.DryRun != dryRun ||
						report.FinalizationReady || report.Wrote ||
						report.Removed == nil || len(report.Removed) != 0 || report.Reanchored == nil || len(report.Reanchored) != 0 ||
						report.StaleReferences == nil || len(report.StaleReferences) != 0 ||
						len(report.Blockers) != 1 || report.Blockers[0].Code != blockerCode || report.Blockers[0].Detail == "" || report.Blockers[0].Remedy != remedy {
						t.Fatalf("inaccurate JSON refusal: ready=%t, wrote=%t, mode=%s, dryRun=%t, schema=%d, removals=%v, reanchors=%v, staleReferences=%v, blockers=%v", report.FinalizationReady, report.Wrote, report.Mode, report.DryRun, report.SchemaVersion, report.Removed, report.Reanchored, report.StaleReferences, report.Blockers)
					}
					if hasNote(report.Notes, "git-exclusion") {
						t.Errorf("refusal published a planned Git exclusion edit: %v", report.Notes)
					}
				})
			}
		}
	})
	if staged || edited {
		t.Errorf("finalization transaction staged=%t, edited=%t, want neither", staged, edited)
	}
	if after := hashTreeWithModes(t, root); !mapsEqual(before, after) {
		t.Fatal("failed stale-reference scan changed the project")
	}
	excludeAfter, err := os.ReadFile(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	excludeAfterInfo, err := os.Stat(excludePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(excludeBefore, excludeAfter) || excludeInfo.Mode() != excludeAfterInfo.Mode() {
		t.Fatal("failed stale-reference scan changed the Git exclusion file")
	}
}

func TestStaleReferenceScanSkipsTrackedSymlinkToProjectFile(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "source.md")
	if err := os.WriteFile(target, []byte("references .tessl/state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("source.md", filepath.Join(root, "notes.md")); err != nil {
		t.Fatal(err)
	}
	gitCommitFixture(t, root)

	stale, err := findStaleReferences(root, []migrate.RemovalRecord{{Path: "source.md"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 0 {
		t.Fatalf("tracked symlink was followed: %#v", stale)
	}
}

func TestFinalizeRollsBackOnFailure(t *testing.T) {
	root := writeUnmappedConsumer(t)
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	setFinalizationHooks(t, realize.FileTransactionHooks{AfterEdit: func(index int, _ realize.FileTransactionEdit) error {
		if index == 0 {
			return errors.New("injected finalization failure after operation 1")
		}
		return nil
	}})
	if _, err := service.Migrate(context.Background(), root, Options{Finalize: true}); err == nil {
		t.Fatal("injected finalization failure succeeded")
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("failed finalization changed project: before=%v after=%v", before, after)
	}
}

func TestFinalizeDryRunWritesNothing(t *testing.T) {
	root := writeUnmappedConsumer(t)
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	if err := os.Chmod(root, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(root, 0o755)
	report, err := service.Migrate(context.Background(), root, Options{Finalize: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Wrote || len(report.Removed) == 0 {
		t.Fatalf("dry-run report = %#v", report)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("finalize dry-run changed project: before=%v after=%v", before, after)
	}
}

func TestFinalizeIdempotentSecondRun(t *testing.T) {
	root := writeUnmappedConsumer(t)
	writeRetainedMCP(t, root)
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Migrate(context.Background(), root, Options{Finalize: true}); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	report, err := service.Migrate(context.Background(), root, Options{Finalize: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Wrote || len(report.Removed) != 0 {
		t.Fatalf("second finalize = %#v", report)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("second finalize changed residue: before=%v after=%v", before, after)
	}
}

func TestMigrateAfterFinalizeReportsNoTesslInstall(t *testing.T) {
	root := writeUnmappedConsumer(t)
	writeRetainedMCP(t, root)
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Migrate(context.Background(), root, Options{Finalize: true}); err != nil {
		t.Fatal(err)
	}
	report, err := service.Migrate(context.Background(), root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Wrote || len(report.Removed) != 0 {
		t.Fatalf("post-finalize migration = %#v", report)
	}
	if _, err := os.Stat(filepath.Join(root, ".cursor", "mcp.json")); err != nil {
		t.Fatalf("MCP residue removed: %v", err)
	}
}

func TestFinalizeRollbackReportListsRemovals(t *testing.T) {
	root := writeUnmappedConsumer(t)
	spliceEntries := []string{
		`{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"SessionStart\" --slot=one"}]}`,
		`{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"SessionStart\" --slot=two"}]}`,
		`{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"SessionStart\" --slot=three"}]}`,
	}
	settings := []byte(`{"hooks":{"SessionStart":[` + strings.Join(spliceEntries, ",") + `]}}`)
	if err := os.WriteFile(filepath.Join(root, ".claude/settings.json"), settings, 0o644); err != nil {
		t.Fatal(err)
	}
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	report, err := service.Migrate(context.Background(), root, Options{Finalize: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	want := map[migrate.RemovalRecord]bool{}
	for _, item := range spliceEntries {
		want[migrate.RemovalRecord{Path: ".claude/settings.json", Kind: "structured-entry", ID: "tessl.hooks.example/orphan", Hash: migrate.HashFinalizationContent([]byte(item)), Operation: "splice"}] = true
	}
	for _, item := range []struct {
		path string
		kind string
		id   string
	}{
		{path: ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json", kind: "tessl-state"},
		{path: ".tessl/plugins/example/orphan/rules/always.md", kind: "tessl-state"},
		{path: ".tessl/plugins/example/orphan/skills/review/SKILL.md", kind: "tessl-state"},
		{path: "tessl.json", kind: "manifest"},
	} {
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(item.path)))
		if err != nil {
			t.Fatal(err)
		}
		want[migrate.RemovalRecord{Path: item.path, Kind: item.kind, ID: item.id, Hash: migrate.HashFinalizationContent(content), Operation: "delete"}] = true
	}
	want[migrate.RemovalRecord{
		Path: ".claude/skills/tessl__review", Kind: "skill", ID: "review", Operation: "delete",
		Hash: migrate.HashFinalizationContent([]byte("../../.tessl/plugins/example/orphan/skills/review")), Replacement: ".claude/skills/acr__example__orphan__review",
	}] = true
	got := make(map[migrate.RemovalRecord]bool, len(report.Removed))
	for _, removal := range report.Removed {
		got[removal] = true
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("removal set = %#v, want %#v", got, want)
	}
	gotOrder := make([]string, 0, len(report.Removed))
	for _, removal := range report.Removed {
		gotOrder = append(gotOrder, removal.Path+"\x00"+removal.Kind+"\x00"+removal.ID)
	}
	wantOrder := []string{
		".claude/settings.json\x00structured-entry\x00tessl.hooks.example/orphan",
		".claude/settings.json\x00structured-entry\x00tessl.hooks.example/orphan",
		".claude/settings.json\x00structured-entry\x00tessl.hooks.example/orphan",
		".claude/skills/tessl__review\x00skill\x00review",
		".tessl/plugins/example/orphan/.tessl-plugin/plugin.json\x00tessl-state\x00",
		".tessl/plugins/example/orphan/rules/always.md\x00tessl-state\x00",
		".tessl/plugins/example/orphan/skills/review/SKILL.md\x00tessl-state\x00",
		"tessl.json\x00manifest\x00",
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("removal order = %#v, want %#v", gotOrder, wantOrder)
	}
}

func TestStructuredFinalizeEditHashesWholeBeforeImage(t *testing.T) {
	root := writeUnmappedConsumer(t)
	settingsPath := filepath.Join(root, ".claude/settings.json")
	settings := []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"SessionStart\""}]},{"hooks":[{"type":"command","command":"user-hook.sh"}]}]}}`)
	if err := os.WriteFile(settingsPath, settings, 0o644); err != nil {
		t.Fatal(err)
	}
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	inventory, err := service.Inventory(root)
	if err != nil {
		t.Fatal(err)
	}
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	plan, _, err := planFinalization(root, inventory, ledger, migrate.AcceptedSet{})
	if err != nil {
		t.Fatal(err)
	}
	wholeFile, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range plan.Edits {
		if edit.Path != ".claude/settings.json" {
			continue
		}
		if edit.Hash != migrate.HashFinalizationContent(wholeFile) || len(edit.Removed) != 1 || edit.Removed[0].Hash == edit.Hash {
			t.Fatalf("structured edit = %#v", edit)
		}
		return
	}
	t.Fatal("missing structured settings edit")
}

func TestFinalizeRetainsAmbiguousAndModified(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		retainPath string
		edit       func(*testing.T, string)
	}{
		{
			name: "marked span with extra prose",
			path: "AGENTS.md",
			edit: func(t *testing.T, root string) {
				writeFile(t, root, "AGENTS.md", []byte("# User\n\n## Agent Rules <!-- tessl-managed -->\n\n@.tessl/RULES.md\n\n### Operator notes\n\nKeep these bytes.\n"), 0o644)
			},
		},
		{
			name:       "native copy diverging from plugin tree",
			path:       ".claude/skills/tessl__review-change/SKILL.md",
			retainPath: ".claude/skills/tessl__review-change",
			edit: func(t *testing.T, root string) {
				native := filepath.Join(root, ".claude/skills/tessl__review-change")
				if err := os.Remove(native); err != nil {
					t.Fatal(err)
				}
				writeFile(t, root, ".claude/skills/tessl__review-change/SKILL.md", []byte("# Hand edited\n"), 0o644)
			},
		},
		{
			name: "cursor mdc remainder mismatch",
			path: ".cursor/rules/tessl__rule__example__alpha__always-rule.mdc",
			edit: func(t *testing.T, root string) {
				source, err := os.ReadFile(filepath.Join(root, ".tessl/plugins/example/alpha/rules/always-rule.md"))
				if err != nil {
					t.Fatal(err)
				}
				native := append([]byte("---\nalwaysApply: true\n---\n\n"), source...)
				native = append(native, []byte("hand-edited\n")...)
				writeFile(t, root, ".cursor/rules/tessl__rule__example__alpha__always-rule.mdc", native, 0o644)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := seedConsumer(t)
			test.edit(t, root)
			filename := filepath.Join(root, filepath.FromSlash(test.path))
			before, err := os.ReadFile(filename)
			if err != nil {
				t.Fatal(err)
			}
			remote := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("4", 40), archive: migrationPackageArchive(t)}
			mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
			if err != nil {
				t.Fatal(err)
			}
			report, err := newService(remote).Migrate(context.Background(), root, Options{Finalize: true, CLIMappings: mappings})
			var migrationErr *Error
			if !errors.As(err, &migrationErr) || migrationErr.Code != "finalization_blocked" {
				t.Fatalf("finalize error = %v", err)
			}
			found := false
			wantRetained := test.retainPath
			if wantRetained == "" {
				wantRetained = test.path
			}
			for _, retained := range report.Retained {
				if retained.Path == wantRetained {
					found = true
				}
			}
			if !found {
				t.Fatalf("retained = %#v, want %s", report.Retained, wantRetained)
			}
			after, readErr := os.ReadFile(filename)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !bytes.Equal(after, before) {
				t.Fatalf("retained file changed: before=%q after=%q", before, after)
			}
		})
	}
}

func TestFinalizeAbsorbsTesslUpgradeInventory(t *testing.T) {
	t.Run("matching upgrade files enter the live removal plan", func(t *testing.T) {
		root := seedConsumer(t)
		remote := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("4", 40), archive: migrationPackageArchive(t)}
		service := newService(remote)
		mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.Migrate(context.Background(), root, Options{CLIMappings: mappings}); err != nil {
			t.Fatal(err)
		}
		const added = ".tessl/plugins/example/alpha/upgrade-metadata.json"
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(added)), []byte("{\"installed\":true}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		report, err := service.Migrate(context.Background(), root, Options{Finalize: true, CLIMappings: mappings})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, removal := range report.Removed {
			if removal.Path == added && removal.Kind == "tessl-state" && removal.Operation == "delete" {
				found = true
			}
		}
		if !found {
			t.Fatalf("live upgrade file missing from removals: %#v", report.Removed)
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(added))); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("upgrade file remains after finalization: %v", err)
		}
	})

	t.Run("digest moving upgrade blocks finalization", func(t *testing.T) {
		root := seedConsumer(t)
		remote := &integrationGitHub{release: dependency.Release{ID: 42, Tag: "v1.0.0"}, commit: strings.Repeat("4", 40), archive: migrationPackageArchive(t)}
		service := newService(remote)
		mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.Migrate(context.Background(), root, Options{CLIMappings: mappings}); err != nil {
			t.Fatal(err)
		}
		rule := filepath.Join(root, ".tessl/plugins/example/alpha/rules/always-rule.md")
		moved := []byte("---\nalwaysApply: true\n---\n# Upgraded body\n")
		if err := os.WriteFile(rule, moved, 0o644); err != nil {
			t.Fatal(err)
		}
		report, err := service.Migrate(context.Background(), root, Options{Finalize: true, CLIMappings: mappings})
		var migrationErr *Error
		if !errors.As(err, &migrationErr) || migrationErr.Code != "finalization_blocked" {
			t.Fatalf("digest-moving error = %v", err)
		}
		if len(report.EffectiveDiffs) == 0 {
			t.Fatalf("digest-moving report = %#v", report)
		}
		content, readErr := os.ReadFile(rule)
		if readErr != nil || !bytes.Equal(content, moved) {
			t.Fatalf("upgraded rule = %q, %v", content, readErr)
		}
	})
}

func TestFinalizeRejectsConcurrentTesslDrift(t *testing.T) {
	tests := []struct {
		name         string
		selectTarget func(int, realize.FileTransactionEdit) bool
	}{
		{name: "before first rename", selectTarget: func(index int, _ realize.FileTransactionEdit) bool { return index == 0 }},
		{name: "before tessl manifest rename", selectTarget: func(_ int, edit realize.FileTransactionEdit) bool { return edit.Path == "tessl.json" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			service := newService(vendorPanicRemote{})
			if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
				t.Fatal(err)
			}
			before := hashTree(t, root)
			injected := false
			setFinalizationHooks(t, realize.FileTransactionHooks{BeforeEdit: func(index int, edit realize.FileTransactionEdit) error {
				if injected || !test.selectTarget(index, edit) {
					return nil
				}
				injected = true
				return os.Remove(filepath.Join(root, filepath.FromSlash(edit.Path)))
			}})
			_, err := service.Migrate(context.Background(), root, Options{Finalize: true})
			var migrationErr *Error
			if !errors.As(err, &migrationErr) || migrationErr.Code != "finalization_conflict" {
				t.Fatalf("concurrent drift error = %v", err)
			}
			var conflict *realize.FileTransactionConflictError
			if !errors.As(err, &conflict) || !migrationErr.Actionable ||
				!strings.Contains(migrationErr.Message, "the transaction's recorded changes were rolled back") ||
				!strings.Contains(migrationErr.Remedy, "acr migrate tessl --finalize --dry-run") {
				t.Fatalf("confirmed rollback lost its cause or remedy: %#v", migrationErr)
			}
			if !injected {
				t.Fatal("drift hook did not run")
			}
			if after := hashTree(t, root); !mapsEqual(before, after) {
				t.Fatalf("concurrent drift was not fully rolled back: before=%v after=%v", before, after)
			}
		})
	}
}

func TestFinalizationConflictOutput(t *testing.T) {
	const journal = ".agents/.acr-transactions/finalize-remedy"
	const changed = "concurrent edit\n"
	const preview = "review and reconcile the reported change, then preview with 'acr migrate tessl --finalize --dry-run' and your original options before retrying finalization"
	const retry = `preserve your edits and resolve the reported recovery issue in the owning project, using any journal at "` + journal + `" as a reference only, then rerun 'acr migrate tessl --finalize' with the same options to retry recovery`
	for _, test := range []struct {
		name   string
		path   string
		status string
		remedy string
	}{
		{name: "dependency state preflight", path: dependency.ProjectFilename, status: "finalization stopped before applying edits", remedy: preview},
		{name: "transaction preflight", path: "tessl.json", status: "file transaction refused before applying edits", remedy: preview},
		{name: "confirmed rollback", path: "tessl.json", status: "the transaction's recorded changes were rolled back", remedy: preview},
		{name: "incomplete rollback", path: "tessl.json", status: `automatic rollback was not confirmed for journal "` + journal + `"`, remedy: retry},
	} {
		for _, format := range []string{"text", "json"} {
			t.Run(test.name+"/"+format, func(t *testing.T) {
				root := writeUnmappedConsumer(t)
				service := newService(vendorPanicRemote{})
				if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
					t.Fatal(err)
				}
				writeFile(t, root, "notes.md", []byte("Retained.\n"), 0o644)
				gitCommitFixture(t, root)
				target := filepath.Join(root, test.path)
				confirmed := test.name == "confirmed rollback"
				incomplete := test.name == "incomplete rollback"
				preflight := !confirmed && !incomplete
				var before map[string]string
				if !incomplete {
					before = hashTree(t, root)
				}
				hooks := realize.FileTransactionHooks{TransactionID: func() (string, error) { return "finalize-remedy", nil }}
				var injectionLog string
				if preflight {
					git, err := exec.LookPath("git")
					if err != nil {
						t.Fatal(err)
					}
					shim := t.TempDir()
					injectionLog = filepath.Join(shim, "injection.log")
					// The stale scan lists tracked files after planning and before
					// both preflights. The earlier tracking query adds path arguments.
					writeFile(t, shim, "git", []byte(`#!/bin/bash
set -euo pipefail
if [[ . -ef "$ACR_TEST_FINALIZE_ROOT" && $# -eq 2 && $1 == ls-files && $2 == -z ]]; then
  printf '%s\n' started >> "$ACR_TEST_FINALIZE_LOG"
  printf '%s' "$ACR_TEST_FINALIZE_CONTENT" > "$ACR_TEST_FINALIZE_TARGET"
  printf '%s\n' completed >> "$ACR_TEST_FINALIZE_LOG"
fi
exec "$ACR_TEST_FINALIZE_GIT" "$@"
`), 0o700)
					t.Setenv("ACR_TEST_FINALIZE_GIT", git)
					t.Setenv("ACR_TEST_FINALIZE_ROOT", root)
					t.Setenv("ACR_TEST_FINALIZE_TARGET", target)
					t.Setenv("ACR_TEST_FINALIZE_CONTENT", changed)
					t.Setenv("ACR_TEST_FINALIZE_LOG", injectionLog)
					t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
				} else {
					hooks.BeforeEdit = func(_ int, edit realize.FileTransactionEdit) error {
						if edit.Path == test.path {
							if confirmed {
								return os.Remove(target)
							}
							return os.WriteFile(target, []byte(changed), 0o644)
						}
						return nil
					}
				}
				setFinalizationHooks(t, hooks)
				app := &Application{service: service, fallback: cli.UnavailableApplication{}}
				args := []string{"migrate", "tessl", "--project", root, "--finalize", "--non-interactive"}
				if format == "json" {
					args = append(args, "--json")
				}
				stdout, stderr, exit := runCLI(t, app, args...)
				if preflight {
					got, err := os.ReadFile(injectionLog)
					if err != nil || string(got) != "started\ncompleted\n" {
						t.Fatalf("expected one completed fixture edit at the stale scan, log=%q, error=%v, exit=%d, stderr=%q", got, err, exit, stderr)
					}
				}
				if exit != cli.ExitConflict || stdout != "" {
					t.Fatalf("exit=%d, stdout=%q, stderr=%q", exit, stdout, stderr)
				}
				var message string
				if format == "json" {
					var failure struct {
						Error  cli.Error               `json:"error"`
						Result migrate.MigrationReport `json:"result"`
					}
					if err := json.Unmarshal([]byte(stderr), &failure); err != nil {
						t.Fatalf("decode CLI error: %v: %q", err, stderr)
					}
					if failure.Error.Code != cli.CodeFinalizationConflict || failure.Error.Remedy != test.remedy {
						t.Fatalf("wrong finalization conflict guidance: %#v", failure.Error)
					}
					report := failure.Result
					if report.FinalizationReady || report.Wrote || len(report.Removed) != 0 || len(report.Reanchored) != 0 ||
						len(report.Blockers) != 1 || report.Blockers[0].Remedy != failure.Error.Remedy {
						t.Fatalf("finalization conflict report disagrees with the refusal: %#v", report)
					}
					message = failure.Error.Message
				} else {
					var report string
					message, report, _ = strings.Cut(stderr, "\n")
					if !strings.HasPrefix(message, "acr migrate: ") ||
						!strings.Contains(report, "\n    remedy: "+test.remedy+"\n") {
						t.Fatalf("wrong finalization conflict guidance: %s", stderr)
					}
				}
				if !strings.Contains(message, test.status) || !strings.Contains(message, test.path) ||
					strings.Contains(message, "were rolled back") != confirmed ||
					(incomplete && strings.Contains(stderr, "--dry-run")) {
					t.Fatalf("wrong finalization conflict message or retry: %s", stderr)
				}
				if confirmed {
					if after := hashTree(t, root); !mapsEqual(before, after) {
						t.Fatal("concurrent drift was not fully rolled back")
					}
				} else if got, err := os.ReadFile(target); err != nil || string(got) != changed {
					t.Fatalf("concurrent edit at %s = %q, %v", test.path, got, err)
				}
				if preflight {
					after := hashTree(t, root)
					delete(before, test.path)
					delete(after, test.path)
					if !mapsEqual(before, after) {
						t.Fatal("preflight refusal changed fixture files beyond the injected edit")
					}
				}
				_, err := os.Stat(filepath.Join(root, journal))
				if (incomplete && err != nil) || (!incomplete && !errors.Is(err, fs.ErrNotExist)) {
					t.Fatalf("journal state at %s: %v", journal, err)
				}
			})
		}
	}
}

func TestFinalizeSurvivesProcessKillMidSplice(t *testing.T) {
	if os.Getenv("ACR_TEST_FINALIZE_HELPER") == "1" {
		finalizationFileTransactionHooks = realize.FileTransactionHooks{
			TransactionID: func() (string, error) { return os.Getenv("ACR_TEST_TRANSACTION_ID"), nil },
			AfterEdit: func(_ int, edit realize.FileTransactionEdit) error {
				if edit.Operation == os.Getenv("ACR_TEST_KILL_OPERATION") {
					os.Exit(86)
				}
				return nil
			}}
		_, _ = newService(vendorPanicRemote{}).Migrate(context.Background(), os.Getenv("ACR_TEST_PROJECT"), Options{Finalize: true})
		os.Exit(0)
	}
	for _, test := range []struct {
		name      string
		operation string
	}{
		{name: "splice", operation: "splice"},
		{name: "removal", operation: "remove"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# User\n\n## Agent Rules <!-- tessl-managed -->\n\n@.tessl/RULES.md\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			settings := []byte(`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"SessionStart\""}]},{"hooks":[{"type":"command","command":"user-hook.sh"}]}]}}`)
			if err := os.WriteFile(filepath.Join(root, ".claude/settings.json"), settings, 0o644); err != nil {
				t.Fatal(err)
			}
			service := newService(vendorPanicRemote{})
			if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
				t.Fatal(err)
			}
			command := exec.Command(os.Args[0], "-test.run=^TestFinalizeSurvivesProcessKillMidSplice$")
			command.Env = append(os.Environ(), "ACR_TEST_FINALIZE_HELPER=1", "ACR_TEST_PROJECT="+root, "ACR_TEST_KILL_OPERATION="+test.operation, "ACR_TEST_TRANSACTION_ID=finalize-kill-"+test.operation)
			err := command.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 86 {
				t.Fatalf("helper exit = %v", err)
			}
			result, err := service.Migrate(context.Background(), root, Options{Finalize: true})
			if err != nil {
				t.Fatal(err)
			}
			if !result.Wrote {
				t.Fatalf("recovered finalize = %#v", result)
			}
			if _, err := service.realizer.Run(context.Background(), root, nil, realize.ModeCheck); err != nil {
				content, readErr := os.ReadFile(filepath.Join(root, ".claude/settings.json"))
				t.Fatalf("check after recovery: %v; settings=%q read=%v", err, content, readErr)
			}
		})
	}
}

func TestFinalizeRecoveryConflictPreservesEdit(t *testing.T) {
	root := writeUnmappedConsumer(t)
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	dryRun, err := service.Migrate(context.Background(), root, Options{Finalize: true, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestFinalizeSurvivesProcessKillMidSplice$")
	command.Env = append(os.Environ(), "ACR_TEST_FINALIZE_HELPER=1", "ACR_TEST_PROJECT="+root, "ACR_TEST_KILL_OPERATION=remove", "ACR_TEST_TRANSACTION_ID=finalize-recovery-conflict")
	if err := command.Run(); err == nil {
		t.Fatal("kill helper completed successfully")
	}
	editPath := filepath.Join(root, filepath.FromSlash(dryRun.Removed[0].Path))
	if err := os.MkdirAll(filepath.Dir(editPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(editPath, []byte("concurrent edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = service.Migrate(context.Background(), root, Options{Finalize: true})
	var recovery *realize.RecoveryConflictError
	if !errors.As(err, &recovery) {
		t.Fatalf("error = %v, want recovery conflict", err)
	}
	content, readErr := os.ReadFile(editPath)
	if readErr != nil || string(content) != "concurrent edit\n" {
		t.Fatalf("concurrent edit = %q, %v", content, readErr)
	}
}

func TestFinalizeConflictsWhenManifestDisappearsMidRun(t *testing.T) {
	root := writeUnmappedConsumer(t)
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	setFinalizationHooks(t, realize.FileTransactionHooks{BeforeEdit: func(_ int, edit realize.FileTransactionEdit) error {
		if edit.Path == "tessl.json" {
			return os.Remove(filepath.Join(root, "tessl.json"))
		}
		return nil
	}})
	_, err := service.Migrate(context.Background(), root, Options{Finalize: true})
	var migrationErr *Error
	if !errors.As(err, &migrationErr) || migrationErr.Code != "finalization_conflict" {
		t.Fatalf("manifest drift error = %v", err)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("manifest drift was not rolled back: before=%v after=%v", before, after)
	}
}

func setFinalizationHooks(t *testing.T, hooks realize.FileTransactionHooks) {
	t.Helper()
	original := finalizationFileTransactionHooks
	finalizationFileTransactionHooks = hooks
	t.Cleanup(func() { finalizationFileTransactionHooks = original })
}

func TestFinalizeReanchorsLedgerOutputHash(t *testing.T) {
	root := writeUnmappedConsumer(t)
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(root, "CLAUDE.md")
	acrContent, err := os.ReadFile(claudePath)
	if err != nil {
		t.Fatal(err)
	}
	mixed := append([]byte("# Tessl rules <!-- tessl-managed -->\n\n# ACR rules\n"), acrContent...)
	if err := os.WriteFile(claudePath, mixed, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	report, err := service.Migrate(context.Background(), root, Options{Finalize: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Reanchored) != 1 || report.Reanchored[0].Path != "CLAUDE.md" || report.Reanchored[0].BeforeHash == report.Reanchored[0].AfterHash {
		t.Fatalf("reanchored = %#v", report.Reanchored)
	}
	if _, err := service.realizer.Run(context.Background(), root, nil, realize.ModeCheck); err != nil {
		t.Fatalf("check after shared splice: %v", err)
	}
}

func TestFinalizeReportsStaleTesslReferences(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const tracked = "notes\npart two.md"
	const prefix = "see .tessl/plugins/example/orphan and tessl__review\x1b[2J "
	line := prefix + strings.Repeat("x", (1<<20)-len(prefix))
	writeProjectFile(t, root, tracked, line+"\n")
	if err := os.WriteFile(filepath.Join(root, "mcp-note.md"), []byte("tessl mcp start reads .tessl/ state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	gitCommitFixture(t, root)
	if err := os.WriteFile(filepath.Join(root, "untracked.md"), []byte("tessl__review\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: service}
	args := []string{"migrate", "tessl", "--project", root, "--finalize"}
	stdout, stderr, exit := runCLI(t, application, append(args, "--dry-run")...)
	if exit != cli.ExitSuccess || stderr != "" {
		t.Fatalf("text preview exit = %d, stderr = %.500q", exit, stderr)
	}
	want := `"notes\npart two.md":1  "see .tessl/plugins/example/orphan and tessl__review\x1b[2J ` +
		strings.Repeat("x", 128-len(prefix)) + `...[truncated]"`
	if len(stdout) > 16384 || strings.ContainsRune(stdout, '\x1b') || strings.Contains(stdout, "\npart two.md") || !strings.Contains(stdout, want) {
		t.Fatalf("unsafe or unexpected stale reference in text (%d bytes)", len(stdout))
	}

	stdout, stderr, exit = runCLI(t, application, append(args, "--json")...)
	if exit != cli.ExitSuccess || stderr != "" {
		t.Fatalf("JSON apply exit = %d, stderr = %.500q", exit, stderr)
	}
	envelope := decodeAcceptanceEnvelope(t, stdout)
	if !envelope.OK || envelope.Result.Mode != "finalized" || len(envelope.Result.StaleReferences) != 1 {
		t.Fatalf("unexpected finalization result with %d stale references", len(envelope.Result.StaleReferences))
	}
	stale := envelope.Result.StaleReferences[0]
	if stale.Path != tracked || stale.Line != 1 || stale.Text != line || !strings.Contains(stale.Replacement, "acr__") {
		t.Fatalf("stale reference path = %q, line = %d, text bytes = %d, replacement = %q", stale.Path, stale.Line, len(stale.Text), stale.Replacement)
	}
}

func TestFinalizeReportsEmptyTesslHookContainerAsRetained(t *testing.T) {
	root := writeUnmappedConsumer(t)
	settings := filepath.Join(root, ".claude/settings.json")
	if err := os.WriteFile(settings, []byte(`{"tessl":{"hooks":{"example/orphan":[]}}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	report, err := service.Migrate(context.Background(), root, Options{Finalize: true})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, retained := range report.Retained {
		if retained.Path == ".claude/settings.json" && retained.Kind == "structured-container" && retained.ID == "tessl.hooks.example/orphan" && retained.Reason == "empty Tessl hook container" {
			found = true
		}
	}
	if !found {
		t.Fatalf("retained = %#v", report.Retained)
	}
	content, readErr := os.ReadFile(settings)
	if readErr != nil || !bytes.Contains(content, []byte(`"example/orphan":[]`)) {
		t.Fatalf("empty hook container = %q, %v", content, readErr)
	}
}

func TestFinalizeSecondRunWithPartialTesslStateBlocks(t *testing.T) {
	root := writeUnmappedConsumer(t)
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Migrate(context.Background(), root, Options{Finalize: true}); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(root, ".tessl", "leftover")
	if err := os.MkdirAll(filepath.Dir(leftover), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leftover, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := service.Migrate(context.Background(), root, Options{Finalize: true})
	var migrationErr *Error
	if !errors.As(err, &migrationErr) || migrationErr.Code != "finalization_blocked" || !strings.Contains(migrationErr.Error(), "tessl.json") {
		t.Fatalf("partial-state error = %v", err)
	}
	if content, readErr := os.ReadFile(leftover); readErr != nil || string(content) != "keep\n" {
		t.Fatalf("partial state changed = %q, %v", content, readErr)
	}
}

func TestVendorDeclarationCollisionOutput(t *testing.T) {
	t.Parallel()
	const diagnostic = `"github:example/orphan" and "vendor:example/orphan" derive the same native package name`
	const retry = `, then repeat the original migration invocation with the revised mapping and all other original options, including --project and --vendor-unmapped if supplied`
	for _, test := range []struct {
		name     string
		retained bool
		remedy   string
	}{
		{name: "incoming mappings", remedy: `revise the mapping for Tessl package "example/alpha" or "example/orphan" (for example with --map or --mapping-file) so the targets have distinct package names` + retry},
		{name: "retained dependency", retained: true, remedy: `revise the mapping for Tessl package "example/orphan" to use a non-conflicting target (for example with --map or --mapping-file)` + retry},
	} {
		t.Run(test.name, func(t *testing.T) {
			remote := &integrationGitHub{release: dependency.Release{ID: 7, Tag: "v1.0.0"}, commit: strings.Repeat("7", 40), archive: orphanPackageArchive(t)}
			app := &Application{service: newService(remote), fallback: dependency.NewApplication(remote)}
			root := verify8Round3WriteTwoPackageConsumer(t)
			mappingArgs := []string{"--map", "example/alpha=github:example/orphan@latest"}
			if test.retained {
				_, stderr, exit := runCLI(t, app, "install", "github:example/orphan", "--project", root, "--non-interactive")
				if exit != cli.ExitSuccess || stderr != "" {
					t.Fatalf("seed existing declaration: exit=%d, stderr=%q", exit, stderr)
				}
				writeMapping(t, root, "schemaVersion: 1\npackages: []\n")
				mappingArgs = []string{"--mapping-file", "mapping.yaml"}
			}
			before := hashTreeWithModes(t, root)
			args := append([]string{"migrate", "tessl", "--vendor-unmapped", "--project", root, "--non-interactive"}, mappingArgs...)
			assertMigrationFailureOutput(t, app, args, cli.CodeVendorCollision, diagnostic+"; "+test.remedy, test.remedy, cli.ExitConflict)
			if after := hashTreeWithModes(t, root); !mapsEqual(before, after) {
				t.Fatal("declaration collision changed the project")
			}
			if test.retained {
				writeMapping(t, root, "schemaVersion: 1\npackages:\n  - from: example/orphan\n    source: github:example/orphan\n    requested: latest\n")
				if _, stderr, exit := runCLI(t, app, args...); exit != cli.ExitSuccess || stderr != "" {
					t.Fatalf("retry with revised mapping and original options: exit=%d, stderr=%q", exit, stderr)
				}
				state, err := dependency.LoadState(root)
				if err != nil {
					t.Fatal(err)
				}
				declared := state.Project.Dependencies
				if len(declared) != 2 || declared[0].Source != "github:example/orphan" || declared[1].Source != "vendor:example/alpha" {
					t.Fatalf("retry should retain the existing dependency and vendor the unmapped package, got %#v", declared)
				}
			}
		})
	}
}

func TestVendorDestinationCollisionOutput(t *testing.T) {
	t.Parallel()
	root := writeUnmappedConsumer(t)
	const destination = ".agents/vendor/example/orphan"
	writeFile(t, root, destination+"/rules/always.md", []byte("Different.\n"), 0o644)
	before := hashTreeWithModes(t, root)
	app := &Application{service: newService(vendorPanicRemote{}), fallback: cli.UnavailableApplication{}}
	const remedy = "inspect the named vendor tree and move it aside to preserve its contents, then rerun 'acr migrate tessl' with the same options"
	diagnostic := fmt.Sprintf("vendor destination %q already exists with different content", destination)
	args := []string{"migrate", "tessl", "--vendor-unmapped", "--project", root, "--non-interactive"}
	assertMigrationFailureOutput(t, app, args, cli.CodeVendorCollision, diagnostic+"; "+remedy, remedy, cli.ExitConflict)
	if after := hashTreeWithModes(t, root); !mapsEqual(before, after) {
		t.Fatal("vendor destination collision changed the project")
	}
	if err := os.Rename(filepath.Join(root, destination), filepath.Join(root, "saved-tree")); err != nil {
		t.Fatal(err)
	}
	if _, stderr, exit := runCLI(t, app, args...); exit != cli.ExitSuccess || stderr != "" {
		t.Fatalf("migration after moving the tree aside: exit=%d, stderr=%q", exit, stderr)
	}
	if saved, err := os.ReadFile(filepath.Join(root, "saved-tree/rules/always.md")); err != nil || string(saved) != "Different.\n" {
		t.Fatalf("saved tree = %q, %v", saved, err)
	}
}

func TestVendorErrorClassificationUsesTypedCauses(t *testing.T) {
	tests := []struct {
		name string
		err  error
		code string
	}{
		{name: "escape", err: &migrate.VendorEscapeError{Reason: "unsafe path"}, code: "vendor_escape"},
		{name: "collision", err: &vendorCollisionError{Destination: ".agents/vendor/example/orphan"}, code: "vendor_collision"},
		{name: "misleading escape text", err: errors.New("package vendor_escape-tools failed")},
		{name: "misleading collision text", err: errors.New("package already exists with different content metadata")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := classifyVendorError(test.err)
			var migrationErr *Error
			if test.code == "" {
				if errors.As(got, &migrationErr) || !errors.Is(got, test.err) {
					t.Fatalf("classification = %#v", got)
				}
				return
			}
			if !errors.As(got, &migrationErr) || migrationErr.Code != test.code {
				t.Fatalf("classification = %#v, want %s", got, test.code)
			}
		})
	}

	validationCodes := []manifest.ErrorCode{
		manifest.CodeRequired,
		manifest.CodeUnsupportedSchema,
		manifest.CodeInvalidPackageName,
		manifest.CodeInvalidVersion,
		manifest.CodeInvalidSource,
		manifest.CodeNoArtifacts,
		manifest.CodeInvalidArtifactID,
		manifest.CodeDuplicateArtifactID,
		manifest.CodeInvalidPath,
		manifest.CodePathNotFound,
		manifest.CodeInvalidArtifactType,
		manifest.CodeInvalidSkillTree,
		manifest.CodeInvalidRuleActivation,
		manifest.CodeUnsupportedHookEvent,
		manifest.CodeDuplicateActivationPath,
	}
	for _, code := range validationCodes {
		t.Run(string(code), func(t *testing.T) {
			cause := &manifest.ValidationErrors{Issues: []manifest.ValidationError{{Code: code, Field: "artifacts", Message: "fixture failure"}}}
			got := classifyVendorError(cause)
			var migrationErr *Error
			if !errors.As(got, &migrationErr) || migrationErr.Code != string(code) || migrationErr.Remedy == "" || !errors.Is(got, cause) {
				t.Fatalf("classification = %#v, want typed %s with remedy", got, code)
			}
		})
	}
}

func TestVendorNoArtifactsUsesTypedCLIError(t *testing.T) {
	root := writeUnmappedConsumer(t)
	plugin := filepath.Join(root, ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json")
	if err := os.WriteFile(plugin, []byte(`{"name":"example/orphan","version":"legacy"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	application := &Application{service: newService(vendorPanicRemote{}), fallback: cli.UnavailableApplication{}}

	stdout, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--vendor-unmapped", "--json", "--project", root)
	if exitCode != cli.ExitOperational || stdout != "" {
		t.Fatalf("no-artifacts exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	var envelope struct {
		OK    bool `json:"ok"`
		Error struct {
			Code   string `json:"code"`
			Remedy string `json:"remedy"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatalf("decode CLI error %q: %v", stderr, err)
	}
	if envelope.OK || envelope.Error.Code != string(manifest.CodeNoArtifacts) || envelope.Error.Remedy == "" || strings.Contains(stderr, `"code":"migrate_failed"`) {
		t.Fatalf("no-artifacts envelope = %#v, stderr = %q", envelope, stderr)
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("no-artifacts refusal changed project: before=%v after=%v", before, after)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".agents")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("no-artifacts refusal created .agents: %v", statErr)
	}
}

func TestMigrationCodesAreDocumented(t *testing.T) {
	cliDocs, err := os.ReadFile(filepath.Join("..", "..", "docs", "cli.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{
		"vendor_collision",
		"tessl_not_installed",
		"finalization_conflict",
		"unmapped_package",
		"no_artifacts",
		"duplicate_artifact_id",
	} {
		if !strings.Contains(string(cliDocs), "`"+code+"`") {
			t.Errorf("docs/cli.md omits %s", code)
		}
	}
	for _, name := range []string{"package-manifest.md", "migration-producer.md"} {
		content, err := os.ReadFile(filepath.Join("..", "..", "docs", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, code := range []string{"no_artifacts", "duplicate_artifact_id"} {
			if !strings.Contains(string(content), "`"+code+"`") {
				t.Errorf("docs/%s omits %s", name, code)
			}
		}
	}
}

func TestVendorDestinationHashIOErrorIsNotACollision(t *testing.T) {
	root := t.TempDir()
	plan := migrate.VendorPlan{
		Destination: ".agents/vendor/example/orphan",
		Files:       []migrate.VendorFile{{Path: "README.md", Content: []byte("vendored\n"), Mode: 0o644}},
		ContentHash: "sha256:expected",
	}
	if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(plan.Destination)), 0o755); err != nil {
		t.Fatal(err)
	}
	original := hashVendorTree
	hashVendorTree = func(string) (string, error) { return "", fs.ErrPermission }
	t.Cleanup(func() { hashVendorTree = original })
	_, err := planVendorInstalls(root, []migrate.VendorPlan{plan})
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("hash error = %v", err)
	}
	var collision *vendorCollisionError
	if errors.As(err, &collision) {
		t.Fatalf("I/O error classified as collision: %v", err)
	}
}

func TestVendorJSONEnvelope(t *testing.T) {
	root := writeUnmappedConsumer(t)
	application := &Application{service: newService(vendorPanicRemote{}), fallback: cli.UnavailableApplication{}}
	stdout, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--vendor-unmapped", "--dry-run", "--json", "--project", root)
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, `"source":"vendor:example/orphan"`) || !strings.Contains(stdout, `"wrote":false`) {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout, stderr)
	}
}

func TestUntrackedTesslManifestRefusalNamesGitAdd(t *testing.T) {
	root := writeUnmappedConsumer(t)
	command := exec.Command("git", "init", "-q")
	command.Dir = root
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: service, fallback: cli.UnavailableApplication{}}
	_, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--finalize", "--json", "--project", root)
	if exitCode != cli.ExitConflict || !strings.Contains(stderr, `"code":"finalization_blocked"`) || !strings.Contains(stderr, `"remedy":"git add tessl.json && git commit"`) || !strings.Contains(stderr, "git add tessl.json && git commit") {
		t.Fatalf("exit=%d stderr=%q", exitCode, stderr)
	}
}

func TestFinalizeRequiresEquivalenceUntrackedVendorNamesGitignoreRemedy(t *testing.T) {
	root := writeUnmappedConsumer(t)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("# user policy\n/.agents/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	service := newService(vendorPanicRemote{})
	if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
		t.Fatal(err)
	}
	gitCommitFixture(t, root)
	_, err := service.Migrate(context.Background(), root, Options{Finalize: true})
	var migrationErr *Error
	if !errors.As(err, &migrationErr) || migrationErr.Code != "finalization_blocked" {
		t.Fatalf("untracked vendor error = %v", err)
	}
	if !strings.Contains(migrationErr.Message, `".gitignore:2 \"/.agents/\""`) || !strings.Contains(migrationErr.Remedy, "/.agents/*") || !strings.Contains(migrationErr.Remedy, "!/.agents/vendor/") {
		t.Fatalf("untracked vendor refusal = %#v", migrationErr)
	}
}

func TestFinalizeSummarizesUntrackedVendorFiles(t *testing.T) {
	for _, count := range []int{1, 10000} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			for i := 0; i < count; i++ {
				filename := filepath.Join(root, ".tessl/plugins/example/orphan", fmt.Sprintf("f%05d", i))
				if err := os.WriteFile(filename, []byte("support file\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			service := newService(vendorPanicRemote{})
			if _, err := service.Migrate(context.Background(), root, Options{VendorUnmapped: true}); err != nil {
				t.Fatal(err)
			}
			// Track every fixture file except the named vendor support files.
			for _, args := range [][]string{{"init", "-q"}, {"add", "-A", "--", ".", ":(exclude).agents/vendor/example/orphan/f*"}} {
				command := exec.Command("git", fixtureGitArguments(args)...)
				command.Dir = root
				command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null")
				if output, err := command.CombinedOutput(); err != nil {
					t.Fatalf("fixture Git %s: %v: %.200s", args[0], err, output)
				}
			}
			before := hashTreeWithModes(t, root)
			const remedy = "git add .agents/vendor && git commit"
			message := `vendored package files are not tracked by Git: ".agents/vendor/example/orphan/f00000"`
			if count > 1 {
				message += "; and 9999 more"
			}
			message += "; track the vendor tree before finalization; " + remedy
			app := &Application{service: service, fallback: cli.UnavailableApplication{}}
			for _, dryRun := range []bool{true, false} {
				report, err := service.Migrate(context.Background(), root, Options{Finalize: true, DryRun: dryRun})
				var failure *Error
				if !errors.As(err, &failure) || failure.Code != "finalization_blocked" || !failure.Actionable || failure.Remedy != remedy || failure.Message != message {
					t.Fatal("untracked files lost their exact diagnostic, code or recovery metadata")
				}
				if len(report.Blockers) != 1 || report.Blockers[0].Detail != message || report.Blockers[0].Remedy != remedy || report.FinalizationReady || report.Wrote {
					t.Fatal("untracked-file refusal lost its blocker or reported a completed finalization")
				}
				owned := map[string]bool{}
				for _, item := range report.TesslOwned {
					owned[item.Path] = true
				}
				for i := 0; i < count; i++ {
					if !owned[fmt.Sprintf(".tessl/plugins/example/orphan/f%05d", i)] {
						t.Fatalf("complete inventory omitted support file %d", i)
					}
				}
				args := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--finalize"}
				if dryRun {
					args = append(args, "--dry-run")
				}
				for _, jsonOutput := range []bool{false, true} {
					invocation := append([]string(nil), args...)
					want := "acr migrate: " + message + "\n" + migrate.FormatCoexistenceText(report)
					if jsonOutput {
						invocation = append(invocation, "--json")
						var encoded bytes.Buffer
						encoder := json.NewEncoder(&encoded)
						encoder.SetEscapeHTML(false)
						if err := encoder.Encode(report); err != nil {
							t.Fatal(err)
						}
						want = fmt.Sprintf("{\"ok\":false,\"command\":\"migrate\",\"result\":%s,\"error\":{\"code\":\"finalization_blocked\",\"message\":%q,\"remedy\":%q}}\n", strings.TrimSuffix(encoded.String(), "\n"), message, remedy)
					}
					stdout, stderr, exit := runCLI(t, app, invocation...)
					if exit != cli.ExitConflict || stdout != "" || stderr != want {
						t.Fatalf("finalization output differs: exit=%d stdout bytes=%d stderr bytes=%d want bytes=%d; prefix=%.200q", exit, len(stdout), len(stderr), len(want), stderr)
					}
				}
				if !mapsEqual(before, hashTreeWithModes(t, root)) {
					t.Fatal("untracked vendor refusal changed the checkout")
				}
			}
		})
	}
}

func writeUnmappedConsumer(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	packageRoot := filepath.Join(root, ".tessl/plugins/example/orphan")
	for _, directory := range []string{filepath.Join(packageRoot, ".tessl-plugin"), filepath.Join(packageRoot, "rules"), filepath.Join(packageRoot, "skills", "review"), filepath.Join(root, ".claude/skills")} {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	document := map[string]any{"name": "consumer", "dependencies": map[string]any{"example/orphan": map[string]string{"version": "legacy"}}}
	tesslJSON, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		filepath.Join(root, "tessl.json"):                       tesslJSON,
		filepath.Join(packageRoot, ".tessl-plugin/plugin.json"): []byte(`{"name":"example/orphan","version":"legacy","rules":["rules"],"skills":["skills"]}`),
		filepath.Join(packageRoot, "rules/always.md"):           []byte("Always.\n"),
		filepath.Join(packageRoot, "skills/review/SKILL.md"):    []byte("# Review\n"),
	}
	for filename, content := range files {
		if err := os.WriteFile(filename, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../../.tessl/plugins/example/orphan/skills/review", filepath.Join(root, ".claude/skills/tessl__review")); err != nil {
		t.Fatal(err)
	}
	return root
}

// writeRetainedMCP writes a user's own MCP server whose command resembles
// Tessl's. Retirement keys on the server name as well as the shape, so this
// entry survives finalization byte for byte.
func writeRetainedMCP(t *testing.T, root string) {
	t.Helper()
	directory := filepath.Join(root, ".cursor")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	content := []byte(`{"mcpServers":{"tessl-proxy":{"type":"stdio","command":"tessl","args":["mcp","start"]}}}` + "\n")
	if err := os.WriteFile(filepath.Join(directory, "mcp.json"), content, 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixtureGitArguments prefixes process-local configuration to one fixture Git
// invocation. Automatic maintenance and garbage collection create and delete
// transient objects under .git after a commit, which races any assertion that
// enumerates the repository. The settings reach this subprocess only: no user
// or system Git configuration is read, written, or relied on.
func fixtureGitArguments(arguments []string) []string {
	return append([]string{"-c", "maintenance.auto=false", "-c", "gc.auto=0"}, arguments...)
}

func gitCommitFixture(t *testing.T, root string) {
	t.Helper()
	commands := [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-qm", "fixture"}}
	for _, arguments := range commands {
		command := exec.Command("git", fixtureGitArguments(arguments)...)
		command.Dir = root
		command.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=ACR Test", "GIT_AUTHOR_EMAIL=acr@example.invalid",
			"GIT_COMMITTER_NAME=ACR Test", "GIT_COMMITTER_EMAIL=acr@example.invalid",
			"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z",
		)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(arguments, " "), err, output)
		}
	}
}

type vendorPanicRemote struct{}

func (vendorPanicRemote) LatestRelease(context.Context, dependency.Repository) (dependency.Release, error) {
	panic("vendor migration contacted GitHub")
}
func (vendorPanicRemote) ReleaseByTag(context.Context, dependency.Repository, string) (dependency.Release, error) {
	panic("vendor migration contacted GitHub")
}
func (vendorPanicRemote) ResolveCommit(context.Context, dependency.Repository, string) (string, error) {
	panic("vendor migration contacted GitHub")
}
func (vendorPanicRemote) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	panic("vendor migration contacted GitHub")
}
func (vendorPanicRemote) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	panic("vendor migration contacted GitHub")
}

func orphanPackageArchive(t *testing.T) []byte {
	return orphanPackageArchiveWithRule(t, "Always.\n")
}

func orphanPackageArchiveWithRule(t *testing.T, ruleBody string) []byte {
	t.Helper()
	manifest := "schemaVersion: 1\nname: example/orphan\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/orphan\nartifacts:\n  rules:\n    - id: always\n      path: rules/always.md\n      activation:\n        mode: always\n  skills:\n    - id: review\n      path: skills/review\n"
	files := map[string]struct {
		content string
		mode    int64
	}{
		"agent-plugin.yaml":      {manifest, 0o644},
		"rules/always.md":        {ruleBody, 0o644},
		"skills/review/SKILL.md": {"# Review\n", 0o644},
	}
	var encoded bytes.Buffer
	gzipWriter := gzip.NewWriter(&encoded)
	tarWriter := tar.NewWriter(gzipWriter)
	for name, file := range files {
		data := []byte(file.content)
		header := &tar.Header{Name: "example-orphan-commit/" + name, Mode: file.mode, Size: int64(len(data)), Typeflag: tar.TypeReg}
		if err := tarWriter.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := tarWriter.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

// TestUnmappedPackageFinalizationRefusesBeforeAReportExists pins the
// documented early-rejection contract. The mapping gate fires before a
// migration report is constructed, so this refusal carries an actionable
// error and no `result`/`blockers[]` — which is what docs/migration.md now
// says, instead of promising a report for every enumerated refusal class.
func TestUnmappedPackageFinalizationRefusesBeforeAReportExists(t *testing.T) {
	root := writeUnmappedConsumer(t)
	application := &Application{service: newService(vendorPanicRemote{}), fallback: cli.UnavailableApplication{}}

	stdout, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--finalize", "--json", "--project", root)
	if exitCode != cli.ExitConflict || stdout != "" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", exitCode, stdout, stderr)
	}
	for _, want := range []string{`"code":"finalization_blocked"`, "no repository mapping", "--mapping-file"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr does not name %q: %q", want, stderr)
		}
	}
	for _, absent := range []string{`"result"`, `"blockers"`} {
		if strings.Contains(stderr, absent) {
			t.Fatalf("the early rejection carried %s: %q", absent, stderr)
		}
	}

	stdout, stderr, exitCode = runCLI(t, application, "migrate", "tessl", "--finalize", "--project", root)
	if exitCode != cli.ExitConflict || stdout != "" || !strings.Contains(stderr, "no repository mapping") {
		t.Fatalf("text mode: exit=%d stdout=%q stderr=%q", exitCode, stdout, stderr)
	}
}

// Recovery must address authored packages, while --vendor-unmapped keeps the
// installed tree frozen, including failures from the real declaration validator.
func TestVendorProducerRecoveryOutput(t *testing.T) {
	const remedy = "fix the reported problem in the source package, ask its publisher if needed, reinstall or update through Tessl, then rerun migration; alternatively, map the package to a published ACR source with --map FROM=github:owner/repository[@TAG]"
	for _, test := range []struct {
		name, plugin, rule, code, diagnostic string
	}{
		{name: "missing rule", plugin: `{"name":"example/orphan","version":"legacy","rules":["rules/missing.md"]}`,
			code: "path_not_found", diagnostic: `declared plugin "rule" path "rules/missing.md" does not exist`},
		{name: "missing skill", plugin: `{"name":"example/orphan","version":"legacy","skills":["skills/missing"]}`,
			code: "path_not_found", diagnostic: `declared plugin "skill" path "skills/missing" does not exist`},
		{name: "missing hook", plugin: `{"name":"example/orphan","version":"legacy","hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"bash", "args":["${TESSL_PLUGIN_DIR}/scripts/missing.sh"]}]}]}}`,
			code: "path_not_found", diagnostic: `validate vendored package "example/orphan": manifest validation failed: path_not_found at artifacts.hooks[0].path: "scripts/missing.sh" does not exist in the package`},
		{name: "invalid activation", plugin: `{"name":"example/orphan","version":"legacy","rules":["rules/always.md"]}`,
			rule: "---\napplyTo: ../outside\n---\nAlways.\n", code: "invalid_rule_activation",
			diagnostic: `validate vendored package "example/orphan": manifest validation failed: invalid_rule_activation at artifacts.rules[0].activation.paths[0]: use a non-empty, package-relative POSIX glob without parent traversal`},
	} {
		for _, dryRun := range []bool{true, false} {
			for _, jsonOutput := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s dry=%t json=%t", test.name, dryRun, jsonOutput), func(t *testing.T) {
					root := writeUnmappedConsumer(t)
					writeFile(t, root, ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json", []byte(test.plugin), 0o644)
					if test.rule != "" {
						writeFile(t, root, ".tessl/plugins/example/orphan/rules/always.md", []byte(test.rule), 0o644)
					}
					before := hashTreeWithModes(t, root)
					args := []string{"migrate", "tessl", "--vendor-unmapped", "--project", root}
					if dryRun {
						args = append(args, "--dry-run")
					}
					message := test.diagnostic + "; " + remedy
					want := "acr migrate: " + message + "\n"
					if jsonOutput {
						args = append(args, "--json")
						want = fmt.Sprintf("{\"ok\":false,\"command\":\"migrate\",\"error\":{\"code\":%q,\"message\":%q,\"remedy\":%q}}\n", test.code, message, remedy)
					}
					stdout, stderr, exit := runCLI(t, &Application{service: newService(vendorPanicRemote{})}, args...)
					if exit != cli.ExitOperational || stdout != "" || stderr != want {
						t.Fatalf("exit=%d stdout=%q\nstderr=%q\nwant=%q", exit, stdout, stderr, want)
					}
					if strings.Contains(remedy, ".tessl/") {
						t.Fatal("recovery targets installed files")
					}
					if !mapsEqual(before, hashTreeWithModes(t, root)) {
						t.Fatal("vendor refusal changed project paths, modes or bytes")
					}
				})
			}
		}
	}
}
