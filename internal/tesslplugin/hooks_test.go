package tesslplugin

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestMapHooksCollectsIndependentFailures(t *testing.T) {
	plugin := &PluginManifest{NativeHooks: map[string]map[string][]HookGroup{
		"claude-code": {"Stop": {{Matcher: "Bash", Hooks: []HookCommand{
			{Type: "prompt"},
			{Type: "command", Command: "python hooks/unknown.py"},
			{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/one.sh"}},
			{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/two.sh"}},
		}}}},
	}}
	_, err := mapPluginHooks(plugin)
	findings := ManualMigrationErrors(err)
	if len(findings) != 5 || findings[0].Field != "matcher" || findings[1].Field != "type" || findings[2].Field != "command" || findings[3].Field != "hooks/one.sh" || findings[4].Field != "hooks/two.sh" {
		t.Fatalf("incomplete hook failures: %+v (%v)", findings, err)
	}
}

func TestVendorHooksPreserveFirstError(t *testing.T) {
	var value manifest.Manifest
	err := appendVendorHooks(&value, map[string][]vendorPluginGroup{
		"Stop": {{Hooks: []vendorPluginCommand{{Type: "prompt"}, {Type: "other"}}}},
	})
	if err == nil || err.Error() != `hook type "prompt" is not supported; only type "command" maps onto agent-plugin.yaml` || len(value.Artifacts.Hooks) != 0 {
		t.Fatalf("first vendor hook type: %v", err)
	}
	for _, tc := range []struct {
		events map[string][]vendorPluginGroup
		want   string
	}{
		{map[string][]vendorPluginGroup{"BeforeAll": nil, "Stop": {{Hooks: []vendorPluginCommand{{Type: "prompt"}}}}}, `hook event "BeforeAll" is outside the v1 vocabulary; use a v1 Tessl event or drop the hook`},
		{map[string][]vendorPluginGroup{"Stop": {{Hooks: []vendorPluginCommand{{Command: "python hooks/unknown.py"}, {Type: "prompt"}}}}}, `hook command "python hooks/unknown.py" is outside the closed Tessl grammar; use bash with ${TESSL_PLUGIN_DIR}/ or drop the hook`},
	} {
		err := appendVendorHooks(&value, tc.events)
		if err == nil || err.Error() != tc.want {
			t.Fatalf("first vendor error=%v; want %s", err, tc.want)
		}
	}
	err = appendVendorNativeHooks(&value, map[string]map[string][]vendorPluginGroup{
		"claude-code": {"Stop": {{Hooks: []vendorPluginCommand{
			{Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/one.sh"}},
			{Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/two.sh"}},
		}}}},
	})
	const want = "native hook \"hooks/one.sh\" would widen across agents; move it into hooks or declare it identically for claude-code, codex, cursor"
	if err == nil || err.Error() != want || len(ManualMigrationErrors(err)) != 1 || len(value.Artifacts.Hooks) != 0 {
		t.Fatalf("first vendor widening error: %v", err)
	}
	_, err = SynthesizeVendorManifest(fstest.MapFS{
		".tessl-plugin/plugin.json": {Data: []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"prompt"}]}]},"nativeHooks":{"claude-code":{"Stop":[{"hooks":[{"command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/one.sh"]}]}]}}}`)},
	}, "example/manual", "1.2.3")
	if err == nil || err.Error() != `hook type "prompt" is not supported; only type "command" maps onto agent-plugin.yaml` {
		t.Fatalf("consensus error must precede native processing: %v", err)
	}
}

func TestVendorNativeHooksFindWideningAfterUnsupportedType(t *testing.T) {
	value, err := SynthesizeVendorManifest(fstest.MapFS{
		".tessl-plugin/plugin.json": {Data: []byte(`{"nativeHooks":{"claude-code":{"Stop":[{"hooks":[{"type":"prompt"},{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/one.sh"]}]}]}}}`)},
	}, "example/manual", "1.2.3")
	var conversion *Error
	const want = `native hook "hooks/one.sh" would widen across agents; move it into hooks or declare it identically for claude-code, codex, cursor`
	if !errors.As(err, &conversion) || conversion.Code != CodeAgentWidening || conversion.Field != "hooks/one.sh" || err.Error() != want {
		t.Fatalf("native hook widening after unsupported type: %v", err)
	}
	if len(ManualMigrationErrors(err)) != 1 || len(value.Artifacts.Hooks) != 0 {
		t.Fatalf("vendor refusal emitted hooks or multiple errors: %+v, %v", value, err)
	}
}

func TestConsensusHooksAreNotWidening(t *testing.T) {
	t.Parallel()

	plugin := &PluginManifest{
		Hooks: map[string][]HookGroup{
			"Stop": {{Hooks: []HookCommand{{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/stop.sh"}}}}},
		},
		NativeHooks: map[string]map[string][]HookGroup{
			"claude-code": {"Stop": {{Hooks: []HookCommand{{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/stop.sh"}}}}}},
		},
	}
	hooks, err := mapPluginHooks(plugin)
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 || !hooks[0].Consensus {
		t.Fatalf("hooks = %#v", hooks)
	}
}

func TestAgentWideningEqualCardinalityBlocks(t *testing.T) {
	t.Parallel()

	plugin := &PluginManifest{NativeHooks: map[string]map[string][]HookGroup{
		"claude-code": {"Stop": {{Hooks: []HookCommand{{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/stop.sh"}}}}}},
		"codex":       {"Stop": {{Hooks: []HookCommand{{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/stop.sh"}}}}}},
		"windsurf":    {"Stop": {{Hooks: []HookCommand{{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/stop.sh"}}}}}},
	}}
	_, err := mapPluginHooks(plugin)
	var conv *Error
	if !errors.As(err, &conv) || conv.Code != CodeAgentWidening {
		t.Fatalf("err = %v", err)
	}
}

func TestNativeHooksForEveryAdapterAreNotWidening(t *testing.T) {
	t.Parallel()

	plugin := &PluginManifest{NativeHooks: map[string]map[string][]HookGroup{
		"claude-code": {"Stop": {{Hooks: []HookCommand{{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/stop.sh"}}}}}},
		"codex":       {"Stop": {{Hooks: []HookCommand{{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/stop.sh"}}}}}},
		"cursor":      {"Stop": {{Hooks: []HookCommand{{Type: "command", Command: "bash", Args: []string{"${TESSL_PLUGIN_DIR}/hooks/stop.sh"}}}}}},
	}}
	hooks, err := mapPluginHooks(plugin)
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 {
		t.Fatalf("hooks = %#v", hooks)
	}

	plugin.NativeHooks["windsurf"] = plugin.NativeHooks["cursor"]
	hooks, err = mapPluginHooks(plugin)
	if err != nil || len(hooks) != 1 {
		t.Fatalf("all supported adapters plus a foreign adapter: hooks = %#v, err = %v", hooks, err)
	}
}

func TestFlatCursorCommand(t *testing.T) {
	plugin, err := decodePlugin([]byte(`{"nativeHooks":{"cursor":{"sessionEnd":[{"command":"bash \"${TESSL_PLUGIN_DIR}/skills/release/native-hook.sh\" session-end"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	commands := plugin.NativeHooks["cursor"]["sessionEnd"][0].Hooks
	if len(commands) != 1 {
		t.Fatal(commands)
	}
	parsed, err := ParseHookCommand(commands[0].Command, commands[0].Args)
	if err != nil || parsed.Path != "skills/release/native-hook.sh" || len(parsed.Args) != 1 || parsed.Args[0] != "session-end" {
		t.Fatalf("%+v, %v", parsed, err)
	}
}

func TestRejectInvalidCommandGroups(t *testing.T) {
	for _, tc := range []struct{ manifest, want string }{
		{`{"hooks":{"Stop":[{"command":"bash \"${TESSL_PLUGIN_DIR}/hooks/stop.sh\""}]}}`, "flat command"},
		{`{"nativeHooks":{"claude-code":{"Stop":[{"command":"bash \"${TESSL_PLUGIN_DIR}/hooks/stop.sh\""}]}}}`, "flat command"},
		{`{"nativeHooks":{"codex":{"Stop":[{"command":"bash \"${TESSL_PLUGIN_DIR}/hooks/stop.sh\""}]}}}`, "flat command"},
		{`{"nativeHooks":{"cursor":{"sessionEnd":[{"hooks":[]}]}}}`, "requires a flat command"},
		{`{"nativeHooks":{"cursor":{"Stop":[{"command":"bash \"${TESSL_PLUGIN_DIR}/hooks/stop.sh\"","hooks":[]}]}}}`, "combine"},
	} {
		_, conversionErr := decodePlugin([]byte(tc.manifest))
		_, vendorErr := SynthesizeVendorManifest(fstest.MapFS{pluginManifestRel: &fstest.MapFile{Data: []byte(tc.manifest)}}, "example/demo", "1.0.0")
		for reader, err := range map[string]error{"conversion": conversionErr, "vendor": vendorErr} {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s read %s: got %v, want %q", reader, tc.manifest, err, tc.want)
			}
		}
	}
}
