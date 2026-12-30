package eval

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

func TestCodexTreatmentHookSandbox(t *testing.T) {
	source := checkout(t, "a")
	write(t, source, "hooks/check.sh", `#!/bin/bash
set -euo pipefail
if (printf leak > ../outside) 2>/dev/null; then exit 9; fi
printf answer > hook-output
`)
	commitFixture(t, source)
	parent := t.TempDir()
	rev, err := snapshot(t.Context(), source, filepath.Join(parent, "source"), "", true)
	if err != nil {
		t.Fatal(err)
	}
	const name = "codex with 'quotes'"
	write(t, parent, name, `#!/bin/bash
set -euo pipefail
case "$1" in
  --version) echo 'codex-cli 0.180.0' ;;
  sandbox)
    if [[ "$2" == -P ]]; then exec /bin/cat SKILL.md; fi
    [[ "$2" == -C && "$3" == "$PWD" && "$7" == permissions.eval.network.enabled=false ]]
    [[ "$9" == 'permissions.eval.filesystem={":workspace_roots"="write",":minimal"="read","/Library/Developer/CommandLineTools"="read"}' ]]
    shift 10
    exec /usr/bin/sandbox-exec -D "SCRATCH=$PWD" -p '(version 1)(allow default)(deny file-write*)(allow file-write* (subpath (param "SCRATCH")) (literal "/dev/null"))' "$@" ;;
  *)
    /bin/cat >/dev/null
    printf '%s\n' '{"type":"thread.started"}' '{"type":"turn.started"}' '{"type":"item.completed","item":{"type":"agent_message","text":"station"}}' '{"type":"turn.completed"}' ;;
esac
`)
	dir := filepath.Join(parent, "solve")
	run, _, err := prepareCodex(t.Context(), filepath.Join(parent, name), dir, rev, &runReport{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run(t.Context(), invocation{role: solve, dir: dir, prompt: []byte("task"), treatment: true}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := adapter.DecodeTOML(data, &config); err != nil {
		t.Fatal(err)
	}
	command := config.Hooks["Stop"][0].Hooks[0].Command
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", command)
	cmd.Dir, cmd.Env = dir, isolatedEnv(dir)
	cmd.Stdin = strings.NewReader(`{"hook_event_name":"Stop"}`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hook: %v: %s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "hook-output")); err != nil || string(got) != "answer" {
		t.Fatalf("missing hook answer: %v: %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(parent, "outside")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook wrote outside solve: %v", err)
	}
}
