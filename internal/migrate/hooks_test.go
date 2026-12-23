package migrate

import (
	"testing"
	"testing/fstest"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

func TestHookCommandGrammar(t *testing.T) {
	t.Parallel()

	const pkgRoot = ".tessl/plugins/example/alpha"
	const script = "#!/bin/sh\necho ready\n"
	const operand = "${TESSL_PLUGIN_DIR}/hooks/stop.sh"
	root := t.TempDir()
	writeFile(t, root, pkgRoot+"/hooks/stop.sh", []byte(script), 0o755)
	writeFile(t, root, pkgRoot+"/not-file/stop.sh/child", []byte("not a hook\n"), 0o644)
	quoted := DeclaredHook{NativeEvent: "Stop", Agent: "codex", Command: `bash "${TESSL_PLUGIN_DIR}/hooks/stop.sh"`}
	argv := DeclaredHook{NativeEvent: "Stop", Agent: "claude-code", Command: "bash", Args: []string{operand}}
	withArgs := DeclaredHook{NativeEvent: "Stop", Command: "bash", Args: []string{operand, "--verbose"}}
	divergent := DeclaredHook{NativeEvent: "Stop", Agent: "codex", Command: "bash", Args: []string{operand, "--other"}}
	missing := DeclaredHook{NativeEvent: "Stop", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/missing/stop.sh"}}
	directory := DeclaredHook{NativeEvent: "Stop", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/not-file/stop.sh"}}
	acr, err := FromPackage("example/alpha", adapter.Package{
		Root: fstest.MapFS{"hooks/stop.sh": {Data: []byte(script), Mode: 0o755}},
		Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{
			Hooks: []manifest.HookArtifact{{ID: "stop", Path: "hooks/stop.sh", Event: manifest.HookStop, Args: []string{"--verbose"}}},
		}},
	})
	if err != nil || len(acr) != 1 || acr[0].Digest == "" {
		t.Fatalf("ACR hook = %+v, %v", acr, err)
	}

	for _, tc := range []struct {
		name, reason string
		hooks        []DeclaredHook
		unsupported  bool
	}{
		{name: "matching forms", hooks: []DeclaredHook{argv, quoted}},
		{name: "effective digest with arguments", hooks: []DeclaredHook{withArgs}},
		{name: "different arguments", hooks: []DeclaredHook{argv, divergent}, reason: reasonHookDivergence},
		{name: "unsupported event", hooks: []DeclaredHook{{ID: "stop", NativeEvent: "OnSession", Command: "bash", Args: []string{operand}}}, reason: reasonBadEvent, unsupported: true},
		{name: "missing then nonregular script", hooks: []DeclaredHook{missing, directory}, reason: reasonHookScriptType, unsupported: true},
		{name: "nonregular then missing script", hooks: []DeclaredHook{directory, missing}, reason: reasonHookScriptType, unsupported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hooks, err := NormalizeHooks(openSnapshot(t, root), PackageInstall{Root: pkgRoot, TesslIdentity: "example/alpha", Hooks: tc.hooks}, []AgentCoverage{{ID: "codex", Covered: true}, {ID: "claude-code", Covered: true}})
			wantCount := 1
			if tc.reason == reasonHookDivergence {
				wantCount = 2
			}
			if err != nil || len(hooks) != wantCount {
				t.Fatalf("NormalizeHooks() = %+v, %v; want %d hooks", hooks, err, wantCount)
			}
			hook := hooks[0]
			if hook.Reason != tc.reason || hook.Unsupported != tc.unsupported {
				t.Fatalf("hook = %+v, want %q with unsupported=%t", hook, tc.reason, tc.unsupported)
			}
			if tc.reason == "" && (hook.Ambiguous || hook.Event != manifest.HookStop || hook.Digest == "") {
				t.Errorf("matching Tessl hooks = %+v, want a migratable stop hook", hook)
			}
			if tc.name == "effective digest with arguments" && hook.Digest != acr[0].Digest {
				t.Errorf("Tessl digest = %s, ACR digest = %s", hook.Digest, acr[0].Digest)
			}
			if tc.reason == reasonHookDivergence && !hook.Ambiguous {
				t.Error("different arguments did not mark the hook ambiguous")
			}
		})
	}
}

func TestHookOutsideGrammarNamesItsScript(t *testing.T) {
	t.Parallel()

	plugin := tesslplugin.PluginManifest{Hooks: map[string][]tesslplugin.HookGroup{"PreToolUse": {{Matcher: "Bash", Hooks: []tesslplugin.HookCommand{
		{Type: "command", Command: `python3 "${TESSL_PLUGIN_DIR}/skills/release/hooks/merge-guard.py"`},
		{Type: "command", Command: `python3 -c 'print(1)'`},
	}}}}}
	hooks := pluginHooks(plugin)
	if len(hooks) != 2 || hooks[0].ID != "merge-guard" || hooks[1].ID != "hook" {
		t.Fatalf("pluginHooks() = %+v, want merge-guard and the generic label", hooks)
	}
	normalized, err := NormalizeHooks(openSnapshot(t, t.TempDir()), PackageInstall{Root: ".tessl/plugins/example/alpha", Hooks: hooks[:1]}, nil)
	if err != nil || len(normalized) != 1 || normalized[0].ID != "merge-guard" || normalized[0].Reason != reasonBadGrammar {
		t.Fatalf("NormalizeHooks() = %+v, %v; want merge-guard outside the grammar", normalized, err)
	}
}
