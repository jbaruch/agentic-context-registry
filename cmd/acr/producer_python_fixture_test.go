package main

import (
	"encoding/json"
	"os"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adaptertest"
	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
)

const pythonFixturePath = "skills/alphabet/tests/test_paths.py"

func TestCleanProducerFunctionFixturePaths(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	const selected = "packages/orbit"
	const target = "example/renamed"
	const beforeLF = "# coding: utf_8\nimport os\n\n" +
		"def café():\n    pass\n\n" +
		"def earlier_example(value):\n" +
		"    return f\"label {{example}} {value!r:>{4}}\"\n\n" +
		"def example(\n    enabled=True,\n):\n" +
		"    global unrelated\n" +
		"    previous = \"" + directoryMount + "/skills/alpha/bin/run.py\"\n" +
		"    label = f\"{1}\"\n" +
		"    separated = f\"{'.tes' + 'sl/plugins/legacy/orbit'} {'.tes', 'sl/plugins/legacy/orbit'}\"\n" +
		"    format_text = t\"{'.tes':sl/plugins/legacy/orbit}{'.tes'}{'sl/plugins/legacy/orbit'}\"\n" +
		"    mount = \"" + directoryMount + "/skills/alpha\"  # Keep this comment\n" +
		"    if enabled:\n" +
		"        helper = (\n" +
		"            '.tes'\n" +
		"            \"sl/plugins/legacy/orbit/skills/alpha/\"\n" +
		"            \"bin/run.py\"\n" +
		"        )  # Keep this too\n" +
		"    text = \"\"\"\n" +
		"    unchanged = '\\x2etessl/plugins/foreign/orbit'\n" +
		"    \"\"\"\n"
	wantLF := strings.NewReplacer(
		directoryMount+"/skills/alpha/bin/run.py", selected+"/skills/alpha/bin/run.py",
		directoryMount+"/skills/alpha", selected+"/skills/alpha/",
		"'.tes'\n            \"sl/plugins/legacy/orbit/skills/alpha/\"\n            \"bin/run.py\"",
		"'"+selected+"/skills/alpha/bin/run.py'",
	).Replace(beforeLF)
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }

	const dir = directoryMount + "/skills/alpha"
	const file = dir + "/bin/run.py"
	const exact = file
	const split = "helper = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n"
	const splitReason = "not a complete supported quoted assignment"
	const unicodeHeader = "def café():\n    pass\n"
	const recovery = "def example():\n\f    pass\n\ndef later():\n    mount = '"
	fullWant, recoveryWant := crlf(wantLF), recovery+selected+"/skills/alpha/'\n"
	for _, tc := range []struct {
		name, body, reason string
		line               int
		want               string
	}{
		{"multiline local fixtures", crlf(beforeLF), "", 0, fullWant},
		{"scope after form feed", recovery + dir + "'\n", "", 0, recoveryWant},

		{"computed", "def example():\n" + "    operand = '" + file + "' + suffix\n", "not a complete supported quoted assignment", 2, ""},
		{"interpolation", "def example():\n" + "    operand = f'" + dir + "/{suffix}'\n", "not a complete supported quoted assignment", 2, ""},
		{"split-after-interpolation", "def example():\n" + "    label = f\"{1}\"\n    helper = (r'.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "not a complete supported quoted assignment", 3, ""},
		{"unproven-interpolation-boundary", "def example():\n" + "    label = f\"{(1}\"\n    helper = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "cannot prove the end of a Python interpolated string", 2, ""},
		{"escaped-split", "def example():\n" + "    operand = ('\\x2etessl/' 'plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "not a complete supported quoted assignment", 2, ""},
		{"comment-between", "def example():\n" + "    operand = (\n        '.tes'  # Retain me\n        'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'\n    )\n", "not a complete supported quoted assignment", 3, ""},
		{"unparenthesized", "def example():\n" + "    operand = '.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'\n", "not a complete supported quoted assignment", 2, ""},
		{"annotated", "def example():\n" + "    operand: str = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "not a complete supported quoted assignment", 2, ""},
		{"explicit-continuation", "def example():\n" + "    operand = \\\n        '" + dir + "'\n", "not a complete supported quoted assignment", 3, ""},
		{"triple-quoted-content", "def example():\n" + "    text = \"\"\"\n    operand = '" + dir + "'\n    \"\"\"\n", "owned reference", 3, ""},
		{"triple-quoted-exact-file", "def example():\n" + "    text = \"\"\"\n    operand = '" + file + "'\n    \"\"\"\n", "multiline Python string", 3, ""},
		{"triple-quoted-annotated-file-after-edit", "def example():\n" + "    mount = '" + dir + "'\n    text = \"\"\"Example \"path\":\n    operand: str = '" + file + "'\n    \"\"\"\n", "multiline Python string", 4, ""},
		{"not-a-local", "def example():\n" + "    global operand\n    operand = '" + dir + "'\n", "not a complete supported quoted assignment", 3, ""},
		{"normalized-global", "def example():\n" + "    global K\n    K = \"" + dir + "\"\n", "not a complete supported quoted assignment", 3, ""},
		{"normalized-nonlocal", "def example():\n" + "    K = None\n    def nested():\n        nonlocal K\n        K = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "not a complete supported quoted assignment", 5, ""},
		{"after-dedent", "def example():\n" + "    pass\noperand = '" + dir + "'\n", "owned reference", 3, ""},
		{"foreign", "def example():\n" + "    operand = '.tessl/plugins/foreign/orbit/skills/alpha'\n", "exact installation path", 2, ""},
		{"bare-package", "def example():\n" + "    operand = '" + directoryMount + "'\n", "no single skill destination", 2, ""},
		{"missing", "def example():\n" + "    operand = (\n        '.tes'\n        'sl/plugins/legacy/orbit/skills/alpha/bin/missing.py'\n    )\n", "exact published skill file", 3, ""},
		{"unpublished", "def example():\n" + "    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "exact published skill file", 2, ""},
		{"unpublished-entrypoint", "def example():\n" + "    operand = '" + dir + "'\n", "no published skill entrypoint", 2, ""},
		{"unpublished-entrypoint-for-file", "def example():\n" + "    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "no published skill entrypoint", 2, ""},
		{"overlapping", "def example():\n" + "    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "more than one declared skill owner", 2, ""},
		{"not-a-file", "def example():\n" + "    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin')\n", "exact published skill file", 2, ""},
		{"native-boundary", "def example():\n" + "    # An unmatched '\n    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "native rebasing boundary", 3, ""},
		{"original-line-after-collapse", "def example():\n" + "    legitimate = (\n        '.tes'\n        'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'\n    )\n    operand = '" + dir + "/missing'\n", "single skill directory", 6, ""},
		{"original-native-line-after-collapse", "def example():\n" + "    legitimate = (\n        '.tes'\n        'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'\n    )\n    # An unmatched '\n    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "native rebasing boundary", 7, ""},

		{"split-after-unicode-header", unicodeHeader + split, splitReason, 3, ""},
		{"split-inside-interpolation-after-unicode-header", unicodeHeader + "helper = f\"{'.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'}\"\n", "unsupported Tessl fixture mount in a Python replacement field", 3, ""},
		{"exact-inside-nested-template-field", "helper = t\"\"\"{value:{\n    '''" + exact + "'''\n}}\"\"\"\n", "unsupported Tessl fixture mount in a Python replacement field", 2, ""},
		{"annotated-example-after-unicode-header", unicodeHeader + "example = \"\"\"A \"path\":\nhelper: str = '" + exact + "'\n\"\"\"\n", "multiline Python string", 4, ""},
		{"split-in-generic-function", "def example[T]():\n    if True:\n        " + split, splitReason, 3, ""},
		{"split-in-unproven-class", "class Café:\n    def example(self):\n        " + split, splitReason, 3, ""},
		{"indented-before-scope-recovery", "def example():\n\f    pass\n    mount = '" + directoryMount + "/skills/alpha'\n", splitReason, 3, ""},
		{"split-triple-quoted-literals", unicodeHeader + "helper = (\"\"\".tes\"\"\" 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", splitReason, 3, ""},
		{"interpolation-boundary-after-unicode-header", unicodeHeader + "label = f\"{(1}\"\n" + split, "cannot prove the end of a Python interpolated string", 3, ""},
		{"ordinary-string-boundary", "label = 'unfinished\nhelper = '" + exact + "'\n", "cannot prove Python lexical boundaries", 1, ""},
		{"delimiter-with-no-statement-tokens", ")\n" + split, "cannot prove Python lexical boundaries", 1, ""},
		{"unknown-encoding", "#!/usr/bin/env python3\n# coding: latin-1\n" + split, "unsupported source encoding", 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, source := directoryProducer(t, selected)
			switch tc.name {
			case "unpublished":
				reverify2Put(t, root, ".gitignore", "/"+selected+"/skills/alpha/bin/run.py\n", 0o644)
			case "unpublished-entrypoint", "unpublished-entrypoint-for-file":
				reverify2Put(t, root, ".gitignore", "/"+selected+"/skills/alpha/SKILL.md\n", 0o644)
			case "overlapping":
				reverify2Put(t, source, ".tessl-plugin/plugin.json", `{"name":"legacy/orbit","version":"1.2.3","skills":["skills/alpha","skills/alpha/bin","skills/alphabet"],"rules":["rules/scope.md"]}`, 0o644)
				reverify2Put(t, source, "skills/alpha/bin/SKILL.md", "---\nname: bin\ndescription: Overlapping synthetic skill.\n---\n# Example\n", 0o644)
			}

			mode := os.FileMode(0o640)
			if tc.want == fullWant {
				mode = 0o751
			}
			reverify2Put(t, source, pythonFixturePath, tc.body, mode)
			if tc.want == "" {
				assertPythonRefusal(t, root, source, selected, pythonFixturePath, tc.reason, tc.line)
				return
			}
			cli := newJourneyProject(t, nil)
			args := acceptanceCleanArgs(source, "https://github.com/"+target)
			report := func(output string) producerconvert.Report {
				t.Helper()
				var result struct{ Result producerconvert.Report }
				if err := json.Unmarshal([]byte(output), &result); err != nil {
					t.Fatal(err)
				}
				return result.Result
			}
			before := snapshotProjectTree(t, root)
			dry := report(cli.runExact(0, append(slices.Clone(args), "--dry-run")...).stdout)
			assertTreeUnchanged(t, before, root, "Python fixture preview")
			applied := report(cli.runExact(0, args...).stdout)
			if dry.Wrote || !applied.Wrote || !reflect.DeepEqual(dry.Changes, applied.Changes) {
				t.Fatal("preview and apply reported different Python fixture deltas")
			}
			index := slices.IndexFunc(dry.Changes, func(change producerconvert.Change) bool {
				return change.Path == path.Join(selected, pythonFixturePath)
			})
			if index < 0 || dry.Changes[index].After != tc.want || dry.Changes[index].AfterMode != uint32(mode) || dry.Changes[index].Before != tc.body || dry.Changes[index].BeforeMode != uint32(mode) {
				t.Fatalf("preview omitted the expected fixture bytes or mode: %+v", dry.Changes)
			}
			assertFileBody(t, source, pythonFixturePath, tc.want)
			assertCleanMode(t, source, pythonFixturePath, mode)

			if tc.want == fullWant {
				cli.run(0, "install", "file:"+root, "--agent", "codex", "--agent", "claude-code", "--agent", "cursor", "--freshness", "none", "--non-interactive")
				cli.run(0, "realize")
				for _, agent := range []string{".codex", ".claude", ".cursor"} {
					mount := nativeSkillDirectory(agent, target, "alpha")
					wantNative := strings.ReplaceAll(tc.want, selected+"/skills/alpha/", mount+"/")
					assertProjectFile(t, cli, nativeSkillDirectory(agent, target, "alphabet")+"/tests/test_paths.py", wantNative, 0o755)
					assertProjectFile(t, cli, mount+"/SKILL.md", "---\nname: alpha\ndescription: Synthetic directory fixture.\n---\n# Example\n", 0o644)
					assertProjectFile(t, cli, mount+"/bin/run.py", "print('orbital test')\n", 0o755)
				}
			}
		})
	}
}

func assertPythonRefusal(t *testing.T, root, source, selected, file, reason string, line int) {
	t.Helper()
	cli := newJourneyProject(t, nil)
	args := acceptanceCleanArgs(source, "https://github.com/example/renamed")
	before := snapshotProjectTree(t, root)
	var preview []producerconvert.Blocker
	for _, flags := range [][]string{{"--dry-run"}, nil} {
		out := cli.runExact(1, append(slices.Clone(args), flags...)...)
		var result struct{ Result producerconvert.Report }
		if err := json.Unmarshal([]byte(out.stderr), &result); err != nil {
			t.Fatal(err)
		}
		blockers := result.Result.Blockers
		if result.Result.Wrote || len(blockers) != 1 ||
			blockers[0].Path != path.Join(selected, file) ||
			!slices.Equal(blockers[0].Lines, []int{line}) ||
			!strings.Contains(blockers[0].Reason, reason) {
			t.Fatalf("unexpected Python fixture refusal: %s", out.stderr)
		}
		if preview == nil {
			preview = blockers
		} else if !reflect.DeepEqual(preview, blockers) {
			t.Fatalf("preview and apply reported different refusals: %+v vs %+v", preview, blockers)
		}
		assertTreeUnchanged(t, before, root, "unsupported Python fixture operand")
	}
}
