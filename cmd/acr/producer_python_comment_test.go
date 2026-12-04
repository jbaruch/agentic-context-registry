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

const pythonCommentFile = "skills/alphabet/scripts/sample.py"

func TestCleanProducerPythonCommentDirectory(t *testing.T) {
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
}

func TestCleanProducerPythonCommentRefusals(t *testing.T) {
	const selected = "packages/orbit"
	for _, tc := range []struct {
		name, body, reason string
		line               int
	}{
		{"checkout competitor", "# See skills/alpha for its schema.\n", "more than one checkout destination", 1},
		{"package competitor", "# See packages/orbit/skills/alpha for its schema.\n", "more than one checkout destination", 1},
		{"ignored entrypoint", "# See skills/alpha for its schema.\n", "no published skill entrypoint", 1},
		{"ignored source", "# See skills/alpha for its schema.\n", "owned reference", 1},
		{"unproven boundary", "#skills/alpha denotes the owner.\n", "native rebasing boundary", 1},
		{"not the skill root", "# See skills/alpha/bin for run.py.\n", "owned reference", 1},
		{"dynamic suffix", "# See skills/alpha/${subdir} for its schema.\n", "owned reference", 1},
		{"compound quote", "# See `read skills/alpha for the schema`.\n", "owned reference", 1},
		{"ordinary literal", "label = 'skills/alpha'\n", "owned reference", 1},
		{"triple string", "label = \"\"\"\n# See skills/alpha for its schema.\n\"\"\"\n", "owned reference", 2},
		{"interpolated string", "label = f\"\"\"{1}\n# See skills/alpha for its schema.\n\"\"\"\n", "owned reference", 2},
		{"comment and string", "# See skills/alpha for its schema.\nlabel = 'skills/alpha'\n", "owned reference", 2},
		{"unproven Python", "label = 'unfinished\n# See skills/alpha for its schema.\n", "owned reference", 2},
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
			reverify2Put(t, source, pythonCommentFile, tc.body, 0o644)
			assertPythonRefusal(t, root, source, selected, pythonCommentFile, tc.reason, tc.line)
		})
	}
}

func TestCleanProducerPythonCommentPreservesFirstEncodingCookie(t *testing.T) {
	const selected = "packages/orbit"
	for _, second := range []string{"utf-8", "latin-1"} {
		t.Run(second, func(t *testing.T) {
			_, source := directoryProducer(t, selected)
			addPythonCookieSkill(t, source)
			header := "# coding: utf-8/cookie-sample\n# coding: " + second + "\n"
			reverify2Put(t, source, pythonCommentFile, header+"# See skills/alpha\nlabel = 'café'\n", 0o644)

			cli := newJourneyProject(t, nil)
			cli.runExact(0, acceptanceCleanArgs(source, "https://github.com/example/renamed")...)
			assertFileBody(t, source, pythonCommentFile, header+"# See packages/orbit/skills/alpha/\nlabel = 'café'\n")
		})
	}
}

func TestCleanProducerPythonCommentRefusesNativeEncodingChange(t *testing.T) {
	for _, tc := range []struct{ name, selected, cookie string }{
		{"direct path", ".", "# coding: utf-8/cookie-sample/\n"},
		{"destination identity", ".", "# coding: utf-8 .tessl/plugins/example/renamed/skills/alpha/\n"},
		{"nested destination identity", "packages/orbit", "# coding: utf-8 .tessl/plugins/example/renamed/packages/orbit/skills/alpha/\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, source := directoryProducer(t, tc.selected)
			addPythonCookieSkill(t, source)
			reverify2Put(t, source, pythonCommentFile, tc.cookie+"# See skills/alpha\n", 0o644)
			assertPythonRefusal(t, root, source, tc.selected, pythonCommentFile, "native rebasing would change the active Python encoding declaration", 1)
		})
	}
}

func TestCleanProducerPythonCommentRefusesSourceIdentityInEncodingCookie(t *testing.T) {
	for _, operand := range []string{"skills/alpha/", "skills/alpha/bin/run.py"} {
		t.Run(operand, func(t *testing.T) {
			root, source := directoryProducer(t, ".")
			body := "# coding: utf-8 " + directoryMount + "/" + operand + "\nvalue = 'sample'\n"
			reverify2Put(t, source, pythonCommentFile, body, 0o644)
			assertPythonRefusal(t, root, source, ".", pythonCommentFile, "owned Tessl source path in the active Python encoding declaration", 1)
		})
	}
}

func TestCleanProducerPythonCommentPreservesOrdinaryEncodingCookie(t *testing.T) {
	const body = "\xef\xbb\xbf#!/usr/bin/env python3\r\n# -*- coding: utf-8 -*-\t\r\nvalue = 'café'\r\n"
	_, source := directoryProducer(t, ".")
	reverify2Put(t, source, pythonCommentFile, body, 0o644)

	cli := newJourneyProject(t, nil)
	cli.runExact(0, acceptanceCleanArgs(source, "https://github.com/example/renamed")...)
	assertFileBody(t, source, pythonCommentFile, body)
}

func TestCleanProducerPythonCommentPreservesBareCREncodingCookie(t *testing.T) {
	const selected = "packages/orbit"
	const body = "\r# coding: utf-8/cookie-sample/\nvalue = 'café'\n"
	root, source := directoryProducer(t, selected)
	addPythonCookieSkill(t, source)
	reverify2Put(t, source, pythonCommentFile, body, 0o644)

	cli := newJourneyProject(t, nil)
	cli.runExact(0, acceptanceCleanArgs(source, "https://github.com/example/renamed")...)
	assertFileBody(t, source, pythonCommentFile, body)
	cli.run(0, "install", "file:"+root, "--agent", "codex", "--agent", "claude-code", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	cli.run(0, "realize")
	for _, agent := range []string{".codex", ".claude", ".cursor"} {
		assertProjectFile(t, cli, nativeSkillDirectory(agent, "example/renamed", "alphabet")+"/scripts/sample.py", body, 0o644)
	}
}

func addPythonCookieSkill(t *testing.T, source string) {
	t.Helper()
	reverify2Put(t, source, ".tessl-plugin/plugin.json", `{"name":"legacy/orbit","version":"1.2.3","skills":["skills/alpha","skills/alphabet","skills/tessl-helper","utf-8/cookie-sample"],"rules":["rules/scope.md"]}`, 0o644)
	reverify2Put(t, source, "utf-8/cookie-sample/SKILL.md", "---\nname: cookie-sample\ndescription: Synthetic encoding cookie fixture.\n---\n# Example\n", 0o644)
}

func TestCleanProducerPythonCommentRejectsUnsupportedShebang(t *testing.T) {
	const selected = "packages/orbit"
	for _, operand := range []string{"skills/alpha", "skills/alpha/bin/run.py"} {
		t.Run(operand, func(t *testing.T) {
			root, source := directoryProducer(t, selected)
			body := "#!/bin/sh -e\ncat <<EOF\n# " + operand + "\nEOF\n"
			reverify2Put(t, source, pythonCommentFile, body, 0o751)
			assertPythonRefusal(t, root, source, selected, pythonCommentFile, "owned reference", 3)
		})
	}
}
