package preserve

import (
	"bytes"
	"context"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// TestMarkdownFinalRemovalTransitionsToUnmanaged covers issue #55: the final
// removal from a shared Markdown target kept shared ownership on its
// candidate, and the realization planner refuses that transition, so uninstall
// failed on AGENTS.md and CLAUDE.md.
func TestMarkdownFinalRemovalTransitionsToUnmanaged(t *testing.T) {
	t.Parallel()

	initial := compileMissingMarkdown(t, testMarkdownInsertion("rule-a", "managed\n"))
	prefix := []byte("# user\nkeep\n")
	suffix := []byte("tail\n")
	content := append(append(append([]byte(nil), prefix...), initial.Candidate.Content...), suffix...)
	previous := markdownTarget("AGENTS.md", content, realize.OwnershipShared, initial.Managed)
	observed := observedFile("AGENTS.md", content)

	removed, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target: adapter.SharedTarget{Path: "AGENTS.md", Observed: &observed, Previous: &previous},
	})
	if err != nil {
		t.Fatalf("CompileMarkdown() error = %v", err)
	}
	if removed.Action != realize.ActionRemove || removed.Candidate == nil {
		t.Fatalf("removal = %#v, want a final removal with a candidate", removed)
	}
	if removed.Candidate.Ownership != realize.OwnershipUnmanaged {
		t.Errorf("candidate ownership = %q, want %q", removed.Candidate.Ownership, realize.OwnershipUnmanaged)
	}
	want := append(append([]byte(nil), prefix...), suffix...)
	if !bytes.Equal(removed.Candidate.Content, want) {
		t.Errorf("candidate content = %q, want the unmanaged bytes %q", removed.Candidate.Content, want)
	}
	if observed.Mode.Perm() != removed.Candidate.Mode.Perm() {
		t.Errorf("candidate mode = %v, want the observed %v", removed.Candidate.Mode.Perm(), observed.Mode.Perm())
	}

	t.Run("formerly generated host with user appendix", func(t *testing.T) {
		generated := markdownTarget("AGENTS.md", initial.Candidate.Content, realize.OwnershipGenerated, initial.Managed)
		human := []byte("user notes\r\nno trailing newline")
		appended := observedFile("AGENTS.md", append(bytes.Clone(initial.Candidate.Content), human...))
		appended.Mode = 0o640
		got, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
			Target: adapter.SharedTarget{Path: "AGENTS.md", Observed: &appended, Previous: &generated},
		})
		if err != nil {
			t.Fatalf("CompileMarkdown() error = %v", err)
		}
		if got.Action != realize.ActionRemove || got.Candidate == nil || len(got.Notices) != 0 || len(got.Managed) != 0 {
			t.Fatalf("removal = %#v, want a final removal with a candidate and no notices", got)
		}
		if got.Candidate.Ownership != realize.OwnershipUnmanaged || got.Candidate.Mode != appended.Mode || !bytes.Equal(got.Candidate.Content, human) {
			t.Errorf("candidate = %#v, want unmanaged content %q with mode %v", got.Candidate, human, appended.Mode)
		}
		if proof := got.Proof; !proof.ManagedIntact || proof.ObservedHash != appended.Hash || len(proof.PreservedContent) != 1 || !bytes.Equal(proof.PreservedContent[0], human) {
			t.Errorf("proof = %#v, want intact managed content and preserved bytes %q", proof, human)
		}
	})

	t.Run("partial removal keeps shared ownership", func(t *testing.T) {
		first := testMarkdownInsertion("rule-a", "managed a\n")
		second := testMarkdownInsertion("rule-b", "managed b\n")
		both, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
			Target:  adapter.SharedTarget{Path: "AGENTS.md"},
			Desired: []adapter.MarkdownInsertion{first, second},
		})
		if err != nil {
			t.Fatalf("CompileMarkdown() error = %v", err)
		}
		bothContent := append([]byte("# user\n"), both.Candidate.Content...)
		bothPrevious := markdownTarget("AGENTS.md", bothContent, realize.OwnershipShared, both.Managed)
		bothObserved := observedFile("AGENTS.md", bothContent)
		partial, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
			Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: &bothObserved, Previous: &bothPrevious},
			Desired: []adapter.MarkdownInsertion{first},
		})
		if err != nil {
			t.Fatalf("CompileMarkdown() error = %v", err)
		}
		if partial.Action != realize.ActionEnsure || partial.Candidate == nil || partial.Candidate.Ownership != realize.OwnershipShared || bytes.Contains(partial.Candidate.Content, []byte("managed b")) {
			t.Errorf("partial removal = %#v, want a shared ensure without the second block", partial)
		}
	})

	t.Run("forced insert and removal keep a restrictive mode", func(t *testing.T) {
		original := []byte("user-owned\n")
		restricted := observedFile("AGENTS.md", original)
		restricted.Mode = 0o600
		inserted, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
			Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: &restricted, Force: true},
			Desired: []adapter.MarkdownInsertion{testMarkdownInsertion("rule-a", "managed\n")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(inserted.Candidate.Content, original) || inserted.Candidate.Ownership != realize.OwnershipShared || inserted.Candidate.Mode.Perm() != 0o600 {
			t.Fatalf("forced insert = %#v", inserted.Candidate)
		}
		sharedPrevious := markdownTarget("AGENTS.md", inserted.Candidate.Content, realize.OwnershipShared, inserted.Managed)
		withBlock := observedFile("AGENTS.md", inserted.Candidate.Content)
		withBlock.Mode = 0o600
		gone, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
			Target: adapter.SharedTarget{Path: "AGENTS.md", Observed: &withBlock, Previous: &sharedPrevious, Force: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		if gone.Action != realize.ActionRemove || gone.Candidate == nil || !bytes.Equal(gone.Candidate.Content, original) || gone.Candidate.Mode.Perm() != 0o600 {
			t.Fatalf("forced removal = %#v", gone)
		}
	})
}
