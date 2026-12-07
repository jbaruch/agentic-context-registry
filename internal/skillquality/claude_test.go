//go:build !windows

package skillquality

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

const claudeInit = `{"type":"system","subtype":"init","model":"fixture-model","tools":[],"mcp_servers":[]}`

func fakeClaude(t *testing.T, body string) (claudeRunner, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte("#!/bin/bash\nset -euo pipefail\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	r, err := newClaudeRunner()
	if err != nil {
		t.Fatal(err)
	}
	return r, path
}

func TestClaudeNativeReview(t *testing.T) {
	result, err := json.Marshal(map[string]any{
		"type": "result", "subtype": "success", "is_error": false, "result": goodAnswer,
	})
	if err != nil {
		t.Fatal(err)
	}
	r, path := fakeClaude(t, `
shopt -s nullglob dotglob
files=(*)
[[ ${#files[@]} -eq 0 ]]
printf '%s' "$PWD" > "$0.cwd"
printf '%s\0' "$@" > "$0.args"
/bin/cat > "$0.stdin"
printf '%s\n' '`+claudeInit+`' '{"type":"assistant","message":{}}'
/bin/cat "$0.result"
`)
	writeFile(t, path+".result", string(result))
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "demo", "SKILL.md"), reviewSkill)
	t.Setenv("TMPDIR", t.TempDir())
	r.input = &cli.Invocation{ProjectDirectory: project, SkillPath: "demo"}
	response, model, err := r.run(t.Context(), []byte(reviewSkill))
	if err != nil || string(response) != goodAnswer || model != "fixture-model" {
		t.Fatalf("native review failed: model=%q err=%v", model, err)
	}
	if _, _, err := parseReview(response, normalizedLines([]byte(reviewSkill))); err != nil {
		t.Fatal(err)
	}
	read := func(suffix string) []byte {
		t.Helper()
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	args := strings.Split(strings.TrimSuffix(string(read(".args")), "\x00"), "\x00")
	want := []string{"-p", "--restricted", "--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "", "--no-session-persistence", "--output-format", "stream-json", "--verbose"}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q", args)
	}
	if stdin := read(".stdin"); !bytes.Contains(stdin, reviewSchema) || !bytes.HasSuffix(stdin, []byte(reviewSkill)) {
		t.Fatal("stdin missing schema or skill prompt")
	}
	if _, err := os.Stat(string(read(".cwd"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary working directory cleanup: %v", err)
	}
}

func TestClaudeNativeFailures(t *testing.T) {
	const success = `{"type":"result","subtype":"success","is_error":false,"result":"{}"}`
	for _, tc := range []struct {
		name, stream string
		exit         string
	}{
		{"missing init", success, "0"},
		{"missing inventory", strings.Replace(claudeInit, `"tools":[]`, `"other":[]`, 1) + "\n" + success, "0"},
		{"null MCP", strings.Replace(claudeInit, `"mcp_servers":[]`, `"mcp_servers":null`, 1) + "\n" + success, "0"},
		{"tool enabled", strings.Replace(claudeInit, `"tools":[]`, `"tools":["Read"]`, 1) + "\n" + success, "0"},
		{"MCP enabled", strings.Replace(claudeInit, `"mcp_servers":[]`, `"mcp_servers":[{}]`, 1) + "\n" + success, "0"},
		{"invalid model", strings.Replace(claudeInit, "fixture-model", "bad model", 1) + "\n" + success, "0"},
		{"duplicate init", claudeInit + "\n" + claudeInit + "\n" + success, "0"},
		{"missing result", claudeInit, "0"},
		{"error result", claudeInit + "\n" + strings.Replace(success, "false", "true", 1), "0"},
		{"missing success flag", claudeInit + "\n" + strings.Replace(success, `"is_error":false,`, "", 1), "0"},
		{"failure subtype", claudeInit + "\n" + strings.Replace(success, "success", "error_max_turns", 1), "0"},
		{"non JSON review", claudeInit + "\n" + strings.Replace(success, "{}", "private-output", 1), "0"},
		{"malformed stream", claudeInit + "\nprivate-output", "0"},
		{"trailing result", claudeInit + "\n" + success + "\n" + success, "0"},
		{"oversized result", claudeInit + "\n" + strings.Replace(success, "{}", strings.Repeat(" ", maxResponseBytes)+"{}", 1), "0"},
		{"oversized event", strings.Repeat(" ", 2<<20) + claudeInit + "\n" + success, "0"},
		{"nonzero exit", claudeInit + "\n" + success, "3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, path := fakeClaude(t, "/bin/cat > /dev/null\necho private-output >&2\n/bin/cat \"$0.events\"\nexit "+tc.exit)
			writeFile(t, path+".events", tc.stream)
			response, model, err := r.run(t.Context(), []byte("fixture"))
			if err == nil || response != nil || model != "" || strings.Contains(err.Error(), "private-output") {
				t.Fatalf("unexpected failure response: model=%q err=%v", model, err)
			}
		})
	}
}

func TestClaudeCancellationAndDiscovery(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := newClaudeRunner(); err == nil {
		t.Fatal("discovered missing binary")
	}
	r, _ := fakeClaude(t, "exec /bin/sleep 30")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if _, _, err := r.run(ctx, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}
}

func TestClaudeRefusesProjectLocalTempBeforeLaunch(t *testing.T) {
	project, external := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(project, "demo", "SKILL.md"), reviewSkill)
	writeFile(t, filepath.Join(external, "demo", "SKILL.md"), reviewSkill)
	writeFile(t, filepath.Join(project, "tmp", "keep"), "")
	alias := filepath.Join(external, "temp-alias")
	if err := os.Symlink(filepath.Join(project, "tmp"), alias); err != nil {
		t.Fatal(err)
	}
	_, executable := fakeClaude(t, "touch_marker=$0.started\nprintf started > \"$touch_marker\"")
	for _, tc := range []struct {
		temp string
		args []string
	}{
		{project, nil},
		{alias, []string{"demo"}},
		{filepath.Join(external, "demo"), []string{filepath.Join(external, "demo")}},
	} {
		t.Setenv("TMPDIR", tc.temp)
		_, stderr := runQuality(t, application{}, project, 1, append([]string{"review", "--runner", "claude", "--json"}, tc.args...)...)
		if !strings.Contains(stderr, "review_runner_unavailable") || !strings.Contains(stderr, "set TMPDIR") {
			t.Fatalf("missing actionable temp refusal: %s", stderr)
		}
		if _, err := os.Stat(executable + ".started"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Claude launched or marker inaccessible: %v", err)
		}
	}
}

func TestClaudeRefusesEnclosingCheckoutTempBeforeLaunch(t *testing.T) {
	for _, kind := range []string{"git-directory", "worktree-gitfile", "outer-checkout", "unrelated-checkout"} {
		t.Run(kind, func(t *testing.T) {
			checkout := t.TempDir()
			project := filepath.Join(checkout, "packages", "demo")
			switch kind {
			case "outer-checkout":
				inner := filepath.Join(checkout, "inner")
				writeFile(t, filepath.Join(inner, ".git", "HEAD"), "ref: refs/heads/main\n")
				project = filepath.Join(inner, "packages", "demo")
			case "unrelated-checkout":
				project = t.TempDir()
			}
			writeFile(t, filepath.Join(project, "skills", "demo", "SKILL.md"), reviewSkill)
			writeFile(t, filepath.Join(checkout, "scratch", "keep"), "")
			marker := filepath.Join(checkout, ".git")
			if kind != "worktree-gitfile" {
				writeFile(t, filepath.Join(marker, "HEAD"), "ref: refs/heads/main\n")
			} else {
				gitDir := filepath.Join(t.TempDir(), ".git", "worktrees", "demo")
				writeFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/demo\n")
				writeFile(t, marker, "gitdir: "+gitDir+"\n")
			}
			_, executable := fakeClaude(t, "printf started > \"$0.started\"")
			for _, temp := range []string{checkout, filepath.Join(checkout, "scratch")} {
				t.Setenv("TMPDIR", temp)
				_, stderr := runQuality(t, application{}, project, 1, "review", "--runner", "claude", "--json")
				if _, err := os.Stat(executable + ".started"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("Claude launched or marker inaccessible: %v", err)
				}
				if !strings.Contains(stderr, "review_runner_unavailable") || !strings.Contains(stderr, "set TMPDIR") {
					t.Fatalf("missing actionable temp refusal: %s", stderr)
				}
			}
		})
	}
}
