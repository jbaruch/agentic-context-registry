package claudecode_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// NUL separators distinguish empty arguments and embedded newlines.
const hookProbe = "#!/bin/bash\nset -euo pipefail\nprintf 'ran\\0'\nfor argument in \"$@\"; do printf '%s\\0' \"$argument\"; done\n"

func TestRealizedShellHookPreservesLiteralArguments(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).
	for _, relative := range []string{
		"hooks/session-start.sh",
		"hooks/session start.sh",
		"hooks/session 'quoted' \"double\" $dollar `backtick` ; & (check) [glob].sh",
	} {
		for _, args := range [][]string{
			nil,
			{},
			{"--policy", "outdated"},
			{"", "two words", "line\nbreak", "tab\there", "'single'", `"double"`, "$HOME", "${UNEXPANDED}", "$(printf injected)", "`printf injected`", "a;b&c|d>e<f", "*?[abc]", `back\slash`, ""},
		} {
			t.Run(relative+"/"+strings.Join(args, ","), func(t *testing.T) {
				project := spacedProjectDir(t)
				pkg := hookProbePackage(t, relative)
				pkg.Manifest.Artifacts.Hooks[0].Args = args
				applyNative(t, claudecode.New(), project, []adapter.Package{pkg})
				realized := ".claude/hooks/acr__example__all-agents__session-start/" + filepath.Base(relative)
				assertMode(t, project, realized, 0o755)
				if got := string(readProjectFile(t, project, realized)); got != hookProbe {
					t.Fatalf("hook payload changed: %q", got)
				}
				command, gotArgs := sessionStartHook(t, readProjectFile(t, project, claudeSettingsPath))
				if gotArgs != nil {
					t.Fatalf("shell hook contains an args member: %s", gotArgs)
				}
				assertProbeRuns(t, t.TempDir(), project, command, args)
				assertProbeRuns(t, project, "", command, args)
			})
		}
	}
}

// Re-realization replaces the owned exec-form entry and preserves foreign settings.
func TestRealizeUpgradesAnExistingExecHook(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	const relative = "hooks/session-start.sh"
	realized := ".claude/hooks/acr__example__all-agents__session-start/session-start.sh"
	unquoted := "${CLAUDE_PROJECT_DIR}/" + realized

	project := spacedProjectDir(t)
	previous := seedOldMaterialization(t, project, unquoted)

	native := claudecode.New()
	coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), native)
	if err != nil {
		t.Fatal(err)
	}
	intents, err := coordinator.Realize(context.Background(), adapter.NewFSSnapshot(os.DirFS(project)), []adapter.Package{hookProbePackage(t, relative)}, previous)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := realize.NewEngine().Run(project, previous, intents, realize.ModeApply, func(realize.Ledger) error { return nil }); err != nil {
		t.Fatal(err)
	}

	settings := readProjectFile(t, project, claudeSettingsPath)
	if !strings.Contains(string(settings), `"tessl": {"enabled": true}`) {
		t.Fatalf("upgrade dropped foreign settings: %s", settings)
	}
	command, args := sessionStartHook(t, settings)
	if args != nil {
		t.Fatalf("upgraded hook still has args: %s", args)
	}
	assertProbeRuns(t, t.TempDir(), project, command, []string{"--mode", "two words"})
}

// seedOldMaterialization writes the settings file an older ACR would have
// left, with the same foreign keys around it, and returns the ledger that ACR
// would have recorded for it. The managed hash comes from the shipped
// preservation compiler rather than from a literal, so the seeded entry is
// owned by exactly the identity the current run reconciles against.
func seedOldMaterialization(t *testing.T, project, command string) realize.Ledger {
	t.Helper()

	owner := adapter.OwnerRef{Source: "github:example/all-agents", ArtifactID: "session-start", SourcePath: "hooks/session-start.sh", Kind: adapter.ArtifactHook, Event: manifest.HookSessionStart}
	encoded, err := json.Marshal(map[string]any{
		"hooks": []any{map[string]any{"type": "command", "command": command, "args": []string{"--mode", "two words"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	foreign := []byte("{\n  \"tessl\": {\"enabled\": true}\n}\n")
	compilation, err := preserve.NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{
			Path:     claudeSettingsPath,
			Observed: &adapter.ObservedFile{Path: claudeSettingsPath, Content: foreign, Mode: 0o644, Hash: sha256Hash(foreign)},
		},
		Format: adapter.ConfigJSON,
		Desired: []adapter.ConfigEntry{{
			Owner: owner, Container: []string{"hooks", "SessionStart"}, Kind: adapter.ConfigElement,
			Key: adapter.CanonicalConfigOwnerKey(owner, "claude-code", claudeSettingsPath, "SessionStart"), EncodedValue: encoded,
			AdapterID: "claude-code",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if compilation.Candidate == nil {
		t.Fatal("the preservation compiler returned no candidate for the seeded materialization")
	}
	writeFixtureFile(t, project, claudeSettingsPath, compilation.Candidate.Content, 0o644)

	entries := make([]realize.Entry, 0, len(compilation.Managed))
	for _, managed := range compilation.Managed {
		entries = append(entries, realize.Entry{
			Source: managed.Owner.Source, ArtifactID: managed.Owner.ArtifactID, ArtifactKind: managed.Kind,
			SourcePath: managed.Owner.SourcePath, Adapter: "claude-code", AdapterVersion: "1.0.5", ManagedHash: managed.ManagedHash,
		})
	}
	return realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{{
		Path: claudeSettingsPath, Mode: 0o644, Ownership: realize.OwnershipShared,
		OutputHash: sha256Hash(compilation.Candidate.Content), Entries: entries,
	}}}
}

// hookProbePackage is one package whose single SessionStart hook is the
// executable probe, carried at relative so a caller can choose whether the
// filename itself contains a space.
func hookProbePackage(t *testing.T, relative string) adapter.Package {
	t.Helper()
	packageRoot := t.TempDir()
	writeFixtureFile(t, packageRoot, relative, []byte(hookProbe), 0o755)
	return adapter.Package{
		Source: "github:example/all-agents", Root: os.DirFS(packageRoot),
		Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{Hooks: []manifest.HookArtifact{{
			ID: "session-start", Event: manifest.HookSessionStart, Path: relative, Args: []string{"--mode", "two words"},
		}}}},
	}
}

// spacedProjectDir is a project root whose own path carries a space, which is
// the half of the command CLAUDE_PROJECT_DIR expands to.
func spacedProjectDir(t *testing.T) string {
	t.Helper()
	project := filepath.Join(t.TempDir(), "project with spaces 'quote' \"double\" $dollar `backtick`")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	return project
}

// sessionStartHook returns the single SessionStart command and its arguments
// from a realized settings document.
func sessionStartHook(t *testing.T, settings []byte) (string, json.RawMessage) {
	t.Helper()
	var decoded struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string          `json:"command"`
				Args    json.RawMessage `json:"args"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(settings, &decoded); err != nil {
		t.Fatalf("decode %s: %v\n%s", claudeSettingsPath, err, settings)
	}
	groups := decoded.Hooks["SessionStart"]
	if len(groups) != 1 || len(groups[0].Hooks) != 1 {
		t.Fatalf("SessionStart handlers = %#v, want exactly one: %s", groups, settings)
	}
	return groups[0].Hooks[0].Command, groups[0].Hooks[0].Args
}

func assertProbeRuns(t *testing.T, directory, project, command string, wantArgs []string) {
	t.Helper()
	var output bytes.Buffer
	process := exec.Command("/bin/bash", "-c", command)
	process.Dir = directory
	process.Env = append(process.Environ(), "CLAUDE_PROJECT_DIR="+project)
	process.Stdout, process.Stderr = &output, &output
	if err := process.Run(); err != nil {
		t.Fatalf("run %s: %v\n%s", command, err, output.String())
	}
	want := "ran\x00"
	for _, arg := range wantArgs {
		want += arg + "\x00"
	}
	if output.String() != want {
		t.Fatalf("run %s output = %q, want %q", command, output.String(), want)
	}
}

func sha256Hash(content []byte) string {
	digest := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func TestRenderRejectsUnencodableHookArguments(t *testing.T) {
	for name, arg := range map[string]string{"NUL": "a\x00b", "invalid UTF-8": "a\xffb"} {
		t.Run(name, func(t *testing.T) {
			pkg := hookProbePackage(t, "hooks/session-start.sh")
			pkg.Manifest.Artifacts.Hooks[0].Args = []string{"ok", arg}
			_, err := claudecode.New().Render(context.Background(), adapter.RenderRequest{Packages: []adapter.Package{pkg}})
			if err == nil || !strings.Contains(err.Error(), "args[1] must be valid UTF-8 without NUL") {
				t.Fatalf("Render error = %v", err)
			}
		})
	}
}

// Grok and Cursor also run .claude/settings.json hooks beside their own
// native copy. ACR's command exits silently under them and still runs under
// Claude Code, Copilot, and a Claude Code session started from a Cursor
// terminal or a Grok hook that leaked its variable.
func TestHookStandsDownUnderImportingHosts(t *testing.T) {
	project := spacedProjectDir(t)
	pkg := hookProbePackage(t, "hooks/session-start.sh")
	ledger := applyNative(t, claudecode.New(), project, []adapter.Package{pkg})
	plain, _ := sessionStartHook(t, readProjectFile(t, project, claudeSettingsPath))

	native := claudecode.Adapter{StandDown: []string{"cursor", "grok"}}
	coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), native)
	if err != nil {
		t.Fatal(err)
	}
	intents, err := coordinator.Realize(context.Background(), adapter.NewFSSnapshot(os.DirFS(project)), []adapter.Package{pkg}, ledger)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := realize.NewEngine().Run(project, ledger, intents, realize.ModeApply, func(realize.Ledger) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// sessionStartHook requires exactly one handler: the entry is replaced.
	command, _ := sessionStartHook(t, readProjectFile(t, project, claudeSettingsPath))
	if command == plain {
		t.Fatalf("command did not gain a stand-down prefix: %s", command)
	}
	for _, test := range []struct {
		name string
		env  []string
		runs bool
	}{
		{"Claude Code", []string{"CLAUDECODE=1"}, true},
		{"Copilot", nil, true},
		{"Grok", []string{"GROK_HOOK_EVENT=session_start"}, false},
		{"Cursor", []string{"CURSOR_VERSION=2026.12.23"}, false},
		{"Claude Code from a Cursor terminal", []string{"CURSOR_VERSION=2026.12.23", "CLAUDECODE=1"}, true},
		{"Claude Code from a Grok hook", []string{"GROK_HOOK_EVENT=session_start", "CLAUDECODE=1"}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := runWithHostEnv(t, project, command, test.env)
			if want := "ran\x00--mode\x00two words\x00"; test.runs != (output == want) || !test.runs && output != "" {
				t.Fatalf("output = %q, want runs = %t", output, test.runs)
			}
		})
	}
	if output := runWithHostEnv(t, project, plain, []string{"GROK_HOOK_EVENT=session_start"}); output == "" {
		t.Fatal("a command for a project without Grok stood down")
	}
}

func runWithHostEnv(t *testing.T, project, command string, env []string) string {
	t.Helper()
	var output bytes.Buffer
	process := exec.Command("/bin/bash", "-c", command)
	process.Dir = t.TempDir()
	for _, variable := range os.Environ() {
		name, _, _ := strings.Cut(variable, "=")
		if name != "GROK_SESSION_ID" && name != "GROK_HOOK_EVENT" && name != "CURSOR_VERSION" && name != "CLAUDECODE" {
			process.Env = append(process.Env, variable)
		}
	}
	process.Env = append(process.Env, "CLAUDE_PROJECT_DIR="+project)
	process.Env = append(process.Env, env...)
	process.Stdin = strings.NewReader(`{"session_id":"inner"}`)
	process.Stdout, process.Stderr = &output, &output
	if err := process.Run(); err != nil {
		t.Fatalf("run %s: %v\n%s", command, err, output.String())
	}
	return output.String()
}

// Inspecting an inherited session must preserve Claude's raw stdin and exit-2
// decision, including when the dispatcher cannot decode the payload.
func TestNestedClaudeHookPreservesInputAndDecision(t *testing.T) {
	root := t.TempDir()
	script := "gate.sh"
	if err := os.WriteFile(filepath.Join(root, script), []byte("#!/bin/sh\ncat\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	command := (claudecode.Adapter{StandDown: []string{"grok", "cursor"}}).HookCommand(adapter.OwnerRef{}, script, nil)
	for _, test := range []struct {
		name, input               string
		missingPython, diagnostic bool
	}{
		{"child session", "{\"tool_input\":{\"session_id\":\"outer\"},\"session_id\":\"inner\"}\n\n", false, false},
		{"Claude reuses Grok session ID", `{"session_id":"outer","hook_event_name":"PreToolUse"}`, false, false},
		{"invalid JSON", "{broken\n", false, true},
		{"missing interpreter", `{"session_id":"inner"}`, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", command)
			cmd.Dir = root
			path := os.Getenv("PATH")
			if test.missingPython {
				path = t.TempDir()
				if err := os.Symlink("/bin/cat", filepath.Join(path, "cat")); err != nil {
					t.Fatal(err)
				}
			}
			cmd.Env = []string{"PATH=" + path, "CLAUDECODE=1", "GROK_HOOK_EVENT=pre_tool_use", "GROK_SESSION_ID=outer"}
			cmd.Stdin = strings.NewReader(test.input)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err == nil || cmd.ProcessState.ExitCode() != 2 || string(out) != test.input {
				t.Fatalf("exit %v, stdout %q, want exit 2 and %q", err, out, test.input)
			}
			if strings.Contains(stderr.String(), "could not identify the hook host") != test.diagnostic {
				t.Fatalf("unexpected host diagnostic: %q", stderr.String())
			}
		})
	}
}
