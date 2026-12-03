package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
)

const automaticArchiveStamp = "## 1.2.3 — 2026-01-09\n\n"
const automaticArchiveRecord = "An old release used `tessl update`."

func automaticArchiveFixture(t *testing.T, file, content string, mode os.FileMode, shipped bool) (string, []string) {
	t.Helper()
	source := t.TempDir()
	journeyGit(t, source, "init", "-q", "-b", "main")
	plugin := `{"name":"example/orbit","version":"1.2.3","skills":["skills/check"]}`
	if shipped {
		plugin = strings.TrimSuffix(plugin, "}") + `,"rules":{"changelog":{"rules":"CHANGELOG.md"}}}`
	}
	reverify2Put(t, source, ".tessl-plugin/plugin.json", plugin, 0o644)
	reverify2Put(t, source, "skills/check/SKILL.md", "# Check\n", 0o644)
	reverify2Put(t, source, file, content, mode)
	return source, []string{"migrate", "tessl-plugin", source, "--acr-only", "--repository", "https://github.com/example/orbit", "--package-version", "1.2.4", "--json"}
}

func automaticArchiveReport(t *testing.T, raw string) producerconvert.Report {
	t.Helper()
	var envelope struct{ Result producerconvert.Report }
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatal(err)
	}
	return envelope.Result
}

// Read only converted bytes. Strip a wrapper and precisely one separator
// inferred from its opening line, without consulting the fixture or receipt.
func recoverAutomaticChangelog(t *testing.T, converted string) (string, int) {
	t.Helper()
	const label = "Historical Tessl record — not current instructions"
	var recovered strings.Builder
	count := 0
	for at := strings.Index(converted, label); at >= 0; at = strings.Index(converted, label) {
		eol := "\n"
		if strings.HasPrefix(converted[at+len(label):], "\r\n") {
			eol = "\r\n"
		}
		start := at - len(eol)
		opener := eol + label + eol + eol + "~~~text" + eol
		if start < 0 || !strings.HasPrefix(converted[start:], opener) {
			t.Fatal("missing automatic archive opener")
		}
		payload, rest, ok := strings.Cut(converted[start+len(opener):], eol+"~~~"+eol+eol)
		if !ok {
			t.Fatal("missing automatic archive closer")
		}
		recovered.WriteString(converted[:start])
		recovered.WriteString(payload)
		count++
		converted = rest
	}
	recovered.WriteString(converted)
	return recovered.String(), count
}

func TestAutomaticChangelogArchives(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const file = "CHANGELOG.md"
	const mount = ".tessl/plugins/example/orbit/skills/check/old.py"
	crlfStamp := strings.ReplaceAll(automaticArchiveStamp, "\n", "\r\n")
	for _, tc := range []struct {
		name, content, eol string
		lines              []int
	}{
		{"paragraphs and duplicate list items", automaticArchiveStamp + automaticArchiveRecord + "  \n\n" +
			"Used `skills/check/SKILL.md` in that release.\n\n- " + automaticArchiveRecord + "\n- " + automaticArchiveRecord + "\n" +
			"- Used `" + mount + "` in that release.\n- Used `skills/check/SKILL.md` in that release.\n\n## 1.2.2 — 2026-01-04\n\n" +
			"+ Used `tessl uninstall` in that release.\n", "\n", []int{3, 7, 8, 9, 14}},
		{"separate sections do not supply context", "## Unreleased\n\nThe next release is in progress.\n\n" +
			automaticArchiveStamp + automaticArchiveRecord + "\n\n## Appendix\n\nSee the project guide for the current workflow.\n", "\n", []int{7}},
		{"LF terminated EOF", automaticArchiveStamp + automaticArchiveRecord + "\n", "\n", []int{3}},
		{"LF unterminated EOF", automaticArchiveStamp + automaticArchiveRecord, "\n", []int{3}},
		{"CRLF terminated EOF", crlfStamp + automaticArchiveRecord + "\r\n", "\r\n", []int{3}},
		{"CRLF heading LF record", crlfStamp + automaticArchiveRecord + "\n", "\r\n", []int{3}},
		{"LF heading CRLF record", automaticArchiveStamp + "* " + automaticArchiveRecord + "\r\n", "\n", []int{3}},
		{"CRLF unterminated EOF", crlfStamp + automaticArchiveRecord, "\r\n", []int{3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := newJourneyProject(t, nil)
			source, args := automaticArchiveFixture(t, file, tc.content, 0o644, false)
			bin := t.TempDir()
			marker := filepath.Join(bin, "invoked")
			reverify2Put(t, bin, "tessl", "#!/bin/bash\nset -euo pipefail\nprintf '%s\\n' invoked > \"${0%/*}/invoked\"\n", 0o755)
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			before := snapshotProjectTree(t, source)
			dry := append(slices.Clone(args), "--dry-run")
			preview := project.runBinary(binary, 0, dry...).stdout
			if second := project.runBinary(binary, 0, dry...).stdout; second != preview {
				t.Fatal("repeated previews differ")
			}
			assertTreeUnchanged(t, before, source, "repeatable preview")
			planned := automaticArchiveReport(t, preview)
			if !planned.DryRun || planned.Wrote || planned.Current || slices.Contains(planned.PublishedFiles, file) {
				t.Fatalf("unexpected preview state: %+v", planned)
			}
			var wantNotes []string
			for _, line := range tc.lines {
				wantNotes = append(wantNotes, fmt.Sprintf("Archived historical Tessl record at %s:%d.", file, line))
			}
			if !slices.Equal(planned.Notes, wantNotes) {
				t.Fatalf("archive locations: %q, want %q", planned.Notes, wantNotes)
			}
			var predictedReceipt string
			var archiveChange bool
			for _, change := range planned.Changes {
				switch change.Path {
				case file:
					archiveChange = true
					if !change.Redacted || change.Before != "" || change.After != "" || change.Diff != "" {
						t.Fatal("archive content was not redacted")
					}
				case producerconvert.ReceiptPath:
					predictedReceipt = change.After
				}
			}
			textPreview := project.runBinary(binary, 0, append(slices.Clone(args[:len(args)-1]), "--dry-run")...).stdout
			if !archiveChange || !strings.Contains(textPreview, "Change content omitted.") || !strings.Contains(textPreview, wantNotes[0]) {
				t.Fatal("preview did not report the redacted archive")
			}
			applied := project.runBinary(binary, 0, args...).stdout
			for _, raw := range []string{preview, applied, textPreview} {
				if strings.Contains(raw, "tessl update") || strings.Contains(raw, mount) {
					t.Fatal("report exposed archived history")
				}
			}
			committed := automaticArchiveReport(t, applied)
			planned.DryRun, planned.Wrote = false, true
			if !reflect.DeepEqual(committed, planned) {
				t.Fatal("apply differs from plan")
			}
			converted, err := os.ReadFile(filepath.Join(source, file))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(converted), "~~~text"+tc.eol) {
				t.Fatal("wrapper did not take the heading's line ending")
			}
			if recovered, count := recoverAutomaticChangelog(t, string(converted)); recovered != tc.content || count != len(tc.lines) {
				t.Fatalf("recovered %d archives and %q, want %d and %q", count, recovered, len(tc.lines), tc.content)
			}
			var fingerprint struct {
				SchemaVersion int
				Output        map[string]struct{ Digest string }
			}
			if err := json.Unmarshal([]byte(predictedReceipt), &fingerprint); err != nil {
				t.Fatal(err)
			}
			if fingerprint.SchemaVersion != 4 || strings.Contains(predictedReceipt, "conversionInputSha256") ||
				fingerprint.Output[file].Digest != fmt.Sprintf("sha256:%x", sha256.Sum256(converted)) {
				t.Fatal("preview did not bind the exact archive output without conversion input")
			}
			receipt, err := os.ReadFile(filepath.Join(source, producerconvert.ReceiptPath))
			if err != nil || string(receipt) != predictedReceipt {
				t.Fatalf("apply receipt differs from preview: %v", err)
			}
			settled := snapshotProjectTree(t, source)
			for _, flags := range [][]string{dry, args} {
				run := automaticArchiveReport(t, project.runBinary(binary, 0, flags...).stdout)
				if !run.Current || run.Wrote || len(run.Changes)+len(run.Notes)+len(run.Blockers) != 0 {
					t.Fatalf("replay was not inert: %+v", run)
				}
				assertTreeUnchanged(t, settled, source, "receipt-bound replay")
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("Tessl ran during conversion or replay: %v", err)
			}
			reverify2Put(t, source, file, strings.Replace(string(converted), "tessl update", "tessl install", 1), 0o644)
			tampered := snapshotProjectTree(t, source)
			for _, flags := range [][]string{dry, args} {
				raw := project.runBinary(binary, 1, flags...).stderr
				if journeyError(t, raw)["code"] != "receipt_conflict" || automaticArchiveReport(t, raw).Wrote {
					t.Fatalf("modified archive did not refuse replay: %s", raw)
				}
				assertTreeUnchanged(t, tampered, source, "tampered archive refusal")
			}
		})
	}
}

func TestAutomaticChangelogArchiveRefusesAmbiguousRecords(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const file = "CHANGELOG.md"
	const label = "Historical Tessl record — not current instructions"
	for _, tc := range []struct {
		name, content, file string
		mode                os.FileMode
		shipped             bool
		lines               []int
	}{
		{name: "adjacent live command", content: automaticArchiveStamp + automaticArchiveRecord + "\n\nRun `tessl install example/current` now.\n", lines: []int{3, 5}},
		{name: "appended instruction", content: automaticArchiveStamp + automaticArchiveRecord + " Run that command now.\n", lines: []int{3}},
		{name: "following paragraph refers to command", content: automaticArchiveStamp + automaticArchiveRecord + "\n\nRun that command now.\n", lines: []int{3}},
		{name: "preceding paragraph calls for command", content: automaticArchiveStamp + "Run the following command.\n\n" + automaticArchiveRecord, lines: []int{5}},
		{name: "wrapped preceding paragraph calls for command", content: automaticArchiveStamp + "Run the following command\nto update this checkout.\n\n" + automaticArchiveRecord, lines: []int{6}},
		{name: "wrapped preceding paragraph after em dash", content: automaticArchiveStamp + "To refresh this checkout —\nrun the following command.\n\n" + automaticArchiveRecord, lines: []int{6}},
		{name: "wrapped following paragraph refers to command", content: automaticArchiveStamp + automaticArchiveRecord + "\n\nRun that\ncommand now.\n", lines: []int{3}},
		{name: "unclear following prose", content: automaticArchiveStamp + automaticArchiveRecord + "\n\nThat workflow remains applicable.\n", lines: []int{3}},
		{name: "unstructured historical-looking prose", content: automaticArchiveStamp + "The release notes describe the old workflow\nfor updating this checkout.\n\n" + automaticArchiveRecord + "\n\nThe next release\nreplaced that workflow.\n", lines: []int{6}},
		{name: "unclear sibling list item", content: automaticArchiveStamp + "- " + automaticArchiveRecord + "\n- See above for the checkout procedure.\n", lines: []int{3}},
		{name: "unclear prose before a group of records", content: automaticArchiveStamp + "The workflow is described below.\n\n- " + automaticArchiveRecord + "\n- " + automaticArchiveRecord + "\n", lines: []int{5, 6}},
		{name: "unclear block omitted from Markdown tree", content: automaticArchiveStamp + automaticArchiveRecord + "\n\n[workflow]: https://example.com/workflow\n", lines: []int{3}},
		{name: "authored archive wrapper does not establish context", content: automaticArchiveStamp + label + "\n\n~~~text\nAn illustrative note.\n~~~\n\n" + automaticArchiveRecord, lines: []int{9}},
		{name: "preceding list item calls for command", content: automaticArchiveStamp + "- Run the following\n  command to update this checkout.\n- " + automaticArchiveRecord, lines: []int{5}},
		{name: "lazy list continuation", content: automaticArchiveStamp + "- " + automaticArchiveRecord + "\nRun that command now.\n", lines: []int{3}},
		{name: "list item with child", content: automaticArchiveStamp + "- " + automaticArchiveRecord + "\n  - Run that command now.\n", lines: []int{3}},
		{name: "continued paragraph", content: automaticArchiveStamp + automaticArchiveRecord + "\nRun that command now.\n", lines: []int{3}},
		{name: "multi-step shell", content: automaticArchiveStamp + "Used `tessl update && echo next` in that release.\n", lines: []int{3}},
		{name: "block quote", content: automaticArchiveStamp + "> " + automaticArchiveRecord, lines: []int{3}},
		{name: "nested list", content: automaticArchiveStamp + "- Section\n  - " + automaticArchiveRecord, lines: []int{4}},
		{name: "HTML block", content: automaticArchiveStamp + "<div>\n" + automaticArchiveRecord + "\n</div>\n", lines: []int{4}},
		{name: "bogus heading", content: "<div>\n" + automaticArchiveStamp + automaticArchiveRecord + "\n</div>\n", lines: []int{4}},
		{name: "unreleased heading", content: automaticArchiveStamp + "Unreleased\n----------\n\n" + automaticArchiveRecord, lines: []int{6}},
		{name: "indented stamp", content: "  " + automaticArchiveStamp + automaticArchiveRecord, lines: []int{3}},
		{name: "future stamp", content: "## 1.2.4 — 2026-01-09\n\n" + automaticArchiveRecord, lines: []int{3}},
		{name: "supplied wrapper", content: automaticArchiveStamp + "\n" + label + "\n\n~~~text\n" + automaticArchiveRecord + "\n\n~~~\n\n", lines: []int{7}},
		{name: "standalone CR", content: automaticArchiveStamp + automaticArchiveRecord + "\r", lines: []int{3}},
		{name: "executable changelog", content: automaticArchiveStamp + automaticArchiveRecord, mode: 0o755, lines: []int{3}},
		{name: "shipped root changelog", content: "---\nalwaysApply: true\n---\n\n" + automaticArchiveStamp + automaticArchiveRecord, shipped: true, lines: []int{7}},
		{name: "shipped nested changelog", content: automaticArchiveStamp + automaticArchiveRecord, file: "skills/check/CHANGELOG.md", lines: []int{3}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := newJourneyProject(t, nil)
			path, mode := tc.file, tc.mode
			if path == "" {
				path = file
			}
			if mode == 0 {
				mode = 0o644
			}
			source, args := automaticArchiveFixture(t, path, tc.content, mode, tc.shipped)
			before := snapshotProjectTree(t, source)
			for _, flags := range [][]string{append(slices.Clone(args), "--dry-run"), args} {
				run := project.runBinary(binary, 1, flags...)
				report := automaticArchiveReport(t, run.stderr)
				if run.stdout != "" || report.Wrote || len(report.Changes)+len(report.Notes) != 0 || len(report.Blockers) != 1 ||
					report.Blockers[0].Path != path || !slices.Equal(report.Blockers[0].Lines, tc.lines) {
					t.Fatalf("unexpected refusal: %s", run.stderr)
				}
				assertTreeUnchanged(t, before, source, "refused automatic archive")
			}
		})
	}
}

func TestAutomaticChangelogArchiveWithReviewedEdits(t *testing.T) {
	binary := journeyBuiltBinary(t)
	const file = "CHANGELOG.md"
	const neutral = "A neutral note.\n\n"
	const historicalNeighbor = "Used `skills/check/SKILL.md` in that release.\n\n"
	const nextRelease = "## 1.2.2 — 2026-01-04\n\n"
	const record = automaticArchiveRecord + "\n"
	const secondRecord = "- Used `tessl install` in that release.\n"
	for _, tc := range []struct {
		name, original, before, after string
		blockLine                     int
		wantInputField                bool
	}{
		{"reviewed archive takes precedence", automaticArchiveStamp + record + "\n" + secondRecord, record, archivedChangelogExcerpt(record), 0, false},
		{"created record is not eligible", automaticArchiveStamp + neutral, neutral, record, 0, true},
		{"record no longer stands alone", automaticArchiveStamp + historicalNeighbor + record, historicalNeighbor, strings.TrimSuffix(historicalNeighbor, "\n"), 5, false},
		{"reviewed prose makes the record indeterminate", automaticArchiveStamp + historicalNeighbor + record, historicalNeighbor, "The workflow is described below.\n\n", 5, false},
		{"reviewed prose cannot establish context", automaticArchiveStamp + neutral + record, neutral, historicalNeighbor, 5, false},
		{"record moved to a different release", automaticArchiveStamp + historicalNeighbor + record, historicalNeighbor, nextRelease, 5, false},
		{"new stamp does not create eligibility", "## Unreleased\n\n" + record, "## Unreleased\n\n", automaticArchiveStamp, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := newJourneyProject(t, nil)
			source, args := automaticArchiveFixture(t, file, tc.original, 0o644, false)
			input := fmt.Sprintf(`{"edits":[{"path":%q,"sha256":"%x","replace":[{"before":%q,"after":%q}]}]}`, file, sha256.Sum256([]byte(tc.original)), tc.before, tc.after)
			reverify2Put(t, project.root, "review.json", input, 0o600)
			withReview := append(slices.Clone(args), "--conversion-input", "review.json")
			before := snapshotProjectTree(t, source)
			if tc.blockLine != 0 || tc.wantInputField {
				for _, flags := range [][]string{append(slices.Clone(withReview), "--dry-run"), withReview} {
					run := automaticArchiveReport(t, project.runBinary(binary, 1, flags...).stderr)
					if len(run.Blockers) != 1 || run.Blockers[0].Path != file || len(run.Changes) != 0 || run.Wrote {
						t.Fatalf("unexpected refusal: %+v", run)
					}
					blocker := run.Blockers[0]
					if tc.blockLine > 0 && !slices.Contains(blocker.Lines, tc.blockLine) ||
						tc.wantInputField && !slices.Contains(blocker.InputFields, "edits[0].replace[0].after") {
						t.Fatalf("refusal lost source origin: %+v", blocker)
					}
					assertTreeUnchanged(t, before, source, "reviewed edits cannot grant automatic archival")
				}
				return
			}
			run := automaticArchiveReport(t, project.runBinary(binary, 0, withReview...).stdout)
			if !run.Wrote || !slices.Equal(run.Notes, []string{"Archived historical Tessl record at CHANGELOG.md:3.", "Archived historical Tessl record at CHANGELOG.md:5."}) {
				t.Fatalf("unexpected archive report: %+v", run)
			}
			updated, err := os.ReadFile(filepath.Join(source, file))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(updated), archivedChangelogExcerpt(record)) || strings.Count(string(updated), "~~~text\n") != 1 ||
				!strings.Contains(string(updated), "~~~text\n"+secondRecord+"\n~~~\n") {
				t.Fatal("reviewed edit did not take precedence over automatic archive")
			}
			settled := snapshotProjectTree(t, source)
			if run := automaticArchiveReport(t, project.runBinary(binary, 0, withReview...).stdout); !run.Current || run.Wrote || len(run.Changes) != 0 {
				t.Fatalf("bound replay was not inert: %+v", run)
			}
			if run := project.runBinary(binary, 1, args...); journeyError(t, run.stderr)["code"] != "receipt_conflict" {
				t.Fatalf("reviewed input binding was lost: %s", run.stderr)
			}
			assertTreeUnchanged(t, settled, source, "reviewed archive replay")
		})
	}
}
