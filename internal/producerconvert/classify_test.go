package producerconvert

import (
	"fmt"
	"testing"
)

func TestManualMigrationReasons(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{"tessl custom", "unknown or custom Tessl command has no established ACR command contract"},
		{"Run `tessl \"skill\" 'lint' skills/check`.", "Tessl skill lint checks a skill, not the whole package validated by acr validate"},
		{"Run `tessl plugin lint 'fixture/$TARGET'`.", "Tessl plugin lint is not a proven standalone validation of the selected repository-root package"},
		{"Run `tessl plugin lint \"fixture/$TARGET\"`.", "Tessl plugin lint has an unresolved validation target"},
		{"tessl.json", "Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)"},
		{"TESSL_PLUGIN_DIR", "Tessl environment access has no established ACR variable or path binding"},
		{".tessl/cache", "Tessl state or installed path has no established ACR location or materialization contract"},
	} {
		_, got := producerInstructions("fixture.txt", fileState{Content: []byte(tc.source)}, false, true, false, sourceSpan{})
		if got != "line 1: "+tc.want {
			t.Fatalf("%q: reason=%q; want %q", tc.source, got, tc.want)
		}
	}
	const reason = "line 2: retired .tessl-plugin directory access has an unresolved metadata dependency"
	for name, source := range map[string]string{
		"run.py":   "from pathlib import Path\nPath('.tessl-plugin') / 'plugin.json'",
		"guide.md": "# Guide\nRun `cat '.tessl-plugin'/'plugin.json'`.",
	} {
		_, got := producerInstructions(name, fileState{Content: []byte(source)}, false, true, false, sourceSpan{})
		if got != reason {
			t.Fatalf("%s: reason=%q; want %q", name, got, reason)
		}
	}
}

func TestLeadingPythonAttributionProof(t *testing.T) {
	const url = "https://github.com/example/orbit/blob/main/.tessl-plugin/plugin.json"
	const label = "# Historical source: " + url
	for _, tc := range []struct{ name, source, reason string }{
		{"leading comment", label + "\r\nlabel = 'sample'\r\n", ""},
		{"separate local reference", label + "\nlabel = 'tessl.json'\n", "line 2: " + statePatterns[0].reason},
		{"local reference in leading comment", label + " and tessl.json\n", "line 1: " + statePatterns[0].reason},
		{"url in a string", "label = '" + url + "'\n", "line 1: " + statePatterns[0].reason},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, reason := producerInstructions("fixture.py", fileState{Content: []byte(tc.source)}, false, true, false, sourceSpan{})
			if string(out) != tc.source || reason != tc.reason {
				t.Fatalf("reason = %q, want %q; bytes changed = %t", reason, tc.reason, string(out) != tc.source)
			}
		})
	}
}

func TestCorrectionHistoricalDetection(t *testing.T) {
	const history = "https://github.com/tessl-labs/original/blob/main/.tessl-plugin/plugin.json"
	for _, executable := range []bool{false, true} {
		t.Run(fmt.Sprintf("operation=%t", executable), func(t *testing.T) {
			root, opts := fixture(t)
			files := map[string]string{
				".github/ISSUE_TEMPLATE/history.md":     "# Research\nSee " + history + "\n",
				".github/workflows/history.yml":         "name: Tessl history\non: push\njobs:\n  check:\n    runs-on: ubuntu-latest\n    steps:\n      - run: curl " + history + "\n",
				"plugins/orbit/skills/check/history.sh": "#!/bin/sh\n# Historical source " + history + "\ncurl " + history + "\n",
			}
			if executable {
				files[".github/ISSUE_TEMPLATE/history.md"] += "Run `tessl install owner/policy`.\n"
			}
			for name, body := range files {
				put(t, root, name, body, 0o640)
			}
			original := treeAt(t, root)
			plan, err := Prepare(opts)
			if !matches(original, treeAt(t, root)) {
				t.Fatal("planning mutated history")
			}
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
			if executable {
				if err == nil {
					t.Fatal("actual operation escaped refusal")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := plan.Apply(); err != nil {
				t.Fatal(err)
			}
			for name, body := range files {
				if read(t, root, name) != body {
					t.Fatalf("history changed: %s", name)
				}
			}
		})
	}
}
