package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestInitializeRetainsInstructionSourceAfterStateWriteFailure(t *testing.T) {
	const prose = "# Project instructions\n"
	root := projectWith(t, map[string]string{"AGENTS.md": prose})
	for _, args := range [][]string{{"init", "-q"}, {"add", "--", "AGENTS.md"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	// An invalid selection fails state validation after migration has copied the source.
	_, err := Initialize(t.Context(), root, Selection{Freshness: "invalid"}, false, nil)
	name := realize.ProjectInstructionsPath
	if err == nil || !strings.Contains(err.Error(), "freshness has unsupported policy") ||
		!strings.Contains(err.Error(), name+" was created") {
		t.Errorf("Initialize() error = %v, want state failure and creation of %s", err, name)
	}
	if content, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(content) != prose {
		t.Errorf("retained source = %q, %v, want %q", content, err, prose)
	}
}
