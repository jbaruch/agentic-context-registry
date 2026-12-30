package skillquality

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
	writeFile(t, filepath.Join(skill, "100% complete.md"), "text")
	writeFile(t, filepath.Join(skill, "SKILL.md"), `---
name: demo
description: Do a demo.
script: ../check.sh
openai-extra: 9
---
[package](../package.md) and [reference](ref%20with%20space.md?view#id)
`+"[`scripts/run.sh`](missing.md) [`scripts/remote.sh`](https://example.org/run) ![`scripts/preview.sh`](preview.png)\n"+
		"```text\n[example](missing.md)\n```\n"+`Ignore ![images](missing.png), [external](https://example.org/), [anchor](#sub).
Ignore code `+"`[example](missing.md)`"+`, [reference][ref].
[ref]: missing.md
[present](100%%20complete.md) [also present](100%25%20complete.md) [absent](100%.md)
`)
	t.Run("skill only", func(t *testing.T) {
		want := []finding{
			{"info", "extension_field", "openai-extra", 5},
			{"info", "extension_field", "script", 4},
			{"not_checked", "outside_scope_reference", "../package.md", 7},
			{"error", "missing_reference", "missing.md", 8},
			{"error", "missing_reference", "100%.md", 15},
			{"not_checked", "outside_scope_script", "../check.sh", 4},
		}
		result, err := lintSkill(cli.Invocation{ProjectDirectory: project, SkillPath: "demo"}, nil, nil)
		if err == nil || !reflect.DeepEqual(result.Value.(lintResult).Findings, want) {
			t.Fatalf("lint = %+v, %v; want %+v", result.Value, err, want)
		}
	})
	t.Run("package", func(t *testing.T) {
		result, err := lintSkill(cli.Invocation{
			ProjectDirectory: project, SkillPath: "demo/SKILL.md", SkillPackageRoot: ".", SkillMaxLines: 12,
		}, nil, nil)
		if err == nil {
			t.Fatal("accepted missing reference and exceeded line limit")
		}
		out := result.Value.(lintResult)
		if out.Lines == nil || *out.Lines != 15 {
			t.Fatalf("lines = %+v", out.Lines)
		}
		var codes []string
		for _, f := range out.Findings {
			codes = append(codes, f.Code)
		}
		if want := []string{"extension_field", "extension_field", "line_limit", "missing_reference", "missing_reference"}; !reflect.DeepEqual(codes, want) {
			t.Fatalf("codes = %v, want %v", codes, want)
		}
	})
}

func TestLintShapeAndLimits(t *testing.T) {
	for _, tc := range []struct {
		name, skill string
		codes       []string
	}{
		{"sequence", "---\n- name\n---", []string{"frontmatter"}},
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
			out := lint([]byte(tc.skill), root, root, ".", "demo", 0)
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

func TestLintJSONBudgetWithInvalidFrontmatter(t *testing.T) {
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "demo", "SKILL.md"), "---\nname: [\n---\n")
	_, stderr := runQuality(t, application{}, project, 1, "lint", "demo", "--max-lines", "2", "--json")
	for _, evidence := range []string{`"lines":3`, `"code":"frontmatter"`, `"code":"line_limit"`} {
		if !strings.Contains(stderr, evidence) {
			t.Fatalf("missing %s from %s", evidence, stderr)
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
	for _, tc := range []struct {
		args    []string
		exit    int
		code    string
		message string
	}{
		{[]string{"lint", "missing"}, 1, "skill_read_failed", ""},
		{[]string{"lint", "demo", "--root", "missing"}, 1, "skill_root_failed", ""},
		{[]string{"lint", "demo", "--root", t.TempDir()}, 2, "usage", ""},
		{[]string{"lint", "demo", "--max-lines", "0"}, 2, "usage", "--max-lines must be a positive integer"},
		{[]string{"lint", "demo", "--runner", "claude"}, 2, "usage", "--runner is not supported by lint"},
		{[]string{"review", "--model", "sonnet"}, 2, "usage", "--model requires --runner AGENT"},
		{[]string{"review", "--runner", "claude", "--model=--help"}, 2, "usage", "invalid --model"},
		{[]string{"review", "--runner", "claude", "--model", "a b"}, 2, "usage", "invalid --model"},
		{[]string{"review", "--runner", "claude", "--model", strings.Repeat("é", 51)}, 2, "usage", "invalid --model"},
		{[]string{"review", "--runner", "claude", "--model", "a\x1b"}, 2, "usage", "invalid --model"},
		{[]string{"lint", "--model", "sonnet"}, 2, "usage", "--model is not supported by lint"},
		{[]string{"review", "demo", "--runner", "/bin/sh"}, 2, "usage", "unsupported review runner"},
		{[]string{"review", "demo", "--runner", "claude", "--root", "."}, 2, "usage", "--root is not supported by review"},
	} {
		if exit := run(tc.args...); exit != tc.exit || stdout.Len() != 0 ||
			!strings.Contains(stderr.String(), `"code":"`+tc.code+`"`) || !strings.Contains(stderr.String(), tc.message) {
			t.Fatalf("%v: %d: %q / %q", tc.args, exit, &stdout, &stderr)
		}
	}
	writeFile(t, file, strings.Repeat("x", maxSkillBytes+1))
	if exit := run("lint", file); exit != 1 || !strings.Contains(stderr.String(), "exceeds") {
		t.Fatalf("oversized input %d: %q / %q", exit, &stdout, &stderr)
	}
}

func TestLintBoundsLinkTargetInText(t *testing.T) {
	dir := t.TempDir()
	target := strings.Repeat("a", 180) + ".md"
	writeFile(t, filepath.Join(dir, "demo", "SKILL.md"), "---\nname: demo\ndescription: Test\n---\n[missing]("+target+")\n")
	_, stderr := runQuality(t, application{}, dir, 1, "lint", "demo")
	if strings.Contains(stderr, target) || !strings.Contains(stderr, "[truncated]") {
		t.Fatalf("unbounded target: %s", stderr)
	}
}

func TestLintInlinePaths(t *testing.T) {
	project, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(project, "pkg", "demo")
	file := filepath.Join(skill, "SKILL.md")
	writeFile(t, filepath.Join(skill, "references", "local.md"), "local")
	writeFile(t, filepath.Join(project, "scripts", "shared.sh"), "shared")
	writeFile(t, filepath.Join(project, "pkg", "scripts", "shared.sh"), "shared")
	body := "---\nname: demo\ndescription: Demo\n---\n" +
		"See `./references/local.md` and `scripts/shared.sh`.\n" +
		"Ignore `bash scripts/run`, `scripts/run --help`, `scripts/a b`, `scripts/*.py`, `references/<name>.md`, `scripts/../x`, `scripts/...`, `references/.../guide.md`.\n" +
		"```sh\n`scripts/example`\n```\n"
	writeFile(t, file, body)
	runs := []struct {
		args         []string
		explicitRoot bool
	}{
		{[]string{"lint"}, false},
		{[]string{"lint", "pkg/demo"}, false},
		{[]string{"lint", "--root", "pkg"}, true},
		{[]string{"lint", "pkg/demo", "--root", "pkg"}, true},
	}
	for _, run := range runs {
		runQuality(t, application{}, project, 0, run.args...)
	}

	writeFile(t, filepath.Join(project, "references", "guide.md"), "outside explicit root")
	writeFile(t, file, body+"Run `./scripts/missing.py`.\nSee `references/guide.md`.\nSee `references/api@v2.md`.\n")
	for _, run := range runs {
		_, stderr := runQuality(t, application{}, project, 1, run.args...)
		pkg := project
		if run.explicitRoot {
			pkg = filepath.Join(project, "pkg")
		}
		checked := " (checked skill folder " + cli.DiagnosticToken(skill) + " and package root " + cli.DiagnosticToken(pkg) + ")"
		if !strings.Contains(stderr, `line 10 [error] missing_reference: "./scripts/missing.py"`+checked) ||
			strings.Contains(stderr, `line 11 [error] missing_reference: "references/guide.md"`) != run.explicitRoot ||
			!strings.Contains(stderr, `line 12 [error] missing_reference: "references/api@v2.md"`) {
			t.Fatalf("%v: %s", run.args, stderr)
		}
	}
	_, stderr := runQuality(t, application{}, project, 1, "lint", "pkg/demo", "--root", "pkg", "--json")
	var out struct {
		Result lintResult `json:"result"`
	}
	if err := json.Unmarshal([]byte(stderr), &out); err != nil {
		t.Fatal(err)
	}
	want := finding{"error", "missing_reference", "./scripts/missing.py (checked skill folder " + skill + " and package root " + filepath.Join(project, "pkg") + ")", 10}
	if !slices.Contains(out.Result.Findings, want) {
		t.Fatalf("missing search locations in JSON: %s", stderr)
	}
}
