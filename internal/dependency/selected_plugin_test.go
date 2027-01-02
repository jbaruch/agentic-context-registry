package dependency

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"go.yaml.in/yaml/v4"
)

func TestSelectedPluginReleaseMetadataAndLockedHash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const source = "github:owner/plugin"
	const tag = "v1.0.0"
	commit := strings.Repeat("a", 40)
	manifest := "schemaVersion: 1\nname: owner/plugin\nversion: 1.0.0\nsource:\n  repository: https://github.com/owner/plugin\nartifacts:\n  rules:\n    - id: guidance\n      path: guidance.md\n      activation:\n        mode: always\n"
	files := map[string]string{
		"agent-plugin.yaml":               manifest,
		"guidance.md":                     "root\n",
		"plugins/alpha/agent-plugin.yaml": manifest,
		"plugins/alpha/guidance.md":       "alpha\n",
		"plugins/beta/agent-plugin.yaml":  manifest,
		"plugins/beta/guidance.md":        "beta\n",
	}
	remote := &fakeGitHub{
		releases: map[string]Release{tag: {ID: 3, Tag: tag}},
		commits:  map[string]string{"refs/tags/" + tag: commit},
		archives: map[string][]byte{commit: testArchive(t, "owner-plugin", files)},
	}
	resolver := NewResolver(remote)
	bare := Declaration{Source: source, Requested: tag}
	root, err := resolver.Resolve(ctx, bare)
	if err != nil {
		t.Fatal(err)
	}
	remote.releases[tag] = Release{ID: 3, Tag: tag, Assets: []ReleaseAsset{{ID: 8, Name: ReleaseMetadataAssetName}}}
	remote.assets = map[int64][]byte{8: releaseMetadataJSON(1, commit, root.ContentHash)}
	selected := Declaration{Source: source + "#alpha", Requested: tag}
	alpha, err := resolver.Resolve(ctx, selected)
	if err != nil {
		t.Fatalf("root metadata hash must not reject the selected plugin: %v", err)
	}
	want, err := verifyPackageArchive(t.Context(), packageArchive(t, "1.0.0", "alpha\n"), Repository{Owner: "owner", Name: "plugin"}, "", LockedDependency{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if root.ContentHash == alpha.ContentHash || alpha.ContentHash != want.ContentHash || alpha.Commit != commit || remote.assetCalls != 1 {
		t.Fatalf("selected lock did not verify its own package-relative content and release commit: %#v", alpha)
	}

	files["plugins/beta/guidance.md"] = "different sibling content\n"
	remote.archives[commit] = testArchive(t, "owner-plugin", files)
	if err := resolver.VerifyLocked(ctx, alpha); err != nil {
		t.Fatalf("sibling content changed the alpha hash: %v", err)
	}
	files["plugins/alpha/guidance.md"] = "different selected content\n"
	remote.archives[commit] = testArchive(t, "owner-plugin", files)
	if err := resolver.VerifyLocked(ctx, alpha); err == nil || !strings.Contains(err.Error(), "content hash mismatch") {
		t.Fatalf("selected content mismatch not diagnosed: %v", err)
	}
	if remote.assetCalls != 1 {
		t.Fatalf("locked verification fetched release metadata: %d asset calls", remote.assetCalls)
	}

	remote.assets[8] = releaseMetadataJSON(1, strings.Repeat("b", 40), root.ContentHash)
	if _, err := resolver.Resolve(ctx, selected); err == nil || !strings.Contains(err.Error(), "release metadata commit mismatch") {
		t.Fatalf("selected package ignored repository metadata commit mismatch: %v", err)
	}
	remote.assets[8] = releaseMetadataJSON(1, commit, root.ContentHash)
	files["plugins/alpha/agent-plugin.yaml"] = strings.Replace(manifest, "version: 1.0.0", "version: 2.0.0", 1)
	remote.archives[commit] = testArchive(t, "owner-plugin", files)
	if _, err := resolver.Resolve(ctx, selected); err == nil || !strings.Contains(err.Error(), "does not match package version") {
		t.Fatalf("root version masked a selected manifest version mismatch: %v", err)
	}
	if _, err := resolver.Resolve(ctx, bare); err != nil {
		t.Fatalf("bare install should still verify only root metadata and content: %v", err)
	}
}

func TestSelectedPluginStateAndSchemas(t *testing.T) {
	t.Parallel()
	projectSchema := compileDependencySchema(t, "agents.schema.json")
	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	for _, test := range []struct {
		name, source, requested string
		kind                    ResolutionKind
		valid                   bool
	}{
		{"release", "github:owner/plugin#review-2", "latest", ResolutionRelease, true},
		{"vendor", "vendor:owner/plugin#review-2", "vendored", ResolutionVendor, false},
		{"local", "github:owner/plugin#review-2", RequestedLocal, ResolutionLocal, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			declaration := Declaration{Source: test.source, Requested: test.requested}
			locked := LockedDependency{
				Source: test.source, Requested: test.requested, Kind: test.kind,
				PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("b", 64),
			}
			switch test.kind {
			case ResolutionRelease:
				locked.ReleaseID, locked.Tag, locked.Commit = 1, "v1.0.0", strings.Repeat("a", 40)
			case ResolutionLocal:
				declaration.Path, locked.Path = "plugin", "plugin"
			}
			project := Project{SchemaVersion: SelectedSourceProjectSchemaVersion, Dependencies: []Declaration{declaration}}
			lock := Lockfile{SchemaVersion: SelectedSourceLockSchemaVersion, Dependencies: []LockedDependency{locked}}
			for check, err := range map[string]error{
				"runtime state": validateState(project, lock),
				"agents schema": validateDependencySchema(t, projectSchema, project),
				"lock schema":   validateDependencySchema(t, lockSchema, lock),
			} {
				if (err == nil) != test.valid {
					t.Errorf("%s valid = %t, want %t (error %v)", check, err == nil, test.valid, err)
				}
			}
		})
	}
}

func selectedSourceFixture(t *testing.T) (State, map[string]any) {
	t.Helper()
	const source = "github:example/tools#review"
	state := heldState("v1.0.0", "v1.1.0")
	state.Project.Dependencies[0].Source = source
	state.Lock.Dependencies[0].Source = source
	hash := state.Lock.Dependencies[0].ContentHash
	ledger, err := realize.EncodeLedger(realize.Ledger{SchemaVersion: 1, Targets: []realize.Target{{
		Path: ".agents/skills/acr__example__review/SKILL.md", Owner: realize.OwnerCoordinator,
		Mode: 0o644, Ownership: realize.OwnershipGenerated, OutputHash: hash,
		Entries: []realize.Entry{{Source: source, ArtifactID: "review", ArtifactKind: realize.ArtifactFile,
			SourcePath: "skills/review/SKILL.md", Adapter: "coordinator", AdapterVersion: "1", ManagedHash: hash}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	state.Project.SchemaVersion, state.Lock.SchemaVersion = 9, 7
	return state, ledger
}

func persistedVersionCheck(t *testing.T) func(*testing.T, State, string, string) {
	t.Helper()
	projectSchema := compileDependencySchema(t, "agents.schema.json")
	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	return func(t *testing.T, sample State, invalidFile, diagnostic string) {
		t.Helper()
		projectData, err := yaml.Marshal(sample.Project)
		if err != nil {
			t.Fatal(err)
		}
		lockData, err := yaml.Marshal(sample.Lock)
		if err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		writeStateFixture(t, root, string(projectData), string(lockData))
		_, err = LoadState(root)
		if diagnostic == "" && err != nil || diagnostic != "" && (err == nil || !strings.Contains(err.Error(), diagnostic)) {
			t.Errorf("LoadState error = %v, want %q", err, diagnostic)
		}
		if err := validateDependencySchema(t, projectSchema, sample.Project); (err != nil) != (invalidFile == ProjectFilename) {
			t.Errorf("project schema error = %v, expected invalid file %q", err, invalidFile)
		}
		if err := validateDependencySchema(t, lockSchema, sample.Lock); (err != nil) != (invalidFile == LockFilename) {
			t.Errorf("lock schema error = %v, expected invalid file %q", err, invalidFile)
		}
		if readTestFile(t, filepath.Join(root, ProjectFilename)) != string(projectData) ||
			readTestFile(t, filepath.Join(root, LockFilename)) != string(lockData) {
			t.Fatal("reading changed the stored state")
		}
	}
}

func TestSelectedSourceVersionFloors(t *testing.T) {
	t.Parallel()
	state, ledger := selectedSourceFixture(t)
	if err := validateHeldPin(state.Project.Dependencies[0], state.Lock.Dependencies[0]); err != nil {
		t.Fatalf("selected held pin: %v", err)
	}
	check := persistedVersionCheck(t)
	check(t, state, "", "")
	for v := 1; v < 9; v++ {
		t.Run(fmt.Sprintf("declaration-v%d", v), func(t *testing.T) {
			sample := state
			sample.Project.SchemaVersion = v
			check(t, sample, ProjectFilename, fmt.Sprintf("%s records a selected plugin source under schemaVersion %d; set schemaVersion 9", ProjectFilename, v))
		})
	}
	for v := 1; v < 7; v++ {
		t.Run(fmt.Sprintf("resolution-v%d", v), func(t *testing.T) {
			sample := state
			sample.Lock.SchemaVersion = v
			check(t, sample, LockFilename, fmt.Sprintf("%s records a selected plugin source under schemaVersion %d; set schemaVersion 7", LockFilename, v))
		})
		t.Run(fmt.Sprintf("ownership-only-v%d", v), func(t *testing.T) {
			sample := State{Project: Project{SchemaVersion: 2}, Lock: Lockfile{SchemaVersion: v, Realization: ledger}}
			check(t, sample, LockFilename, fmt.Sprintf("%s records a selected plugin source under schemaVersion %d; set schemaVersion 7", LockFilename, v))
		})
	}
	t.Run("mixed features require the highest stamp", func(t *testing.T) {
		sample := state
		sample.Project.Agents = []string{"grok"}
		sample.Project.TrackRealized = true
		sample.Lock.Realization, sample.Lock.RealizationHash = ledger, sample.Lock.Dependencies[0].ContentHash
		sample.Project.SchemaVersion = 5
		check(t, sample, ProjectFilename, "agents.yaml records a selected plugin source under schemaVersion 5; set schemaVersion 9")
		sample.Project.SchemaVersion, sample.Lock.SchemaVersion = 9, 5
		check(t, sample, LockFilename, ".agents/registry.lock records a selected plugin source under schemaVersion 5; set schemaVersion 7")
	})
	t.Run("empty ledger with newer stamp", func(t *testing.T) {
		check(t, State{Project: Project{SchemaVersion: 2}, Lock: Lockfile{
			SchemaVersion: 2, Realization: map[string]any{"schemaVersion": 3},
		}}, "", "")
	})
	for _, v := range append(realize.SupportedLedgerSchemaVersions(), realize.CurrentLedgerSchemaVersion+1) {
		t.Run(fmt.Sprintf("ledger-v%d", v), func(t *testing.T) {
			sample := state
			sample.Lock.Realization = mapsClone(ledger)
			sample.Lock.Realization["schemaVersion"] = v
			switch v {
			case 1, 2:
				check(t, sample, LockFilename, fmt.Sprintf("realization records a selected plugin source under schemaVersion %d; set schemaVersion 3 in the realization ledger", v))
			case realize.CurrentLedgerSchemaVersion + 1:
				check(t, sample, LockFilename, fmt.Sprintf("unsupported realization schemaVersion %d; upgrade acr", v))
			default:
				check(t, sample, "", "")
			}
		})
	}

	t.Run("future project or lock", func(t *testing.T) {
		sample := state
		sample.Project.SchemaVersion = opencodeSchemaVersion + 1
		check(t, sample, ProjectFilename, fmt.Sprintf("unsupported agents.yaml schemaVersion %d; upgrade acr", sample.Project.SchemaVersion))
		sample.Project.SchemaVersion, sample.Lock.SchemaVersion = 9, TesslLockSchemaVersion+1
		check(t, sample, LockFilename, fmt.Sprintf("unsupported .agents/registry.lock schemaVersion %d; upgrade acr", sample.Lock.SchemaVersion))
	})
}

func TestSelectedSourceVersionWrites(t *testing.T) {
	t.Parallel()
	state, ledger := selectedSourceFixture(t)

	// Exercise owner writes from lower supported stamps, including the transient
	// state after removing a declaration while an omitted agent still owns output.
	root := t.TempDir()
	write := func(wantProject, wantLock int) {
		t.Helper()
		if err := WriteState(root, state); err != nil {
			t.Fatal(err)
		}
		project := readTestFile(t, filepath.Join(root, ProjectFilename))
		lock := readTestFile(t, filepath.Join(root, LockFilename))
		if !strings.HasPrefix(project, fmt.Sprintf("schemaVersion: %d\n", wantProject)) ||
			!strings.HasPrefix(lock, fmt.Sprintf("schemaVersion: %d\n", wantLock)) {
			t.Fatalf("want written versions %d/%d, got:\n%s\n%s", wantProject, wantLock, project, lock)
		}
	}
	rows := state.Lock.Dependencies
	state.Project.SchemaVersion, state.Lock.SchemaVersion = 2, 2
	state.Lock.Dependencies = nil
	write(9, 2)
	state.Project.Agents = []string{"grok"}
	state.Project.EnableTrackedRealization()
	state.Lock.Dependencies, state.Lock.Realization, state.Lock.RealizationHash = rows, ledger, rows[0].ContentHash
	write(9, 7)
	state.Project = Project{SchemaVersion: 9}
	state.Lock.Dependencies, state.Lock.RealizationHash = nil, ""
	write(2, 7)
	state.Lock.SchemaVersion = 7
	state.Lock.Realization = map[string]any{"schemaVersion": 3}
	write(2, 2)
}

func TestLocalInstallPreservesSelectedSourceVersions(t *testing.T) {
	root, directory, service, _ := localFixture(t)
	state, _ := selectedSourceFixture(t)
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	if _, err := service.InstallLocal(t.Context(), root, directory, false); err != nil {
		t.Fatal(err)
	}
	state, err := LoadState(root)
	if err != nil || state.Project.SchemaVersion != 9 || state.Lock.SchemaVersion != 7 {
		t.Fatalf("after local install: versions %d/%d, error %v", state.Project.SchemaVersion, state.Lock.SchemaVersion, err)
	}
	result, err := service.InstallLocal(t.Context(), root, directory, false)
	if err != nil || result.Changed {
		t.Fatalf("unchanged local install: changed %t, error %v", result.Changed, err)
	}
}
