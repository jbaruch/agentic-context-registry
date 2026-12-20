package preserve

import (
	"bytes"
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestSharedCompilerCreatesGeneratedOnlyMarkdown(t *testing.T) {
	t.Parallel()
	insertion := testMarkdownInsertion("rule-a", "managed\n")
	got, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target: adapter.SharedTarget{Path: "CLAUDE.md"}, Desired: []adapter.MarkdownInsertion{insertion},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Action != realize.ActionEnsure || got.Candidate == nil || got.Candidate.Ownership != realize.OwnershipGenerated || len(got.Proof.PreservedContent) != 0 {
		t.Fatalf("compilation = %#v", got)
	}
	if !bytes.Contains(got.Candidate.Content, []byte("source=github:owner/pkg artifact=rule-a adapter=test-adapter prefix=none")) || len(got.Managed) != 1 {
		t.Fatalf("candidate = %q, managed = %#v", got.Candidate.Content, got.Managed)
	}
}

func TestMarkdownSplicesWithoutTouchingUnmanagedBytes(t *testing.T) {
	t.Parallel()
	initial := compileMissingMarkdown(t, testMarkdownInsertion("rule-a", "version one\n"))
	prefix := []byte{0xef, 0xbb, 0xbf, '#', ' ', 'u', 's', 'e', 'r', '\r', '\n'}
	suffix := []byte("mixed\nend-without-newline")
	content := append(append(append([]byte(nil), prefix...), initial.Candidate.Content...), suffix...)
	previous := markdownTarget("AGENTS.md", content, realize.OwnershipShared, initial.Managed)
	observed := observedFile("AGENTS.md", content)

	updated, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: &observed, Previous: &previous},
		Desired: []adapter.MarkdownInsertion{testMarkdownInsertion("rule-a", "version two\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Candidate == nil || !bytes.HasPrefix(updated.Candidate.Content, prefix) || !bytes.HasSuffix(updated.Candidate.Content, suffix) {
		t.Fatalf("candidate did not retain prefix/suffix: %q", updated.Candidate.Content)
	}
	if len(updated.Proof.PreservedContent) != 2 || !bytes.Equal(updated.Proof.PreservedContent[0], prefix) || !bytes.Equal(updated.Proof.PreservedContent[1], suffix) {
		t.Fatalf("preservation proof = %q", updated.Proof.PreservedContent)
	}
	if !bytes.Contains(updated.Candidate.Content, []byte("version two")) || bytes.Contains(updated.Candidate.Content, []byte("version one")) {
		t.Fatalf("candidate = %q", updated.Candidate.Content)
	}

	t.Run("unterminated original round trip", func(t *testing.T) {
		original := []byte("user text")
		notes := observedFile("notes.md", original)
		inserted, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
			Target: adapter.SharedTarget{Path: "notes.md", Observed: &notes}, Desired: []adapter.MarkdownInsertion{testMarkdownInsertion("rule-a", "managed\n")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if inserted.Candidate == nil || !bytes.Contains(inserted.Candidate.Content, []byte("prefix=lf")) ||
			len(inserted.Proof.PreservedContent) != 1 || !bytes.Equal(inserted.Proof.PreservedContent[0], original) {
			t.Fatalf("inserted = %#v", inserted)
		}
		notesPrevious := markdownTarget("notes.md", inserted.Candidate.Content, realize.OwnershipShared, inserted.Managed)
		withBlock := observedFile("notes.md", inserted.Candidate.Content)
		removed, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
			Target: adapter.SharedTarget{Path: "notes.md", Observed: &withBlock, Previous: &notesPrevious},
		})
		if err != nil {
			t.Fatal(err)
		}
		if removed.Action != realize.ActionRemove || removed.Candidate == nil || !bytes.Equal(removed.Candidate.Content, original) {
			t.Fatalf("removed = %#v", removed)
		}
	})

	t.Run("CRLF host gets CRLF block", func(t *testing.T) {
		crlf := []byte("# user\r\nkeep\r\n")
		crlfObserved := observedFile("AGENTS.md", crlf)
		compiled, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
			Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: &crlfObserved},
			Desired: []adapter.MarkdownInsertion{testMarkdownInsertion("rule-a", "managed\nsecond\n")},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(compiled.Candidate.Content, crlf) || bytes.Contains(bytes.ReplaceAll(compiled.Candidate.Content, []byte("\r\n"), nil), []byte{'\n'}) {
			t.Fatalf("CRLF host candidate = %q", compiled.Candidate.Content)
		}
	})

	t.Run("indented copied marker stays user content", func(t *testing.T) {
		indented := append([]byte("# notes\n  "), bytes.ReplaceAll(initial.Candidate.Content, []byte("\n"), []byte("\n  "))...)
		compiled := compileObservedMarkdown(t, "AGENTS.md", indented, testMarkdownInsertion("rule-b", "other\n"))
		if !bytes.HasPrefix(compiled.Candidate.Content, indented) {
			t.Fatalf("indented copied marker text was rewritten: %q", compiled.Candidate.Content)
		}
	})
}

func TestMarkdownTwoPackageBlocksAreStableAndIdempotent(t *testing.T) {
	t.Parallel()
	first := testMarkdownInsertion("rule-a", "first\n")
	second := testMarkdownInsertion("rule-b", "second\n")
	initial, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target: adapter.SharedTarget{Path: "AGENTS.md"}, Desired: []adapter.MarkdownInsertion{second, first},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(initial.Managed) != 2 || !bytes.Contains(initial.Candidate.Content, first.Body) || !bytes.Contains(initial.Candidate.Content, second.Body) {
		t.Fatalf("two-block compilation = %#v", initial)
	}
	previous := markdownTarget("AGENTS.md", initial.Candidate.Content, realize.OwnershipGenerated, initial.Managed)
	observed := observedFile("AGENTS.md", initial.Candidate.Content)
	repeated, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: &observed, Previous: &previous},
		Desired: []adapter.MarkdownInsertion{first, second},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(repeated.Candidate.Content, initial.Candidate.Content) {
		t.Fatalf("idempotent candidate changed\nfirst: %q\nnext:  %q", initial.Candidate.Content, repeated.Candidate.Content)
	}
}

func TestMarkdownPromotionIsStickyAndReportsCommit(t *testing.T) {
	t.Parallel()
	insertion := testMarkdownInsertion("rule-a", "managed v1\n")
	initial := compileMissingMarkdown(t, insertion)
	previous := markdownTarget("AGENTS.md", initial.Candidate.Content, realize.OwnershipGenerated, initial.Managed)
	changed := append(append([]byte(nil), initial.Candidate.Content...), []byte("user appendix\n")...)
	observed := observedFile("AGENTS.md", changed)
	insertion.Body = []byte("managed v2\n")
	promoted, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target: adapter.SharedTarget{Path: "AGENTS.md", Observed: &observed, Previous: &previous}, Desired: []adapter.MarkdownInsertion{insertion},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantNotice := adapter.Notice{
		Code: "shared_file_requires_commit", Path: "AGENTS.md",
		Message: "commit the now-authoritative shared file; ACR did not stage it",
	}
	if promoted.Action != realize.ActionEnsure || promoted.Candidate == nil || promoted.Candidate.Ownership != realize.OwnershipShared || len(promoted.Notices) != 1 || promoted.Notices[0] != wantNotice {
		t.Fatalf("promotion = %#v", promoted)
	}
	shared := markdownTarget("AGENTS.md", promoted.Candidate.Content, realize.OwnershipShared, promoted.Managed)
	sharedObserved := observedFile("AGENTS.md", promoted.Candidate.Content)
	sticky, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target: adapter.SharedTarget{Path: "AGENTS.md", Observed: &sharedObserved, Previous: &shared}, Desired: []adapter.MarkdownInsertion{insertion},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sticky.Candidate.Ownership != realize.OwnershipShared {
		t.Fatalf("sticky ownership = %q", sticky.Candidate.Ownership)
	}
}

func TestMarkdownDemotionRequiresNoUnmanagedBytes(t *testing.T) {
	t.Parallel()
	insertion := testMarkdownInsertion("rule-a", "managed\n")
	initial := compileMissingMarkdown(t, insertion)
	clean := markdownTarget("AGENTS.md", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	cleanObserved := observedFile("AGENTS.md", initial.Candidate.Content)
	demoted, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: &cleanObserved, Previous: &clean},
		Desired: []adapter.MarkdownInsertion{insertion},
	})
	if err != nil || demoted.Candidate.Ownership != realize.OwnershipGenerated {
		t.Fatalf("clean demotion = %#v, %v", demoted, err)
	}

	leftover := append(append([]byte(nil), initial.Candidate.Content...), []byte("user\n")...)
	leftoverTarget := markdownTarget("AGENTS.md", leftover, realize.OwnershipShared, initial.Managed)
	leftoverObserved := observedFile("AGENTS.md", leftover)
	merged, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: &leftoverObserved, Previous: &leftoverTarget},
		Desired: []adapter.MarkdownInsertion{insertion},
	})
	if err != nil || merged.Candidate.Ownership != realize.OwnershipShared || !bytes.Equal(merged.Candidate.Content, leftover) {
		t.Fatalf("merge with unmanaged bytes = %#v, %v", merged, err)
	}
}

func TestMarkdownRejectsEditedOwnedAndAmbiguousMarkersEvenWithForce(t *testing.T) {
	t.Parallel()
	insertion := testMarkdownInsertion("rule-a", "managed\n")
	initial := compileMissingMarkdown(t, insertion)
	previous := markdownTarget("AGENTS.md", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	edited := bytes.Replace(initial.Candidate.Content, []byte("managed"), []byte("edited"), 1)
	editedObserved := observedFile("AGENTS.md", edited)
	_, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: &editedObserved, Previous: &previous, Force: true},
		Desired: []adapter.MarkdownInsertion{insertion},
	})
	if err == nil || !strings.Contains(err.Error(), "was edited") {
		t.Fatalf("edited block error = %v", err)
	}

	ambiguous := []byte("<!-- acr:begin copied by user -->\n")
	ambiguousObserved := observedFile("AGENTS.md", ambiguous)
	_, err = NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: &ambiguousObserved, Force: true},
		Desired: []adapter.MarkdownInsertion{insertion},
	})
	if err == nil || !strings.Contains(err.Error(), CodeMarkerConflict) {
		t.Fatalf("ambiguous marker error = %v", err)
	}

	duplicate := append(append([]byte("# notes\n"), initial.Candidate.Content...), initial.Candidate.Content...)
	_, err = NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: ptrObserved("AGENTS.md", duplicate)},
		Desired: []adapter.MarkdownInsertion{insertion},
	})
	if err == nil || !strings.Contains(err.Error(), CodeMarkerConflict) {
		t.Fatalf("duplicate exact marker error = %v", err)
	}
}

// committedSharedMarkdown is the AGENTS.md another checkout committed: project
// text around the block that checkout's realize wrote for insertion.
func committedSharedMarkdown(t *testing.T, insertion adapter.MarkdownInsertion) (head, block, tail []byte) {
	t.Helper()
	return []byte("# Project\r\nkeep me\r\n"), compileMissingMarkdown(t, insertion).Candidate.Content, []byte("## Notes\nend-without-newline")
}

func TestMarkdownAdoptsCommittedBlockWithoutLedger(t *testing.T) {
	t.Parallel()
	insertion := testMarkdownInsertion("rule-a", "release one\n")

	t.Run("identical", func(t *testing.T) {
		t.Parallel()
		head, block, tail := committedSharedMarkdown(t, insertion)
		content := bytes.Join([][]byte{head, block, tail}, nil)
		compiled := compileObservedMarkdown(t, "AGENTS.md", content, insertion)
		if !bytes.Equal(compiled.Candidate.Content, content) {
			t.Fatalf("identical committed block changed:\n got: %q\nwant: %q", compiled.Candidate.Content, content)
		}
		if compiled.Candidate.Ownership != realize.OwnershipShared || len(compiled.Notices) != 0 {
			t.Fatalf("ownership = %q, notices = %#v", compiled.Candidate.Ownership, compiled.Notices)
		}
		if len(compiled.Managed) != 1 || compiled.Managed[0].ManagedHash != hashBytes(block) {
			t.Fatalf("managed = %#v, want the committed block's hash", compiled.Managed)
		}
		if len(compiled.Proof.PreservedContent) != 2 || !bytes.Equal(compiled.Proof.PreservedContent[0], head) || !bytes.Equal(compiled.Proof.PreservedContent[1], tail) {
			t.Fatalf("proof = %q", compiled.Proof.PreservedContent)
		}
	})

	t.Run("stale", func(t *testing.T) {
		t.Parallel()
		head, block, tail := committedSharedMarkdown(t, insertion)
		content := bytes.Join([][]byte{head, block, tail}, nil)
		upgraded := insertion
		upgraded.Body = []byte("release two\n")
		compiled := compileObservedMarkdown(t, "AGENTS.md", content, upgraded)
		want := bytes.Join([][]byte{head, compileMissingMarkdown(t, upgraded).Candidate.Content, tail}, nil)
		if !bytes.Equal(compiled.Candidate.Content, want) {
			t.Fatalf("stale committed block was not rewritten in place:\n got: %q\nwant: %q", compiled.Candidate.Content, want)
		}
		if len(compiled.Managed) != 1 || compiled.Managed[0].Identity != insertion.BlockID {
			t.Fatalf("managed = %#v", compiled.Managed)
		}
	})
}

func TestMarkdownRefusesUnclaimedBlockWithoutLedger(t *testing.T) {
	t.Parallel()
	committed := testMarkdownInsertion("rule-a", "managed\n")
	head, block, tail := committedSharedMarkdown(t, committed)
	content := bytes.Join([][]byte{head, block, tail}, nil)
	cases := map[string]adapter.SharedTarget{
		"no ledger": {Path: "AGENTS.md", Observed: ptrObserved("AGENTS.md", content), Force: true},
		"ledger lacks the block": {
			Path: "AGENTS.md", Observed: ptrObserved("AGENTS.md", content),
			Previous: ptrTarget(markdownTarget("AGENTS.md", content, realize.OwnershipShared, nil)),
		},
	}
	for name, target := range cases {
		target := target
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
				Target: target, Desired: []adapter.MarkdownInsertion{testMarkdownInsertion("rule-b", "other\n")},
			})
			if err == nil || !strings.Contains(err.Error(), CodeMarkerConflict) || !strings.Contains(err.Error(), committed.BlockID) {
				t.Fatalf("unclaimed block error = %v, want marker_conflict naming %s", err, committed.BlockID)
			}
		})
	}

	t.Run("forged attribution", func(t *testing.T) {
		t.Parallel()
		// The marker claims rule-b, which this run writes, but keeps rule-a's
		// ID, so the span cannot be the contribution it names.
		forged := bytes.Replace(content, []byte("artifact=rule-a"), []byte("artifact=rule-b"), 1)
		_, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
			Target:  adapter.SharedTarget{Path: "AGENTS.md", Observed: ptrObserved("AGENTS.md", forged), Force: true},
			Desired: []adapter.MarkdownInsertion{testMarkdownInsertion("rule-b", "other\n")},
		})
		if err == nil || !strings.Contains(err.Error(), CodeMarkerConflict) || !strings.Contains(err.Error(), "does not match its source, artifact, and adapter attribution") {
			t.Fatalf("forged attribution error = %v", err)
		}
	})
}

// TestMarkdownRejectsSeparatorOwnedByPrecedingBlock covers a block whose
// prefix claims the line ending that closes the block before it. Both spans
// would own that byte, so the file cannot be spliced and must conflict.
func TestMarkdownRejectsSeparatorOwnedByPrecedingBlock(t *testing.T) {
	t.Parallel()
	first := testMarkdownInsertion("rule-a", "first\n")
	second := testMarkdownInsertion("rule-b", "second\n")
	for _, prefix := range []struct{ name, eol string }{{"lf", "\n"}, {"crlf", "\r\n"}} {
		firstRaw, err := renderMarkdownBlock(first, "none", []byte(prefix.eol))
		if err != nil {
			t.Fatal(err)
		}
		secondRaw, err := renderMarkdownBlock(second, prefix.name, []byte(prefix.eol))
		if err != nil {
			t.Fatal(err)
		}
		// The second block's separator is the first block's closing line ending.
		content := append(append([]byte(nil), firstRaw...), secondRaw[len(prefix.eol):]...)
		ledger := markdownTarget("AGENTS.md", content, realize.OwnershipShared, []adapter.ManagedResult{
			managedMarkdownResult(first, firstRaw), managedMarkdownResult(second, secondRaw),
		})
		targets := map[string]adapter.SharedTarget{
			"no ledger":    {Path: "AGENTS.md", Observed: ptrObserved("AGENTS.md", content)},
			"ledger owned": {Path: "AGENTS.md", Observed: ptrObserved("AGENTS.md", content), Previous: &ledger},
		}
		for name, target := range targets {
			prefix, target := prefix, target
			t.Run(prefix.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				_, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
					Target: target, Desired: []adapter.MarkdownInsertion{first, second},
				})
				if err == nil || !strings.Contains(err.Error(), CodeMarkerConflict) || !strings.Contains(err.Error(), second.BlockID) {
					t.Fatalf("overlapping block error = %v, want marker_conflict naming %s", err, second.BlockID)
				}
			})
		}
	}
}

func TestExistingZeroByteMarkdownFailsClosed(t *testing.T) {
	t.Parallel()
	empty := observedFile("CLAUDE.md", nil)
	_, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target: adapter.SharedTarget{Path: "CLAUDE.md", Observed: &empty}, Desired: []adapter.MarkdownInsertion{testMarkdownInsertion("rule-a", "managed\n")},
	})
	if err == nil || !strings.Contains(err.Error(), "zero-byte") {
		t.Fatalf("zero-byte error = %v", err)
	}
}

func compileMissingMarkdown(t *testing.T, insertion adapter.MarkdownInsertion) adapter.SharedCompilation {
	t.Helper()
	compiled, err := NewCompiler().CompileMarkdown(context.Background(), adapter.MarkdownCompileRequest{
		Target: adapter.SharedTarget{Path: "AGENTS.md"}, Desired: []adapter.MarkdownInsertion{insertion},
	})
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

func testMarkdownInsertion(artifactID, body string) adapter.MarkdownInsertion {
	owner := adapter.OwnerRef{Source: "github:owner/pkg", ArtifactID: artifactID, SourcePath: "rules/" + artifactID + ".md", Kind: adapter.ArtifactRule}
	adapterID := "test-adapter"
	return adapter.MarkdownInsertion{
		Owner: owner, AdapterID: adapterID, BlockID: adapter.CanonicalMarkdownBlockID(owner, adapterID), Body: []byte(body),
	}
}

func markdownTarget(path string, content []byte, ownership realize.Ownership, managed []adapter.ManagedResult) realize.Target {
	entries := make([]realize.Entry, 0, len(managed))
	for _, result := range managed {
		entries = append(entries, realize.Entry{
			Source: result.Owner.Source, ArtifactID: result.Owner.ArtifactID, SourcePath: result.Owner.SourcePath,
			ArtifactKind: result.Kind, Adapter: "test-adapter", AdapterVersion: "1.0.0", ManagedHash: result.ManagedHash,
		})
	}
	return realize.Target{Path: path, Mode: 0o644, Ownership: ownership, OutputHash: hashBytes(content), Entries: entries}
}

func observedFile(path string, content []byte) adapter.ObservedFile {
	return adapter.ObservedFile{Path: path, Content: append([]byte(nil), content...), Mode: fs.FileMode(0o644), Hash: hashBytes(content)}
}
