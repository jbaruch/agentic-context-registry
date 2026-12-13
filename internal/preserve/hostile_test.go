package preserve

import (
	"context"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func compileObservedMarkdown(t *testing.T, path string, content []byte, insertions ...adapter.MarkdownInsertion) adapter.SharedCompilation {
	t.Helper()
	compiled, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target: adapter.SharedTarget{Path: path, Observed: ptrObserved(path, content)}, Desired: insertions,
	})
	if err != nil {
		t.Fatal(err)
	}
	if compiled.Candidate == nil {
		t.Fatal("missing candidate")
	}
	return compiled
}

func ptrObserved(path string, content []byte) *adapter.ObservedFile {
	observed := observedFile(path, content)
	return &observed
}

func ptrTarget(target realize.Target) *realize.Target {
	return &target
}
