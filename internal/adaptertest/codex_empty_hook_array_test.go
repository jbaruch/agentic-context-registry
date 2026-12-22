package adaptertest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/pelletier/go-toml/v2"
)

// Issue #475: `SessionStart = []` under [hooks] means "no hooks"; the managed
// [[hooks.SessionStart]] group replaces it, and uninstall leaves valid TOML
// without restoring the empty array.
func TestCodexEmptyHookArrayYieldsToManagedGroup(t *testing.T) {
	fixture := filepath.Join("testdata", "freshness-session-start")
	loaded, err := manifest.Load(filepath.Join(fixture, "package"))
	if err != nil {
		t.Fatal(err)
	}
	const sessionEnd = "[[hooks.SessionEnd]]\n[[hooks.SessionEnd.hooks]]\ntype = \"command\"\ncommand = \"user-command\"\n"
	cases := map[string]struct {
		config  string
		refused bool
	}{
		"minimal":   {config: "[hooks]\nSessionStart = []\n"},
		"empty":     {config: "[hooks]\nSessionStart = []\nUserPromptSubmit = []\n\n" + sessionEnd},
		"non-empty": {config: "[hooks]\nSessionStart = [{ hooks = [] }]\n\n" + sessionEnd, refused: true},
		"comments":  {config: "[hooks]\nSessionStart = [\n# keep\n]\n", refused: true},
		"duplicate": {config: "[hooks]\nSessionStart = []\n\n[[hooks.SessionStart]]\n", refused: true},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			projectRoot := t.TempDir()
			configPath := filepath.Join(projectRoot, ".codex", "config.toml")
			if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, []byte(test.config), 0o644); err != nil {
				t.Fatal(err)
			}
			pkg := adapter.Package{Source: "github:" + loaded.Name, Root: os.DirFS(filepath.Join(fixture, "package")), Manifest: loaded}
			coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), codex.New())
			if err != nil {
				t.Fatal(err)
			}
			snapshot := adapter.NewFSSnapshot(os.DirFS(projectRoot))
			ledger := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}
			intents, err := coordinator.Realize(context.Background(), snapshot, []adapter.Package{pkg}, ledger)
			if test.refused {
				if err == nil {
					t.Fatal("conflicting inline hook array accepted")
				}
				return
			}
			if err != nil {
				t.Fatalf("empty hook array refused: %v", err)
			}
			apply := func(intents []realize.Intent) {
				t.Helper()
				if _, err := realize.NewEngine().Run(projectRoot, ledger, intents, realize.ModeApply, func(next realize.Ledger) error {
					ledger = next
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			apply(intents)
			unchanged, err := coordinator.Realize(context.Background(), snapshot, []adapter.Package{pkg}, ledger)
			if err != nil {
				t.Fatal(err)
			}
			if plan, err := realize.NewEngine().Run(projectRoot, ledger, unchanged, realize.ModeCheck, nil); err != nil || plan.HasChanges() {
				t.Fatalf("check after realize = %#v, %v", plan, err)
			}
			realized, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{strings.Replace(test.config, "SessionStart = []", "", 1), "[[hooks.SessionStart]]", "freshness-session-start/session-start.sh"} {
				if !strings.Contains(string(realized), want) {
					t.Fatalf("realized config lacks %q:\n%s", want, realized)
				}
			}
			if strings.Contains(string(realized), "SessionStart = []") {
				t.Fatalf("empty array kept beside the managed group:\n%s", realized)
			}
			apply(unchanged)
			if again, err := os.ReadFile(configPath); err != nil || string(again) != string(realized) {
				t.Fatalf("second apply changed the config: %v\n%s", err, again)
			}
			intents, err = coordinator.Realize(context.Background(), snapshot, nil, ledger, map[string]adapter.TargetOptions{
				".codex/config.toml": {ConfigFormat: adapter.ConfigTOML},
			})
			if err != nil {
				t.Fatal(err)
			}
			apply(intents)
			removed, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			var decoded map[string]any
			if err := toml.Unmarshal(removed, &decoded); err != nil {
				t.Fatalf("uninstalled config is invalid TOML: %v\n%s", err, removed)
			}
			if strings.TrimSpace(string(removed)) != strings.TrimSpace(strings.Replace(test.config, "SessionStart = []", "", 1)) {
				t.Fatalf("uninstalled config = %s", removed)
			}
		})
	}
}
