package copilot

import (
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// Copilot runs the built-in update check through its own hook at a Git root
// and skips it elsewhere; realization turns the skip into acr outdated advice.
func TestFreshnessSkipNoticeOnlyOutsideAGitRoot(t *testing.T) {
	freshness := adapter.Package{Source: "github:jbaruch/agentic-context-registry", Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{Hooks: []manifest.HookArtifact{{
		ID: "freshness-session-start", Event: manifest.HookSessionStart, Path: "internal/freshness/session-start.sh",
	}}}}}
	for _, test := range []struct {
		name    string
		copilot Adapter
		skipped bool
	}{
		{"Git root", Adapter{GitRoot: true}, false},
		{"outside a Git root", Adapter{}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			notices, err := adapter.CheckCapabilities([]adapter.Adapter{test.copilot, codex.Adapter{}}, []adapter.Package{freshness})
			if err != nil {
				t.Fatal(err)
			}
			if !test.skipped {
				if len(notices) != 0 {
					t.Fatalf("notices = %+v, want none", notices)
				}
				return
			}
			if len(notices) != 1 || !strings.HasPrefix(notices[0].Message, "Copilot skipped github:jbaruch/agentic-context-registry") {
				t.Fatalf("notices = %+v", notices)
			}
		})
	}
}
