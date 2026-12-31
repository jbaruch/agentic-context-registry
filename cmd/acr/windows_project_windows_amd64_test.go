package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// The publisher hash covers the manifest and rule with normalized 0644 modes.
const windowsProjectPublisherHash = "sha256:c546560a056bfe63b9c045097fb782b59832d1d472947312d53a3e785feac29a"

func TestWindowsNativeCodexProjectRoundTrip(t *testing.T) {
	const crashRoot = "ACR_TEST_WINDOWS_RECOVERY_ROOT"
	if root := os.Getenv(crashRoot); root != "" {
		interruptWindowsProjectState(t, root)
		return
	}
	remote, source, _, _, _ := windowsProjectPackages(t)
	t.Run("install realizes", func(t *testing.T) {
		root := windowsProjectCheckout(t, "codex")
		runWindowsProject(t, root, remote, 0, "install", source+"@v1.0.0")
		if rendered, err := os.ReadFile(filepath.Join(root, "AGENTS.md")); err != nil || !bytes.Contains(rendered, []byte("Windows fixture rule.")) {
			t.Fatalf("install did not realize the package: %q, %v", rendered, err)
		}
		before := snapshotProjectTree(t, root)
		runWindowsProject(t, root, remote, 0, "check")
		assertTreeUnchanged(t, before, root, "check after a realizing install")
	})
	t.Run("interrupted state recovery", func(t *testing.T) {
		root := windowsProjectCheckout(t, "codex")
		runWindowsProject(t, root, remote, 0, "install", source+"@v1.0.0", "--lock-only")
		projectPath := filepath.Join(root, dependency.ProjectFilename)
		original, err := os.ReadFile(projectPath)
		if err != nil {
			t.Fatal(err)
		}
		crash := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWindowsNativeCodexProjectRoundTrip$")
		crash.Env = append(crash.Environ(), crashRoot+"="+root)
		var exited *exec.ExitError
		if out, err := crash.CombinedOutput(); !errors.As(err, &exited) || exited.ExitCode() != windowsRecoveryCrashExit {
			t.Fatalf("state writer did not exit after publishing its edit: %v\n%s", err, out)
		}
		if got, err := os.ReadFile(projectPath); err != nil || string(got) != windowsRecoveryAfterState {
			t.Fatalf("interrupted project did not contain the journaled after-state: %q, %v", got, err)
		}
		before := snapshotProjectTree(t, root)
		for _, args := range [][]string{{"check"}, {"realize", "--dry-run"}} {
			failure := journeyError(t, runWindowsProject(t, root, remote, cli.ExitOperational, args...))
			if failure["code"] != cli.CodePendingTransaction {
				t.Fatalf("%v did not report the pending journal: %v", args, failure)
			}
			assertTreeUnchanged(t, before, root, strings.Join(args, " "))
		}
		windowsProjectWrite(t, projectPath, "# Concurrent user edit\n")
		conflicted := snapshotProjectTree(t, root)
		failure := journeyError(t, runWindowsProject(t, root, remote, cli.ExitOperational, "realize"))
		if failure["code"] != cli.CodeRecoveryConflict {
			t.Fatalf("realize did not refuse the conflicting edit: %v", failure)
		}
		assertTreeUnchanged(t, conflicted, root, "recovery conflict")

		windowsProjectWrite(t, projectPath, windowsRecoveryAfterState)
		runWindowsProject(t, root, remote, 0, "realize")
		if got, err := os.ReadFile(projectPath); err != nil || !bytes.Equal(got, original) {
			t.Fatalf("realize did not restore the project state: %q, %v", got, err)
		}
		if rendered, err := os.ReadFile(filepath.Join(root, "AGENTS.md")); err != nil || !bytes.Contains(rendered, []byte("Windows fixture rule.")) {
			t.Fatalf("realize did not render the package from the recovered state: %q, %v", rendered, err)
		}
		runWindowsProject(t, root, remote, 0, "check")
	})
	for _, userContent := range []string{"", "# My instructions\r\n\r\nKeep this exactly.\r\n"} {
		name := "generated"
		if userContent != "" {
			name = "shared CRLF"
		}
		t.Run(name, func(t *testing.T) {
			root := windowsProjectCheckout(t, "codex")
			instructions := filepath.Join(root, "AGENTS.md")
			if userContent != "" {
				windowsProjectWrite(t, instructions, userContent)
			}
			config := filepath.Join(root, ".codex", "config.toml")
			if err := os.Mkdir(filepath.Dir(config), 0o755); err != nil {
				t.Fatal(err)
			}
			windowsProjectWrite(t, config, "model = \"untouched\"\r\n")

			before := snapshotProjectTree(t, root)
			runWindowsProject(t, root, remote, 0, "install", source+"@v1.0.0", "--dry-run")
			assertTreeUnchanged(t, before, root, "install dry run")
			runWindowsProject(t, root, remote, 0, "install", source+"@v1.0.0", "--lock-only")
			installed, _, err := dependency.LoadStateFiles(root)
			if err != nil || len(installed.Lock.Dependencies) != 1 || installed.Lock.Dependencies[0].ContentHash != windowsProjectPublisherHash {
				t.Fatalf("installed lock does not match the publisher fixture: %+v, %v", installed.Lock.Dependencies, err)
			}
			before = snapshotProjectTree(t, root)
			if stderr := runWindowsProject(t, root, remote, cli.ExitChanges, "check"); !strings.Contains(stderr, "realization_changes") {
				t.Fatalf("check diagnostic = %s", stderr)
			}
			assertTreeUnchanged(t, before, root, "check before realization")
			runWindowsProject(t, root, remote, 0, "realize")
			rendered, err := os.ReadFile(instructions)
			if err != nil || !bytes.Contains(rendered, []byte("Windows fixture rule.")) {
				t.Fatalf("realized rule = %q, %v", rendered, err)
			}
			if userContent != "" && !bytes.HasPrefix(rendered, []byte(userContent)) {
				t.Fatalf("realize changed user-owned CRLF bytes: %q", rendered)
			}
			before = snapshotProjectTree(t, root)
			runWindowsProject(t, root, remote, 0, "check")
			runWindowsProject(t, root, remote, 0, "realize")
			assertTreeUnchanged(t, before, root, "converged check and realize")

			runWindowsProject(t, root, remote, 0, "uninstall", source, "--dry-run")
			assertTreeUnchanged(t, before, root, "uninstall dry run")
			runWindowsProject(t, root, remote, 0, "uninstall", source)
			left, err := os.ReadFile(instructions)
			if userContent == "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("generated instructions after uninstall = %q, %v", left, err)
				}
			} else if err != nil || string(left) != userContent {
				t.Fatalf("shared instructions after uninstall = %q, %v", left, err)
			}
			data, err := os.ReadFile(config)
			if err != nil || string(data) != "model = \"untouched\"\r\n" {
				t.Fatalf("unmanaged Codex config = %q, %v", data, err)
			}
			state, _, err := dependency.LoadStateFiles(root)
			if err != nil || len(state.Project.Dependencies) != 0 || len(state.Lock.Dependencies) != 0 {
				t.Fatalf("dependency state after uninstall = %+v, %v", state, err)
			}
			runWindowsProject(t, root, remote, 0, "check")
		})
	}
}

const (
	windowsRecoveryAfterState = "schemaVersion: [interrupted\n"
	windowsRecoveryCrashExit  = 85
)

func interruptWindowsProjectState(t *testing.T, root string) {
	t.Helper()
	name := filepath.Join(root, dependency.ProjectFilename)
	before, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	mode := uint32(info.Mode().Perm())
	err = realize.ApplyFileTransactionWithHooks(root, []realize.FileTransactionEdit{{
		Path: dependency.ProjectFilename, Operation: "splice", Before: before, BeforeMode: mode,
		After: []byte(windowsRecoveryAfterState), AfterMode: mode,
	}}, nil, realize.FileTransactionHooks{AfterEdit: func(int, realize.FileTransactionEdit) error {
		// Exit without running rollback or claim-release defers.
		os.Exit(windowsRecoveryCrashExit)
		return nil
	}})
	t.Fatalf("state writer returned instead of interrupting: %v", err)
}

// This exercises the CLI lifecycle on native Windows. The adapter fixtures
// separately exercise PowerShell and translation without a live Codex session.
func TestWindowsNativeCodexHookProjectRoundTrip(t *testing.T) {
	fixture := filepath.Join("..", "..", "internal", "adapter", "codex", "testdata", "windows-hook")
	files := make([]journeyFile, 0, 2)
	for _, name := range []string{"agent-plugin.yaml", "hooks/gate.ps1"} {
		data, err := os.ReadFile(filepath.Join(fixture, name))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, journeyFile{path: name, body: string(data)})
	}
	const repo = "example/windows-hook"
	const source = "github:" + repo
	commit := journeyCommit(repo, "1.0.0")
	github := newInProcessJourneyGitHub(t)
	github.SeedRelease(repo, "v1.0.0", commit, journeyGitHubArchive(t, journeyArchiveRoot(repo, commit), commit, files))
	remote := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: github.Transport()}))
	root := windowsProjectCheckout(t, "codex")
	config := filepath.Join(root, ".codex", "config.toml")
	if err := os.Mkdir(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	const userConfig = "# User settings\r\nmodel = \"untouched\"\r\n"
	windowsProjectWrite(t, config, userConfig)

	before := snapshotProjectTree(t, root)
	runWindowsProject(t, root, remote, 0, "install", source+"@v1.0.0", "--dry-run")
	assertTreeUnchanged(t, before, root, "hook install dry run")
	runWindowsProject(t, root, remote, 0, "install", source+"@v1.0.0", "--lock-only")
	before = snapshotProjectTree(t, root)
	if stderr := runWindowsProject(t, root, remote, cli.ExitChanges, "check"); !strings.Contains(stderr, "realization_changes") {
		t.Fatalf("hook check diagnostic = %s", stderr)
	}
	assertTreeUnchanged(t, before, root, "hook check before realization")
	runWindowsProject(t, root, remote, 0, "realize")

	data, err := os.ReadFile(config)
	if err != nil || !bytes.Contains(data, []byte(userConfig)) {
		t.Fatalf("realized config lost user content: %q, %v", data, err)
	}
	var rendered struct {
		Hooks struct {
			PreToolUse []struct {
				Hooks []struct {
					CommandWindows string `toml:"command_windows"`
				} `toml:"hooks"`
			} `toml:"PreToolUse"`
		} `toml:"hooks"`
	}
	if err := adapter.DecodeTOML(data, &rendered); err != nil {
		t.Fatal(err)
	}
	groups := rendered.Hooks.PreToolUse
	if len(groups) != 1 || len(groups[0].Hooks) != 1 ||
		!strings.Contains(groups[0].Hooks[0].CommandWindows, adapter.WindowsHookTranslatorBasename) {
		t.Fatalf("expected one native Windows PreToolUse registration, got %+v", groups)
	}
	outputs := map[string][]byte{
		".codex/hooks/acr__example__windows-hook__windows-gate/gate.ps1": []byte(files[1].body),
		".codex/hooks/" + adapter.HookTranslatorBasename:                 adapter.HookTranslator(),
		".codex/hooks/" + adapter.WindowsHookTranslatorBasename:          adapter.WindowsHookTranslator(),
	}
	for name, want := range outputs {
		if data, err := os.ReadFile(filepath.Join(root, name)); err != nil || !bytes.Equal(data, want) {
			t.Fatalf("realized output %s does not match fixture: %v", name, err)
		}
	}

	before = snapshotProjectTree(t, root)
	runWindowsProject(t, root, remote, 0, "check")
	runWindowsProject(t, root, remote, 0, "realize")
	runWindowsProject(t, root, remote, 0, "uninstall", source, "--dry-run")
	assertTreeUnchanged(t, before, root, "converged hook lifecycle and uninstall dry run")
	runWindowsProject(t, root, remote, 0, "uninstall", source)
	if data, err := os.ReadFile(config); err != nil || string(data) != userConfig {
		t.Fatalf("user config after hook uninstall = %q, %v", data, err)
	}
	for name := range outputs {
		if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected removal of %s, got %v", name, err)
		}
	}
	runWindowsProject(t, root, remote, 0, "check")
}

func TestWindowsNativeCodexProjectRefusals(t *testing.T) {
	remote, source, hooks, unix, oversized := windowsProjectPackages(t)
	for _, tt := range []struct {
		name, agent, code, detail string
		exit                      int
		args                      []string
	}{
		{"command", "codex", "not_implemented", "supported Unix host", cli.ExitOperational, []string{"update"}},
		{"configured adapter", "cursor", "not_implemented", "only codex", cli.ExitOperational, []string{"install", source}},
		{"unsupported layout without lock", "cursor", "not_implemented", "supported Unix host", cli.ExitOperational, []string{"realize"}},
		{"uninstall without lock", "cursor", "not_implemented", "supported Unix host", cli.ExitOperational, []string{"uninstall", source}},
		{"explicit adapter", "codex", "not_implemented", "configured Codex adapter", cli.ExitOperational, []string{"realize", "--agent", "cursor"}},
		{"Unix hook", "codex", "incompatible_package", "Unix-only", cli.ExitConflict, []string{"install", hooks}},
		{"OS allowlist", "codex", "incompatible_package", "does not allow this OS", cli.ExitConflict, []string{"install", unix}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := windowsProjectCheckout(t, tt.agent)
			before := snapshotProjectTree(t, root)
			stderr := runWindowsProject(t, root, remote, tt.exit, tt.args...)
			if !strings.Contains(stderr, tt.code) || !strings.Contains(stderr, tt.detail) {
				t.Fatalf("refusal = %s, want %s and %s", stderr, tt.code, tt.detail)
			}
			assertTreeUnchanged(t, before, root, "unsupported project invocation")
			assertWindowsProjectUnclaimed(t, root)
		})
	}
	t.Run("missing uninstall lock", func(t *testing.T) {
		root := windowsProjectCheckout(t, "codex")
		state := dependency.State{Project: dependency.Project{
			SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex"}, Freshness: "none",
			Dependencies: []dependency.Declaration{{Source: source, Requested: "v1.0.0"}},
		}, Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion}}
		data, _, err := dependency.MarshalState(state)
		if err != nil {
			t.Fatal(err)
		}
		windowsProjectWrite(t, filepath.Join(root, dependency.ProjectFilename), string(data))
		before := snapshotProjectTree(t, root)
		stderr := runWindowsProject(t, root, remote, cli.ExitConflict, "uninstall", source, "--lock-only")
		if !strings.Contains(stderr, "acr install "+source+"@v1.0.0") {
			t.Fatalf("missing-lock refusal: %s", stderr)
		}
		assertTreeUnchanged(t, before, root, "missing-lock refusal")
		assertWindowsProjectUnclaimed(t, root)
	})
	t.Run("oversized Windows launcher", func(t *testing.T) {
		root := windowsProjectCheckout(t, "codex")
		const requested = "v1.0.0"
		assertRefused := func(exit int, code string, args ...string) {
			t.Helper()
			before := snapshotProjectTree(t, root)
			stderr := runWindowsProject(t, root, remote, exit, args...)
			if !strings.Contains(stderr, code) || !strings.Contains(stderr, "maximum 30000") ||
				!strings.Contains(stderr, "shorten the hook path or args") {
				t.Fatalf("%v did not report the launcher size refusal: %s", args, stderr)
			}
			assertTreeUnchanged(t, before, root, args[0]+" with oversized launcher")
			assertWindowsProjectClaimsAbsent(t, root, ".git/acr-project-lock", ".git/info/acr-exclusion-lock")
		}
		assertRefused(cli.ExitOperational, "dependency_operation_failed", "install", oversized+"@"+requested)
		assertWindowsProjectUnclaimed(t, root)

		// Seed an existing selection without invoking install or taking a claim.
		declaration := dependency.Declaration{Source: oversized, Requested: requested}
		locked, err := dependency.NewResolver(remote).Resolve(t.Context(), declaration)
		if err != nil {
			t.Fatal(err)
		}
		state := dependency.State{
			Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex"},
				Freshness: "none", Dependencies: []dependency.Declaration{declaration}},
			Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.LockedDependency{locked}},
		}
		projectData, lockData, err := dependency.MarshalState(state)
		if err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(root, dependency.LockFilename)
		if err := os.Mkdir(filepath.Dir(lockPath), 0o755); err != nil {
			t.Fatal(err)
		}
		windowsProjectWrite(t, filepath.Join(root, dependency.ProjectFilename), string(projectData))
		windowsProjectWrite(t, lockPath, string(lockData))
		assertRefused(cli.ExitConflict, "realization_conflict", "realize")
	})
	t.Run("empty Git metadata", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		windowsProjectWrite(t, filepath.Join(root, "agents.yaml"), "schemaVersion: 2\nagents: [codex]\nfreshness: none\n")
		if stderr := runWindowsProject(t, root, remote, cli.ExitOperational, "install", source); !strings.Contains(stderr, "Git worktree metadata") {
			t.Fatalf("expected Git discovery refusal, got %s", stderr)
		}
		assertWindowsProjectUnclaimed(t, root)
	})
	t.Run("external Git metadata", func(t *testing.T) {
		root := windowsProjectCheckout(t, "codex")
		other := windowsProjectCheckout(t, "codex")
		t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
		t.Setenv("GIT_WORK_TREE", root)
		if stderr := runWindowsProject(t, root, remote, cli.ExitOperational, "install", source); !strings.Contains(stderr, "standalone worktree root") {
			t.Fatalf("expected Git metadata binding refusal, got %s", stderr)
		}
		assertWindowsProjectUnclaimed(t, root)
		assertWindowsProjectUnclaimed(t, other)
	})
	t.Run("alternate Codex host", func(t *testing.T) {
		root := windowsProjectCheckout(t, "codex")
		windowsProjectWrite(t, filepath.Join(root, "AGENTS.override.md"), "# Keep this override\r\n")
		runWindowsProject(t, root, remote, 0, "install", source, "--lock-only")
		before := snapshotProjectTree(t, root)
		for _, command := range []string{"check", "realize"} {
			stderr := runWindowsProject(t, root, remote, cli.ExitOperational, command)
			if !strings.Contains(stderr, "not_implemented") || !strings.Contains(stderr, "only the root AGENTS.md target") {
				t.Fatalf("%s did not refuse the alternate Codex host: %s", command, stderr)
			}
			assertTreeUnchanged(t, before, root, command+" with alternate Codex host")
		}
	})
	t.Run("named stream on generated target", func(t *testing.T) {
		root := windowsProjectCheckout(t, "codex")
		runWindowsProject(t, root, remote, 0, "install", source, "--lock-only")
		runWindowsProject(t, root, remote, 0, "realize")
		target := filepath.Join(root, "AGENTS.md")
		stream := target + ":note"
		const userBytes = "Keep this stream.\r\n"
		windowsProjectWrite(t, stream, userBytes)
		before := snapshotProjectTree(t, root)
		if stderr := runWindowsProject(t, root, remote, cli.ExitOperational, "uninstall", source); !strings.Contains(stderr, "data stream") {
			t.Fatalf("expected named-stream removal refusal, got %s", stderr)
		}
		assertTreeUnchanged(t, before, root, "uninstall with named stream")
		if got, err := os.ReadFile(stream); err != nil || string(got) != userBytes {
			t.Fatalf("named stream after uninstall refusal = %q, %v", got, err)
		}
	})
}

func assertWindowsProjectUnclaimed(t *testing.T, root string) {
	t.Helper()
	assertWindowsProjectClaimsAbsent(t, root, ".agents", ".git/acr-project-lock", ".git/info/acr-exclusion-lock")
}

func assertWindowsProjectClaimsAbsent(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("refusal created or failed to inspect %s: %v", name, err)
		}
	}
}

func windowsProjectPackages(t *testing.T) (dependency.Remote, string, string, string, string) {
	t.Helper()
	fixture := newInProcessJourneyGitHub(t)
	client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: fixture.Transport()}))
	seed := func(repo, osList, extra, publisherHash string, files ...journeyFile) string {
		t.Helper()
		manifest := "schemaVersion: 2\nname: " + repo + "\nversion: 1.0.0\nos: " + osList +
			"\nsource:\n  repository: https://github.com/" + repo +
			"\nartifacts:\n  rules:\n    - id: guidance\n      path: rule.md\n      activation:\n        mode: always\n" + extra
		files = append(files, journeyFile{path: "agent-plugin.yaml", body: manifest}, journeyFile{path: "rule.md", body: "Windows fixture rule.\n"})
		commit := journeyCommit(repo, "1.0.0")
		release := fixture.SeedRelease(repo, "v1.0.0", commit, journeyGitHubArchive(t, journeyArchiveRoot(repo, commit), commit, files))
		if publisherHash != "" {
			owner, name, _ := strings.Cut(repo, "/")
			metadata := fmt.Appendf(nil, `{"metadataVersion":1,"commit":%q,"contentHash":%q}`, commit, publisherHash)
			_, _, err := client.UploadAsset(t.Context(), dependency.Repository{Owner: owner, Name: name}, release.ID,
				dependency.ReleaseMetadataAssetName, "application/json", metadata)
			if err != nil {
				t.Fatal(err)
			}
		}
		return "github:" + repo
	}
	source := seed("example/windows-rules", "[windows]", "", windowsProjectPublisherHash)
	hooks := seed("example/unix-hook", "[windows]", "  hooks:\n    - id: start\n      event: session-start\n      path: start.sh\n", "",
		journeyFile{path: "start.sh", body: "#!/bin/sh\nexit 0\n", executable: true})
	unix := seed("example/unix-rules", "[linux]", "", "")
	oversized := seed("example/oversized-windows-hook", "[windows]", "  hooks:\n    - id: gate\n      event: pre-tool-use\n      path: gate.ps1\n      args: ['"+
		strings.Repeat("a", 25_000)+"']\n", "", journeyFile{path: "gate.ps1", body: "exit 0\n"})
	return client, source, hooks, unix, oversized
}

func windowsProjectCheckout(t *testing.T, agent string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "Codex café project")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git.exe", "-C", root, "init", "--quiet").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	windowsProjectWrite(t, filepath.Join(root, "agents.yaml"), "schemaVersion: 2\nagents: ["+agent+"]\nfreshness: none\n")
	return root
}

func windowsProjectWrite(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runWindowsProject(t *testing.T, root string, remote dependency.Remote, want int, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	args = append(args, "--project", root, "--json")
	if exit := runWith(remote, strings.NewReader(""), &stdout, &stderr, args); exit != want {
		t.Fatalf("%v: exit = %d, want %d\nstdout: %s\nstderr: %s", args, exit, want, &stdout, &stderr)
	}
	return stderr.String()
}
