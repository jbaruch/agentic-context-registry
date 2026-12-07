package skillquality

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLintReferenceScope(t *testing.T) {
	project := t.TempDir()
	skill := filepath.Join(project, "demo")
	writeFile(t, filepath.Join(project, "package.md"), "text")
	writeFile(t, filepath.Join(project, "check.sh"), "not executed")
	writeFile(t, filepath.Join(skill, "ref with space.md"), "text")
	writeFile(t, filepath.Join(skill, "SKILL.md"), `---
name: demo
description: Do a demo.
script: ../check.sh
openai-extra: 9
---
[package](../package.md) and [reference](ref%20with%20space.md?view#id)
[absent](missing.md)
`+"```text\n[example](missing.md)\n```\n"+`Ignore ![images](missing.png), [external](https://example.org/), [anchor](#sub).
Ignore code `+"`[example](missing.md)`"+`, [reference][ref].
[ref]: missing.md
`)
	t.Run("skill only", func(t *testing.T) {
		want := []finding{
			{"info", "extension_field", "openai-extra", 1},
			{"info", "extension_field", "script", 1},
			{"not_checked", "outside_scope_reference", "../package.md", 7},
			{"error", "missing_reference", "missing.md", 8},
			{"not_checked", "outside_scope_script", "../check.sh", 1},
		}
		result, err := executeLint(cli.Invocation{ProjectDirectory: project, SkillPath: "demo"})
		if err == nil || !reflect.DeepEqual(result.Value.(lintResult).Findings, want) {
			t.Fatalf("lint = %+v, %v; want %+v", result.Value, err, want)
		}
	})
	t.Run("package", func(t *testing.T) {
		result, err := executeLint(cli.Invocation{
			ProjectDirectory: project, SkillPath: "demo/SKILL.md", SkillPackageRoot: ".", SkillMaxLines: 12,
		})
		if err == nil {
			t.Fatal("accepted missing reference and exceeded line limit")
		}
		out := result.Value.(lintResult)
		if out.Lines == nil || *out.Lines != 14 {
			t.Fatalf("lines = %+v", out.Lines)
		}
		var codes []string
		for _, f := range out.Findings {
			codes = append(codes, f.Code)
		}
		if want := []string{"extension_field", "extension_field", "line_limit", "missing_reference"}; !reflect.DeepEqual(codes, want) {
			t.Fatalf("codes = %v, want %v", codes, want)
		}
	})
}

func TestLintShapeAndLimits(t *testing.T) {
	for _, tc := range []struct {
		name, skill string
		codes       []string
	}{
		{"no frontmatter", "# demo", []string{"frontmatter"}},
		{"sequence", "---\n- name\n---", []string{"frontmatter"}},
		{"duplicate", "---\nname: demo\nname: other\n---", []string{"frontmatter"}},
		{"nested duplicate", "---\nmetadata: {x: yes, x: no}\n---", []string{"frontmatter"}},
		{"nonstring key", "---\n1: one\n---", []string{"frontmatter"}},
		{"wrong types", "---\nname: true\ndescription: 5\nlicense: []\ncompatibility: ''\nmetadata: {key: 1}\nallowed-tools: {}\n---", []string{"name", "description", "compatibility", "metadata", "license", "allowed-tools"}},
		{"oversized", "---\nname: " + strings.Repeat("a", 65) + "\ndescription: " + strings.Repeat("い", 1025) + "\n---", []string{"name", "description"}},
		{"directory mismatch", "---\nname: other\ndescription: Demo\n---", []string{"directory_name"}},
		{"CRLF extensions", "---\r\nname: demo\r\ndescription: Demo\r\na: random\r\n---", []string{"extension_field"}},
		{"absolute script", "---\nname: demo\ndescription: Demo\nscript: /bin/sh\n---", []string{"extension_field", "script"}},
		{"missing script", "---\nname: demo\ndescription: Demo\nscript: missing\n---", []string{"extension_field", "missing_script"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			folder := t.TempDir()
			root, err := os.OpenRoot(folder)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { root.Close() })
			out := lint([]byte(tc.skill), root, ".", "demo", 0)
			var codes []string
			for _, f := range out.Findings {
				codes = append(codes, f.Code)
			}
			if !reflect.DeepEqual(codes, tc.codes) {
				t.Fatalf("findings = %+v, want %v", out.Findings, tc.codes)
			}
		})
	}
}

func TestLintLiteralPercentReferences(t *testing.T) {
	project := t.TempDir()
	skill := filepath.Join(project, "demo")
	writeFile(t, filepath.Join(skill, "100% complete.md"), "exists")
	writeFile(t, filepath.Join(skill, "SKILL.md"), `---
name: demo
description: Demo
---
[present](100%%20complete.md) [also present](100%25%20complete.md) [absent](100%.md)
`)
	out, err := executeLint(cli.Invocation{ProjectDirectory: project, SkillPath: "demo"})
	want := []finding{{"error", "missing_reference", "100%.md", 5}}
	if err == nil || !reflect.DeepEqual(out.Value.(lintResult).Findings, want) {
		t.Fatalf("lint = %+v, %v; want %+v", out.Value, err, want)
	}
}

func TestLintJSONBudgetWithInvalidFrontmatter(t *testing.T) {
	project := t.TempDir()
	for _, skill := range []string{"---\nname: [\n---\n", "---\nname: demo\nbody\n"} {
		writeFile(t, filepath.Join(project, "demo", "SKILL.md"), skill)
		_, stderr := runQuality(t, application{}, project, 1, "lint", "demo", "--max-lines", "2", "--json")
		for _, evidence := range []string{`"lines":3`, `"code":"frontmatter"`, `"code":"line_limit"`} {
			if !strings.Contains(stderr, evidence) {
				t.Fatalf("missing %s from %s", evidence, stderr)
			}
		}
	}
}

func TestLintJSONAndRefusals(t *testing.T) {
	project := t.TempDir()
	file := filepath.Join(project, "demo", "SKILL.md")
	const frontmatter = "---\nname: demo\ndescription: Demo\n---\n"
	writeFile(t, file, frontmatter+"[unchecked](../outside)\n")
	var stdout, stderr bytes.Buffer
	runner := cli.New(&stdout, &stderr, NewApplication(nil), cli.Build{})
	run := func(args ...string) int {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		return runner.Run(context.Background(), append(args, "--json", "--project", project))
	}
	if exit := run("lint", "demo"); exit != 0 || stderr.Len() != 0 ||
		!strings.Contains(stdout.String(), `"ok":true,"command":"lint","result":{"findings":[{"level":"not_checked"`) {
		t.Fatalf("lint %d: %q / %q", exit, &stdout, &stderr)
	}
	if exit := run("lint", "demo", "--max-lines", "1"); exit != 1 || stdout.Len() != 0 ||
		!strings.Contains(stderr.String(), `"code":"line_limit"`) || !strings.Contains(stderr.String(), `"code":"skill_lint_failed"`) {
		t.Fatalf("lint %d: %q / %q", exit, &stdout, &stderr)
	}
	for _, tc := range []struct {
		args []string
		exit int
		code string
	}{
		{[]string{"lint", "missing"}, 1, "skill_read_failed"},
		{[]string{"lint", "demo", "--root", "missing"}, 1, "skill_root_failed"},
		{[]string{"lint", "demo", "--root", t.TempDir()}, 2, "usage"},
		{[]string{"lint", "demo", "--max-lines", "0"}, 2, "usage"},
		{[]string{"lint", "demo", "--runner", "claude"}, 2, "usage"},
		{[]string{"review", "demo", "--runner", "/bin/sh"}, 2, "usage"},
		{[]string{"review", "demo", "--runner", "claude", "--root", "."}, 2, "usage"},
	} {
		if exit := run(tc.args...); exit != tc.exit || stdout.Len() != 0 ||
			!strings.Contains(stderr.String(), `"code":"`+tc.code+`"`) {
			t.Fatalf("%v: %d: %q / %q", tc.args, exit, &stdout, &stderr)
		}
	}
	writeFile(t, file, strings.Repeat("x", maxSkillBytes+1))
	if exit := run("lint", file); exit != 1 || !strings.Contains(stderr.String(), "exceeds") {
		t.Fatalf("oversized input %d: %q / %q", exit, &stdout, &stderr)
	}
}
