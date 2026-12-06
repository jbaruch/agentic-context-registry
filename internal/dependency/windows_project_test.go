package dependency

import (
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestCheckWindowsCodexTarget(t *testing.T) {
	hook := realize.Entry{Adapter: "codex", Source: "github:example/windows-hook", ArtifactID: "gate",
		SourcePath: "hooks/gate.ps1", ArtifactKind: realize.ArtifactFile}
	structured := hook
	structured.ArtifactKind = realize.ArtifactStructuredEntry
	foreign := structured
	foreign.Adapter = "cursor"
	unix := structured
	unix.SourcePath = "hooks/gate.sh"
	runtime := adapter.WindowsHookTranslatorOwner
	runtimeEntry := realize.Entry{Adapter: "codex", Source: runtime.Source, ArtifactID: runtime.ArtifactID,
		SourcePath: runtime.SourcePath, ArtifactKind: realize.ArtifactFile}
	for _, tc := range []struct {
		name, target, owner string
		entries             []realize.Entry
		allowed             bool
	}{
		{"root instructions", "AGENTS.md", "", nil, true},
		{"alternate instructions", "AGENTS.override.md", "", nil, false},
		{"hook registration", ".codex/config.toml", "", []realize.Entry{structured}, true},
		{"last hook removal", ".codex/config.toml", "", nil, true},
		{"foreign registration", ".codex/config.toml", "", []realize.Entry{foreign}, false},
		{"Unix registration", ".codex/config.toml", "", []realize.Entry{unix}, false},
		{"non-structured config", ".codex/config.toml", "", []realize.Entry{hook}, false},
		{"hook file", ".codex/hooks/acr__example__windows-hook__gate/gate.ps1", "", []realize.Entry{hook}, true},
		{"unrelated hook file", ".codex/hooks/custom/gate.ps1", "", []realize.Entry{hook}, false},
		{"standalone script", ".codex/scripts/acr__example__windows-hook__gate/gate.ps1", "", []realize.Entry{hook}, false},
		{"translator", ".codex/hooks/acr-hook-windows.py", "", []realize.Entry{runtimeEntry}, true},
		{"unrelated translator owner", ".codex/hooks/acr-hook-windows.py", "", []realize.Entry{hook}, false},
		{"coordinator ownership", "AGENTS.md", realize.OwnerCoordinator, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckWindowsCodexTarget(tc.target, tc.owner, tc.entries); (err == nil) != tc.allowed {
				t.Fatalf("target %q allowed = %t, want %t (%v)", tc.target, err == nil, tc.allowed, err)
			}
		})
	}
}
