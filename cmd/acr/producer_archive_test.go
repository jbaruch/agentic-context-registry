package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
)

func archivedChangelogExcerpt(excerpt string) string {
	const label = "Historical Tessl record — not current instructions"

	eol := "\n"
	if strings.Contains(excerpt, "\r\n") {
		eol = "\r\n"
	}
	separator := ""
	if !strings.HasSuffix(excerpt, "\n") {
		separator = eol
	}
	return eol + label + eol + eol + "```text" + eol + excerpt + separator + "```" + eol + eol
}

func TestStampedChangelogConversion(t *testing.T) {
	binary := journeyBuiltBinary(t)
	project := newJourneyProject(t, nil)
	const changelog = "CHANGELOG.md"
	const stamp = "## 1.2.3 — 2026-01-09\n\n"
	const mount = ".tessl/plugins/example/orbit/skills/check/check.py"
	const command = "Run `python3 " + mount + "` before use.\n"
	const record = "An old release used `tessl update` (archive excerpt marker).\n"
	const records = record + "The next release used `tessl install`.\n"
	const neutral = "The Tessl release added a check at `skills/check/check.py`.\n"

	type replacement struct {
		Before string `json:"before"`
		After  string `json:"after"`
	}
	type scenario struct {
		name, path, content string
		mode                os.FileMode
		replace             []replacement
		stale, shipped      bool
		blockLines          []int
		inputError          string
		want                string
		archiveLocation     string
	}
	for _, tc := range []scenario{
		{name: "plugin-mount phrase", content: stamp + "Replace the placeholder with the plugin-mount path `" + mount + "`.\n", blockLines: []int{3}},
		{name: "regenerates phrase", content: stamp + "Need to know which files `python3 " + mount + "` regenerates (or verify your current installation)? Run that command now.\n", blockLines: []int{3}},
		{name: "quoted command", content: stamp + "> " + command, blockLines: []int{3}},
		{name: "lazy continuation", content: stamp + "> To verify the setup,\n" + command, blockLines: []int{4}},
		{name: "plain quoted operation", content: stamp + "> tessl update\n", blockLines: []int{3}},
		{name: "quoted bare command", content: stamp + "> tessl\n", blockLines: []int{3}},
		{name: "escaped backtick above", content: stamp + "For a literal backtick, type \\`.\n" + command, blockLines: []int{4}},
		{name: "neutral history and surviving checkout path", content: stamp + neutral, want: stamp + neutral},
		{name: "source-authored archive", content: stamp + archivedChangelogExcerpt(record), blockLines: []int{7}},
		{name: "reviewed archive", content: stamp + record + neutral, replace: []replacement{{record, archivedChangelogExcerpt(record)}}, want: stamp + archivedChangelogExcerpt(record) + neutral, archiveLocation: "CHANGELOG.md:3"},
		{name: "archive complete lines", content: stamp + records + neutral, replace: []replacement{{records, archivedChangelogExcerpt(records)}}, want: stamp + archivedChangelogExcerpt(records) + neutral, archiveLocation: "CHANGELOG.md:3–4"},
		{name: "CRLF archive", content: strings.ReplaceAll(stamp+record, "\n", "\r\n"), replace: []replacement{{strings.ReplaceAll(record, "\n", "\r\n"), archivedChangelogExcerpt(strings.ReplaceAll(record, "\n", "\r\n"))}}, want: strings.ReplaceAll(stamp, "\n", "\r\n") + archivedChangelogExcerpt(strings.ReplaceAll(record, "\n", "\r\n")), archiveLocation: "CHANGELOG.md:3"},
		{name: "archive without final newline", content: stamp + strings.TrimSuffix(record, "\n"), replace: []replacement{{strings.TrimSuffix(record, "\n"), archivedChangelogExcerpt(strings.TrimSuffix(record, "\n"))}}, want: stamp + archivedChangelogExcerpt(strings.TrimSuffix(record, "\n")), archiveLocation: "CHANGELOG.md:3"},
		{name: "adjacent unmarked command", content: stamp + record + command, replace: []replacement{{record, archivedChangelogExcerpt(record)}}, blockLines: []int{4}},
		{name: "ordinary edit in live history", content: stamp + command, replace: []replacement{{mount, "skills/check/check.py"}}, want: stamp + strings.ReplaceAll(command, mount, "skills/check/check.py")},
		{name: "stale digest", content: stamp + record, replace: []replacement{{record, archivedChangelogExcerpt(record)}}, stale: true, inputError: "source SHA-256 differs"},
		{name: "changed payload", content: stamp + record, replace: []replacement{{record, archivedChangelogExcerpt(command)}}, inputError: "unchanged original excerpt"},
		{name: "overlap", content: stamp + record, replace: []replacement{{record, archivedChangelogExcerpt(record)}, {"archive excerpt marker", "another marker"}}, inputError: "ranges overlap"},
		{name: "partial line", content: stamp + record, replace: []replacement{{"An old release", archivedChangelogExcerpt("An old release")}}, inputError: "complete original lines"},
		{name: "Unreleased", content: "## Unreleased\n\n" + record + stamp + neutral, replace: []replacement{{record, archivedChangelogExcerpt(record)}}, inputError: "stamped source release"},
		{name: "future stamp", content: "## 1.9.0 — 2026-01-09\n\n" + record, replace: []replacement{{record, archivedChangelogExcerpt(record)}}, inputError: "stamped source release"},
		{name: "spans releases", content: stamp + record + "## 1.2.2 — 2026-01-01\n\n" + neutral, replace: []replacement{{record + "## 1.2.2 — 2026-01-01\n", archivedChangelogExcerpt(record + "## 1.2.2 — 2026-01-01\n")}}, inputError: "stamped source release"},
		{name: "includes release heading", content: stamp + record, replace: []replacement{{stamp + record, archivedChangelogExcerpt(stamp + record)}}, inputError: "stamped source release"},
		{name: "payload closes fence", content: stamp + "~~~md\n" + record + "   ```` \n" + "~~~\n", replace: []replacement{{"~~~md\n" + record + "   ```` \n" + "~~~\n", archivedChangelogExcerpt("~~~md\n" + record + "   ```` \n" + "~~~\n")}}, inputError: "one visible text fence"},
		{name: "wrapper inside an existing fence", content: stamp + "~~~md\n" + record + "~~~\n", replace: []replacement{{record, archivedChangelogExcerpt(record)}}, inputError: "one visible text fence"},
		{name: "wrapper inside a comment", content: stamp + "<!--\n" + record + "-->\n", replace: []replacement{{record, archivedChangelogExcerpt(record)}}, inputError: "one visible text fence"},
		{name: "executable changelog", mode: 0o755, content: stamp + record, replace: []replacement{{record, archivedChangelogExcerpt(record)}}, inputError: "non-executable CHANGELOG.md"},
		{name: "shipped changelog", path: "skills/check/CHANGELOG.md", content: stamp + record, replace: []replacement{{record, archivedChangelogExcerpt(record)}}, inputError: "checkout-only"},
		{name: "shipped root changelog", shipped: true, content: stamp + record, replace: []replacement{{record, archivedChangelogExcerpt(record)}}, inputError: "checkout-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := t.TempDir()
			journeyGit(t, source, "init", "-q", "-b", "main")
			plugin := `{"name":"example/orbit","version":"1.2.3","skills":["skills/check"]}`
			if tc.shipped {
				plugin = strings.TrimSuffix(plugin, "}") + `,"rules":["CHANGELOG.md"]}`
			}
			reverify2Put(t, source, ".tessl-plugin/plugin.json", plugin, 0o644)
			reverify2Put(t, source, "skills/check/SKILL.md", "# Check\n", 0o644)
			reverify2Put(t, source, "skills/check/check.py", "print('ready')\n", 0o644)
			file, mode := tc.path, tc.mode
			if file == "" {
				file = changelog
			}
			if mode == 0 {
				mode = 0o644
			}
			reverify2Put(t, source, file, tc.content, mode)
			before := snapshotProjectTree(t, source)
			args := []string{"migrate", "tessl-plugin", source, "--acr-only", "--repository", "https://github.com/example/orbit", "--package-version", "1.2.4"}
			if len(tc.replace) > 0 {
				digestSource := tc.content
				if tc.stale {
					digestSource += "stale"
				}
				data, err := json.Marshal(map[string]any{"edits": []any{map[string]any{
					"path": file, "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(digestSource))), "replace": tc.replace,
				}}})
				if err != nil {
					t.Fatal(err)
				}
				reverify2Put(t, project.root, "archives.json", string(data), 0o600)
				args = append(args, "--conversion-input", "archives.json")
			}
			status := 0
			if tc.inputError != "" || len(tc.blockLines) != 0 {
				status = 1
			}
			for _, dry := range []bool{true, false} {
				flags := slices.Clone(args)
				if dry {
					flags = append(flags, "--dry-run")
				}
				if status == 1 {
					// Exercise both renderers for refused preview and apply.
					text := project.runBinary(binary, status, flags...)
					if text.stdout != "" || strings.Contains(text.stderr, "archive excerpt marker") || strings.Contains(text.stderr, mount) {
						t.Fatal("text refusal exposed content or produced stdout")
					}
				}
				if dry && status == 0 && tc.archiveLocation != "" {
					text := project.runBinary(binary, 0, flags...)
					if !strings.Contains(text.stdout, "Archived historical Tessl record at "+tc.archiveLocation+".") ||
						strings.Contains(text.stdout, "archive excerpt marker") {
						t.Fatal("text preview did not locate the archive or exposed excerpt content")
					}
				}
				run := project.runBinary(binary, status, append(flags, "--json")...)
				raw := run.stdout
				if status == 1 {
					raw = run.stderr
				}
				if strings.Contains(raw, "archive excerpt marker") || strings.Contains(raw, mount) {
					t.Fatal("report exposed source or edit text")
				}
				var envelope struct {
					Result producerconvert.Report
					Error  struct{ Code, Message string }
				}
				if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
					t.Fatal(err)
				}
				report := envelope.Result
				if tc.inputError != "" {
					if envelope.Error.Code != "invalid_options" || !strings.Contains(envelope.Error.Message, tc.inputError) {
						t.Fatalf("unexpected input error: %+v", envelope.Error)
					}
				} else if len(tc.blockLines) > 0 {
					if len(report.Blockers) != 1 || report.Blockers[0].Path != file ||
						!slices.Equal(report.Blockers[0].Lines, tc.blockLines) || len(report.Blockers[0].InputFields) != 0 {
						t.Fatalf("unexpected refusal: %+v", report.Blockers)
					}
				}
				if dry || status == 1 {
					if report.Wrote || status == 1 && len(report.Changes) != 0 {
						t.Fatal("a refusal or preview reported a write")
					}
					assertTreeUnchanged(t, before, source, "changelog preview or refusal")
				}
				if status == 0 && tc.archiveLocation != "" {
					if !slices.Contains(report.Notes, "Archived historical Tessl record at "+tc.archiveLocation+".") ||
						!slices.ContainsFunc(report.Changes, func(c producerconvert.Change) bool {
							return c.Path == file && c.Redacted && c.Before == "" && c.After == "" && c.Diff == ""
						}) {
						t.Fatal("archive did not report its original line and redact content")
					}
				}
			}
			if status == 0 {
				got, err := os.ReadFile(filepath.Join(source, file))
				if err != nil || string(got) != tc.want {
					t.Fatalf("changelog changed unexpectedly: %v", err)
				}
				if tc.archiveLocation != "" && strings.Replace(string(got), tc.replace[0].After, tc.replace[0].Before, 1) != tc.content {
					t.Fatal("unwrapping the archive did not recover the original")
				}
			}
		})
	}
}
