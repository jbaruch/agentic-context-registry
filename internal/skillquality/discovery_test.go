//go:build !windows

package skillquality

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// The fake process cannot finish until it is interrupted or the test releases it.
func blockReview(t *testing.T, executable string) string {
	t.Helper()
	path := executable + ".block"
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	release, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := release.WriteString("done\n"); err != nil {
			t.Error(err)
		}
		if err := release.Close(); err != nil {
			t.Error(err)
		}
	})
	return `read -r release < "$0.block"` + "\n"
}

const interruptReview = `kill -INT "$PPID"` + "\n"

func TestReviewSelectionWithCursorHint(t *testing.T) {
	project, bin := t.TempDir(), t.TempDir()
	for _, name := range []string{"claude", "agent"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	code, out, stderr := runFixtureCLI(t, bin, "", nil, "review", "--project", project, "my skill")
	want := "acr review --runner claude-code --project " + diagnostic.SingleQuote(project) + " -- 'my skill'\nIf agent"
	if code != 0 || !strings.Contains(out, want) {
		t.Fatalf("selection: %d %s %s", code, out, stderr)
	}
}

func TestReviewRecognizesEveryNativeCLI(t *testing.T) {
	t.Parallel()
	project, bin := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(project, "SKILL.md"), reviewSkill)
	code, empty, stderr := runReviewFixture(t, bin, project, "", "SKILL.md")
	if code != 0 {
		t.Fatalf("empty inventory: %s", stderr)
	}
	discovery := decodeQuality(t, empty).Result
	if runners := discovery.Runners; runners == nil || len(runners) != 0 {
		t.Fatalf("empty PATH inventory: %v", runners)
	}
	want := "acr review --runner claude-code --json --project " + diagnostic.SingleQuote(project) + " -- SKILL.md"
	if !strings.Contains(discovery.Instructions, want) {
		t.Errorf("missing review command: %s", discovery.Instructions)
	}
	for _, name := range []string{"claude", "codex", "cursor-agent", "agy", "grok", "copilot"} {
		path := filepath.Join(bin, name)
		if err := os.WriteFile(path, []byte("#!/bin/bash\nset -euo pipefail\nprintf started > \"$0.started\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	code, out, stderr := runReviewFixture(t, bin, project, "")
	if code != 0 {
		t.Fatalf("installed inventory: %s", stderr)
	}
	if got := decodeQuality(t, out).Result.Runners; !reflect.DeepEqual(got, setup.SupportedAgents()) {
		t.Fatalf("detected %v", got)
	}
	code, _, stderr = runReviewFixture(t, bin, project, "", "--runner", "typo", "--runner", "claude")
	if code != cli.ExitUsage || !strings.Contains(stderr, "one --runner") {
		t.Fatalf("repeated runner returned %d: %s", code, stderr)
	}
	started, err := filepath.Glob(filepath.Join(bin, "*.started"))
	if err != nil || len(started) != 0 {
		t.Fatalf("unexpected launches: %v (%v)", started, err)
	}
}
