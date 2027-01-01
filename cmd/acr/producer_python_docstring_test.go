package main

import (
	"encoding/json"
	"os/exec"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adaptertest"
	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
)

func TestCleanProducerPythonDocstringDirectory(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	const target = "example/renamed"
	const template = "\xef\xbb\xbf#!/usr/bin/env python3\r\n" +
		"# coding: utf-8\r\n" +
		"assigned = \"\"\"Read @OLD@ as data.\"\"\"\r\n" +
		"argument = str(\"\"\"Read @OLD@ as an argument.\"\"\")\r\n" +
		"standalone = \"@OLD@\"\r\n" +
		"warning = f\"Read @OLD@ in the warning.\"\r\n" +
		"joined_warning = (f\"Read {argument!r} and see \"\r\n" +
		"                  f\"@OLD@ in the warning.\")\r\n" +
		"def write_inventory(content):\r\n" +
		"    # The direct statement follows this comment.\r\n\r\n" +
		"    \"\"\"Persist the café inventory.\r\n" +
		"    See @DIR@ to learn how to upgrade it.  \r\n" +
		"    \"\"\"\r\n" +
		"    \"\"\"Read @OLD@ as a later expression.\"\"\"\r\n" +
		"    return content\r\n" +
		"def migrate():\r\n" +
		"    '''See the owner (@OLD@); this mention stays.'''"
	const combined = "\xef\xbb\xbf#!/usr/bin/env python3\r\n# coding: utf-8\r\n" +
		combinedPythonOperands +
		"    label = 'café'\r\n" +
		"    return mount, label"
	combinedImage := func(doc, mount string) string {
		return strings.NewReplacer("@DOC@", doc, "@MOUNT@", mount).Replace(combined)
	}

	for _, tc := range []struct {
		selected, spelling string
		mixed              bool
	}{
		{".", "skills/alpha", false},
		{"packages/orbit", "skills/alpha", false},
		{"packages/orbit", "skills/alpha", true},
		{"packages/orbit", "packages/orbit/skills/alpha", false},
	} {
		name := tc.selected + "/" + tc.spelling
		if tc.mixed {
			name += " with fixture assignment"
		}
		t.Run(name, func(t *testing.T) {
			root, source := directoryProducer(t, tc.selected)
			image := func(dir string) string {
				return strings.NewReplacer("@DIR@", dir, "@OLD@", tc.spelling).Replace(template)
			}
			original := image(tc.spelling)
			file, nativeFile := pythonCommentFile, "/scripts/sample.py"
			if tc.mixed {
				file, nativeFile = pythonFixturePath, "/tests/test_paths.py"
				original = combinedImage(tc.spelling, directoryMount+"/skills/alpha")
				image = func(dir string) string { return combinedImage(dir, dir) }
			}
			reverify2Put(t, source, file, original, 0o751)
			cli := newJourneyProject(t, nil)
			args := acceptanceCleanArgs(source, "https://github.com/"+target)
			run := func(flags ...string) producerconvert.Report {
				t.Helper()
				out := cli.runExact(0, append(slices.Clone(args), flags...)...)
				var result struct{ Result producerconvert.Report }
				if err := json.Unmarshal([]byte(out.stdout), &result); err != nil {
					t.Fatal(err)
				}
				return result.Result
			}
			before := snapshotProjectTree(t, root)
			dry := run("--dry-run")
			assertTreeUnchanged(t, before, root, "Python docstring dry-run")
			applied := run()
			canonical := path.Join(tc.selected, "skills/alpha") + "/"
			want := image(canonical)
			if dry.Wrote || !applied.Wrote || !reflect.DeepEqual(dry.Changes, applied.Changes) || !slices.Equal(dry.PublishedFiles, applied.PublishedFiles) ||
				!slices.ContainsFunc(dry.Changes, func(c producerconvert.Change) bool {
					return c.Path == path.Join(tc.selected, file) && c.Before == original &&
						c.After == want && c.BeforeMode == 0o751 && c.AfterMode == 0o751
				}) {
				t.Fatalf("expected identical docstring byte and mode changes: dry=%+v apply=%+v", dry.Changes, applied.Changes)
			}
			assertFileBody(t, source, file, want)
			assertCleanMode(t, source, file, 0o751)
			if !tc.mixed {
				assertPythonDocstringOracle(t, original, want, tc.spelling, canonical)
			}

			cli.run(0, "install", "file:"+root, "--agent", "codex", "--agent", "claude-code", "--agent", "cursor", "--freshness", "none", "--non-interactive")
			cli.run(0, "realize")
			for _, agent := range []string{".codex", ".claude", ".cursor"} {
				mount := nativeSkillDirectory(agent, target, "alpha") + "/"
				assertProjectFile(t, cli, mount+"SKILL.md", "---\nname: alpha\ndescription: Synthetic directory fixture.\n---\n# Example\n", 0o644)
				realized := nativeSkillDirectory(agent, target, "alphabet") + nativeFile
				assertProjectFile(t, cli, realized, image(mount), 0o755)
				if !tc.mixed {
					assertPythonDocstringOracle(t, original, image(mount), tc.spelling, mount)
				}
			}
		})
	}

	const doc = "\"\"\"See skills/alpha for the schema.\"\"\""
	const header = "def describe():\n"
	mixed := strings.NewReplacer("@DOC@", "skills/alpha", "@MOUNT@", directoryMount+"/skills/alpha").Replace(combinedPythonOperands)
	for _, tc := range []struct {
		name, body             string
		line                   int
		selected, file, reason string
	}{
		{"module", doc + "\n", 1, ".", pythonCommentFile, "owned reference"},
		{"later expression", header + "    pass\n    " + doc + "\n", 3, ".", pythonCommentFile, "owned reference"},
		{"nested body", header + "    if True:\n        " + doc + "\n", 3, ".", pythonCommentFile, "owned reference"},
		{"nested function", header + "    def inner():\n        " + doc + "\n", 3, ".", pythonCommentFile, "owned reference"},
		{"method", "class Holder:\n    def method(self):\n        " + doc + "\n", 3, ".", pythonCommentFile, "owned reference"},
		{"inline suite", "def describe(): " + doc + "\n", 1, ".", pythonCommentFile, "owned reference"},
		{"parenthesized", header + "    (" + doc + ")\n", 2, ".", pythonCommentFile, "owned reference"},
		{"concatenated", header + "    " + doc + " 'extra'\n", 2, ".", pythonCommentFile, "owned reference"},
		{"adjacent path argument", header + "    " + doc + "\nopen(\"skills/alpha\" \"/SKILL.md\")\n", 3, ".", pythonCommentFile, "owned reference"},
		{"adjacent path prefix", header + "    " + doc + "\nopen(\"./\" \"skills/alpha\")\n", 3, ".", pythonCommentFile, "owned reference"},
		{"prefixed", header + "    r" + doc + "\n", 2, ".", pythonCommentFile, "owned reference"},
		{"single quoted", header + "    'See skills/alpha for the schema.'\n", 2, ".", pythonCommentFile, "owned reference"},
		{"async", "async " + header + "    " + doc + "\n", 2, ".", pythonCommentFile, "owned reference"},
		{"decorated", "@decorate\n" + header + "    " + doc + "\n", 3, ".", pythonCommentFile, "owned reference"},
		{"complex signature", "def describe(arg=(1, 2)):\n    " + doc + "\n", 2, ".", pythonCommentFile, "owned reference"},
		{"ambiguous indentation", header + " \t" + doc + "\n", 2, ".", pythonCommentFile, "owned reference"},
		{"explicit continuation", header + "    \\\n    " + doc + "\n", 3, ".", pythonCommentFile, "owned reference"},
		{"escaped literal", header + "    \"\"\"See skills/alpha for the schema.\\n\"\"\"\n", 2, ".", pythonCommentFile, "owned reference"},
		{"tab expansion", header + "    \"\"\"See skills/alpha for the schema.\t\"\"\"\n", 2, ".", pythonCommentFile, "owned reference"},
		{"punctuated", header + "    \"\"\"See (skills/alpha); read the schema.\"\"\"\n", 2, ".", pythonCommentFile, "owned reference"},
		{"literal boundary", header + "    \"\"\"skills/alpha\"\"\"\n", 2, ".", pythonCommentFile, "owned reference"},
		{"subdirectory", header + "    \"\"\"See skills/alpha/bin for the script.\"\"\"\n", 2, ".", pythonCommentFile, "owned reference"},
		{"checkout competitor", header + "    " + doc + "\n", 2, "packages/orbit", pythonCommentFile, "more than one checkout destination"},
		{"destination identity collateral", header + "    " + doc + "\nordinary = '.tessl/plugins/example/renamed/skills/alpha/'\n", 2, ".", pythonCommentFile, "without collateral edits"},
		{"exact-file fallback", mixed + "    return '" + directoryMount + "/skills/alpha/bin/run.py'\r\n", 2, "packages/orbit", pythonFixturePath, "requires additional Python string rewrites"},
		{"native collateral", mixed + "ordinary = 'packages/orbit/skills/alpha/'\r\n", 2, "packages/orbit", pythonFixturePath, "without collateral edits"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, source := directoryProducer(t, tc.selected)
			if tc.name == "checkout competitor" {
				reverify2Put(t, root, "skills/alpha/other.txt", "A different directory.\n", 0o644)
			}
			reverify2Put(t, source, tc.file, tc.body, 0o644)
			assertPythonRefusal(t, root, source, tc.selected, tc.file, tc.reason, tc.line)
		})
	}
}

const combinedPythonOperands = "def describe():\r\n" +
	"    \"\"\"See @DOC@ for the schema.\"\"\"\r\n" +
	"    mount = \"@MOUNT@\"  # Keep this comment.\r\n"

// Python compiles only the synthetic source. It checks the AST as well as the
// observed values, including the later standalone string (optimized away at runtime).
func assertPythonDocstringOracle(t *testing.T, before, after, old, new string) {
	t.Helper()
	const oracle = `
import ast, json, sys
before, after, old, new = json.load(sys.stdin)
trees = [ast.parse(body.encode("utf-8")) for body in (before, after)]
for tree in trees:
    fn = next(node for node in tree.body if isinstance(node, ast.FunctionDef) and node.name == "write_inventory")
    assert isinstance(fn.body[0], ast.Expr)
    assert isinstance(fn.body[0].value, ast.Constant)
    if tree is trees[0]:
        fn.body[0].value.value = fn.body[0].value.value.replace(old, new, 1)
assert ast.dump(trees[0]) == ast.dump(trees[1])
original, revised = {}, {}
for source, namespace in ((before, original), (after, revised)):
    exec(compile(source.encode("utf-8"), "<synthetic>", "exec", optimize=0), namespace)
assert original["write_inventory"].__doc__.replace(old, new, 1) == revised["write_inventory"].__doc__
assert original["write_inventory"].__doc__ != revised["write_inventory"].__doc__
for name in ("assigned", "argument", "standalone", "warning", "joined_warning"):
    assert original[name] == revised[name]
assert original["migrate"].__doc__ == revised["migrate"].__doc__
assert revised["write_inventory"]("value") == "value"
`
	input, err := json.Marshal([]string{before, after, old, new})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3", "-I", "-B", "-c", oracle)
	cmd.Stdin = strings.NewReader(string(input))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Python docstring oracle failed: %v\n%s", err, out)
	}
}
