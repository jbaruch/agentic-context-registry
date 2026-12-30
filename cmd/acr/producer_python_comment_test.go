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

const pythonCommentFile = "skills/alphabet/scripts/sample.py"

func TestCleanProducerPythonCommentDirectory(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	const target = "example/renamed"
	const schema = "# Sample schema\n"
	const template = "\xef\xbb\xbf#!/usr/bin/env python3\r\n" +
		"# coding: utf-8\r\n" +
		"# Check the sample owner.\r\n" +
		"# @DIR@\t— see its state-schema.md.\t\r\n" +
		"value = '# ordinary string'\r\n" +
		"raise RuntimeError(value)  # See `@DIR@`."
	image := func(dir string) string { return strings.ReplaceAll(template, "@DIR@", dir) }
	for _, tc := range []struct{ selected, spelling string }{
		{".", "skills/alpha"},
		{"packages/orbit", "skills/alpha"},
		{"packages/orbit", "packages/orbit/skills/alpha"},
	} {
		t.Run(tc.selected+"/"+tc.spelling, func(t *testing.T) {
			root, source := directoryProducer(t, tc.selected)
			reverify2Put(t, source, "skills/alpha/state-schema.md", schema, 0o644)
			reverify2Put(t, source, pythonCommentFile, image(tc.spelling), 0o751)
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
			assertTreeUnchanged(t, before, root, "Python comment dry-run")
			applied := run()
			want := image(path.Join(tc.selected, "skills/alpha") + "/")
			if dry.Wrote || !applied.Wrote || !reflect.DeepEqual(dry.Changes, applied.Changes) ||
				!slices.ContainsFunc(dry.Changes, func(c producerconvert.Change) bool {
					return c.Path == path.Join(tc.selected, pythonCommentFile) && c.Before == image(tc.spelling) &&
						c.After == want && c.BeforeMode == 0o751 && c.AfterMode == 0o751
				}) {
				t.Fatalf("expected identical comment byte and mode changes: dry=%+v apply=%+v", dry.Changes, applied.Changes)
			}
			assertFileBody(t, source, pythonCommentFile, want)
			assertCleanMode(t, source, pythonCommentFile, 0o751)

			cli.run(0, "install", "file:"+root, "--agent", "codex", "--agent", "claude-code", "--agent", "cursor", "--freshness", "none", "--non-interactive")
			cli.run(0, "realize")
			for _, agent := range []string{".codex", ".claude", ".cursor"} {
				mount := nativeSkillDirectory(agent, target, "alpha")
				assertProjectFile(t, cli, mount+"/state-schema.md", schema, 0o644)
				assertProjectFile(t, cli, nativeSkillDirectory(agent, target, "alphabet")+"/scripts/sample.py", image(mount+"/"), 0o755)
			}
		})
	}

	const selected = "packages/orbit"
	for _, tc := range []struct {
		name, body, reason string
		line               int
		mode               os.FileMode
	}{
		{"checkout competitor", "# See skills/alpha for its schema.\n", "more than one checkout destination", 1, 0o644},
		{"package competitor", "# See packages/orbit/skills/alpha for its schema.\n", "more than one checkout destination", 1, 0o644},
		{"ignored entrypoint", "# See skills/alpha for its schema.\n", "no published skill entrypoint", 1, 0o644},
		{"ignored source", "# See skills/alpha for its schema.\n", "owned reference", 1, 0o644},
		{"unproven boundary", "#skills/alpha denotes the owner.\n", "native rebasing boundary", 1, 0o644},
		{"not the skill root", "# See skills/alpha/bin for run.py.\n", "owned reference", 1, 0o644},
		{"dynamic suffix", "# See skills/alpha/${subdir} for its schema.\n", "owned reference", 1, 0o644},
		{"compound quote", "# See `read skills/alpha for the schema`.\n", "owned reference", 1, 0o644},
		{"ordinary literal", "label = 'skills/alpha'\n", "owned reference", 1, 0o644},
		{"triple string", "label = \"\"\"\n# See skills/alpha for its schema.\n\"\"\"\n", "owned reference", 2, 0o644},
		{"interpolated string", "label = f\"\"\"{1}\n# See skills/alpha for its schema.\n\"\"\"\n", "owned reference", 2, 0o644},
		{"comment and string", "# See skills/alpha for its schema.\nlabel = 'skills/alpha'\n", "owned reference", 2, 0o644},
		{"unproven Python", "label = 'unfinished\n# See skills/alpha for its schema.\n", "owned reference", 2, 0o644},
		{"shell shebang", "#!/bin/sh -e\ncat <<EOF\n# skills/alpha\nEOF\n", "owned reference", 3, 0o751},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, source := directoryProducer(t, selected)
			switch tc.name {
			case "checkout competitor":
				reverify2Put(t, root, "skills/alpha/other.txt", "Another checkout directory.\n", 0o644)
			case "package competitor":
				reverify2Put(t, source, selected+"/skills/alpha/other.txt", "Another package-relative directory.\n", 0o644)
			case "ignored entrypoint":
				reverify2Put(t, root, ".gitignore", "/"+selected+"/skills/alpha/SKILL.md\n", 0o644)
			case "ignored source":
				reverify2Put(t, root, ".gitignore", "/"+selected+"/"+pythonCommentFile+"\n", 0o644)
			}
			reverify2Put(t, source, pythonCommentFile, tc.body, tc.mode)
			assertPythonRefusal(t, root, source, selected, pythonCommentFile, tc.reason, tc.line)
		})
	}
}

func TestCleanProducerPythonCommentPreservesBareCREncodingCookie(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	const nested = "packages/orbit"
	const direct = "# coding: utf-8/cookie-sample/\n"
	const first = "# coding: utf-8/cookie-sample\n# coding: latin-1\n"
	const ordinary = "\xef\xbb\xbf#!/usr/bin/env python3\r\n# -*- coding: utf-8 -*-\t\r\nvalue = 'café'\r\n"
	const bareCR = "\r" + direct + "value = 'café'\n"
	const nativeRefusal = "native rebasing would change the active Python encoding declaration"
	for _, test := range []struct {
		name, selected, body, want, refusal string
		cookieSkill, realize                bool
	}{
		{name: "bare CR before active cookie", selected: nested, body: bareCR, want: bareCR, cookieSkill: true, realize: true},
		{name: "first cookie wins", selected: nested, body: first + "# See skills/alpha\nlabel = 'café'\n",
			want: first + "# See packages/orbit/skills/alpha/\nlabel = 'café'\n", cookieSkill: true},
		{name: "BOM and shebang before CRLF cookie", selected: ".", body: ordinary, want: ordinary},
		{name: "native rebasing of a direct cookie path", selected: ".", body: direct + "# See skills/alpha\n", refusal: nativeRefusal, cookieSkill: true},
		{name: "native rebasing of a destination mount", selected: nested, body: "# coding: utf-8 .tessl/plugins/example/renamed/packages/orbit/skills/alpha/\n# See skills/alpha\n", refusal: nativeRefusal, cookieSkill: true},
		{name: "retired source mount in active cookie", selected: ".", body: "# coding: utf-8 " + directoryMount + "/skills/alpha/\nvalue = 'sample'\n",
			refusal: "owned Tessl source path in the active Python encoding declaration"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, source := directoryProducer(t, test.selected)
			if test.cookieSkill {
				addPythonCookieSkill(t, source)
			}
			reverify2Put(t, source, pythonCommentFile, test.body, 0o644)
			if test.refusal != "" {
				assertPythonRefusal(t, root, source, test.selected, pythonCommentFile, test.refusal, 1)
				return
			}
			cli := newJourneyProject(t, nil)
			cli.runExact(0, acceptanceCleanArgs(source, "https://github.com/example/renamed")...)
			assertFileBody(t, source, pythonCommentFile, test.want)
			if test.realize {
				cli.run(0, "install", "file:"+root, "--agent", "codex", "--agent", "claude-code", "--agent", "cursor", "--freshness", "none", "--non-interactive")
				cli.run(0, "realize")
				for _, agent := range []string{".codex", ".claude", ".cursor"} {
					assertProjectFile(t, cli, nativeSkillDirectory(agent, "example/renamed", "alphabet")+"/scripts/sample.py", test.want, 0o644)
				}
			}
		})
	}
}

func addPythonCookieSkill(t *testing.T, source string) {
	t.Helper()
	reverify2Put(t, source, ".tessl-plugin/plugin.json", `{"name":"legacy/orbit","version":"1.2.3","skills":["skills/alpha","skills/alphabet","skills/tessl-helper","utf-8/cookie-sample"],"rules":["rules/scope.md"]}`, 0o644)
	reverify2Put(t, source, "utf-8/cookie-sample/SKILL.md", "---\nname: cookie-sample\ndescription: Synthetic encoding cookie fixture.\n---\n# Example\n", 0o644)
}
