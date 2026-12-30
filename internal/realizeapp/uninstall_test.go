package realizeapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const (
	firstSource  = "github:example/first"
	secondSource = "github:example/second"
)

type fixturePackage struct {
	root     string
	manifest manifest.Manifest
}

// multiPackageLoader answers per declared source, which fixtureLoader cannot
// do, and counts every materialization so an offline claim stays honest.
type multiPackageLoader struct {
	packages map[string]fixturePackage
	failures map[string]error
	calls    int
}

func (loader *multiPackageLoader) MaterializeLocked(_ context.Context, locked dependency.LockedDependency) (dependency.MaterializedPackage, func() error, error) {
	loader.calls++
	if err, failing := loader.failures[locked.Source]; failing {
		return dependency.MaterializedPackage{}, nil, err
	}
	value, known := loader.packages[locked.Source]
	if !known {
		return dependency.MaterializedPackage{}, nil, fmt.Errorf("no fixture package for %s", locked.Source)
	}
	return dependency.MaterializedPackage{Root: value.root, Manifest: value.manifest}, func() error { return nil }, nil
}

// uninstallFixture writes a project declaring one package per source, each
// contributing one always-on rule, without realizing it yet.
func uninstallFixture(t *testing.T, agents []string, sources ...string) (string, *multiPackageLoader, *Application) {
	t.Helper()
	return newUninstallFixture(t, agents, false, sources...)
}

// uninstallFixtureWithHooks adds a session-start hook to every package, so two
// packages contribute entries to one generated-only structured config target
// (.claude/settings.json) as well as to one generated-only host file.
func uninstallFixtureWithHooks(t *testing.T, agents []string, sources ...string) (string, *multiPackageLoader, *Application) {
	t.Helper()
	return newUninstallFixture(t, agents, true, sources...)
}

func newUninstallFixture(t *testing.T, agents []string, hooks bool, sources ...string) (string, *multiPackageLoader, *Application) {
	t.Helper()
	projectRoot := t.TempDir()
	loader := &multiPackageLoader{packages: map[string]fixturePackage{}, failures: map[string]error{}}
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: agents},
		Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
	}
	for index, source := range sources {
		packageRoot := t.TempDir()
		writeFixture(t, filepath.Join(packageRoot, "rules", "guidance.md"), []byte("# Guidance from "+source+"\n"), 0o644)
		artifacts := manifest.Artifacts{
			Rules: []manifest.RuleArtifact{{ID: "guidance", Path: "rules/guidance.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}},
		}
		if hooks {
			writeFixture(t, filepath.Join(packageRoot, "hooks", "session.sh"), []byte("#!/bin/sh\necho "+source+"\n"), 0o755)
			artifacts.Hooks = []manifest.HookArtifact{{ID: "session", Event: manifest.HookSessionStart, Path: "hooks/session.sh"}}
		}
		loader.packages[source] = fixturePackage{root: packageRoot, manifest: manifest.Manifest{Artifacts: artifacts}}
		state.Project.Dependencies = append(state.Project.Dependencies, dependency.Declaration{Source: source, Requested: "latest"})
		state.Lock.Dependencies = append(state.Lock.Dependencies, dependency.LockedDependency{
			Source: source, Requested: "latest", Kind: dependency.ResolutionRelease, ReleaseID: int64(index + 1),
			Tag: "v1." + strconv.Itoa(index) + ".0", Commit: strings.Repeat(string(rune('a'+index)), 40),
			PackageVersion: "1." + strconv.Itoa(index) + ".0", ContentHash: "sha256:" + strings.Repeat(strconv.Itoa(index), 64),
		})
	}
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	return projectRoot, loader, &Application{service: NewService(loader), fallback: cli.UnavailableApplication{}}
}

func realizeProject(t *testing.T, application *Application, projectRoot string) {
	t.Helper()
	stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--json")
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("fixture realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
}

// projectFiles hashes every file except the two dependency state files, which
// an uninstall is expected to rewrite.
func projectFiles(t *testing.T, projectRoot string) map[string]string {
	t.Helper()
	digests := hashProjectTree(t, projectRoot)
	delete(digests, dependency.ProjectFilename)
	delete(digests, dependency.LockFilename)
	return digests
}

func ledgerPaths(ledger realize.Ledger) map[string]struct{} {
	paths := make(map[string]struct{}, len(ledger.Targets))
	for _, target := range ledger.Targets {
		paths[target.Path] = struct{}{}
	}
	return paths
}

// gitExcludeFile is the one path outside the previous ledger an uninstall may
// write; the markers are the block delimiters internal/realize/git.go writes.
const (
	gitExcludeFile     = ".git/info/exclude"
	excludeBeginMarker = "# BEGIN ACR WORKTREE OUTPUTS v1 "
	excludeEndMarker   = "# END ACR WORKTREE OUTPUTS v1 "
)

// seededTimer pins the machine-local freshness record and the bytes it must
// still carry. The record is keyed by project and policy, never by package, so
// an uninstall has no business rewriting it.
type seededTimer struct {
	path    string
	content []byte
}

func freshnessTimer(t *testing.T, stateHome, projectRoot string) seededTimer {
	t.Helper()
	store := freshness.Store{BaseDirectory: stateHome}
	checkedAt := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	if err := store.Write(projectRoot, checkedAt, freshness.PolicyOutdated, freshness.OutcomeOK); err != nil {
		t.Fatal(err)
	}
	statePath, _, err := store.Paths(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	return seededTimer{path: statePath, content: readFile(t, statePath)}
}

func (timer seededTimer) assertUnchanged(t *testing.T) {
	t.Helper()
	if after := readFile(t, timer.path); !bytes.Equal(after, timer.content) {
		t.Fatalf("freshness timer %q = %s, want %s", timer.path, after, timer.content)
	}
}

// initRepository makes the fixture a real initialized repository so the
// planner's Git inspection is live. A fake inspector disables exclusion
// planning entirely, which would hide every .git/info/exclude operation.
func initRepository(t *testing.T, root string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("Git is required for realization integration tests; install Git and ensure it is on PATH: %v", err)
	}
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v: %s", root, err, output)
	}
}

// excludePatterns returns the patterns inside the ACR marker block of
// .git/info/exclude. It fails when the file is missing, because uninstall may
// prune the block's entries and must never remove the file.
func excludePatterns(t *testing.T, projectRoot string) []string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(projectRoot, filepath.FromSlash(gitExcludeFile)))
	if err != nil {
		t.Fatalf("read %s: %v", gitExcludeFile, err)
	}
	body := string(content)
	begin := strings.Index(body, excludeBeginMarker)
	end := strings.Index(body, excludeEndMarker)
	if begin < 0 || end < begin {
		return nil
	}
	patterns := make([]string, 0, 4)
	begin += strings.IndexByte(body[begin:], '\n') + 1
	for _, line := range strings.Split(body[begin:end], "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			patterns = append(patterns, trimmed)
		}
	}
	return patterns
}

func TestUninstallLockOnlyWithoutOutputs(t *testing.T) {
	for _, agents := range [][]string{nil, {"cursor"}} {
		root, _, app := uninstallFixtureWithHooks(t, agents, firstSource)
		stdout, stderr, code := runCLI(t, app, "uninstall", firstSource, "--lock-only", "--project", root)
		if code != 0 || !strings.Contains(stdout, "Removed "+firstSource) || strings.Contains(stdout, "hooks") || strings.Contains(stdout, "acr realize") {
			t.Errorf("agents %v: exit %d: %s %s", agents, code, stdout, stderr)
		}
	}
}

func TestUninstallLockOnlyWarnsAboutHooks(t *testing.T) {
	root, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource)
	realizeProject(t, app, root)
	stdout, stderr, code := runCLI(t, app, "uninstall", firstSource, "--lock-only", "--project", root)
	if code != 0 || !strings.Contains(stdout, "hooks") || !strings.Contains(stdout, "still on disk") ||
		!strings.Contains(stdout, "acr realize --project '"+root+"'") || !strings.Contains(stdout, "to remove") {
		t.Fatalf("uninstall exit %d: %s %s", code, stdout, stderr)
	}
	readFile(t, filepath.Join(root, ".cursor/hooks/acr__example__first__session/session.sh"))
}

// TestUninstallRemovesDeclarationLockHoldAndOutputs asserts the whole
// preserve half of its row, not only the removal half: the agent selection,
// the freshness policy, both files' unknown top-level fields, and the
// machine-local timer keyed by ACR_STATE_HOME all survive byte-identical.
//
// t.Setenv forbids t.Parallel, and the timer lives outside the project by
// design, so it can only be pinned to this test's temporary directory here.
func TestUninstallRemovesDeclarationLockHoldAndOutputs(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("ACR_STATE_HOME", stateHome)

	projectRoot, _, application := uninstallFixture(t, []string{"claude-code", "codex"}, firstSource, secondSource)
	seeded, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	seeded.Project.Freshness = "outdated"
	seeded.Project.Extra = map[string]any{"experimental": map[string]any{"owner": "someone"}}
	seeded.Lock.Extra = map[string]any{"generator": "acr-test"}
	if err := dependency.WriteState(projectRoot, seeded); err != nil {
		t.Fatal(err)
	}
	timer := freshnessTimer(t, stateHome, projectRoot)
	realizeProject(t, application, projectRoot)
	before := projectLedger(t, projectRoot)
	if len(ledgerPaths(before)) == 0 {
		t.Fatal("fixture realized no targets")
	}

	stdout, stderr, exitCode := runCLI(t, application, "uninstall", firstSource, "--project", projectRoot)
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, "Removed "+firstSource+"@v1.0.0") {
		t.Fatalf("uninstall exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}

	state, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != secondSource {
		t.Fatalf("declarations after uninstall = %#v", state.Project.Dependencies)
	}
	if len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Source != secondSource {
		t.Fatalf("lock rows after uninstall = %#v", state.Lock.Dependencies)
	}
	if !reflect.DeepEqual(state.Project.Agents, []string{"claude-code", "codex"}) {
		t.Fatalf("agent selection changed: %#v", state.Project.Agents)
	}
	if state.Project.Freshness != "outdated" {
		t.Fatalf("freshness policy after uninstall = %q, want outdated", state.Project.Freshness)
	}
	if !reflect.DeepEqual(state.Project.Extra, seeded.Project.Extra) {
		t.Fatalf("project Extra after uninstall = %#v, want %#v", state.Project.Extra, seeded.Project.Extra)
	}
	if !reflect.DeepEqual(state.Lock.Extra, seeded.Lock.Extra) {
		t.Fatalf("lock Extra after uninstall = %#v, want %#v", state.Lock.Extra, seeded.Lock.Extra)
	}
	timer.assertUnchanged(t)
	after := projectLedger(t, projectRoot)
	for _, target := range after.Targets {
		for _, entry := range target.Entries {
			if entry.Source == firstSource {
				t.Fatalf("ledger still owns %s in %q", firstSource, target.Path)
			}
		}
	}
	for path := range ledgerPaths(before) {
		if _, kept := ledgerPaths(after)[path]; kept {
			continue
		}
		if _, err := os.Stat(filepath.Join(projectRoot, filepath.FromSlash(path))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dropped target %q survives on disk: %v", path, err)
		}
	}
}

// siblingRows returns the surviving package's declaration and lock row.
func siblingRows(t *testing.T, projectRoot string) (dependency.Declaration, dependency.LockedDependency) {
	t.Helper()
	state, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	var declaration dependency.Declaration
	var locked dependency.LockedDependency
	for _, candidate := range state.Project.Dependencies {
		if candidate.Source == secondSource {
			declaration = candidate
		}
	}
	for _, candidate := range state.Lock.Dependencies {
		if candidate.Source == secondSource {
			locked = candidate
		}
	}
	if declaration.Source != secondSource || locked.Source != secondSource {
		t.Fatalf("%s is not declared and locked: %#v", secondSource, state)
	}
	return declaration, locked
}

// siblingLedgerPaths returns the sorted targets owned solely by the surviving
// package.
func siblingLedgerPaths(t *testing.T, projectRoot string) []string {
	t.Helper()
	var paths []string
	for _, target := range projectLedger(t, projectRoot).Targets {
		owned := len(target.Entries) != 0
		for _, entry := range target.Entries {
			if entry.Source != secondSource {
				owned = false
			}
		}
		if owned {
			paths = append(paths, target.Path)
		}
	}
	sort.Strings(paths)
	return paths
}

func TestUninstallIncompatibleLockedPackagesEitherOrder(t *testing.T) {
	t.Parallel()
	for _, pair := range [][2]string{{firstSource, secondSource}, {secondSource, firstSource}} {
		t.Run(pair[0], func(t *testing.T) {
			project, loader, application := uninstallFixtureWithHooks(t, []string{"codex"}, firstSource, secondSource)
			setOtherUnixOS(loader, firstSource, secondSource)
			ctx := context.Background()
			before := reverifyGuardTree(t, project)
			if _, err := application.service.Run(ctx, project, nil, realize.ModeCheck); err == nil {
				t.Fatal("check accepted an incompatible lock")
			} else {
				var incompatible *manifest.CompatibilityError
				if !errors.As(err, &incompatible) || incompatible.TargetOS != runtime.GOOS {
					t.Fatalf("check = %v, want host incompatibility", err)
				}
			}
			dryRun, err := application.service.Uninstall(ctx, project, pair[0], true)
			if err != nil || !dryRun.Changed || !hasRecoveryNotice(dryRun) {
				t.Fatalf("dry-run = %+v, %v", dryRun, err)
			}
			if !reverifyTreesEqual(before, reverifyGuardTree(t, project)) {
				t.Fatal("check or uninstall dry-run changed the project")
			}
			result, err := application.service.Uninstall(ctx, project, pair[0], false)
			if err != nil || !result.Changed || !hasRecoveryNotice(result) {
				t.Fatalf("uninstall = %+v, %v", result, err)
			}
			state, err := dependency.LoadState(project)
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != pair[1] ||
				len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Source != pair[1] {
				t.Fatalf("uninstall did not settle exactly one dep: %+v", state)
			}
			if len(projectLedger(t, project).Targets) != 0 {
				t.Fatal("uninstall realized a survivor's outputs")
			}
			for _, nativePath := range []string{"AGENTS.md", ".codex"} {
				if _, err := os.Stat(filepath.Join(project, nativePath)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("uninstall created %q: %v", nativePath, err)
				}
			}
			result, err = application.service.Uninstall(ctx, project, pair[1], false)
			if err != nil || !result.Changed {
				t.Fatalf("uninstall last package = %+v, %v", result, err)
			}
			state, err = dependency.LoadState(project)
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Project.Dependencies) != 0 || len(state.Lock.Dependencies) != 0 {
				t.Fatalf("last uninstall did not empty project: %+v", state)
			}
		})
	}
}

func TestUninstallRecoveryKeepsProjectInstructionsForMatchingSource(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("incompatible-survivor cleanup is Unix-only")
	}
	const departingSource = "github:jbaruch/agentic-context-registry"
	const instructions = "# Project instructions\n"
	project, loader, application := uninstallFixture(t, []string{"codex", "claude-code"}, departingSource, secondSource)
	gitFixtureCommand(t, project, "init", "-q")
	sourcePath := filepath.Join(project, "AGENTS.source.md")
	writeFixture(t, sourcePath, []byte(instructions), 0o644)
	realizeProject(t, application, project)
	claudePath := filepath.Join(project, "CLAUDE.md")
	claudeBefore := readFile(t, claudePath)
	if !bytes.Contains(claudeBefore, []byte("@AGENTS.md")) {
		t.Fatalf("fixture CLAUDE.md missing project import: %s", claudeBefore)
	}
	setOtherUnixOS(loader, secondSource)

	result, err := application.service.Uninstall(t.Context(), project, departingSource, false)
	if err != nil || !result.Changed || !hasRecoveryNotice(result) {
		t.Fatalf("uninstall = %+v, %v, want incompatible survivor recovery", result, err)
	}
	if got := string(readFile(t, filepath.Join(project, "AGENTS.md"))); !strings.Contains(got, instructions) ||
		strings.Contains(got, "Guidance from "+departingSource) || !strings.Contains(got, "Guidance from "+secondSource) {
		t.Errorf("AGENTS.md should retain project and survivor guidance only: %s", got)
	}
	if got, err := os.ReadFile(claudePath); err != nil || !bytes.Equal(got, claudeBefore) {
		t.Errorf("CLAUDE.md project import changed: %q, %v", got, err)
	}
	if got := string(readFile(t, sourcePath)); got != instructions {
		t.Errorf("AGENTS.source.md changed: %q", got)
	}
}

func TestUninstallRecoveryRemovesDeletedProjectInstructions(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("incompatible-survivor cleanup is Unix-only")
	}
	const departingSource = "github:jbaruch/agentic-context-registry"
	const instructions = "# Project instructions\n"
	project, loader, application := uninstallFixture(t, []string{"codex", "claude-code"}, departingSource, secondSource)
	gitFixtureCommand(t, project, "init", "-q")
	sourcePath := filepath.Join(project, "AGENTS.source.md")
	writeFixture(t, sourcePath, []byte(instructions), 0o644)
	realizeProject(t, application, project)
	if err := os.Remove(sourcePath); err != nil {
		t.Fatal(err)
	}
	setOtherUnixOS(loader, secondSource)

	result, err := application.service.Uninstall(t.Context(), project, departingSource, false)
	if err != nil || !result.Changed || !hasRecoveryNotice(result) {
		t.Fatalf("uninstall = %+v, %v, want incompatible survivor recovery", result, err)
	}
	if got := string(readFile(t, filepath.Join(project, "AGENTS.md"))); strings.Contains(got, instructions) ||
		strings.Contains(got, "Guidance from "+departingSource) || !strings.Contains(got, "Guidance from "+secondSource) {
		t.Errorf("AGENTS.md should retain only survivor guidance: %s", got)
	}
	if got, err := os.ReadFile(filepath.Join(project, "CLAUDE.md")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("CLAUDE.md should be removed: %q, %v", got, err)
	}
}

func TestUninstallWithIncompatibleSurvivorKeepsRealizedOwnership(t *testing.T) {
	t.Parallel()
	const thirdSource = "github:example/third"
	project, loader, application := uninstallFixtureWithHooks(t, []string{"claude-code", "codex"}, firstSource, secondSource, thirdSource)
	for _, source := range []string{firstSource, secondSource} {
		pkg := loader.packages[source]
		writeFixture(t, filepath.Join(pkg.root, "skills", "review", "SKILL.md"), []byte("---\nname: review\ndescription: Review changes\n---\n"), 0o644)
		pkg.manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "review", Path: "skills/review"}}
		loader.packages[source] = pkg
	}
	state, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.SchemaVersion = dependency.SharedSkillsSchemaVersion
	state.Project.SharedSkills = true
	// Model moving an already-realized checkout across OSes, with a third
	// locked source that has never been realized and must not gain outputs.
	fullState := state
	state.Project.Dependencies = slices.Clone(state.Project.Dependencies[:2])
	state.Lock.Dependencies = slices.Clone(state.Lock.Dependencies[:2])
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	operators := map[string]string{
		"AGENTS.md":             "# Operator rules\n",
		".claude/settings.json": `{"env":{"ACR_TEST":"keep-me"}}`,
		".codex/config.toml":    "model = 'keep-me'\n",
	}
	for path, content := range operators {
		writeFixture(t, filepath.Join(project, path), []byte(content), 0o644)
	}
	realizeProject(t, application, project)
	state, err = dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Dependencies = fullState.Project.Dependencies
	state.Lock.Dependencies = fullState.Lock.Dependencies
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	setOtherUnixOS(loader, firstSource, secondSource)
	previous := projectLedger(t, project)
	before := projectFiles(t, project)
	result, err := application.service.Uninstall(context.Background(), project, firstSource, false)
	if err != nil || !result.Changed || !hasRecoveryNotice(result) {
		t.Fatalf("uninstall = %+v, %v", result, err)
	}
	after := projectFiles(t, project)
	curr := projectLedger(t, project)
	for path := range after {
		if _, exists := before[path]; !exists {
			t.Errorf("removal created %q", path)
		}
	}
	shared, untouched, coordinator := 0, 0, 0
	for _, target := range previous.Targets {
		var retained []realize.Entry
		for _, entry := range target.Entries {
			if entry.Source != firstSource {
				retained = append(retained, entry)
			}
		}
		index := slices.IndexFunc(curr.Targets, func(candidate realize.Target) bool { return candidate.Path == target.Path })
		switch {
		case len(retained) == 0:
			if index >= 0 {
				t.Errorf("removed package still owns %q", target.Path)
			}
			if target.Ownership == realize.OwnershipGenerated {
				if _, exists := after[target.Path]; exists {
					t.Errorf("removed generated file %q still exists", target.Path)
				}
			}
		case len(retained) == len(target.Entries):
			untouched++
			if target.Owner == realize.OwnerCoordinator {
				coordinator++
			}
			if index < 0 || !reflect.DeepEqual(curr.Targets[index], target) || before[target.Path] != after[target.Path] {
				t.Errorf("retained target changed: %q", target.Path)
			}
		default:
			shared++
			if index < 0 || !reflect.DeepEqual(curr.Targets[index].Entries, retained) {
				t.Errorf("co-owned target lost survivor entries: %q", target.Path)
			}
		}
	}
	if shared < 3 || untouched == 0 || coordinator == 0 {
		t.Fatalf("fixture did not exercise Markdown, JSON, TOML and coordinator-owned files: shared=%d untouched=%d coordinator=%d", shared, untouched, coordinator)
	}
	for path, marker := range map[string]string{
		"AGENTS.md":             operators["AGENTS.md"],
		".claude/settings.json": "keep-me",
		".codex/config.toml":    operators[".codex/config.toml"],
	} {
		content := string(readFile(t, filepath.Join(project, path)))
		if !strings.Contains(content, marker) || strings.Contains(content, firstSource) || strings.Contains(content, "acr__example__first__") {
			t.Errorf("unexpected content after removal from %s: %s", path, content)
		}
	}
}

func incompatibleVendorUninstallFixture(t *testing.T) (string, *Application, *multiPackageLoader) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("incompatible-survivor cleanup is Unix-only")
	}
	project, application := vendorUninstallFixture(t)
	sibling, loader, _ := uninstallFixture(t, []string{"codex"}, firstSource)
	state, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	vendorPackage, cleanup, err := dependency.NewResolver(vendorUninstallRemote{}).MaterializeLockedAt(t.Context(), project, state.Lock.Dependencies[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{vendorUninstallSource, firstSource} {
		if source == vendorUninstallSource {
			loader.packages[source] = fixturePackage{root: vendorPackage.Root, manifest: vendorPackage.Manifest}
		}
		pkg := loader.packages[source]
		writeFixture(t, filepath.Join(pkg.root, "skills", "review", "SKILL.md"), []byte("---\nname: review\ndescription: Review changes\n---\n"), 0o644)
		pkg.manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "review", Path: "skills/review"}}
		loader.packages[source] = pkg
	}
	siblingState, err := dependency.LoadState(sibling)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Dependencies = append(state.Project.Dependencies, siblingState.Project.Dependencies...)
	state.Lock.Dependencies = append(state.Lock.Dependencies, siblingState.Lock.Dependencies...)
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	application.service.loader = loader
	rules := filepath.Join(project, "AGENTS.md")
	writeFixture(t, rules, append(readFile(t, rules), []byte("\n# Operator instructions\n")...), 0o640)
	if _, err := application.service.Run(t.Context(), project, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	setOtherUnixOS(loader, firstSource)
	loader.failures[vendorUninstallSource] = errors.New("the removed package must not be materialized")
	return project, application, loader
}

func TestVendorUninstallWithIncompatibleSurvivorRetainsOwnership(t *testing.T) {
	t.Parallel()
	project, application, loader := incompatibleVendorUninstallFixture(t)
	writeFixture(t, filepath.Join(project, ".agents/vendor/example/orphan/rules/guidance.md"), []byte("Hand-edited vendor rule.\n"), 0o600)
	const vendorPath = ".agents/vendor/example/orphan"
	state, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	ledger := projectLedger(t, project)
	before := reverifyGuardTree(t, project)
	calls := loader.calls
	preview, err := application.service.Uninstall(t.Context(), project, vendorUninstallSource, true)
	if err != nil || !preview.Changed || !hasRecoveryNotice(preview) || preview.VendorTreeRemoval == nil || preview.VendorTreeRemoval.Path != vendorPath || preview.VendorTreeRemoval.Files != 3 {
		t.Fatalf("vendor uninstall preview = %+v, %v", preview, err)
	}
	if !reverifyTreesEqual(before, reverifyGuardTree(t, project)) {
		t.Fatal("vendor uninstall preview wrote to the project")
	}
	result, err := application.service.Uninstall(t.Context(), project, vendorUninstallSource, false)
	if err != nil || !result.Changed || !hasRecoveryNotice(result) || loader.calls != calls+2 {
		t.Fatalf("vendor uninstall = %+v, %v, materializations = %d", result, err, loader.calls-calls)
	}
	if _, err := os.Lstat(filepath.Join(project, vendorPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned vendor tree survived uninstall: %v", err)
	}
	pruned, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	wantState, _, err := dependency.PruneDependency(state, vendorUninstallSource)
	if err != nil {
		t.Fatal(err)
	}
	wantState.Lock.Realization = pruned.Lock.Realization
	wantProject, wantLock, err := dependency.MarshalState(wantState)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wantProject, readFile(t, filepath.Join(project, dependency.ProjectFilename))) ||
		!bytes.Equal(wantLock, readFile(t, filepath.Join(project, dependency.LockFilename))) {
		t.Fatal("uninstall changed dependency state beyond the requested dependency and output ledger")
	}
	after := reverifyGuardTree(t, project)
	current := projectLedger(t, project)
	shared, retained, removed := 0, 0, 0
	for _, target := range ledger.Targets {
		want := slices.DeleteFunc(slices.Clone(target.Entries), func(entry realize.Entry) bool { return entry.Source == vendorUninstallSource })
		idx := slices.IndexFunc(current.Targets, func(item realize.Target) bool { return item.Path == target.Path })
		switch {
		case len(want) == 0:
			removed++
			if _, exists := after[target.Path]; exists || idx >= 0 {
				t.Errorf("vendor-only output or ownership survived at %q", target.Path)
			}
		case len(want) == len(target.Entries):
			retained++
			if idx < 0 || !reflect.DeepEqual(target, current.Targets[idx]) || before[target.Path] != after[target.Path] {
				t.Errorf("retained output or ownership changed at %q", target.Path)
			}
		default:
			shared++
			if idx < 0 || !reflect.DeepEqual(want, current.Targets[idx].Entries) {
				t.Errorf("shared output lost survivor ownership at %q", target.Path)
			}
		}
	}
	if shared == 0 || retained == 0 || removed == 0 || len(current.Targets) != shared+retained {
		t.Fatalf("unexpected ownership coverage: shared=%d retained=%d removed=%d remaining=%d", shared, retained, removed, len(current.Targets))
	}
	content := string(readFile(t, filepath.Join(project, "AGENTS.md")))
	if !strings.Contains(content, "# Operator instructions\n") || !strings.Contains(content, "Guidance from "+firstSource) || strings.Contains(content, "Original vendored guidance") {
		t.Fatalf("unexpected shared rule content: %q", content)
	}
}

func TestVendorUninstallWithIncompatibleSurvivorRejectsChangedTreePresence(t *testing.T) {
	const vendorPath = ".agents/vendor/example/orphan"
	for _, test := range []struct {
		name            string
		absentInitially bool
	}{
		{name: "absent-to-present", absentInitially: true},
		{name: "present-to-absent"},
	} {
		t.Run(test.name, func(t *testing.T) {
			project, application, loader := incompatibleVendorUninstallFixture(t)
			live := filepath.Join(project, vendorPath)
			parked := filepath.Join(project, "parked-vendor")
			if test.absentInitially {
				if err := os.Rename(live, parked); err != nil {
					t.Fatal(err)
				}
			}
			var afterChange map[string]string
			application.service.loader = appliedChangingLoader{packageLoader: loader, change: func() {
				from, to := live, parked
				if test.absentInitially {
					from, to = parked, live
				}
				if err := os.Rename(from, to); err != nil {
					t.Fatal(err)
				}
				afterChange = reverifyGuardTree(t, project)
			}}

			_, err := application.service.Uninstall(t.Context(), project, vendorUninstallSource, false)
			want := fmt.Sprintf("vendor tree %q changed after uninstall planning; keep it stable and retry", vendorPath)
			if err == nil || err.Error() != want {
				t.Fatalf("uninstall error = %v, want %q", err, want)
			}
			if !reverifyTreesEqual(afterChange, reverifyGuardTree(t, project)) {
				t.Fatal("refused uninstall changed project paths, modes, or contents")
			}

			application.service.loader = loader
			if _, err := application.service.Uninstall(t.Context(), project, vendorUninstallSource, false); err != nil {
				t.Fatalf("retry with stable vendor tree: %v", err)
			}
		})
	}
}

func TestVendorUninstallWithIncompatibleSurvivorRefusesKnownCleanupFailureBeforeCommit(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not deny cleanup as root")
	}
	project, application, loader := incompatibleVendorUninstallFixture(t)
	readOnly := filepath.Join(project, ".agents/vendor/example/orphan/rules")
	if err := os.Chmod(readOnly, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(readOnly, 0o755); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
	before := reverifyGuardTree(t, project)
	calls := loader.calls
	_, err := application.service.Uninstall(t.Context(), project, vendorUninstallSource, false)
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "restore write and search access") || loader.calls != calls+1 {
		t.Fatalf("cleanup failure = %v, materializations = %d", err, loader.calls-calls)
	}
	after := reverifyGuardTree(t, project)
	if !reverifyTreesEqual(before, after) {
		t.Fatal("cleanup preflight changed state, native outputs, or the vendor tree")
	}
	if err := os.Chmod(readOnly, 0o755); err != nil {
		t.Fatal(err)
	}
	result, err := application.service.Uninstall(t.Context(), project, vendorUninstallSource, false)
	if err != nil || !result.Changed || !hasRecoveryNotice(result) || loader.calls != calls+2 {
		t.Fatalf("retry after restoring permissions = %+v, %v, materializations = %d", result, err, loader.calls-calls)
	}
}

func setOtherUnixOS(loader *multiPackageLoader, sources ...string) {
	other := "darwin"
	if runtime.GOOS == other {
		other = "linux"
	}
	for _, source := range sources {
		pkg := loader.packages[source]
		pkg.manifest.SchemaVersion = manifest.CurrentSchemaVersion
		pkg.manifest.OS = []string{other}
		loader.packages[source] = pkg
	}
}

func hasRecoveryNotice(result UninstallResult) bool {
	return slices.ContainsFunc(result.Notices, func(notice adapter.Notice) bool {
		return notice.Code == "uninstall_retained_incompatible"
	})
}

func TestUninstallIncludeRefusalGuidesRetryBeforeCheck(t *testing.T) {
	t.Parallel()

	projectRoot, _, application := uninstallFixture(t, []string{"codex"}, firstSource, secondSource)
	realizeProject(t, application, projectRoot)
	host := filepath.Join(projectRoot, "AGENTS.md")
	original := readFile(t, host)
	args := []string{"uninstall", firstSource, "--project", projectRoot}
	const invalidDiagnostic = "invalid_include: AGENTS.md:1: include path escapes the project"
	const invalidRepair = "point the invalid import at a regular file inside the project or remove it"
	retryAndCheck := ", then retry the original uninstall command, then run 'acr check --project '" + projectRoot + "''"

	for _, test := range []struct {
		name, imports, diagnostics, repairs string
	}{
		{name: "invalid import", imports: "@../outside.md\n", diagnostics: invalidDiagnostic, repairs: invalidRepair},
		{
			name:        "invalid import and cycle",
			imports:     "@../outside.md\n@AGENTS.md\n",
			diagnostics: "include_cycle: AGENTS.md:2: include cycle: AGENTS.md -> AGENTS.md; " + invalidDiagnostic,
			repairs:     invalidRepair + "; resolve the conflicting managed content",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeFixture(t, host, append([]byte(test.imports), original...), 0o644)
			before := reverifyGuardTree(t, projectRoot)
			wantMessage := "plan shared instruction hosts: " + test.diagnostics + "; " + test.repairs + retryAndCheck
			stdout, stderr, exitCode := runCLI(t, application, args...)
			if exitCode != cli.ExitConflict || stdout != "" || stderr != "acr uninstall: "+strings.ReplaceAll(wantMessage, "; ", "\n")+"\n" {
				t.Errorf("uninstall text refusal exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			stdout, stderr, exitCode = runCLI(t, application, append(args, "--json")...)
			if exitCode != cli.ExitConflict || stdout != "" {
				t.Fatalf("uninstall JSON refusal exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			var envelope map[string]any
			if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
				t.Fatalf("decode JSON refusal: %v", err)
			}
			diagnostic, _ := envelope["error"].(map[string]any)
			if len(envelope) != 3 || envelope["ok"] != false || envelope["command"] != "uninstall" ||
				len(diagnostic) != 2 || diagnostic["code"] != "realization_conflict" || diagnostic["message"] != wantMessage {
				t.Fatalf("unexpected uninstall JSON refusal: %s", stderr)
			}
			if after := reverifyGuardTree(t, projectRoot); !reverifyTreesEqual(before, after) {
				t.Fatal("uninstall refusal changed project bytes or modes")
			}
		})
	}

	writeFixture(t, host, original, 0o644)
	stdout, stderr, exitCode := runCLI(t, application, args...)
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, "Removed "+firstSource) {
		t.Fatalf("uninstall retry exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	state, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != secondSource {
		t.Fatalf("declarations after uninstall retry = %#v, want only %s", state.Project.Dependencies, secondSource)
	}
	stdout, stderr, exitCode = runCLI(t, application, "check", "--project", projectRoot)
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("check after uninstall exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
}

func operationKind(plan realize.Plan, targetPath string) (realize.OperationKind, bool) {
	for _, operation := range plan.Operations {
		if operation.Path == targetPath {
			return operation.Kind, true
		}
	}
	return "", false
}

func TestUninstallCoversEveryLedgerAgentNotOnlyDeclaredAgents(t *testing.T) {
	t.Parallel()

	projectRoot, _, application := uninstallFixture(t, []string{"claude-code", "codex"}, firstSource, secondSource)
	realizeProject(t, application, projectRoot)
	state, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"codex"}
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	claudeOwned := 0
	for _, target := range projectLedger(t, projectRoot).Targets {
		if strings.HasPrefix(target.Path, ".claude/") || target.Path == "CLAUDE.md" {
			claudeOwned++
		}
	}
	if claudeOwned == 0 {
		t.Fatal("fixture recorded no claude-code targets to cover")
	}

	stdout, stderr, exitCode := runCLI(t, application, "uninstall", firstSource, "--project", projectRoot)
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("uninstall exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stdout, "claude-code") {
		t.Fatalf("uninstall did not cover the ledger's claude-code targets: %q", stdout)
	}

	host, err := os.ReadFile(filepath.Join(projectRoot, "CLAUDE.md"))
	if err != nil {
		t.Fatalf("claude-code host removed: %v", err)
	}
	if strings.Contains(string(host), firstSource) || !strings.Contains(string(host), secondSource) {
		t.Fatalf("claude-code host after uninstall = %s", host)
	}
	for _, target := range projectLedger(t, projectRoot).Targets {
		if !strings.HasPrefix(target.Path, ".claude/") && target.Path != "CLAUDE.md" {
			continue
		}
		if _, err := os.Stat(filepath.Join(projectRoot, filepath.FromSlash(target.Path))); err != nil {
			t.Fatalf("covered claude-code target %q is missing: %v", target.Path, err)
		}
		claudeOwned--
	}
	if claudeOwned != 0 {
		t.Fatalf("uninstall dropped %d claude-code target(s) from the ledger", claudeOwned)
	}
}

// TestUninstallOnlyTouchesLedgerAndStatePaths runs in a real initialized
// repository, where Git inspection is live and the planner can emit its
// .git/info/exclude operation. Dependency state is part of the journal, and
// that Git metadata is the sole approved non-state exception to the
// previous-ledger path invariant. Every other path outside the previous ledger
// stays byte-identical.
func TestUninstallOnlyTouchesLedgerAndStatePaths(t *testing.T) {
	t.Parallel()

	// Each package has its own generated hook script, which plans the
	// exclude update.
	projectRoot, _, application := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource, secondSource)
	initRepository(t, projectRoot)
	realizeProject(t, application, projectRoot)
	unmanaged := map[string]string{
		".tessl/RULES.md":                "# Tessl rules\n",
		".agents/vendor/ws/pkg/rules.md": "# Vendored\n",
		"notes/operator.md":              "# Operator notes\n",
	}
	for name, content := range unmanaged {
		writeFixture(t, filepath.Join(projectRoot, filepath.FromSlash(name)), []byte(content), 0o644)
	}
	owned := ledgerPaths(projectLedger(t, projectRoot))
	before := projectFiles(t, projectRoot)

	stdout, stderr, exitCode := runCLI(t, application, "uninstall", firstSource, "--project", projectRoot, "--json")
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("uninstall exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}

	var payload struct {
		Result UninstallResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
		t.Fatalf("decode %q: %v", stdout, err)
	}
	excepted := false
	for _, operation := range payload.Result.Plan.Operations {
		if operation.Path == dependency.ProjectFilename || operation.Path == dependency.LockFilename {
			continue
		}
		if operation.Path == gitExcludeFile {
			excepted = true
			continue
		}
		if _, recorded := owned[operation.Path]; !recorded {
			t.Fatalf("uninstall planned %s on %q outside dependency state and the previous ledger", operation.Kind, operation.Path)
		}
	}
	// The approved exception must be live, not merely tolerated: a fixture that
	// never plans it would let the invariant pass without ever being tested.
	if !excepted {
		t.Fatalf("uninstall planned no %s operation, so the approved exception went untested: %#v", gitExcludeFile, payload.Result.Plan.Operations)
	}
	after := projectFiles(t, projectRoot)
	for name, digest := range before {
		if _, recorded := owned[name]; recorded || name == gitExcludeFile || name == appliedPath {
			continue
		}
		if after[name] != digest {
			t.Fatalf("unmanaged file %q = %q, want %q", name, after[name], digest)
		}
	}
}

// TestUninstallPrunesOnlyTheRemovedTargetFromTheGitExcludeBlock proves the
// approved exception in a real repository: the removed generated-only target
// loses its exclusion pattern, the surviving package keeps its own, the file
// still exists, and nothing outside the marker block changes.
func TestUninstallPrunesOnlyTheRemovedTargetFromTheGitExcludeBlock(t *testing.T) {
	t.Parallel()

	projectRoot, _, application := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource, secondSource)
	initRepository(t, projectRoot)
	excludeFile := filepath.Join(projectRoot, filepath.FromSlash(gitExcludeFile))
	writeFixture(t, excludeFile, []byte("# operator exclusion\nbuild/\n"), 0o644)
	realizeProject(t, application, projectRoot)

	removed := "/.cursor/hooks/acr__example__first__session/session.sh"
	surviving := "/.cursor/hooks/acr__example__second__session/session.sh"
	patternsBefore := excludePatterns(t, projectRoot)
	if !contains(patternsBefore, removed) || !contains(patternsBefore, surviving) {
		t.Fatalf("exclusion block before uninstall = %#v, want both packages' targets", patternsBefore)
	}
	owned := ledgerPaths(projectLedger(t, projectRoot))
	before := projectFiles(t, projectRoot)

	if _, stderr, exitCode := runCLI(t, application, "uninstall", firstSource, "--project", projectRoot); exitCode != cli.ExitSuccess {
		t.Fatalf("uninstall exit = %d, stderr = %q", exitCode, stderr)
	}

	patternsAfter := excludePatterns(t, projectRoot)
	var want []string
	for _, pattern := range patternsBefore {
		if pattern != removed {
			want = append(want, pattern)
		}
	}
	if !reflect.DeepEqual(patternsAfter, want) {
		t.Fatalf("exclusion block after uninstall = %#v, want %#v", patternsAfter, want)
	}
	content, err := os.ReadFile(excludeFile)
	if err != nil {
		t.Fatalf("uninstall removed %s: %v", gitExcludeFile, err)
	}
	if !strings.Contains(string(content), "# operator exclusion\nbuild/\n") {
		t.Fatalf("uninstall rewrote operator exclusions: %s", content)
	}
	after := projectFiles(t, projectRoot)
	for name, digest := range before {
		if _, recorded := owned[name]; recorded || name == gitExcludeFile || name == appliedPath {
			continue
		}
		if after[name] != digest {
			t.Fatalf("path outside the previous ledger %q = %q, want %q", name, after[name], digest)
		}
	}
}

func contains(values []string, value string) bool {
	for _, existing := range values {
		if existing == value {
			return true
		}
	}
	return false
}

func TestUninstallDryRunWritesNothing(t *testing.T) {
	t.Parallel()

	projectRoot, _, application := uninstallFixture(t, []string{"codex"}, firstSource, secondSource)
	realizeProject(t, application, projectRoot)
	before := hashProjectTree(t, projectRoot)

	stdout, stderr, exitCode := runCLI(t, application, "uninstall", firstSource, "--project", projectRoot, "--dry-run")
	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, "Would remove "+firstSource) {
		t.Fatalf("dry-run uninstall exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(before, after) {
		t.Fatalf("dry-run uninstall wrote files:\n before %#v\n after  %#v", before, after)
	}

	if _, stderr, exitCode := runCLI(t, application, "uninstall", firstSource, "--project", projectRoot); exitCode != cli.ExitSuccess {
		t.Fatalf("uninstall after dry run exit = %d, stderr = %q", exitCode, stderr)
	}
	state, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != secondSource {
		t.Fatalf("declarations after the applied uninstall = %#v", state.Project.Dependencies)
	}
}

func TestUninstallWithoutRemainingPackagesMakesNoNetworkCall(t *testing.T) {
	t.Parallel()

	projectRoot, loader, application := uninstallFixture(t, []string{"codex"}, firstSource)
	realizeProject(t, application, projectRoot)
	loader.calls = 0
	loader.failures[firstSource] = errors.New("remote must not be reached")

	if _, stderr, exitCode := runCLI(t, application, "uninstall", firstSource, "--project", projectRoot); exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("last-dependency uninstall exit = %d, stderr = %q", exitCode, stderr)
	}
	if loader.calls != 0 {
		t.Fatalf("last-dependency uninstall materialized %d package(s), want 0", loader.calls)
	}
	state, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Project.Dependencies) != 0 || len(state.Lock.Dependencies) != 0 {
		t.Fatalf("state after the last uninstall = %#v", state)
	}
}

func TestUninstallRefusesAnUndeclaredSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		source         string
		wantCode       string
		wantDiagnostic string
	}{
		{name: "never declared", source: "github:owner/missing", wantCode: cli.CodeDependencyNotDeclared, wantDiagnostic: "acr list"},
		{name: "undeclared vendor source", source: "vendor:workspace/package", wantCode: cli.CodeDependencyNotDeclared, wantDiagnostic: "acr list"},
		{name: "uppercase owner", source: "github:Owner/plugin", wantCode: "usage", wantDiagnostic: "github:owner/repository"},
		{name: "bare repository", source: "owner/plugin", wantCode: cli.CodeDependencyNotDeclared, wantDiagnostic: "acr list"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			projectRoot, loader, application := uninstallFixture(t, []string{"codex"}, firstSource)
			before := hashProjectTree(t, projectRoot)

			stdout, stderr, exitCode := runCLI(t, application, "uninstall", test.source, "--project", projectRoot, "--json")

			if exitCode != cli.ExitUsage || stdout != "" {
				t.Fatalf("uninstall %s exit = %d, stdout = %q, stderr = %q", test.source, exitCode, stdout, stderr)
			}
			if !strings.Contains(stderr, `"code":"`+test.wantCode+`"`) || !strings.Contains(stderr, test.wantDiagnostic) {
				t.Fatalf("uninstall %s stderr = %q, want %q and %q", test.source, stderr, test.wantCode, test.wantDiagnostic)
			}
			if loader.calls != 0 {
				t.Fatalf("refused uninstall materialized %d package(s), want 0", loader.calls)
			}
			if after := hashProjectTree(t, projectRoot); !reflect.DeepEqual(before, after) {
				t.Fatalf("refused uninstall wrote files:\n before %#v\n after  %#v", before, after)
			}
		})
	}
}

func TestUninstallJSONEnvelope(t *testing.T) {
	t.Parallel()

	for _, dryRun := range []bool{true, false} {
		dryRun := dryRun
		t.Run(fmt.Sprintf("dryRun=%t", dryRun), func(t *testing.T) {
			t.Parallel()

			projectRoot, _, application := uninstallFixture(t, []string{"codex"}, firstSource, secondSource)
			realizeProject(t, application, projectRoot)
			args := []string{"uninstall", firstSource, "--project", projectRoot, "--json"}
			if dryRun {
				args = append(args, "--dry-run")
			}

			stdout, stderr, exitCode := runCLI(t, application, args...)

			if exitCode != cli.ExitSuccess || stderr != "" {
				t.Fatalf("uninstall exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			var envelope struct {
				OK      bool            `json:"ok"`
				Command string          `json:"command"`
				Result  UninstallResult `json:"result"`
			}
			if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
				t.Fatalf("decode %q: %v", stdout, err)
			}
			if !envelope.OK || envelope.Command != "uninstall" || !envelope.Result.Changed {
				t.Fatalf("uninstall envelope = %#v", envelope)
			}
			if envelope.Result.Source != firstSource || envelope.Result.Removed == nil || envelope.Result.Removed.Tag != "v1.0.0" {
				t.Fatalf("uninstall result = %#v", envelope.Result)
			}
			if !reflect.DeepEqual(envelope.Result.Agents, []string{"codex"}) {
				t.Fatalf("covered agents = %#v", envelope.Result.Agents)
			}
			if len(envelope.Result.Plan.Operations) == 0 {
				t.Fatalf("uninstall plan carries no operations: %#v", envelope.Result.Plan)
			}
			if strings.Contains(stdout, "Guidance from") {
				t.Fatalf("uninstall envelope leaked rendered file bodies: %q", stdout)
			}
		})
	}
}

func TestUninstallDropsTheRollbackHoldAndItsResumeBarrier(t *testing.T) {
	t.Parallel()

	projectRoot, loader, application := uninstallFixture(t, []string{"codex"}, firstSource, secondSource)
	state, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatal(err)
	}
	index := -1
	for position, declaration := range state.Project.Dependencies {
		if declaration.Source == firstSource {
			index = position
		}
	}
	if index < 0 || state.Lock.Dependencies[index].Source != firstSource {
		t.Fatalf("fixture does not declare %s at a matching lock row: %#v", firstSource, state)
	}
	state.Project.Dependencies[index].Hold = &dependency.Hold{Pin: "v1.0.0", Rejected: "v2.0.0"}
	state.Lock.Dependencies[index].Hold = &dependency.LockHold{RejectedTag: "v2.0.0"}
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	realizeProject(t, application, projectRoot)

	if _, stderr, exitCode := runCLI(t, application, "uninstall", firstSource, "--project", projectRoot); exitCode != cli.ExitSuccess {
		t.Fatalf("held uninstall exit = %d, stderr = %q", exitCode, stderr)
	}

	loaded, err := dependency.LoadState(projectRoot)
	if err != nil {
		t.Fatalf("pruned state does not validate: %v", err)
	}
	for _, declaration := range loaded.Project.Dependencies {
		if declaration.Source == firstSource || declaration.Hold != nil {
			t.Fatalf("hold survived the uninstall: %#v", declaration)
		}
	}
	for _, locked := range loaded.Lock.Dependencies {
		if locked.Source == firstSource || locked.Hold != nil {
			t.Fatalf("lock hold survived the uninstall: %#v", locked)
		}
	}
	resume := &Application{service: NewService(loader), fallback: dependency.NewApplication(&noRemote{})}
	stdout, stderr, exitCode := runCLI(t, resume, "resume", firstSource, "--project", projectRoot, "--json")
	if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, `"code":"`+cli.CodeDependencyNotDeclared+`"`) {
		t.Fatalf("resume after uninstall exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
}

// noRemote fails every GitHub call so a refusal that must precede the network
// cannot pass by reaching it.
type noRemote struct{}

func (noRemote) LatestRelease(context.Context, dependency.Repository) (dependency.Release, error) {
	return dependency.Release{}, errors.New("remote must not be called")
}

func (noRemote) ReleaseByTag(context.Context, dependency.Repository, string) (dependency.Release, error) {
	return dependency.Release{}, errors.New("remote must not be called")
}

func (noRemote) ResolveCommit(context.Context, dependency.Repository, string) (string, error) {
	return "", errors.New("remote must not be called")
}

func (noRemote) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	return nil, errors.New("remote must not be called")
}

func (noRemote) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	return nil, errors.New("remote must not be called")
}

func TestUninstallReportsSharedEdits(t *testing.T) {
	t.Parallel()
	project, _, app := uninstallFixtureWithHooks(t, []string{"claude-code"}, firstSource, secondSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	out, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != 0 {
		t.Fatal(stderr)
	}
	for _, line := range []string{"Edited CLAUDE.md", "Edited .claude/settings.json"} {
		if !slices.Contains(strings.Split(strings.TrimSpace(out), "\n"), line) {
			t.Errorf("missing %q in %s", line, out)
		}
	}
	config := string(readProjectFile(t, project, ".claude/settings.json"))
	if strings.Contains(config, "acr__example__first__session") || !strings.Contains(config, "acr__example__second__session") {
		t.Fatal(config)
	}
}

func TestUninstallMissingOwnershipSummary(t *testing.T) {
	t.Parallel()
	project, _, app := uninstallFixtureWithHooks(t, []string{"claude-code"}, firstSource)
	realizeProject(t, app, project)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	for _, preview := range []bool{true, false} {
		args := []string{"uninstall", firstSource, "--project", project}
		create := "Created "
		if preview {
			args = append(args, "--dry-run")
			create = "Would create "
		}
		stdout, stderr, code := runCLI(t, app, args...)
		if code != cli.ExitSuccess || !strings.Contains(stdout, "no prior ownership record") ||
			!slices.Contains(strings.Split(stdout, "\n"), create+dependency.LockFilename) {
			t.Fatalf("uninstall exit %d: %s%s", code, stdout, stderr)
		}
		requireExists(t, project, !preview, dependency.LockFilename)
	}
}

func TestUninstallPlanReceipt(t *testing.T) {
	for _, tc := range []struct {
		agent, root string
	}{
		{"claude-code", ".claude"}, {"codex", ".codex"}, {"cursor", ".cursor"},
		{"antigravity", ".agents"}, {"grok", ".grok"}, {"copilot", ".github"},
	} {
		for _, scenario := range []string{"tracked descriptor", "tracked template", "absent tree"} {
			t.Run(tc.agent+"/"+scenario, func(t *testing.T) {
				agents := []string{tc.agent}
				if tc.agent == "claude-code" {
					agents = append(agents, "codex")
				}
				project, loader, service := sharedSkillFixture(t, agents, tc.agent == "antigravity", firstSource)
				const guide = "docs/skills/guide.md"
				const owner = "Owner notes.\n"
				for _, host := range []string{"CLAUDE.md", "AGENTS.md"} {
					writeFixture(t, filepath.Join(project, host), []byte("@"+guide+"\n"), 0644)
				}
				writeFixture(t, filepath.Join(project, guide), []byte(owner), 0644)
				pkg := loader.packages[firstSource]
				pkg.manifest.Artifacts.Rules = []manifest.RuleArtifact{{ID: "guide", Path: "guide.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}}
				loader.packages[firstSource] = pkg
				writeFixture(t, filepath.Join(pkg.root, "guide.md"), []byte("Release guidance.\n"), 0644)
				const template = "assets/template/SKILL.md"
				for path, name := range map[string]string{"SKILL.md": "skill0", template: "starter-template"} {
					writeFixture(t, filepath.Join(pkg.root, "skills/skill0", path), []byte("---\nname: "+name+"\ndescription: Example skill.\n---\nRead references/notes.md.\n"), 0644)
				}
				setFreshnessPolicy(t, project, "none")
				app := &Application{service: service}
				initRepository(t, project)
				realizeProject(t, app, project)
				if tc.agent == "claude-code" && string(readProjectFile(t, project, guide)) == owner {
					t.Fatal("fixture did not install the rule in the imported guide")
				}
				const tree = "/skills/acr__example__first__skill0"
				kept := tc.root + tree + "/SKILL.md"
				if scenario == "absent tree" {
					for _, target := range loadLedger(t, project).Targets {
						if strings.Contains(target.Path, tree+"/") {
							if err := os.Remove(filepath.Join(project, target.Path)); err != nil {
								t.Fatal(err)
							}
						}
					}
					kept = ""
				} else {
					if scenario == "tracked template" {
						kept = tc.root + tree + "/" + template
					}
					gitFixtureCommand(t, project, "add", "-f", "--", kept)
				}
				snapshot := func() map[string]string {
					files := hashProjectTree(t, project)
					files[".git/info/exclude"] = string(readProjectFile(t, project, ".git/info/exclude"))
					return files
				}
				before := snapshot()
				args := []string{"uninstall", firstSource, "--project", project}
				preview, stderr, code := runCLI(t, app, append(args, "--dry-run")...)
				if code != 0 || !reflect.DeepEqual(before, snapshot()) {
					t.Fatalf("preview exit %d or changed files: %s", code, stderr)
				}
				applied, stderr, code := runCLI(t, app, args...)
				if code != 0 {
					t.Fatal(stderr)
				}
				after := snapshot()
				if string(readProjectFile(t, project, guide)) != owner || (kept != "" && before[kept] != after[kept]) {
					t.Fatal("uninstall changed retained content")
				}
				// The public plan omits the checkout-local applied receipt.
				delete(before, appliedPath)
				delete(after, appliedPath)
				lines := []string{"Removed " + firstSource + "@v1.0.0.", "Agents: " + strings.Join(agents, ", ")}
				for path, original := range before {
					switch updated, exists := after[path]; {
					case !exists:
						lines = append(lines, "Deleted "+path)
					case updated != original:
						line := "Edited " + path
						if path == guide || path == "AGENTS.md" || path == "CLAUDE.md" {
							line += " (package content removed, rest kept)"
						}
						lines = append(lines, line)
					case path == kept:
						lines = append(lines, "Kept "+path+" (Git tracks it, ACR stops managing it)")
					}
				}
				sort.Strings(lines)
				past := strings.NewReplacer("Would delete ", "Deleted ", "Would edit ", "Edited ", "Would keep ", "Kept ", "Would remove ", "Removed ")
				for _, receipt := range []string{past.Replace(preview), applied} {
					got := strings.Split(strings.TrimSpace(receipt), "\n")
					sort.Strings(got)
					if !slices.Equal(got, lines) {
						t.Errorf("receipt %q, want %q", got, lines)
					}
				}
			})
		}
	}
}

// Preserve operations can also describe an adapter leaving an absent path alone.
func TestUninstallExplicitPreserve(t *testing.T) {
	result := UninstallResult{Source: firstSource, Plan: realize.Plan{Operations: []realize.Operation{
		{Kind: realize.OperationPreserve, Path: "local.md", BeforeHash: "observed", Reason: "adapter explicitly preserved the current target"},
		{Kind: realize.OperationPreserve, Path: "absent.md", Reason: "adapter explicitly preserved the current target"},
		{Kind: realize.OperationRemove, Path: "tracked.md", BeforeHash: "old", AfterHash: "new", Reason: "remove managed content while retaining a tracked target"},
		{Kind: realize.OperationRemove, Path: "added.md", BeforeHash: "old", AfterHash: "new", Reason: "remove managed entries while retaining newly added unmanaged content"},
	}}}
	for _, preview := range []bool{true, false} {
		out := uninstallMessage(result, ".", preview, false)
		verb := "Kept"
		if preview {
			verb = "Would keep"
		}
		if !strings.Contains(out, verb+" local.md (agent leaves this file as is)") ||
			!strings.Contains(out, "tracked.md (package content removed, Git-tracked file kept)") ||
			!strings.Contains(out, "added.md (package content removed, your additions kept)") || strings.Contains(out, "absent.md") {
			t.Fatalf("preview=%t: %s", preview, out)
		}
	}
}

func TestUninstallVendorReceipt(t *testing.T) {
	project, app := vendorUninstallFixture(t)
	const tree = ".agents/vendor/example/orphan/"
	writeFixture(t, filepath.Join(project, tree, "owner-notes.md"), []byte("owner notes\n"), 0o644)
	for _, preview := range []bool{true, false} {
		args := []string{"uninstall", vendorUninstallSource, "--project", project}
		verb := "Deleted "
		if preview {
			args = append(args, "--dry-run")
			verb = "Would delete "
		}
		out, stderr, code := runCLI(t, app, args...)
		if code != 0 {
			t.Fatal(stderr)
		}
		for _, path := range []string{"owner-notes.md", "rules/guidance.md", ".tessl-plugin/plugin.json"} {
			if !slices.Contains(strings.Split(out, "\n"), verb+tree+path) {
				t.Errorf("missing %s in %s", path, out)
			}
			requireExists(t, project, preview, tree+path)
		}
	}
}

func TestUninstallWithoutAgentsReceipt(t *testing.T) {
	project, _, app := uninstallFixture(t, nil, firstSource)
	before := hashProjectTree(t, project)
	for _, preview := range []bool{true, false} {
		args := []string{"uninstall", firstSource, "--project", project}
		verb := "Edited "
		if preview {
			args = append(args, "--dry-run")
			verb = "Would edit "
		}
		out, stderr, code := runCLI(t, app, args...)
		if code != 0 {
			t.Fatal(stderr)
		}
		after := hashProjectTree(t, project)
		for _, path := range []string{dependency.ProjectFilename, dependency.LockFilename} {
			if !slices.Contains(strings.Split(out, "\n"), verb+path) || (before[path] == after[path]) != preview {
				t.Errorf("preview=%t: receipt disagrees with %s: %s", preview, path, out)
			}
		}
	}
}

func TestUninstallEditedDescriptorJSON(t *testing.T) {
	project, _, service := sharedSkillFixture(t, []string{"codex"}, false, firstSource)
	app := &Application{service: service}
	realizeProject(t, app, project)
	const path = ".codex/skills/acr__example__first__skill0/SKILL.md"
	writeFixture(t, filepath.Join(project, path), []byte("local edit\n"), 0o644)
	before := hashProjectTree(t, project)
	_, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project, "--json")
	var envelope struct {
		Error struct{ Code, Message string }
	}
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil || code != cli.ExitConflict ||
		envelope.Error.Code != "realization_conflict" || !strings.Contains(envelope.Error.Message, path) ||
		!strings.HasSuffix(envelope.Error.Message, "; resolve the conflicting managed content, then retry the command") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !reflect.DeepEqual(before, hashProjectTree(t, project)) {
		t.Fatal("descriptor conflict changed the checkout")
	}
}

func TestUninstallRestoredExclusionPreview(t *testing.T) {
	project, _, service := sharedSkillFixture(t, []string{"codex"}, false, firstSource)
	app := &Application{service: service}
	initRepository(t, project)
	setFreshnessPolicy(t, project, "none")
	realizeProject(t, app, project)
	copyRoot := t.TempDir()
	if err := os.CopyFS(copyRoot, os.DirFS(project)); err != nil {
		t.Fatal(err)
	}
	const exclude = gitExcludeFile
	before := readProjectFile(t, copyRoot, exclude)
	args := []string{"uninstall", firstSource, "--project", copyRoot}
	machine, stderr, code := runCLI(t, app, append(args, "--dry-run", "--json")...)
	if code != 0 || strings.Contains(machine, exclude) {
		t.Fatalf("changed JSON preview: %s%s", machine, stderr)
	}
	preview, stderr, code := runCLI(t, app, append(args, "--dry-run")...)
	if code != 0 || !bytes.Equal(before, readProjectFile(t, copyRoot, exclude)) {
		t.Fatalf("preview exit %d or wrote Git exclusions: %s", code, stderr)
	}
	applied, stderr, code := runCLI(t, app, args...)
	if code != 0 || bytes.Equal(before, readProjectFile(t, copyRoot, exclude)) ||
		!strings.Contains(applied, "Edited "+exclude) || !strings.Contains(preview, "Would edit "+exclude) {
		t.Fatalf("preview %s, apply %s%s", preview, applied, stderr)
	}
}

func TestUninstallUnchangedImportedRule(t *testing.T) {
	project, loader, service := sharedSkillFixture(t, []string{"codex"}, false, firstSource, secondSource)
	const guide = "docs/skills/guide.md"
	writeFixture(t, filepath.Join(project, "AGENTS.md"), []byte("@"+guide+"\n"), 0644)
	writeFixture(t, filepath.Join(project, guide), []byte("Owner notes.\n"), 0644)
	pkg := loader.packages[firstSource]
	pkg.manifest.Artifacts.Rules = []manifest.RuleArtifact{{ID: "guide", Path: "guide.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}}
	loader.packages[firstSource] = pkg
	writeFixture(t, filepath.Join(pkg.root, "guide.md"), []byte("Release guidance.\n"), 0644)
	app := &Application{service: service}
	realizeProject(t, app, project)
	before := append(readProjectFile(t, project, guide), []byte("New notes.\n")...)
	writeFixture(t, filepath.Join(project, guide), before, 0644)
	if !bytes.Contains(before, []byte("Release guidance.")) {
		t.Fatal("missing managed rule")
	}
	for _, preview := range []bool{true, false} {
		args := []string{"uninstall", secondSource, "--project", project}
		if preview {
			args = append(args, "--dry-run")
		}
		out, stderr, code := runCLI(t, app, args...)
		if code != 0 || !bytes.Equal(before, readProjectFile(t, project, guide)) || strings.Contains(out, "edit "+guide) || strings.Contains(out, "Edited "+guide) {
			t.Errorf("exit %d: %s%s", code, out, stderr)
		}
	}
}
