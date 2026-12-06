package codex_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestWindowsPowerShellHookFixture(t *testing.T) {
	fixture := filepath.Join("testdata", "windows-hook")
	pkg, err := manifest.Load(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.SchemaVersion != 2 || !slices.Equal(pkg.OS, []string{"windows"}) || len(pkg.Artifacts.Hooks) != 1 {
		t.Fatalf("unexpected Windows fixture manifest: %+v", pkg)
	}
	hook := pkg.Artifacts.Hooks[0]
	if hook.Event != manifest.HookPreToolUse || filepath.Ext(hook.Path) != ".ps1" ||
		!slices.Equal(hook.Args, []string{"two words", "~/literal", "#literal", "$env:TEMP"}) {
		t.Fatalf("unexpected Windows fixture hook: %+v", hook)
	}
	if runtime.GOOS != "windows" {
		t.Log("fixture manifest validated")
		t.Skip("direct PowerShell control requires native Windows")
	}
	script, err := os.ReadFile(filepath.Join(fixture, hook.Path))
	if err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(t.TempDir(), "project with spaces")
	target := filepath.Join(project, filepath.FromSlash(hook.Path))
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, script, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "agents.yaml"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// This is the direct interpreter control, not a Codex or ACR launch.
	powershell := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	for _, test := range []struct {
		input, output string
		code          int
	}{
		{"allow-fixture", "{}", 0},
		{"deny-fixture", "windows fixture denied this call", 2},
	} {
		t.Run(test.input, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			args := append([]string{"-NoProfile", "-NonInteractive", "-File", target}, hook.Args...)
			cmd := exec.CommandContext(ctx, powershell, args...)
			cmd.Dir = project
			cmd.Env = append(os.Environ(), "CLAUDE_PROJECT_DIR="+project)
			cmd.Stdin = strings.NewReader(`{"hook_event_name":"PreToolUse","tool_input":{"command":"` + test.input + `"}}`)
			out, err := cmd.Output()
			if test.code == 0 {
				if err != nil || strings.TrimSpace(string(out)) != test.output {
					t.Fatalf("control output %q, error %+v", out, err)
				}
				return
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != test.code ||
				strings.TrimSpace(string(exit.Stderr)) != test.output || len(out) > 0 {
				t.Fatalf("deny output %q, error %+v", out, err)
			}
		})
	}
}

func TestWindowsCodexPreToolUse(t *testing.T) {
	fixture := filepath.Join("testdata", "windows-hook")
	value, err := manifest.Load(fixture)
	if err != nil {
		t.Fatal(err)
	}
	value.Artifacts.Hooks[0].Args = append(value.Artifacts.Hooks[0].Args,
		"", "-switch", `a"b`, "a'b", `trail\`, `x; $(throw "not code")`, "雪", "a\nb")
	pkg := adapter.Package{Source: "github:example/windows-hook", Root: os.DirFS(fixture), Manifest: value}
	if err := codex.CheckWindowsHookCommands(pkg.Source, value); err != nil {
		t.Fatalf("admit Windows fixture: %v", err)
	}
	// A bracketed cwd can make Windows PowerShell 5.1 start at PSHOME.
	project := filepath.Join(t.TempDir(), "project with spaces & [brackets]")
	command := renderWindowsFixture(t, pkg, project, true)
	t.Run("oversized Windows command", func(t *testing.T) {
		other := pkg
		other.Manifest.Artifacts.Hooks = slices.Clone(value.Artifacts.Hooks)
		other.Manifest.Artifacts.Hooks[0].Args = []string{strings.Repeat("a", 25_000)}
		emptyProject := t.TempDir()
		coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), codex.New())
		if err != nil {
			t.Fatal(err)
		}
		intents, _, err := coordinator.RenderForPublication(t.Context(), adapter.NewFSSnapshot(os.DirFS(emptyProject)), []adapter.Package{other}, realize.Ledger{})
		if err == nil || !strings.Contains(err.Error(), `hook "windows-gate" from github:example/windows-hook`) ||
			!strings.Contains(err.Error(), "maximum 30000") || !strings.Contains(err.Error(), "shorten the hook path or args") {
			t.Fatalf("expected actionable Windows command length error, got %v", err)
		}
		if len(intents) != 0 {
			t.Fatalf("oversized hook produced %d write intents", len(intents))
		}
		var renderErr *adapter.NativeValidationError
		if admissionErr := codex.CheckWindowsHookCommands(other.Source, other.Manifest); !errors.As(err, &renderErr) ||
			admissionErr == nil || admissionErr.Error() != renderErr.Error() {
			t.Fatalf("admission error %v differs from render error %v", admissionErr, err)
		}
		other.Manifest.OS = nil
		renderWindowsFixture(t, other, emptyProject, false)
	})
	for _, test := range []struct {
		name   string
		change func(*manifest.Manifest)
	}{
		{"no opt-in", func(m *manifest.Manifest) { m.OS = nil }},
		{"legacy", func(m *manifest.Manifest) { m.SchemaVersion = 1 }},
		{"other event", func(m *manifest.Manifest) { m.Artifacts.Hooks[0].Event = manifest.HookPostToolUse }},
		{"other extension", func(m *manifest.Manifest) { m.Artifacts.Hooks[0].Path = "agent-plugin.yaml" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			other := pkg
			other.Manifest.Artifacts.Hooks = slices.Clone(value.Artifacts.Hooks)
			test.change(&other.Manifest)
			renderWindowsFixture(t, other, t.TempDir(), false)
		})
	}
	if runtime.GOOS != "windows" {
		translator := filepath.Join(project, ".codex", "hooks", adapter.WindowsHookTranslatorBasename)
		cmd := exec.CommandContext(t.Context(), "python3", "-I", "-c",
			"import pathlib, sys; compile(pathlib.Path(sys.argv[1]).read_bytes(), sys.argv[1], 'exec')", translator)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("compile Windows translator: %v\n%s", err, out)
		}
		t.Log("native TOML, plan, trust preservation and opt-in exclusions validated")
		return
	}
	writeFixtureFile(t, project, "agents.yaml", []byte("{}\n"), 0o644)
	session := filepath.Join(project, "nested", "session")
	if err := os.MkdirAll(session, 0o755); err != nil {
		t.Fatal(err)
	}
	powershell := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	for _, test := range []struct {
		name, out, diagnostic string
		code                  int
	}{
		{"allow-fixture", "{}", "", 0},
		{"deny-fixture", "", "windows fixture denied this call", 2},
		{"json-deny-fixture", "", "", 0},
		{"timeout-fixture", "", "timed out; stdout and stderr discarded", 2},
		{"missing-python", "", "Python >= 3.9 is unavailable", 2},
		{"missing-translator", "", "translator is missing", 2},
		{"missing-project", "", "no agents.yaml above session cwd", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			script, cwd := command, session
			if test.name == "timeout-fixture" {
				// Use the same watchdog with a shorter native deadline for the fixture.
				script = strings.Replace(script, "$env:acr_hook_timeout = '600'", "$env:acr_hook_timeout = '12'", 1)
				if script == command {
					t.Fatal("fixture could not shorten the watchdog deadline")
				}
			}
			switch test.name {
			case "missing-project":
				cwd = t.TempDir()
			case "missing-translator":
				// The closest marker wins even if there is a translator farther up.
				cwd = filepath.Join(session, "inner-project")
				writeFixtureFile(t, cwd, "agents.yaml", []byte("{}\n"), 0o644)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, powershell, "-NoProfile", "-NonInteractive", "-Command", script)
			cmd.Dir = cwd
			cmd.Stdin = strings.NewReader(`{"hook_event_name":"PreToolUse","tool_input":{"extended_args":true,"command":"` + test.name + `"}}` + "\r\n")
			if test.name == "missing-python" {
				cmd.Env = append(os.Environ(), "PATH="+t.TempDir())
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			if test.code != 0 {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != test.code || ctx.Err() != nil {
					t.Fatalf("exit = %v, stdout = %q, stderr = %q, want %d", err, stdout.String(), stderr.String(), test.code)
				}
			} else if err != nil {
				t.Fatalf("run Windows command: %v, stderr = %q", err, stderr.String())
			}
			out := strings.TrimSpace(stdout.String())
			if test.name == "json-deny-fixture" {
				var reply struct {
					HookSpecificOutput struct {
						HookEventName, PermissionDecision, PermissionDecisionReason string
					}
				}
				if err := json.Unmarshal(stdout.Bytes(), &reply); err != nil {
					t.Fatalf("decode structured denial: %v, stdout = %q", err, out)
				}
				denial := reply.HookSpecificOutput
				if denial.HookEventName != "PreToolUse" || denial.PermissionDecision != "deny" || !strings.Contains(denial.PermissionDecisionReason, "structured fixture denial") {
					t.Fatalf("structured denial = %q", out)
				}
			} else if out != test.out {
				t.Fatalf("stdout = %q, want %q", out, test.out)
			}
			if (test.diagnostic == "" && stderr.Len() != 0) || !strings.Contains(stderr.String(), test.diagnostic) ||
				strings.Contains(stderr.String(), "discard-this-partial-diagnostic") {
				t.Fatalf("stderr = %q, want %q", stderr.String(), test.diagnostic)
			}
			if test.name == "timeout-fixture" {
				if _, err := os.Stat(filepath.Join(project, "watchdog-started")); err != nil {
					t.Fatalf("PowerShell hook never reached its sleep: %v", err)
				}
			}
		})
	}
}

func renderWindowsFixture(t *testing.T, pkg adapter.Package, project string, wantWindows bool) string {
	t.Helper()
	const configPath = ".codex/config.toml"
	const trust = "[hooks.state]\n\"user-approved-hook\" = { trusted_hash = \"user-value\" }\n"
	writeFixtureFile(t, project, configPath, []byte(trust), 0o644)
	coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), codex.New())
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the native rendering pipeline without admitting Windows project commands.
	intents, _, err := coordinator.RenderForPublication(t.Context(), adapter.NewFSSnapshot(os.DirFS(project)), []adapter.Package{pkg}, realize.Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	byPath := intentMap(intents)
	if _, exists := byPath[".codex/hooks/"+adapter.WindowsHookTranslatorBasename]; exists != wantWindows {
		t.Fatalf("Windows translator present = %v, want %v", exists, wantWindows)
	}
	config := byPath[configPath].Content
	if !strings.Contains(string(config), trust) {
		t.Fatalf("user hook trust changed: %s", config)
	}
	var document struct {
		Hooks map[string][]struct {
			Hooks []struct {
				CommandWindows string `toml:"command_windows"`
			}
		}
	}
	if err := adapter.DecodeTOML(config, &document); err != nil {
		t.Fatal(err)
	}
	command := ""
	groups := document.Hooks["PreToolUse"]
	if len(groups) == 1 && len(groups[0].Hooks) == 1 {
		command = groups[0].Hooks[0].CommandWindows
	}
	if (command != "") != wantWindows {
		t.Fatalf("command_windows = %q, want present = %v", command, wantWindows)
	}
	for _, intent := range intents {
		writeFixtureFile(t, project, intent.Path, intent.Content, os.FileMode(intent.Mode))
	}
	return command
}

func TestWindowsHookAdmissionUsesNativeComponentPolicy(t *testing.T) {
	value, err := manifest.Load(filepath.Join("testdata", "windows-hook"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hooks/check.ps1", "hooks/NUL.ps1", "hooks/check?.ps1", "hooks/check:old.ps1"} {
		t.Run(name, func(t *testing.T) {
			value.Artifacts.Hooks[0].Path = name
			err := codex.CheckWindowsHookCommands("github:example/windows-hook", value)
			if runtime.GOOS != "windows" || name == "hooks/check.ps1" {
				if err != nil {
					t.Fatalf("admit hook %q: %v", name, err)
				}
				return
			}
			var invalid *adapter.NativeValidationError
			if !errors.As(err, &invalid) || !strings.Contains(err.Error(), "Windows hook target") ||
				!strings.Contains(err.Error(), "rename the hook file") {
				t.Fatalf("expected actionable Windows target error, got %v", err)
			}
		})
	}
}
