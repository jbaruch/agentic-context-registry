package producerconvert

import (
	"fmt"
	"testing"
)

func TestManualMigrationReasons(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{"tessl custom", "unknown or custom Tessl command has no established ACR command contract"},
		{"tessl.json", "Tessl configuration or manifest access has an unresolved state dependency (including pins and rollback)"},
		{"TESSL_PLUGIN_DIR", "Tessl environment access has no established ACR variable or path binding"},
		{".tessl/cache", "Tessl state or installed path has no established ACR location or materialization contract"},
	} {
		if got := semanticRefusal([]byte(tc.source), nil, false); got != "line 1: "+tc.want {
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
