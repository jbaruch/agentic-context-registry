package main

import (
	"encoding/json"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
)

const pythonFixturePath = "skills/alphabet/tests/test_paths.py"

func TestCleanProducerFunctionFixturePaths(t *testing.T) {
	const selected = "packages/orbit"
	const target = "example/renamed"
	root, source := directoryProducer(t, selected)
	cli := newJourneyProject(t, nil)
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
	reverify2Put(t, source, pythonFixturePath, crlf(beforeLF), 0o751)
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
	if index < 0 || dry.Changes[index].After != crlf(wantLF) || dry.Changes[index].AfterMode != 0o751 {
		t.Fatalf("preview omitted the expected fixture bytes or mode: %+v", dry.Changes)
	}
	assertFileBody(t, source, pythonFixturePath, crlf(wantLF))
	assertCleanMode(t, source, pythonFixturePath, 0o751)

	cli.run(0, "install", "file:"+root, "--agent", "codex", "--agent", "claude-code", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	cli.run(0, "realize")
	for _, agent := range []string{".codex", ".claude", ".cursor"} {
		mount := nativeSkillDirectory(agent, target, "alpha")
		wantNative := strings.ReplaceAll(crlf(wantLF), selected+"/skills/alpha/", mount+"/")
		assertProjectFile(t, cli, nativeSkillDirectory(agent, target, "alphabet")+"/tests/test_paths.py", wantNative, 0o755)
		assertProjectFile(t, cli, mount+"/SKILL.md", "---\nname: alpha\ndescription: Synthetic directory fixture.\n---\n# Example\n", 0o644)
		assertProjectFile(t, cli, mount+"/bin/run.py", "print('orbital test')\n", 0o755)
	}
}

func TestCleanProducerFunctionFixtureRefusals(t *testing.T) {
	const selected = "packages/orbit"
	const file = directoryMount + "/skills/alpha/bin/run.py"
	const dir = directoryMount + "/skills/alpha"
	for _, tc := range []struct {
		name, body, reason string
		line               int
	}{
		{"computed", "    operand = '" + file + "' + suffix\n", "not a complete supported quoted assignment", 2},
		{"interpolation", "    operand = f'" + dir + "/{suffix}'\n", "not a complete supported quoted assignment", 2},
		{"split-after-interpolation", "    label = f\"{1}\"\n    helper = (r'.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "not a complete supported quoted assignment", 3},
		{"unproven-interpolation-boundary", "    label = f\"{(1}\"\n    helper = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "cannot prove the end of a Python interpolated string", 2},
		{"prefixed-split", "    operand = (r'.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "not a complete supported quoted assignment", 2},
		{"escaped-split", "    operand = ('\\x2etessl/' 'plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "not a complete supported quoted assignment", 2},
		{"comment-between", "    operand = (\n        '.tes'  # Retain me\n        'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'\n    )\n", "not a complete supported quoted assignment", 3},
		{"unparenthesized", "    operand = '.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'\n", "not a complete supported quoted assignment", 2},
		{"annotated", "    operand: str = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "not a complete supported quoted assignment", 2},
		{"explicit-continuation", "    operand = \\\n        '" + dir + "'\n", "not a complete supported quoted assignment", 3},
		{"triple-quoted-content", "    text = \"\"\"\n    operand = '" + dir + "'\n    \"\"\"\n", "owned reference", 3},
		{"triple-quoted-exact-file", "    text = \"\"\"\n    operand = '" + file + "'\n    \"\"\"\n", "multiline Python string", 3},
		{"triple-quoted-annotated-file", "    text = \"\"\"Example \"path\":\n    operand: str = '" + file + "'\n    \"\"\"\n", "multiline Python string", 3},
		{"triple-quoted-annotated-file-after-edit", "    mount = '" + dir + "'\n    text = \"\"\"Example \"path\":\n    operand: str = '" + file + "'\n    \"\"\"\n", "multiline Python string", 4},
		{"not-a-local", "    global operand\n    operand = '" + dir + "'\n", "not a complete supported quoted assignment", 3},
		{"normalized-global", "    global K\n    K = \"" + dir + "\"\n", "not a complete supported quoted assignment", 3},
		{"normalized-nonlocal", "    K = None\n    def nested():\n        nonlocal K\n        K = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "not a complete supported quoted assignment", 5},
		{"after-dedent", "    pass\noperand = '" + dir + "'\n", "owned reference", 3},
		{"foreign", "    operand = '.tessl/plugins/foreign/orbit/skills/alpha'\n", "exact installation path", 2},
		{"bare-package", "    operand = '" + directoryMount + "'\n", "no single skill destination", 2},
		{"missing", "    operand = (\n        '.tes'\n        'sl/plugins/legacy/orbit/skills/alpha/bin/missing.py'\n    )\n", "exact published skill file", 3},
		{"unpublished", "    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "exact published skill file", 2},
		{"unpublished-entrypoint", "    operand = '" + dir + "'\n", "no published skill entrypoint", 2},
		{"unpublished-entrypoint-for-file", "    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "no published skill entrypoint", 2},
		{"overlapping", "    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "more than one declared skill owner", 2},
		{"not-a-file", "    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin')\n", "exact published skill file", 2},
		{"native-boundary", "    # An unmatched '\n    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "native rebasing boundary", 3},
		{"original-line-after-collapse", "    legitimate = (\n        '.tes'\n        'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'\n    )\n    operand = '" + dir + "/missing'\n", "single skill directory", 6},
		{"original-native-line-after-collapse", "    legitimate = (\n        '.tes'\n        'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'\n    )\n    # An unmatched '\n    operand = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", "native rebasing boundary", 7},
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
			reverify2Put(t, source, pythonFixturePath, "def example():\n"+tc.body, 0o640)
			assertPythonRefusal(t, root, source, selected, pythonFixturePath, tc.reason, tc.line)
		})
	}
}

func TestCleanProducerPythonFixtureLexicalCoverage(t *testing.T) {
	const selected = "packages/orbit"
	const split = "helper = ('.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n"
	const splitReason = "not a complete supported quoted assignment"
	const exact = directoryMount + "/skills/alpha/bin/run.py"
	const unicodeHeader = "def café():\n    pass\n"
	for _, tc := range []struct {
		name, body, reason string
		line               int
	}{
		{"split-after-unicode-header", unicodeHeader + split, splitReason, 3},
		{"split-inside-interpolation-after-unicode-header", unicodeHeader + "helper = f\"{'.tes' 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py'}\"\n", "unsupported Tessl fixture mount in a Python replacement field", 3},
		{"exact-inside-nested-template-field", "helper = t\"\"\"{value:{\n    '''" + exact + "'''\n}}\"\"\"\n", "unsupported Tessl fixture mount in a Python replacement field", 2},
		{"annotated-example-after-unicode-header", unicodeHeader + "example = \"\"\"A \"path\":\nhelper: str = '" + exact + "'\n\"\"\"\n", "multiline Python string", 4},
		{"split-in-generic-function", "def example[T]():\n    if True:\n        " + split, splitReason, 3},
		{"split-in-unproven-class", "class Café:\n    def example(self):\n        " + split, splitReason, 3},
		{"split-after-form-feed-indent", "def example():\n\f    pass\n" + split, splitReason, 3},
		{"indented-before-scope-recovery", "def example():\n\f    pass\n    mount = '" + directoryMount + "/skills/alpha'\n", splitReason, 3},
		{"split-triple-quoted-literals", unicodeHeader + "helper = (\"\"\".tes\"\"\" 'sl/plugins/legacy/orbit/skills/alpha/bin/run.py')\n", splitReason, 3},
		{"interpolation-boundary-after-unicode-header", unicodeHeader + "label = f\"{(1}\"\n" + split, "cannot prove the end of a Python interpolated string", 3},
		{"ordinary-string-boundary", "label = 'unfinished\nhelper = '" + exact + "'\n", "cannot prove Python lexical boundaries", 1},
		{"delimiter-with-no-statement-tokens", ")\n" + split, "cannot prove Python lexical boundaries", 1},
		{"unknown-encoding", "#!/usr/bin/env python3\n# coding: latin-1\n" + split, "unsupported source encoding", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, source := directoryProducer(t, selected)
			reverify2Put(t, source, pythonFixturePath, tc.body, 0o640)
			assertPythonRefusal(t, root, source, selected, pythonFixturePath, tc.reason, tc.line)
		})
	}
}

func TestCleanProducerPythonFixtureScopeRecovery(t *testing.T) {
	t.Run("recover-after-form-feed-indent", func(t *testing.T) {
		const selected = "packages/orbit"
		const prefix = "def example():\n\f    pass\n\ndef later():\n    mount = '"
		const input = prefix + directoryMount + "/skills/alpha'\n"
		const want = prefix + selected + "/skills/alpha/'\n"
		const mode = 0o640
		root, source := directoryProducer(t, selected)
		reverify2Put(t, source, pythonFixturePath, input, mode)
		cli := newJourneyProject(t, nil)
		args := acceptanceCleanArgs(source, "https://github.com/example/renamed")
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
		assertTreeUnchanged(t, before, root, "Python fixture scope recovery preview")
		applied := report(cli.runExact(0, args...).stdout)
		if dry.Wrote || !applied.Wrote || !reflect.DeepEqual(dry.Changes, applied.Changes) {
			t.Fatal("preview and apply reported different Python fixture deltas")
		}
		if !slices.ContainsFunc(dry.Changes, func(change producerconvert.Change) bool {
			return change.Path == path.Join(selected, pythonFixturePath) && change.Before == input &&
				change.After == want && change.BeforeMode == mode && change.AfterMode == mode
		}) {
			t.Fatalf("preview omitted the expected fixture bytes or mode: %+v", dry.Changes)
		}
		assertFileBody(t, source, pythonFixturePath, want)
		assertCleanMode(t, source, pythonFixturePath, mode)
	})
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
