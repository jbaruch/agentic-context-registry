package producerconvert

import (
	"encoding/json"
	"errors"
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

func TestDeclarativeContextsStillRefuseOperationalReferences(t *testing.T) {
	for _, test := range []struct{ path, body string }{
		{"pyrightconfig.json", `{"include":["skills/check/missing"]}`},
		{"pyrightconfig.json", `{"include":["skills/check"],"unknown":".tessl/plugins/upstream/orbit/skills/check/check.sh"}`},
		{"README.md", "Run `rules/during.md`.\n"},
		{"rules/during.md", "---\nalwaysApply: false\napplyTo: skills/check/** — editing\n---\nRun `skills/check/missing.sh`.\n"},
		{"rules/during.md", "---\nalwaysApply: false\napplyTo: skills/check/** — editing\ntool: 'skills/check/missing.sh'\n---\n# Rule\n"},
		{"CHANGELOG.md", "## Unreleased\n\nRun `tessl install upstream/orbit`.\n"},
		{"CHANGELOG.md", "## 9.9.9 — 2026-01-09\n\nRun `tessl update`.\n"},
		{"CHANGELOG.md", "## 1.2.3 — 2026-01-09\n\n```sh\ntessl update\n```\n"},
		{"CHANGELOG.md", "## 1.2.3 — 2026-01-09\n\n```sh\nsh .tessl/plugins/upstream/orbit/skills/check/check.sh\n```\n"},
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
