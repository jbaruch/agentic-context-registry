package freshnessapp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
)

// TestVerify8SessionStartHookExcludesVendoredAndKeepsUpstream mixes a vendored
// dependency with an ordinary GitHub dependency that is genuinely behind, and
// requires the session-start hook to surface exactly one of them.
//
// The vendored row has no upstream to advance to, so a notice about it is pure
// noise a user cannot act on -- but suppressing it must not suppress the real
// one that shares the run. The existing coverage checks the vendored row's
// Actionable() in isolation, which cannot catch an over-broad filter that drops
// the whole batch.
func TestVerify8SessionStartHookExcludesVendoredAndKeepsUpstream(t *testing.T) {
	t.Parallel()

	project := t.TempDir()
	writeProjectFile(t, project, "agents.yaml", "schemaVersion: 3\nfreshness: outdated\n")
	writeProjectFile(t, project, ".agents/registry.lock", "schemaVersion: 1\n")
	writeProjectFile(t, project, ".agents/packages/immutable.txt", "package bytes\n")
	writeProjectFile(t, project, ".codex/config.toml", "model = \"gpt-5\"\n")
	before := hashProjectTree(t, project)
	checker := &fakeOutdatedChecker{outdated: []dependency.OutdatedDependency{
		{Source: "vendor:example/orphan", Status: dependency.OutdatedVendored, CurrentContentHash: "sha256:" + strings.Repeat("c", 64)},
		{
			Status: dependency.OutdatedUpdate, Source: "github:example/plugin", CurrentTag: "v1.0.0", CurrentCommit: strings.Repeat("a", 40),
			LatestTag: "v1.1.0", LatestCommit: strings.Repeat("b", 40),
		},
	}}
	runner := NewRunner(freshness.Store{BaseDirectory: t.TempDir()}, func() time.Time { return runnerNow }, checker)
	result, err := runner.Run(context.Background(), project, freshness.PolicyOutdated)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Outdated) != 1 || result.Outdated[0].Source != "github:example/plugin" {
		t.Fatalf("hook reported %#v, want only the upstream dependency", result.Outdated)
	}
	if len(result.Notices) != 1 || result.Notices[0].Code != CodeOutdated {
		t.Fatalf("notices = %#v, want exactly the upstream outdated notice", result.Notices)
	}
	if strings.Contains(result.Notices[0].Message, "vendor:") {
		t.Fatalf("the vendored dependency leaked into the hook notice: %q", result.Notices[0].Message)
	}

	// A project whose every dependency is vendored has nothing to report and
	// must produce no notice rather than an empty "outdated" banner.
	vendorOnly := &fakeOutdatedChecker{outdated: []dependency.OutdatedDependency{
		{Source: "vendor:example/orphan", Status: dependency.OutdatedVendored},
	}}
	vendorRunner := NewRunner(freshness.Store{BaseDirectory: t.TempDir()}, func() time.Time { return runnerNow }, vendorOnly)
	vendorResult, err := vendorRunner.Run(context.Background(), project, freshness.PolicyOutdated)
	if err != nil {
		t.Fatal(err)
	}
	if len(vendorResult.Outdated) != 0 || len(vendorResult.Notices) != 0 {
		t.Fatalf("vendor-only project produced session-start output: %#v", vendorResult)
	}
	if after := hashProjectTree(t, project); after != before {
		t.Fatalf("the session-start hook changed the project tree: before %s, after %s", before, after)
	}
}
