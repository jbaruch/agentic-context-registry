package setupapp

import (
	"context"
	"reflect"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

func TestTesterReverifyConfiguredNonInteractiveInitNeverDetects(t *testing.T) {
	t.Parallel()

	root := storedProject(t)
	before := hashTree(t, root)
	prompter := &recordingPrompter{interactive: true}
	application := NewApplication(nil, prompter, setup.Host{})
	application.detect = func(context.Context, string) ([]string, error) {
		panic("configured non-interactive init called the detector")
	}

	stdout, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("stored selection = %#v, want codex", got)
	}
	if len(prompter.asked) != 0 {
		t.Fatalf("non-interactive init asked questions: %#v", prompter.asked)
	}
	if after := hashTree(t, root); !reflect.DeepEqual(after, before) {
		t.Fatalf("configured non-interactive init changed the tree:\n before %#v\n after  %#v", before, after)
	}
}
