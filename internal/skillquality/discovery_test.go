//go:build !windows

package skillquality

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

func TestReviewRecognizesEveryNativeCLI(t *testing.T) {
	project, bin := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(project, "SKILL.md"), reviewSkill)
	t.Setenv("PATH", bin)
	empty, _ := runQuality(t, application{}, project, 0, "review", "--json")
	if runners := decodeQuality(t, empty).Result.Runners; runners == nil || len(runners) != 0 {
		t.Fatalf("empty PATH inventory: %v", runners)
	}
	for _, name := range []string{"claude", "codex", "cursor-agent", "agy", "grok", "copilot"} {
		path := filepath.Join(bin, name)
		if err := os.WriteFile(path, []byte("#!/bin/bash\nset -euo pipefail\nprintf started > \"$0.started\"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := runQuality(t, application{}, project, 0, "review", "--json")
	if got := decodeQuality(t, out).Result.Runners; !reflect.DeepEqual(got, setup.SupportedAgents()) {
		t.Fatalf("detected %v", got)
	}
	for _, name := range []string{"cursor", "antigravity", "grok", "copilot"} {
		_, stderr := runQuality(t, application{}, project, 1, "review", "SKILL.md", "--runner", name, "--json")
		if !strings.Contains(stderr, `"code":"review_runner_unavailable"`) || !strings.Contains(stderr, name) ||
			!strings.Contains(stderr, "session") {
			t.Errorf("%s refusal: %s", name, stderr)
		}
	}
	started, err := filepath.Glob(filepath.Join(bin, "*.started"))
	if err != nil || len(started) != 0 {
		t.Fatalf("unexpected launches: %v (%v)", started, err)
	}
}
