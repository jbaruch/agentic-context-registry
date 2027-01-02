// Package setup owns the domain half of the interactive setup flow: detecting
// which agents a project already uses, and writing the answered selections
// into agents.yaml. It holds no prompter and reads no stream, so every
// behavior here is testable without a terminal.
package setup

import (
	"context"
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/antigravity"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/copilot"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/cursor"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/grok"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/opencode"
)

// SupportedAgents lists every adapter a project may select, in stable order.
func SupportedAgents() []string {
	return []string{"claude-code", "codex", "cursor", "antigravity", "grok", "copilot", "opencode"}
}

// RunnerAgents lists the agents acr review and acr eval can drive as runners.
// OpenCode takes part in realization but has no runner, so it is not listed.
func RunnerAgents() []string {
	return []string{"claude-code", "codex", "cursor", "antigravity", "grok", "copilot"}
}

// Detect reports which supported agents the project tree already shows
// evidence of, sorted. It writes nothing, and absence of evidence is not an
// error: a project with no agent files detects an empty set.
func Detect(ctx context.Context, project adapter.Snapshot) ([]string, error) {
	adapters := []adapter.Adapter{claudecode.New(), codex.New(), cursor.New(), antigravity.Adapter{}, grok.New(), copilot.New(), opencode.New()}
	detected := make([]string, 0, len(adapters))
	for _, candidate := range adapters {
		descriptor := candidate.Descriptor()
		detection, err := candidate.Detect(ctx, adapter.DetectRequest{Project: project})
		if err != nil {
			return nil, diagnostic.WithAdvice(fmt.Errorf("detect %s: %w", descriptor.ID, err), "fix the reported project file or pass --agent to select adapters explicitly")
		}
		if detection.Detected {
			detected = append(detected, descriptor.ID)
		}
	}
	sort.Strings(detected)
	return detected, nil
}
