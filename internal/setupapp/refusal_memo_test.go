package setupapp

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

func TestInstalledAgentNoticeChecksEachSelectionOnce(t *testing.T) {
	root := t.TempDir()
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex"}, Freshness: "none",
			Dependencies: []dependency.Declaration{{Source: "github:example/first", Requested: "latest"}}},
		Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.LockedDependency{{
			Source: "github:example/first", Requested: "latest", Kind: dependency.ResolutionRelease, ReleaseID: 1, Tag: "v1.0.0",
			Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("0", 64),
		}}},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	application := installedApplication(succeeding(), &recordingPrompter{}, nil, "claude", "codex", "grok")
	checks := map[string]int{}
	application.check = func(_ context.Context, _ *os.Root, state *dependency.State, _ []byte, _ []string) error {
		checks[strings.Join(state.Project.Agents, ",")]++
		return nil
	}
	if _, stderr, exitCode := runSetupCLI(t, application, "check", "--project", root); exitCode != 0 || !strings.Contains(stderr, "--agent claude-code --agent codex --agent grok") {
		t.Fatalf("check exit = %d, stderr = %q", exitCode, stderr)
	}
	for agents, count := range checks {
		if count != 1 {
			t.Errorf("checked %s %d times", agents, count)
		}
	}
	if len(checks) == 0 {
		t.Fatal("the notice ran no capability check")
	}
}
