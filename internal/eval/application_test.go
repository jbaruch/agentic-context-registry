package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const rubric = `{"context":"route","type":"weighted_checklist","checklist":[{"name":"transfer","description":"names a station","max_score":2}]}`

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	dest := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
}

func checkout(t *testing.T, ids ...string) string {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, "agent-plugin.yaml", `schemaVersion: 2
name: example/routes
version: 1.2.3
source:
  repository: https://github.com/example/routes
artifacts:
  skills:
    - id: search
      path: skills/search
  hooks:
    - id: check
      event: stop
      path: hooks/check.sh
    - id: close
      event: session-end
      path: hooks/check.sh
`)
	write(t, dir, "skills/search/SKILL.md", "---\nname: search\ndescription: Find routes.\n---\n# Search\n")
	write(t, dir, "hooks/check.sh", "#!/bin/sh\necho hook >> \"$STARTED\"\n")
	write(t, dir, "evals/README.md", "Suite notes")
	for _, id := range ids {
		write(t, dir, "evals/"+id+"/task.md", "Find a route.")
		write(t, dir, "evals/"+id+"/criteria.json", rubric)
	}
	return dir
}

func invoke(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	app := cli.ApplicationFunc(func(ctx context.Context, input cli.Invocation) (cli.Result, error) {
		return ExecuteContext(ctx, input, "1.0.0")
	})
	code := cli.New(&out, &stderr, app, cli.Build{Version: "1.0.0"}).Run(t.Context(), append([]string{"eval"}, args...))
	return code, out.String(), stderr.String()
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "eval-fixture" {
		app := cli.ApplicationFunc(func(ctx context.Context, input cli.Invocation) (cli.Result, error) {
			return ExecuteContext(ctx, input, "1.0.0")
		})
		os.Exit(cli.New(os.Stdout, os.Stderr, app, cli.Build{Version: "1.0.0"}).Run(context.Background(), os.Args[2:]))
	}
	os.Exit(m.Run())
}

func invokeWithEnv(t *testing.T, env []string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"eval-fixture", "eval"}, args...)...)
	cmd.Env = append(os.Environ(), env...)
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := cmd.Run(); err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); !ok {
			t.Fatal(err)
		}
	}
	return cmd.ProcessState.ExitCode(), out.String(), diag.String()
}

func TestOfflinePreview(t *testing.T) {
	dir := checkout(t, "z", "skills/search/b", "a")
	bin := t.TempDir()
	marker := filepath.Join(bin, "started")
	env := []string{"STARTED=" + marker, "PATH=" + bin}
	for _, exe := range []string{"claude", "codex", "cursor-agent", "agy", "grok", "copilot"} {
		write(t, bin, exe, "#!/bin/sh\necho agent >> \"$STARTED\"\n")
	}
	for _, tc := range []struct {
		args  []string
		count int
		agent any
		skill any
	}{
		{nil, 36, nil, nil},
		{[]string{"--repeats", "4"}, 48, nil, nil},
		{[]string{"--repeats=5"}, 60, nil, nil},
		{[]string{"--skill", "search", "--runner", "grok"}, 12, "grok", "search"},
	} {
		args := append([]string{"--project", filepath.Dir(dir), filepath.Base(dir), "--json"}, tc.args...)
		code, out, stderr := invokeWithEnv(t, env, args...)
		var env struct {
			OK      bool
			Command string
			Result  map[string]any
		}
		if err := json.Unmarshal([]byte(out), &env); err != nil || code != 0 || !env.OK || env.Command != "eval" {
			t.Fatalf("%v: %d %s %s %v", args, code, out, stderr, err)
		}
		p := env.Result
		for key, want := range map[string]any{"package": "example/routes", "version": "1.2.3", "agent": tc.agent, "agentVersion": nil, "model": nil, "judgeModel": nil, "skill": tc.skill, "invocations": float64(tc.count), "maxAgentMinutes": float64(tc.count * 15 / 2)} {
			if got, ok := p[key]; !ok || got != want {
				t.Errorf("%s = %v, want %v in %s", key, got, want, out)
			}
		}
		if fmt.Sprint(p["runners"]) != "[claude-code codex cursor antigravity grok copilot]" {
			t.Errorf("runners = %v", p["runners"])
		}
		rows := p["scenarios"].([]any)
		want := []string{"a", "skills/search/b", "z"}
		if tc.skill != nil {
			want = want[1:2]
		}
		if len(rows) != len(want) {
			t.Fatalf("scenarios: %v", rows)
		}
		for i, row := range rows {
			s := row.(map[string]any)
			_, runs := s["runs"]
			skill, present := s["skill"]
			if runs || !present || s["id"] != want[i] || (skill == "search") != strings.HasPrefix(want[i], "skills/") || fmt.Sprint(s["criteria"]) != "[map[id:transfer weight:2]]" {
				t.Fatalf("scenario: %v", s)
			}
		}
		notices := fmt.Sprint(p["notices"])
		if stderr != "" || strings.Count(notices, "Keep secrets out.") != 1 {
			t.Errorf("preview cautions: %s stderr=%q", notices, stderr)
		}
		wantSkipped := tc.agent == nil // Antigravity skips session-end. Grok delivers both hooks.
		if strings.Contains(notices, "adapter_hook_skipped") != wantSkipped ||
			strings.Contains(notices, "antigravity skips hook close (session-end)") != wantSkipped ||
			strings.Contains(notices, "skips hook check (stop)") || !strings.Contains(fmt.Sprint(p["hooks"]), "id:check") {
			t.Fatal(out)
		}
	}
	code, out, stderr := invokeWithEnv(t, env, dir, "--runner", "grok")
	out += stderr
	for _, part := range []string{"36 invocations", "270 minutes", "check (stop)", "host code", "judge model", "solver’s reported model", "judge uses its CLI default", "even if a child never detaches itself", "read-only", "activation unverified", "your own login", "3 scenarios", "(1 criterion)"} {
		if code != 0 || !strings.Contains(strings.ToLower(out), strings.ToLower(part)) {
			t.Errorf("missing %q: %s %s", part, out, stderr)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("agent or hook started: %v", err)
	}
}

func TestEvalRunnerAliases(t *testing.T) {
	dir := checkout(t, "a")
	bin := t.TempDir()
	env := []string{"PATH=" + bin, "HOME=" + dir}
	write(t, dir, ".codex/config.toml", "")
	for _, exe := range []string{"cursor", "antigravity"} {
		write(t, bin, exe, "#!/bin/sh\nexit 1\n")
	}
	code, out, stderr := invokeWithEnv(t, env, dir, "--json")
	if code != 0 || !strings.Contains(out, `"runners":["cursor","antigravity"]`) {
		t.Fatalf("executable aliases on PATH: %d %s %s", code, out, stderr)
	}
}

func TestEvalExplainsAmbiguousCursorCommand(t *testing.T) {
	dir, bin := checkout(t, "a"), t.TempDir()
	marker := filepath.Join(bin, "started")
	write(t, bin, "agent", "#!/bin/sh\necho 'Start the Cursor Agent' > \"${0%/*}/started\"\n")
	for _, args := range [][]string{nil, {"--json"}} {
		code, out, stderr := invokeWithEnv(t, []string{"PATH=" + bin}, append([]string{dir, "--runner", "cursor"}, args...)...)
		if code != 0 || !strings.Contains(out, "cursor-agent") || !strings.Contains(out, "PATH") || !strings.Contains(out, "agent --help") || strings.Contains(out, "(available)") {
			t.Errorf("Cursor preview: %d %s %s", code, out, stderr)
		}
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("preview probed agent: %v", err)
	}
}

func TestEvalRunnerSelection(t *testing.T) {
	dir := checkout(t, "a")
	bin := t.TempDir()
	env := []string{"PATH=" + bin}
	code, out, errout := invokeWithEnv(t, env, dir, "--runner", "claude")
	if code != 0 || !strings.Contains(out, "claude-code is unavailable") {
		t.Fatalf("runner alias: %d %s %s", code, out, errout)
	}
	write(t, bin, "claude", "#!/bin/sh\nexit 1\n")
	code, out, _ = invokeWithEnv(t, env, dir, "--runner", "claude")
	if code != 0 || !strings.HasSuffix(strings.TrimSpace(out), "calls with acr eval "+dir+" --run --runner claude-code") {
		t.Errorf("preview must end with the command that starts the run: %d %s", code, out)
	}
	code, _, errout = invokeWithEnv(t, env, dir, "--run", "--runner", "unknown")
	if code != cli.ExitUsage || !strings.Contains(errout, "claude-code codex cursor antigravity grok copilot") || !strings.Contains(errout, "acr eval "+dir+" --runner claude-code") || strings.Contains(errout, "--run ") {
		t.Fatalf("unknown runner: %d %s", code, errout)
	}
	code, out, errout = invokeWithEnv(t, env, dir, "--runner", "claude-code")
	if code != 0 || !strings.Contains(out+errout, "User settings and instructions") {
		t.Fatalf("missing solve settings notice: %s %s", out, errout)
	}
	code, out, errout = invokeWithEnv(t, env, dir, "--runner", "codex")
	out += errout
	if code != 0 || !strings.Contains(out, "codex is unavailable") || !strings.Contains(out, "No agents or hooks ran") || strings.Contains(out, "eval_preview:") || strings.Contains(out, "No supported runners detected") || !strings.Contains(out, "CLI default model") || strings.Contains(errout, "eval_preview:") || strings.Contains(out, "skips hook") {
		t.Fatalf("offline selection: %d %s %s", code, out, errout)
	}
	code, out, errout = invokeWithEnv(t, env, dir, "--runner", "copilot")
	if code != 0 || strings.Contains(out+errout, "gpt-") || !strings.Contains(out+errout, "CLI default model") {
		t.Fatalf("Copilot preview: %d %s %s", code, out, errout)
	}
}

func TestInvalidSuite(t *testing.T) {
	for _, tc := range []struct {
		name string
		ids  []string
		args []string
	}{
		{"empty", nil, nil},
		{"reserved", []string{"skills"}, nil},
		{"unknown", []string{"skills/other/a"}, nil},
		{"no matching skill", []string{"a"}, []string{"--skill", "search"}},
		{"last invalid even when filtered", []string{"skills/search/a", "z"}, []string{"--skill", "search"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := checkout(t, tc.ids...)
			if slices.Contains(tc.ids, "z") {
				write(t, dir, "evals/z/criteria.json", "{}")
			}
			code, out, stderr := invoke(t, append([]string{dir, "--json"}, tc.args...)...)
			if code != 1 || !strings.Contains(stderr, `"code":"invalid_evals"`) || out != "" {
				t.Fatalf("%d %s %s", code, out, stderr)
			}
		})
	}
}

func TestPreviewNoticesOnDevelopmentBuild(t *testing.T) {
	dir := checkout(t, "a")
	var out, stderr bytes.Buffer
	app := cli.ApplicationFunc(func(ctx context.Context, input cli.Invocation) (cli.Result, error) {
		return ExecuteContext(ctx, input, "1.0.0")
	})
	code := cli.New(&out, &stderr, app, cli.Build{Version: "1.0.0-dev"}).Run(t.Context(), []string{"eval", dir, "--json"})
	var env struct {
		Result struct{ Notices []cli.Notice }
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil || code != 0 {
		t.Fatalf("%d %s %s %v", code, out.String(), stderr.String(), err)
	}
	var codes []string
	for _, n := range env.Result.Notices {
		codes = append(codes, n.Code)
	}
	if !slices.Contains(codes, "eval_preview") || !slices.Contains(codes, "development_build") ||
		!strings.Contains(stderr.String(), "development_build:") || strings.Contains(stderr.String(), "eval_preview:") {
		t.Fatalf("notices = %v, stderr = %s", codes, &stderr)
	}
}

func TestMissingSuiteDirectory(t *testing.T) {
	dir := checkout(t, "a")
	if err := os.RemoveAll(filepath.Join(dir, "evals")); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "agent-plugin.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir, "agent-plugin.yaml", strings.Replace(string(body), "schemaVersion: 2", "schemaVersion: 5\nevals: checks/scenarios", 1))
	write(t, dir, "checks/README.md", "notes")
	for _, committed := range []bool{false, true} {
		if committed {
			commitFixture(t, dir)
		}
		code, _, stderr := invoke(t, dir)
		for _, want := range []string{"checks/scenarios", "task.md", "criteria.json", "acr eval " + dir, "No calls started or results written"} {
			if code != 1 || !strings.Contains(stderr, want) || strings.Contains(stderr, "no such file") {
				t.Fatalf("%d %s", code, stderr)
			}
		}
	}
}

func TestUnknownSkillSuggestsScenarioSelection(t *testing.T) {
	dir := checkout(t, "skills/search/a")
	code, _, msg := invoke(t, dir, "--skill", "serach")
	if code != 1 || !strings.Contains(msg, "Unknown skill") || !strings.Contains(msg, string(diagnostic.ShellCommand("acr", "eval", dir, "--skill", "search"))) || strings.Contains(msg, "fix the suite") {
		t.Fatal(msg)
	}
}
