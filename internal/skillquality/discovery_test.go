//go:build !windows

package skillquality

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// Run the public CLI in a child so each fixture can supply its own PATH.
func TestMain(m *testing.M) {
	if len(os.Args) < 3 || os.Args[1] != "review-fixture" {
		os.Exit(m.Run())
	}
	ctx := context.Background()
	if os.Args[2] == "deadline" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
	}
	os.Exit(cli.New(os.Stdout, os.Stderr, NewApplication(nil), cli.Build{}).Run(ctx, os.Args[3:]))
}

func runReviewFixture(t *testing.T, bin, project, mode string, args ...string) (int, string, string) {
	t.Helper()
	argv := append([]string{"review-fixture", mode, "review", "--project", project, "--json"}, args...)
	cmd := exec.CommandContext(t.Context(), os.Args[0], argv...)
	cmd.Env = append(os.Environ(), "PATH="+bin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()
}

func TestReviewRecognizesEveryNativeCLI(t *testing.T) {
	t.Parallel()
	project, bin := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(project, "SKILL.md"), reviewSkill)
	code, empty, stderr := runReviewFixture(t, bin, project, "")
	if code != 0 {
		t.Fatalf("empty inventory: %s", stderr)
	}
	if runners := decodeQuality(t, empty).Result.Runners; runners == nil || len(runners) != 0 {
		t.Fatalf("empty PATH inventory: %v", runners)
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
	for _, name := range []string{"cursor", "antigravity", "grok", "copilot"} {
		code, _, stderr := runReviewFixture(t, bin, project, "", "SKILL.md", "--runner", name)
		if code != cli.ExitOperational || !strings.Contains(stderr, `"code":"review_runner_unavailable"`) || !strings.Contains(stderr, name) ||
			!strings.Contains(stderr, "session") {
			t.Errorf("%s refusal: %s", name, stderr)
		}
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
