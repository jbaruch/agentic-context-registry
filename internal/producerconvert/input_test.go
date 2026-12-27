package producerconvert

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReviewedInputRefusesStaleAmbiguousAndOperationalEdits(t *testing.T) {
	const file = "plugins/orbit/skills/check/usage.md"
	const original = "Set up once.\nRun `tessl install upstream/orbit`.\nRepeat setup once.\n"
	type patch struct {
		Before string `json:"before"`
		After  string `json:"after,omitempty"`
	}
	for _, test := range []struct {
		name, path, source, code string
		changes                  []patch
	}{
		{"stale", file, "different bytes", "invalid_options", []patch{{"Run", "Rerun"}}},
		{"missing", file, original, "invalid_options", []patch{{"absent", "Rerun"}}},
		{"implicit deletion", file, original, "invalid_options", []patch{{"Set up", ""}}},
		{"repeated", file, original, "invalid_options", []patch{{"once", "twice"}}},
		{"overlap", file, original, "invalid_options", []patch{{"Set up", "Prepare"}, {"up once", "up twice"}}},
		{"consumer", "AGENTS.md", "", "invalid_options", []patch{{"Tessl", "ACR"}}},
		{"workflow", ".github/workflows/publish.yml", "", "invalid_options", []patch{{"Publish", "ACR"}}},
		{"notice", "plugins/orbit/skills/check/LICENSE", "", "invalid_options", []patch{{"Original", "Replaced"}}},
		{"operation remains", file, original, "unsupported_semantic_conversion", []patch{{"Set up", "Prepare"}}},
		{"unresolved replacement", file, original, "unsupported_semantic_conversion", []patch{{"tessl install upstream/orbit", "sh skills/check/missing.sh"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, opts := fixture(t)
			put(t, root, file, original, 0o644)
			before := treeAt(t, root)
			data, err := json.Marshal(map[string][]any{"edits": {
				map[string]any{"path": test.path, "sha256": strings.TrimPrefix(digest([]byte(test.source)), "sha256:"), "replace": test.changes},
			}})
			if err != nil {
				t.Fatal(err)
			}
			scratch := t.TempDir()
			put(t, scratch, "input.json", string(data), 0o600)
			opts.ConversionInput = filepath.Join(scratch, "input.json")
			report, err := Convert(opts)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != test.code || refusal.Path != test.path || report.Wrote {
				t.Fatalf("unexpected refusal: %v", err)
			}
			if !reflect.DeepEqual(before, treeAt(t, root)) {
				t.Fatal("rejected input changed the source")
			}
		})
	}
}

func TestReviewedEditAtEvalDirectoryAlias(t *testing.T) {
	root, opts := fixture(t)
	const file = "plugins/orbit/Evals/a/task.md"
	const prompt = "Inspect data"
	put(t, root, file, prompt, 0o644)
	_, lookup := os.Stat(filepath.Join(opts.PackageRoot, "evals"))
	if lookup != nil && !errors.Is(lookup, os.ErrNotExist) {
		t.Fatal(lookup)
	}
	if lookup != nil {
		// Both spellings can coexist. Only the lowercase directory is the suite.
		put(t, opts.PackageRoot, "evals/a/task.md", prompt, 0o644)
	}
	scratch := t.TempDir()
	data := fmt.Sprintf(`{"edits":[{"path":%q,"sha256":%q,"replace":[{"before":"Inspect","after":"Modify"}]}]}`, file, strings.TrimPrefix(digest([]byte(prompt)), "sha256:"))
	put(t, scratch, "input.json", data, 0o600)
	opts.ConversionInput = filepath.Join(scratch, "input.json")
	report, err := Convert(opts)
	if lookup == nil {
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "invalid_options" || refusal.Path != file || report.Wrote {
			t.Fatalf("expected refusal to edit the eval suite, got %v", err)
		}
	} else if err != nil || !report.Wrote || read(t, root, file) != "Modify data" {
		t.Fatalf("reviewed edit outside the suite: %v", err)
	}
	if got := read(t, opts.PackageRoot, "evals/a/task.md"); got != prompt {
		t.Fatalf("suite prompt changed to %q", got)
	}
}

func TestReviewedInputRefusesInvalidDocument(t *testing.T) {
	for name, data := range map[string]string{
		"duplicate keys": `{"edits":[],"edits":[{}]}`,
		"unknown key":    `{"edits":[{"before":"incorrect field"}]}`,
		"multiple":       `{"edits":[{}]}{}`,
		"empty":          `{"edits":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, opts := fixture(t)
			scratch := t.TempDir()
			put(t, scratch, "input.json", data, 0o600)
			opts.ConversionInput = filepath.Join(scratch, "input.json")
			if _, err := Prepare(opts); err == nil || !strings.Contains(err.Error(), "--conversion-input") {
				t.Fatalf("invalid document passed or had no input diagnostic: %v", err)
			}
		})
	}
	root, opts := fixture(t)
	put(t, root, "input.json", `{"edits":[{}]}`, 0o600)
	opts.ConversionInput = filepath.Join(root, "input.json")
	if _, err := Prepare(opts); err == nil || !strings.Contains(err.Error(), "outside the source checkout") {
		t.Fatalf("in-tree input passed or had no location diagnostic: %v", err)
	}
}

func TestReviewedInputCheckoutDirectoryIdentity(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "Source")
	const input = `{"edits":[{"path":"README.md"}]}`
	put(t, parent, "Source/nested/input.json", input, 0o600)
	put(t, parent, "external/input.json", input, 0o600)
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	paths := []string{filepath.Join(root, "nested", "input.json"), filepath.Join(alias, "nested", "input.json")}
	caseAlias := filepath.Join(parent, "SOURCE", "nested", "input.json")
	if _, err := os.Stat(caseAlias); err == nil {
		paths = append(paths, caseAlias)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, name := range paths {
		if _, _, err := readConversionInput(name, root); err == nil || !strings.Contains(err.Error(), "keep the conversion input outside the source checkout") {
			t.Fatalf("inside input %s returned %v", name, err)
		}
	}
	external := filepath.Join(parent, "external", "input.json")
	if _, got, err := readConversionInput(external, root); err != nil || got != digest([]byte(input)) {
		t.Fatalf("external input digest = %q, %v", got, err)
	}
	if err := os.Symlink(external, filepath.Join(parent, "link.json")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readConversionInput(filepath.Join(parent, "link.json"), root); err == nil {
		t.Fatal("accepted a symlink instead of a regular input")
	}
}

func TestProducerRefusesLocalEnvironmentFileInPublishedSkill(t *testing.T) {
	root, opts := fixture(t)
	const name = "plugins/orbit/skills/check/.env.local"
	const body = "local value marker\n"
	put(t, root, name, body, 0o600)
	before := treeAt(t, root)
	report, err := Convert(opts)
	refusedInstruction(t, root, name, before, report, err)
	if len(report.Changes) != 0 || read(t, root, name) != body || strings.Contains(FormatText(report), body) || !strings.Contains(report.Blockers[0].Remedy, "outside the published artifact tree") {
		t.Fatalf("unexpected distribution refusal: %+v", report.Blockers)
	}
}

func TestDeclarativeContextsStillRefuseOperationalReferences(t *testing.T) {
	for _, test := range []struct{ path, body string }{
		{"pyrightconfig.json", `{"include":["skills/check/missing"]}`},
		{"pyrightconfig.json", `{"include":["skills/check"],"unknown":".tessl/plugins/upstream/orbit/skills/check/check.sh"}`},
		{"README.md", "Run `cat rules/during.md`.\n"},
		{"rules/during.md", "---\nalwaysApply: false\napplyTo: skills/check/** — editing\n---\nRun `skills/check/missing.sh`.\n"},
		{"rules/during.md", "---\nalwaysApply: false\napplyTo: skills/check/** — editing\ntool: 'skills/check/missing.sh'\n---\n# Rule\n"},
		{"CHANGELOG.md", "## Unreleased\n\nRun `tessl install upstream/orbit`.\n"},
		{"CHANGELOG.md", "## 9.9.9 — 2026-01-09\n\nRun `tessl update`.\n"},
		{"CHANGELOG.md", "## 1.2.3 — 2026-01-09\n\n```sh\ntessl update\n```\n"},
		{"CHANGELOG.md", "## 1.2.3 — 2026-01-09\n\n```sh\nsh .tessl/plugins/upstream/orbit/skills/check/check.sh\n```\n"},
		{"CHANGELOG.md", "## 1.2.3 — 2026-01-09\n\nFor current installs, run `sh .tessl/plugins/upstream/orbit/skills/check/check.sh` before use.\n"},
		{"CHANGELOG.md", "## 1.2.3 — 2026-01-09\n\nRun `tessl update` before use.\n"},
		{"CHANGELOG.md", "## 1.2.3 — 2026-01-09\n\nRun `.tessl/plugins/upstream/orbit/skills/check/check.sh`.\n"},
		{"CHANGELOG.md", "## 1.2.3 — 2026-01-09\n\n- ```sh\n  sh .tessl/plugins/upstream/orbit/skills/check/check.sh\n  ```\n"},
		{"CHANGELOG.md", "## 1.2.3 — 2026-01-09\n\n1. ~~~sh\n   sh .tessl/plugins/upstream/orbit/skills/check/check.sh\n   ~~~\n"},
		{"CHANGELOG.md", "```md\n## 1.2.3 — 2026-01-09\n```\nRun `tessl update`.\n"},
	} {
		t.Run(test.path+"/"+test.body[:min(25, len(test.body))], func(t *testing.T) {
			root, opts := fixture(t)
			put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/check","skills/inspect"],"rules":["rules/during.md"]}`, 0o644)
			put(t, root, "plugins/orbit/rules/during.md", "---\nalwaysApply: true\n---\n# Scope\n", 0o644)
			name := "plugins/orbit/" + test.path
			put(t, root, name, test.body, 0o644)
			before := treeAt(t, root)
			report, err := Convert(opts)
			refusedInstruction(t, root, name, before, report, err)
		})
	}
}

func TestReleasedHistoryPreservesNeutralTextAndCheckoutPaths(t *testing.T) {
	root, opts := fixture(t)
	const name = "plugins/orbit/CHANGELOG.md"
	const history = "## 1.2.3 — 2026-01-09\n\n- The Tessl release included new checks.\n- `skills/check` contains the checkout helper.\n"
	put(t, root, name, history, 0o644)
	if report, err := Convert(opts); err != nil || !report.Wrote || read(t, root, name) != history {
		t.Fatalf("released history was not preserved: %+v, %v", report.Blockers, err)
	}
}

func TestReleasedHistoryRefusesAmbiguousOperations(t *testing.T) {
	const mount = ".tessl/plugins/upstream/orbit/skills/check/check.sh"
	for _, tc := range []struct {
		instruction string
		lines       []int
	}{
		{"Run in your terminal: `tessl update`.", []int{3}},
		{"To verify the current installation, execute the following: `sh " + mount + "`.", []int{3}},
		{"**Run** `sh " + mount + "` before use.", []int{3}},
		{"Run the following: `sh " + mount + "`.", []int{3}},
		{"Before deployment, run the following command locally with `sh " + mount + "`.", []int{3}},
		{"Check the current setup with `sh\n" + mount + "`.", []int{4}},
		{"- Check the current setup with ``sh\r\n  " + mount + "``.", []int{4}},
		{"Use `tessl\nupdate`.", []int{3, 4}},
		{"Setup details: `" + mount + "`.", []int{3}},
		{"A note about `tessl update`.", []int{3}},
		{"Setup details: `tessl`.", []int{3}},
		{"Previously used `" + mount + "`. For current installs: `sh " + mount + "`.", []int{3}},
	} {
		t.Run(tc.instruction, func(t *testing.T) {
			root, opts := fixture(t)
			const file = "plugins/orbit/CHANGELOG.md"
			put(t, root, file, "## 1.2.3 — 2026-01-09\n\n"+tc.instruction+"\n", 0o644)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				refusedInstruction(t, root, file, before, report, err)
				if report.Wrote || !reflect.DeepEqual(report.Blockers[0].Lines, tc.lines) {
					t.Fatalf("dry=%t: bad location or write: %+v", dry, report.Blockers)
				}
			}
		})
	}
}

func TestDecodedRuleScopeRefusesOperationalInstructions(t *testing.T) {
	for _, scope := range []string{
		`"skills/check/** — Run ` + "`" + `t\x65ssl update` + "`" + ` before checking"`,
		"\"skills/check/** — Run `tes\\\n  sl update` before checking\"",
	} {
		root, opts := fixture(t)
		put(t, root, "plugins/orbit/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/check","skills/inspect"],"rules":["rules/during.md"]}`, 0o644)
		const name = "plugins/orbit/rules/during.md"
		put(t, root, name, "---\nalwaysApply: false\napplyTo: "+scope+"\n---\n# Rule\n", 0o644)
		before := treeAt(t, root)
		report, err := Convert(opts)
		refusedInstruction(t, root, name, before, report, err)
		blocker := report.Blockers[0]
		if !reflect.DeepEqual(blocker.Lines, []int{3}) || !strings.Contains(blocker.Remedy, "decoded rule activation") {
			t.Fatalf("decoded scope diagnostic = %+v", blocker)
		}
	}
}
