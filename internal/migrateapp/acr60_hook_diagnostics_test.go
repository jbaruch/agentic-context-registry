package migrateapp

import (
	"context"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
)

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
