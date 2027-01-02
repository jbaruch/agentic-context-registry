package dependency

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v4"
)

func TestDirectStateWriterRespectsProjectClaim(t *testing.T) {
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "project")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	state := State{Project: Project{SchemaVersion: CurrentSchemaVersion}, Lock: Lockfile{SchemaVersion: CurrentSchemaVersion}}
	claim, err := realize.ClaimProject(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := claim.Close(); err != nil {
			t.Error(err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		done := make(chan error, 1)
		go func() { done <- WriteState(alias, state) }()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("writer returned before release: %v", err)
		default:
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatalf("waiting writer left entries %v: %v", entries, err)
		}
		if err := claim.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestStateRoundTripIsDeterministicAndPreservesExtensions(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	state := State{
		Project: Project{
			SchemaVersion: CurrentSchemaVersion,
			Agents:        []string{"cursor", "claude-code", "codex"},
			Freshness:     "outdated",
			Dependencies: []Declaration{
				{Source: "github:zeta/plugin", Requested: "latest"},
				{Source: "github:alpha/plugin", Requested: "v1.2.3"},
			},
			Extra: map[string]any{"extension": "preserved"},
		},
		Lock: Lockfile{
			SchemaVersion: CurrentSchemaVersion,
			Dependencies: []LockedDependency{
				{Source: "github:zeta/plugin", Requested: "latest", Kind: ResolutionRelease, ReleaseID: 2, Tag: "v2.0.0", Commit: strings.Repeat("b", 40), PackageVersion: "2.0.0", ContentHash: "sha256:" + strings.Repeat("b", 64)},
				{Source: "github:alpha/plugin", Requested: "v1.2.3", Kind: ResolutionRelease, ReleaseID: 1, Tag: "v1.2.3", Commit: strings.Repeat("a", 40), PackageVersion: "1.2.3", ContentHash: "sha256:" + strings.Repeat("a", 64)},
			},
			Extra: map[string]any{"ownership": map[string]any{"version": 1}},
		},
	}

	if err := WriteState(root, state); err != nil {
		t.Fatalf("WriteState() error = %v", err)
	}
	firstProject := readTestFile(t, filepath.Join(root, ProjectFilename))
	firstLock := readTestFile(t, filepath.Join(root, filepath.FromSlash(LockFilename)))
	if strings.Index(firstProject, "github:alpha/plugin") > strings.Index(firstProject, "github:zeta/plugin") {
		t.Fatalf("agents.yaml dependencies are not sorted:\n%s", firstProject)
	}
	if strings.Index(firstProject, "claude-code") > strings.Index(firstProject, "codex") || strings.Index(firstProject, "codex") > strings.Index(firstProject, "cursor") {
		t.Fatalf("agents.yaml adapters are not sorted:\n%s", firstProject)
	}

	loaded, err := LoadState(root)
	if err != nil {
		t.Fatalf("LoadState() error = %v", err)
	}
	if got := loaded.Project.Freshness; got != "outdated" {
		t.Fatalf("project freshness = %#v, want outdated", got)
	}
	if got := loaded.Project.Extra["extension"]; got != "preserved" {
		t.Fatalf("project extension = %#v, want preserved", got)
	}
	if _, ok := loaded.Lock.Extra["ownership"]; !ok {
		t.Fatalf("lock extensions = %#v, want ownership", loaded.Lock.Extra)
	}
	if err := WriteState(root, loaded); err != nil {
		t.Fatalf("second WriteState() error = %v", err)
	}
	if got := readTestFile(t, filepath.Join(root, ProjectFilename)); got != firstProject {
		t.Fatalf("agents.yaml changed across round trip:\nfirst:\n%s\nsecond:\n%s", firstProject, got)
	}
	if got := readTestFile(t, filepath.Join(root, filepath.FromSlash(LockFilename))); got != firstLock {
		t.Fatalf("lockfile changed across round trip:\nfirst:\n%s\nsecond:\n%s", firstLock, got)
	}
}

func TestProjectFreshnessValidatesAndRoundTrips(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	state := State{
		Project: Project{SchemaVersion: CurrentSchemaVersion, Freshness: "install"},
		Lock:    Lockfile{SchemaVersion: CurrentSchemaVersion},
	}
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Project.Freshness != "install" {
		t.Fatalf("freshness = %q, want install", loaded.Project.Freshness)
	}

	state.Project.Freshness = "sometimes"
	if err := WriteState(root, state); err == nil || !strings.Contains(err.Error(), "outdated, install, or none") {
		t.Fatalf("WriteState() error = %v, want policy guidance", err)
	}
}

func TestProjectAgentSelectionsValidateAndRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		agents []string
		want   string
	}{
		{name: "unsupported", agents: []string{"windsurf"}, want: "unsupported adapter"},
		{name: "duplicate", agents: []string{"codex", "codex"}, want: "selected more than once"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			err := validateState(Project{SchemaVersion: CurrentSchemaVersion, Agents: test.agents}, Lockfile{SchemaVersion: CurrentSchemaVersion})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("validateState() error = %v, want %q", err, test.want)
			}
		})
	}

	root := t.TempDir()
	state := State{
		Project: Project{SchemaVersion: CurrentSchemaVersion, Agents: []string{"cursor", "claude-code", "codex"}},
		Lock:    Lockfile{SchemaVersion: CurrentSchemaVersion},
	}
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"claude-code", "codex", "cursor"}
	if !reflect.DeepEqual(loaded.Project.Agents, want) {
		t.Fatalf("loaded agents = %#v, want %#v", loaded.Project.Agents, want)
	}
}

func TestLockedReferenceNamesTheVersionAnOperatorReads(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("c", 40)
	tests := []struct {
		name   string
		locked LockedDependency
		want   string
	}{
		{name: "release", locked: LockedDependency{Kind: ResolutionRelease, Tag: "v1.2.3", Commit: commit, PackageVersion: "1.2.3"}, want: "v1.2.3"},
		{name: "commit", locked: LockedDependency{Kind: ResolutionCommit, Commit: commit, PackageVersion: "1.2.3"}, want: commit},
		{name: "vendor", locked: LockedDependency{Kind: ResolutionVendor, PackageVersion: "1.2.3"}, want: "1.2.3"},
		{name: "local", locked: LockedDependency{Kind: ResolutionLocal, Path: "../my-plugin", PackageVersion: "1.2.3"}, want: "local ../my-plugin"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := test.locked.Reference(); got != test.want {
				t.Fatalf("Reference() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestLoadStateRejectsDuplicateSources(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	contents := "schemaVersion: 1\ndependencies:\n  - source: github:owner/plugin\n    requested: latest\n  - source: github:owner/plugin\n    requested: v1.0.0\n"
	if err := os.WriteFile(filepath.Join(root, ProjectFilename), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := LoadState(root)
	if err == nil || !strings.Contains(err.Error(), "declared more than once") {
		t.Fatalf("LoadState() error = %v, want duplicate guidance", err)
	}
}

func TestLoadStateRejectsInvalidDependencySourcesAndLocks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		project []Declaration
		locked  LockedDependency
		want    string
		guide   string
	}{
		{
			name:    "shorthand declaration",
			project: []Declaration{{Source: "owner/plugin", Requested: "latest"}},
			locked: LockedDependency{
				Source: "github:owner/plugin", Requested: "latest", Kind: ResolutionRelease,
				ReleaseID: 1, Tag: "v1.0.0", Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("a", 64),
			},
			want:  `dependencies[0].source: invalid source "owner/plugin"`,
			guide: "use github:owner/repository",
		},
		{
			name:    "shorthand lock",
			project: []Declaration{{Source: "github:owner/plugin", Requested: "latest"}},
			locked: LockedDependency{
				Source: "owner/plugin", Requested: "latest", Kind: ResolutionRelease,
				ReleaseID: 1, Tag: "v1.0.0", Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("a", 64),
			},
			want:  `locked dependencies[0].source: invalid source "owner/plugin"`,
			guide: "use github:owner/repository",
		},
		{
			name: "orphaned",
			locked: LockedDependency{
				Source: "github:owner/plugin", Requested: "latest", Kind: ResolutionRelease,
				ReleaseID: 1, Tag: "v1.0.0", Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("a", 64),
			},
			want:  "not declared",
			guide: "restore the matching declaration",
		},
		{
			name:    "requested mismatch",
			project: []Declaration{{Source: "github:owner/plugin", Requested: "latest"}},
			locked: LockedDependency{
				Source: "github:owner/plugin", Requested: "v1.0.0", Kind: ResolutionRelease,
				ReleaseID: 1, Tag: "v1.0.0", Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("a", 64),
			},
			want:  "agents.yaml requests",
			guide: "acr install",
		},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			projectData, err := yaml.Marshal(Project{SchemaVersion: CurrentSchemaVersion, Dependencies: test.project})
			if err != nil {
				t.Fatal(err)
			}
			lockData, err := yaml.Marshal(Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{test.locked}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ProjectFilename), projectData, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, ".agents"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(LockFilename)), lockData, 0o644); err != nil {
				t.Fatal(err)
			}

			_, err = LoadState(root)
			if err == nil || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), test.guide) || strings.Contains(err.Error(), "delete "+LockFilename) {
				t.Fatalf("LoadState() error = %v, want %q and lock-preserving guidance %q", err, test.want, test.guide)
			}
		})
	}
}

func TestLoadStateRejectsSymlinkedState(t *testing.T) {
	t.Parallel()

	tests := map[string]func(t *testing.T, root string){
		"linked state leaf": func(t *testing.T, root string) {
			target := filepath.Join(root, "target.yaml")
			if err := os.WriteFile(target, []byte("schemaVersion: 1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(root, ProjectFilename)); err != nil {
				t.Fatalf("create symlink on supported platform: %v", err)
			}
		},
		"linked .agents parent": func(t *testing.T, root string) {
			if err := os.Symlink(t.TempDir(), filepath.Join(root, ".agents")); err != nil {
				t.Fatalf("create symlink on supported platform: %v", err)
			}
		},
	}
	for name, link := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			link(t, root)

			_, err := LoadState(root)
			if err == nil || !(strings.Contains(err.Error(), "regular file") || strings.Contains(err.Error(), ".agents")) {
				t.Fatalf("LoadState() error = %v, want symlink refusal guidance", err)
			}
		})
	}
}

func TestWriteFileAtomicNamesRejectedDestination(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.Symlink("target.yaml", filepath.Join(root, ProjectFilename)); err != nil {
		t.Fatalf("create symlink on supported platform: %v", err)
	}
	projectRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer projectRoot.Close()

	err = writeFileAtomic(projectRoot, ProjectFilename, []byte("schemaVersion: 1\n"), 0o644)
	if err == nil || !strings.Contains(err.Error(), ProjectFilename) || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("writeFileAtomic() error = %v, want destination filename and regular-file guidance", err)
	}
}

func TestWriteStateRollsBackBothFilesWhenLockReplacementFails(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	initial := State{
		Project: Project{SchemaVersion: CurrentSchemaVersion, Dependencies: []Declaration{{Source: "github:owner/plugin", Requested: "latest"}}},
		Lock: Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{{
			Source: "github:owner/plugin", Requested: "latest", Kind: ResolutionRelease,
			ReleaseID: 1, Tag: "v1.0.0", Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("a", 64),
		}}},
	}
	if err := WriteState(root, initial); err != nil {
		t.Fatal(err)
	}
	projectBefore := readTestFile(t, filepath.Join(root, ProjectFilename))
	lockBefore := readTestFile(t, filepath.Join(root, filepath.FromSlash(LockFilename)))
	updated := initial
	updated.Project.Dependencies = []Declaration{{Source: "github:owner/plugin", Requested: "v2.0.0"}}
	updated.Lock.Dependencies = []LockedDependency{{
		Source: "github:owner/plugin", Requested: "v2.0.0", Kind: ResolutionRelease,
		ReleaseID: 2, Tag: "v2.0.0", Commit: strings.Repeat("b", 40), PackageVersion: "2.0.0", ContentHash: "sha256:" + strings.Repeat("b", 64),
	}}
	injected := errors.New("injected post-replacement failure")

	err := writeStateWith(root, updated, func(projectRoot *os.Root, filename string, contents []byte, mode os.FileMode) (bool, error) {
		if err := writeFileAtomic(projectRoot, filename, contents, mode); err != nil {
			return false, err
		}
		if filename == LockFilename {
			return true, injected
		}
		return true, nil
	})

	if !errors.Is(err, injected) || !strings.Contains(err.Error(), "both state files were restored") {
		t.Fatalf("writeStateWith() error = %v, want restored-state diagnostic", err)
	}
	if got := readTestFile(t, filepath.Join(root, ProjectFilename)); got != projectBefore {
		t.Fatalf("agents.yaml after rollback:\n%s\nwant:\n%s", got, projectBefore)
	}
	if got := readTestFile(t, filepath.Join(root, filepath.FromSlash(LockFilename))); got != lockBefore {
		t.Fatalf("registry.lock after rollback:\n%s\nwant:\n%s", got, lockBefore)
	}
}

func TestDependencySchemasMatchGoContracts(t *testing.T) {
	t.Parallel()

	projectSchema := compileDependencySchema(t, "agents.schema.json")
	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	project := Project{SchemaVersion: CurrentSchemaVersion, Dependencies: []Declaration{{Source: "github:owner/plugin", Requested: "latest"}}}
	lock := Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{{
		Source: "github:owner/plugin", Requested: "latest", Kind: ResolutionRelease,
		ReleaseID: 1, Tag: "v1.0.0", Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("b", 64),
	}}}

	if err := validateDependencySchema(t, projectSchema, project); err != nil {
		t.Fatalf("agents schema rejected valid project: %v", err)
	}
	if err := validateDependencySchema(t, lockSchema, lock); err != nil {
		t.Fatalf("lock schema rejected valid lock: %v", err)
	}
	lock.Dependencies[0].Commit = "short"
	if err := validateState(project, lock); err == nil {
		t.Fatal("validateState() accepted short lock commit")
	}
	if err := validateDependencySchema(t, lockSchema, lock); err == nil {
		t.Fatal("lock schema accepted short commit")
	}
}

func TestAdapterProjectSchema(t *testing.T) {
	t.Parallel()

	schema := compileDependencySchema(t, "agents.schema.json")
	const lock = "# unchanged lock\nschemaVersion: 2\n"
	for _, adapter := range []struct {
		agents   []string
		yaml     string
		named    string
		required int
	}{
		{[]string{"codex", "antigravity"}, "[codex, antigravity]", "antigravity", 6},
		{[]string{"codex", "grok"}, "[codex, grok]", "grok", 7},
		{[]string{"antigravity", "grok"}, "[antigravity, grok]", "grok", 7},
		{[]string{"codex", "copilot"}, "[codex, copilot]", "copilot", 13},
		{[]string{"codex", "opencode"}, "[codex, opencode]", "opencode", 14},
	} {
		for version := MinimumSchemaVersion; version <= max(grokSchemaVersion, adapter.required); version++ {
			t.Run(adapter.yaml+"/"+strconv.Itoa(version), func(t *testing.T) {
				root := t.TempDir()
				project := "schemaVersion: " + strconv.Itoa(version) + "\nagents: " + adapter.yaml + "\n"
				writeStateFixture(t, root, project, lock)

				state, err := LoadState(root)
				schemaErr := validateDependencySchema(t, schema, Project{SchemaVersion: version, Agents: adapter.agents})
				if version >= adapter.required {
					if err != nil || state.Project.SchemaVersion != adapter.required || state.Lock.SchemaVersion != 2 {
						t.Errorf("LoadState() = %+v, %v; want project version %d and lock version 2", state, err, adapter.required)
					}
					if schemaErr != nil {
						t.Errorf("agents schema rejected version %d: %v", version, schemaErr)
					}
				} else {
					want := "agents.yaml selects " + adapter.named + " under schemaVersion " + strconv.Itoa(version) + "; set schemaVersion " + strconv.Itoa(adapter.required)
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Errorf("LoadState() error = %v; want %q", err, want)
					}
					if schemaErr == nil {
						t.Errorf("agents schema accepted %s under version %d", adapter.named, version)
					}
				}
				if got := readTestFile(t, filepath.Join(root, ProjectFilename)); got != project {
					t.Errorf("LoadState() rewrote agents.yaml: %q", got)
				}
				if got := readTestFile(t, filepath.Join(root, filepath.FromSlash(LockFilename))); got != lock {
					t.Errorf("LoadState() rewrote registry.lock: %q", got)
				}
			})
		}
	}
	t.Run("owner stamps grok and leaves the lock", func(t *testing.T) {
		projectData, lockData, err := MarshalState(State{
			Project: Project{SchemaVersion: BaselineSchemaVersion, Agents: []string{"grok"}},
			Lock:    Lockfile{SchemaVersion: BaselineSchemaVersion},
		})
		if err != nil || !strings.HasPrefix(string(projectData), "schemaVersion: 7\n") || string(lockData) != "schemaVersion: 2\n" {
			t.Fatalf("MarshalState() = %q, %q, %v; want project version 7 and baseline lock", projectData, lockData, err)
		}
	})
	t.Run("owner restamps a project that drops grok", func(t *testing.T) {
		projectData, _, err := MarshalState(State{
			Project: Project{SchemaVersion: grokSchemaVersion, Agents: []string{"codex"}},
			Lock:    Lockfile{SchemaVersion: BaselineSchemaVersion},
		})
		if err != nil || !strings.HasPrefix(string(projectData), "schemaVersion: 2\n") {
			t.Fatalf("MarshalState() = %q, %v; want baseline project version", projectData, err)
		}
	})
	for _, version := range []int{SkillsSHProjectSchemaVersion, TesslProjectSchemaVersion} {
		t.Run("lock rejects project-only version "+strconv.Itoa(version), func(t *testing.T) {
			root := t.TempDir()
			writeStateFixture(t, root, "schemaVersion: 7\nagents: [grok]\n", "schemaVersion: "+strconv.Itoa(version)+"\n")
			_, err := LoadState(root)
			if err == nil || !strings.Contains(err.Error(), "unsupported .agents/registry.lock schemaVersion "+strconv.Itoa(version)) {
				t.Fatalf("LoadState() error = %v; want unsupported lock version", err)
			}
			lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
			if err := validateDependencySchema(t, lockSchema, Lockfile{SchemaVersion: version}); err == nil {
				t.Fatalf("lock schema accepted project-only version %d", version)
			}
		})
	}
}

func TestRealizationHashLockSchemaMatchesRuntime(t *testing.T) {
	t.Parallel()

	schema := compileDependencySchema(t, "registry-lock.schema.json")
	digest := "sha256:" + strings.Repeat("a", 64)
	ledger := map[string]any{"schemaVersion": 1}
	check := func(t *testing.T, lock map[string]any, wantVersion int, wantError string) {
		t.Helper()
		root := t.TempDir()
		lockData, err := yaml.Marshal(lock)
		if err != nil {
			t.Fatal(err)
		}
		writeStateFixture(t, root, "schemaVersion: 2\n", string(lockData))
		state, loadErr := LoadState(root)
		schemaErr := validateDependencySchema(t, schema, lock)
		if wantError != "" {
			if loadErr == nil || !strings.Contains(loadErr.Error(), wantError) || schemaErr == nil {
				t.Fatalf("lock %v: runtime error = %v, schema error = %v; want refusal mentioning %q", lock, loadErr, schemaErr, wantError)
			}
			if wantError == "set schemaVersion 6" && !strings.Contains(diagnostic.AdviceText(loadErr),
				fmt.Sprintf("records realizationHash under schemaVersion %v\nset schemaVersion 6", lock["schemaVersion"])) {
				t.Fatalf("lock recovery advice = %q", diagnostic.AdviceText(loadErr))
			}
			return
		}
		if loadErr != nil || schemaErr != nil || state.Lock.SchemaVersion != wantVersion {
			t.Fatalf("lock %v: runtime error = %v, schema error = %v, in-memory version = %d; want acceptance at version %d", lock, loadErr, schemaErr, state.Lock.SchemaVersion, wantVersion)
		}
		if got := readTestFile(t, filepath.Join(root, LockFilename)); got != string(lockData) {
			t.Fatalf("LoadState() rewrote the lock: %s", got)
		}
	}
	for version := 1; version <= 5; version++ {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			check(t, map[string]any{"schemaVersion": version, "realization": ledger}, 2, "")
			for _, value := range []any{digest, "", nil} {
				check(t, map[string]any{"schemaVersion": version, "realization": ledger, "realizationHash": value}, 0, "set schemaVersion 6")
			}
		})
	}
	t.Run("version 6", func(t *testing.T) {
		check(t, map[string]any{"schemaVersion": 6, "realization": ledger, "realizationHash": digest}, 6, "")
		check(t, map[string]any{"schemaVersion": 6, "realization": ledger}, 2, "")
		check(t, map[string]any{"schemaVersion": 6, "realizationHash": digest}, 0, "requires realization")
		for _, value := range []any{"not-a-digest", "", nil} {
			check(t, map[string]any{"schemaVersion": 6, "realization": ledger, "realizationHash": value}, 0, "invalid .agents/registry.lock realizationHash")
		}
	})
}

func TestRealizationLedgerSchemaMatchesRuntime(t *testing.T) {
	t.Parallel()

	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	ledger := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{{
		Path: ".agent/rules.md", Mode: 0o644, Ownership: realize.OwnershipGenerated,
		OutputHash: "sha256:" + strings.Repeat("a", 64), Excluded: true,
		Entries: []realize.Entry{{
			Source: "github:owner/plugin", ArtifactID: "rule", ArtifactKind: realize.ArtifactFile,
			SourcePath: "rules/source.md", Adapter: "test-adapter", AdapterVersion: "1.0.0",
			ManagedHash: "sha256:" + strings.Repeat("b", 64),
		}},
	}}}
	encoded, err := realize.EncodeLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	lock := Lockfile{SchemaVersion: CurrentSchemaVersion, Realization: encoded}
	if err := validateDependencySchema(t, lockSchema, lock); err != nil {
		t.Fatalf("lock schema rejected valid realization ledger: %v", err)
	}
	if _, err := realize.DecodeLedger(lock.Realization); err != nil {
		t.Fatalf("runtime rejected valid realization ledger: %v", err)
	}

	invalid := mapsClone(lock.Realization)
	targets := invalid["targets"].([]any)
	target := mapsClone(targets[0].(map[string]any))
	target["path"] = "../outside"
	targets[0] = target
	invalid["targets"] = targets
	lock.Realization = invalid
	if _, err := realize.DecodeLedger(lock.Realization); err == nil {
		t.Fatal("runtime accepted traversal realization path")
	}
	if err := validateDependencySchema(t, lockSchema, lock); err == nil {
		t.Fatal("lock schema accepted traversal realization path")
	}
}

func TestLockSchemaRejectsRequestedKindMismatch(t *testing.T) {
	t.Parallel()

	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	base := LockedDependency{
		Source: "github:owner/plugin", Commit: strings.Repeat("a", 40),
		PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("b", 64),
	}
	tests := []struct {
		name       string
		dependency LockedDependency
	}{
		{
			name: "release with commit request",
			dependency: func() LockedDependency {
				dependency := base
				dependency.Requested = "abcdef1"
				dependency.Kind = ResolutionRelease
				dependency.ReleaseID = 1
				dependency.Tag = "abcdef1"
				return dependency
			}(),
		},
		{
			name: "commit with latest request",
			dependency: func() LockedDependency {
				dependency := base
				dependency.Requested = "latest"
				dependency.Kind = ResolutionCommit
				return dependency
			}(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lock := Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{test.dependency}}
			if err := validateDependencySchema(t, lockSchema, lock); err == nil {
				t.Fatalf("lock schema accepted kind %q with requested %q", test.dependency.Kind, test.dependency.Requested)
			}
		})
	}

	validCommit := base
	validCommit.Requested = "abcdef1"
	validCommit.Kind = ResolutionCommit
	lock := Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{validCommit}}
	if err := validateDependencySchema(t, lockSchema, lock); err != nil {
		t.Fatalf("lock schema rejected valid commit request: %v", err)
	}
}

func TestRequestedSchemasMatchRuntimeValidation(t *testing.T) {
	t.Parallel()

	projectSchema := compileDependencySchema(t, "agents.schema.json")
	lockSchema := compileDependencySchema(t, "registry-lock.schema.json")
	tests := []struct {
		requested string
		wantValid bool
	}{
		{requested: "latest", wantValid: true},
		{requested: "v1.0.0", wantValid: true},
		{requested: "release/candidate", wantValid: true},
		{requested: ""},
		{requested: " leading"},
		{requested: "trailing "},
		{requested: "bad..tag"},
		{requested: "bad@tag"},
		{requested: "bad~tag"},
		{requested: "bad^tag"},
		{requested: "bad:tag"},
		{requested: "bad?tag"},
		{requested: "bad*tag"},
		{requested: "bad[tag"},
		{requested: `bad\tag`},
		{requested: ".leading-dot"},
		{requested: "trailing-dot."},
		{requested: "/leading-slash"},
		{requested: "trailing-slash/"},
	}
	for _, test := range tests {
		t.Run(test.requested, func(t *testing.T) {
			project := Project{SchemaVersion: CurrentSchemaVersion, Dependencies: []Declaration{{
				Source: "github:owner/plugin", Requested: test.requested,
			}}}
			projectSchemaValid := validateDependencySchema(t, projectSchema, project) == nil
			runtimeValid := validateRequested(test.requested) == nil
			if projectSchemaValid != runtimeValid || runtimeValid != test.wantValid {
				t.Fatalf("agents requested %q validity: schema=%t runtime=%t want=%t", test.requested, projectSchemaValid, runtimeValid, test.wantValid)
			}

			lock := Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{{
				Source: "github:owner/plugin", Requested: test.requested, Kind: ResolutionRelease,
				ReleaseID: 1, Tag: test.requested, Commit: strings.Repeat("a", 40),
				PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("b", 64),
			}}}
			if test.requested == "latest" {
				lock.Dependencies[0].Tag = "v1.0.0"
			}
			lockSchemaValid := validateDependencySchema(t, lockSchema, lock) == nil
			stateValid := validateState(project, lock) == nil
			if lockSchemaValid != stateValid || stateValid != test.wantValid {
				t.Fatalf("release requested %q validity: schema=%t runtime=%t want=%t", test.requested, lockSchemaValid, stateValid, test.wantValid)
			}
		})
	}
}

func readTestFile(t *testing.T, filename string) string {
	t.Helper()
	contents, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

func compileDependencySchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller() did not return a filename")
	}
	schemaPath := filepath.Join(filepath.Dir(filename), "..", "..", "schemas", name)
	schema, err := jsonschema.NewCompiler().Compile(schemaPath)
	if err != nil {
		t.Fatalf("compile %s: %v", name, err)
	}
	return schema
}

func validateDependencySchema(t *testing.T, schema *jsonschema.Schema, value any) error {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	return schema.Validate(instance)
}

func mapsClone(value map[string]any) map[string]any {
	result := make(map[string]any, len(value))
	for key, item := range value {
		result[key] = item
	}
	return result
}

func TestLoadStateFilesBindsDecodedBytesAndModes(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(map[bool]string{true: "existing", false: "absent"}[exists], func(t *testing.T) {
			project := t.TempDir()
			raw := []byte("# preserved formatting\nschemaVersion: 2\n")
			if exists {
				if err := os.Mkdir(filepath.Join(project, ".agents"), 0o755); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{ProjectFilename, LockFilename} {
					if err := os.WriteFile(filepath.Join(project, name), raw, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			state, files, err := LoadStateFiles(project)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := LoadState(project)
			if err != nil || !reflect.DeepEqual(state, decoded) || len(files) != 2 {
				t.Fatalf("decoded state differs: %v, %#v", err, files)
			}
			for i, name := range []string{ProjectFilename, LockFilename} {
				file := files[i]
				if file.Path != name || file.BeforeExists != exists {
					t.Fatalf("wrong binding: %#v", file)
				}
				if exists && (string(file.BeforeContent) != string(raw) || file.BeforeMode != 0o600) {
					t.Fatalf("binding lost bytes or mode: %#v", file)
				}
				if !exists && (len(file.BeforeContent) != 0 || file.BeforeMode != 0) {
					t.Fatalf("absent binding: %#v", file)
				}
			}
		})
	}
}
