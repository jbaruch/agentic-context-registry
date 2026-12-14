package migrateapp

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

func TestVendorUnsupportedHookTypeRefusesWithoutWriting(t *testing.T) {
	for _, tc := range []struct{ name, event, hookType, field, operand, path string }{
		{name: "unknown event", event: "BeforeCoffee", hookType: "command", field: "BeforeCoffee", operand: "BeforeCoffee", path: "hooks/check.sh"},
		{name: "unsupported hook type", event: "SessionStart", hookType: "prompt", field: "type", operand: "prompt", path: "rules"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			const packageRoot = ".tessl/plugins/example/orphan"
			writeFile(t, root, packageRoot+"/hooks/check.sh", []byte("#!/bin/sh\nexit 0\n"), 0o755)
			writeJSON(t, root, packageRoot+"/.tessl-plugin/plugin.json", map[string]any{
				"name": "example/orphan", "version": "legacy", "rules": []string{"rules"}, "skills": []string{"skills"},
				"hooks": map[string]any{tc.event: []any{map[string]any{"hooks": []any{map[string]any{
					"type": tc.hookType, "command": "bash", "args": []string{"${TESSL_PLUGIN_DIR}/" + tc.path},
				}}}}},
			})
			before := hashTreeWithModes(t, root)
			stdout, stderr, exit := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl", "--dry-run", "--json", "--project", root)
			if exit != cli.ExitSuccess || stderr != "" {
				t.Fatalf("inventory: exit=%d stdout=%q stderr=%q", exit, stdout, stderr)
			}
			report := decodeReport(t, stdout)
			unsupported := false
			for _, pkg := range report.Packages {
				for _, artifact := range pkg.Artifacts {
					unsupported = unsupported || artifact.Kind == "hook" && artifact.Classification == "unsupported"
				}
			}
			if !unsupported {
				t.Fatalf("inventory did not retain the unsupported hook: %#v", report.Packages)
			}
			application := &Application{service: newService(vendorPanicRemote{}), fallback: cli.UnavailableApplication{}}
			stdout, stderr, exit = runCLI(t, application, "migrate", "tessl", "--vendor-unmapped", "--json", "--project", root)
			var envelope reverifyEnvelope
			if err := json.Unmarshal([]byte(stderr), &envelope); exit != cli.ExitOperational || stdout != "" || err != nil {
				t.Fatalf("vendor refusal: exit=%d stdout=%q stderr=%q decode=%v", exit, stdout, stderr, err)
			}
			if envelope.OK || envelope.Error.Code != tesslplugin.CodeUnmappedField ||
				envelope.Error.Field != tc.field || !strings.Contains(envelope.Error.Message, tc.operand) {
				t.Fatalf("vendor refusal = %+v, want unmapped field %q naming %q", envelope, tc.field, tc.operand)
			}
			if after := hashTreeWithModes(t, root); !mapsEqual(before, after) {
				t.Fatal("unsupported hook refusal changed the project")
			}
			if _, err := os.Stat(filepath.Join(root, ".agents")); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("unsupported hook refusal created .agents: %v", err)
			}
		})
	}
}

func TestVendorSingleAgentNativeHookNeverWidens(t *testing.T) {
	root := writeUnmappedConsumer(t)
	packageRoot := filepath.Join(root, ".tessl/plugins/example/orphan")
	if err := os.MkdirAll(filepath.Join(packageRoot, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageRoot, "hooks/claude-only.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pluginJSON := []byte(`{"name":"example/orphan","version":"legacy","rules":["rules"],"skills":["skills"],"nativeHooks":{"claude-code":{"SessionStart":[{"hooks":[{"type":"command","command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/claude-only.sh"]}]}]}}}`)
	if err := os.WriteFile(filepath.Join(packageRoot, ".tessl-plugin/plugin.json"), pluginJSON, 0o644); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, root)
	application := &Application{service: newService(vendorPanicRemote{}), fallback: cli.UnavailableApplication{}}

	stdout, stderr, exitCode := runCLI(t, application, "migrate", "tessl", "--vendor-unmapped", "--json", "--project", root)
	if exitCode != cli.ExitOperational || stdout != "" {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	var envelope struct {
		OK    bool `json:"ok"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatalf("decode CLI error %q: %v", stderr, err)
	}
	if envelope.OK || envelope.Error.Code != tesslplugin.CodeAgentWidening {
		t.Fatalf("single-agent native hook refusal = %#v, want %s", envelope, tesslplugin.CodeAgentWidening)
	}
	for _, want := range []string{"hooks/claude-only.sh", "claude-code", "codex", "cursor"} {
		if !strings.Contains(envelope.Error.Message, want) {
			t.Fatalf("single-agent native hook refusal = %#v, want %q", envelope, want)
		}
	}
	if after := hashTree(t, root); !mapsEqual(before, after) {
		t.Fatalf("single-agent native hook refusal changed project: before=%v after=%v", before, after)
	}
	for _, generated := range []string{".agents", ".codex/hooks", ".cursor/hooks"} {
		if _, err := os.Stat(filepath.Join(root, generated)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("single-agent native hook created %s: %v", generated, err)
		}
	}
}
