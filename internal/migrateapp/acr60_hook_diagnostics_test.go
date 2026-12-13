package migrateapp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
)

func TestUnmappedPackagePreservesUnsupportedHookGuidance(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	selectReviewedMigrationPolicy(t, project)
	writeJSON(t, project, "tessl.json", map[string]any{
		"name": "consumer",
		"mode": "vendored",
		"dependencies": map[string]any{
			"example/alpha": map[string]string{"version": "1.0.0"},
		},
	})
	writeJSON(t, project, ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json", map[string]any{
		"name":    "example/alpha",
		"version": "1.0.0",
		"hooks": map[string]any{
			// The invalid event is enough to classify the hook. No script is present.
			"OnSession": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "command", "command": "bash",
				"args": []string{"${TESSL_PLUGIN_DIR}/hooks/unused.sh"},
			}}}},
		},
	})
	before := hashTree(t, project)
	github := &integrationGitHub{}
	application := &Application{service: newService(github), fallback: cli.UnavailableApplication{}}
	const mappingRefusal = `Tessl package "example/alpha" has no repository mapping`
	const hookPath = "example/alpha/hook/"
	const reason = "hook-event"
	const remedy = "update the hook event name in plugin.json to a supported value"
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			args := []string{"migrate", "tessl", "--dry-run", "--project", project}
			if format == "json" {
				args = append(args, "--json")
			}
			stdout, stderr, exitCode := runCLI(t, application, args...)
			if exitCode != cli.ExitOperational || stdout != "" {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			if format == "text" {
				for _, want := range []string{mappingRefusal, hookPath, reason, remedy} {
					if !strings.Contains(stderr, want) {
						t.Errorf("stderr missing %q:\n%s", want, stderr)
					}
				}
				return
			}
			var failure struct {
				OK    bool `json:"ok"`
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
				Result migrate.MigrationReport `json:"result"`
			}
			if err := json.Unmarshal([]byte(stderr), &failure); err != nil {
				t.Fatalf("decode failure: %v\nstderr: %s", err, stderr)
			}
			if failure.OK || failure.Error.Code != cli.CodeUnmappedPackage || !strings.Contains(failure.Error.Message, mappingRefusal) {
				t.Errorf("expected unmapped package failure, got %s", stderr)
			}
			if failure.Result.Wrote || failure.Result.FinalizationReady || len(failure.Result.Mappings) != 0 || len(failure.Result.Plan.Operations) != 0 {
				t.Errorf("refused migration reported progress, got %s", stderr)
			}
			notes := failure.Result.Notes
			if len(notes) != 1 || notes[0].Code != "unsupported" || !strings.HasPrefix(notes[0].Path, hookPath) || notes[0].Detail != reason || !strings.HasPrefix(notes[0].Remedy, remedy) {
				t.Errorf("expected unsupported hook guidance, got %+v", notes)
			}
		})
	}
	if github.latestCalls != 0 || github.resolveCalls != 0 || github.downloadCalls != 0 {
		t.Fatalf("unmapped package reached GitHub: %#v", github)
	}
	if after := hashTree(t, project); !mapsEqual(before, after) {
		t.Fatalf("unmapped migration changed tree\nbefore=%v\nafter=%v", before, after)
	}
}

// TestNonNilClientMigrateTessl_UnsupportedHookReasonAndRemedy is the non-nil-client
// regression for ACR #60: when migrate tessl runs through the full migration path
// (github client present), unsupported hook artifacts must surface their reason
// and remedy in the coexistence text and in the JSON notes, not just in the
// inventory-only (nil-client) path.
//
// This guards PR #304's policy advisory, which observed that the hook reason did
// not reach the report at all in the full migration path. Commit 667bb8e fixed
// the inventory-only path; this test covers the non-nil-client path.
func TestNonNilClientMigrateTessl_UnsupportedHookReasonAndRemedy(t *testing.T) {
	t.Parallel()

	// seedConsumer creates example/alpha with a valid SessionStart hook.
	// Overwrite the plugin.json with an unsupported event name so the hook
	// is classified as unsupported (reasonBadEvent) during inventory.
	root := seedConsumer(t)
	writeJSON(t, root, ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json", map[string]any{
		"name":    "example/alpha",
		"version": "1.0.0",
		"rules":   []string{"rules/always-rule.md"},
		"skills":  []string{"skills/review-change"},
		"hooks": map[string]any{
			// "OnSession" is not in nativeHookEvents, triggering reasonBadEvent.
			"OnSession": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "command", "command": "bash",
				"args": []string{"${TESSL_PLUGIN_DIR}/hooks/session-start.sh"},
			}}}},
		},
	})

	github := &integrationGitHub{
		release: dependency.Release{ID: 42, Tag: "v1.0.0"},
		commit:  strings.Repeat("a", 40),
		archive: migrationPackageArchive(t),
	}
	mappings, err := migrate.ParseInlineMappings([]string{"example/alpha=github:example/alpha@latest"})
	if err != nil {
		t.Fatal(err)
	}
	report, err := newService(github).Migrate(context.Background(), root, Options{DryRun: true, CLIMappings: mappings})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// The unsupported hook must appear in the coexistence notes with reason and remedy.
	var unsupportedNote *migrate.CoexistenceNote
	for i, note := range report.Notes {
		if note.Code == "unsupported" && strings.Contains(note.Path, "/hook/") {
			unsupportedNote = &report.Notes[i]
			break
		}
	}
	if unsupportedNote == nil {
		t.Fatalf("no unsupported hook note in notes:\n%#v", report.Notes)
	}
	if unsupportedNote.Detail != "hook-event" {
		t.Errorf("note Detail = %q, want %q", unsupportedNote.Detail, "hook-event")
	}
	if unsupportedNote.Remedy == "" {
		t.Errorf("note Remedy is empty; want the hook-event remedy")
	}

	// The coexistence text must surface the reason and remedy.
	text := migrate.FormatCoexistenceText(report)
	for _, want := range []string{"hook-event", "supported value"} {
		if !strings.Contains(text, want) {
			t.Errorf("coexistence text missing %q:\n%s", want, text)
		}
	}
}
