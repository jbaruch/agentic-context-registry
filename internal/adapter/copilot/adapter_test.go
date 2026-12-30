package copilot

import (
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// Copilot gets no update check of its own, so its notice says what it lacks
// in plain words for text output and keeps the original message for JSON.
func TestFreshnessSkipNoticeIsPlain(t *testing.T) {
	freshness := adapter.Package{Source: "github:jbaruch/agentic-context-registry", Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{Hooks: []manifest.HookArtifact{{
		ID: "freshness-session-start", Event: manifest.HookSessionStart, Path: "internal/freshness/session-start.sh",
	}}}}}
	for _, test := range []struct {
		name    string
		copilot Adapter
		text    string
	}{
		{"Git root", Adapter{GitRoot: true}, "Copilot checks for package updates at session start only when Claude Code is also selected."},
		{"outside a Git root", Adapter{}, "Copilot runs no project hooks here, so it will not check for package updates at session start."},
	} {
		t.Run(test.name, func(t *testing.T) {
			notices, err := adapter.CheckCapabilities([]adapter.Adapter{test.copilot, codex.Adapter{}}, []adapter.Package{freshness})
			if err != nil {
				t.Fatal(err)
			}
			if len(notices) != 1 || notices[0].TextMessage != test.text || !strings.HasPrefix(notices[0].Message, "Copilot skipped github:jbaruch/agentic-context-registry") {
				t.Fatalf("notices = %+v", notices)
			}
		})
	}
}
