package freshness

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

func TestSessionStartWrapperFailsOpenAfterFreshnessFailure(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	tests := []struct {
		name        string
		policy      Policy
		hookDir     string
		fakeBody    string // empty: ACR_BIN points at a binary that does not exist
		env         []string
		wantCall    bool
		wantContext []string // substrings; nil means the wrapper must stay silent
	}{
		{
			name: "missing acr", policy: PolicyOutdated, hookDir: ".claude",
			wantContext: []string{"install acr or set ACR_BIN"},
		},
		{
			name: "failing child", policy: PolicyInstall, hookDir: ".claude", wantCall: true,
			fakeBody:    "#!/usr/bin/env bash\nset -euo pipefail\nprintf '%s\\n' \"$*\" >\"$ACR_TEST_CALL\"\nprintf 'simulated \"freshness\" failure\\n' >&2\nexit 4\n",
			wantContext: []string{"simulated \"freshness\" failure"},
		},
		{
			name: "child exited without a diagnostic", policy: PolicyInstall, hookDir: ".codex",
			fakeBody: "#!/usr/bin/env bash\nset -euo pipefail\nexit 27\n", wantContext: []string{"exited 27", "freshness run --project", "--policy install"},
		},
		{
			name: "successful status under cursor", policy: PolicyOutdated, hookDir: ".cursor",
			fakeBody:    "#!/usr/bin/env bash\nset -euo pipefail\nprintf 'freshness_outdated: update available\\n' >&2\n",
			env:         []string{"CURSOR_VERSION=test"},
			wantContext: []string{"update available"},
		},
		{
			name: "busy project", policy: PolicyInstall, hookDir: ".codex",
			fakeBody: "#!/bin/sh\necho 'freshness_busy: Another ACR operation is active. No check ran.' >&2\n",
		},
		{
			name: "successful empty status", policy: PolicyOutdated, hookDir: ".claude",
			fakeBody: "#!/usr/bin/env bash\nset -euo pipefail\nexit 0\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			path := installTestHook(t, root, test.hookDir, test.policy, "")
			fakeACR := filepath.Join(root, "missing-acr")
			if test.fakeBody != "" {
				fakeACR = filepath.Join(root, "fake-acr")
				if err := os.WriteFile(fakeACR, []byte(test.fakeBody), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			callPath := filepath.Join(root, "call.txt")
			context := session(t, path, fakeACR, test.policy, append(test.env, "ACR_TEST_CALL="+callPath)...)
			if test.wantCall {
				call, err := os.ReadFile(callPath)
				if err != nil {
					t.Fatal(err)
				}
				canonicalRoot, err := filepath.EvalSymlinks(root)
				if err != nil {
					t.Fatal(err)
				}
				wantCall := "freshness run --project " + canonicalRoot + " --policy " + string(test.policy) + "\n"
				if string(call) != wantCall {
					t.Fatalf("wrapper call = %q, want %q", call, wantCall)
				}
			}
			if test.wantContext == nil {
				if context != "" {
					t.Fatalf("wrapper stdout without status = %q", context)
				}
				return
			}
			if strings.Contains(context, "to diagnose it") || strings.Contains(context, "failed open") {
				t.Fatalf("duplicate wrapper advice: %s", context)
			}
			if !strings.HasPrefix(context, "Session-start status — ") {
				t.Fatalf("wrapper additionalContext = %q", context)
			}
			for _, want := range test.wantContext {
				if !strings.Contains(context, want) {
					t.Fatalf("wrapper additionalContext = %q, want %q", context, want)
				}
			}
		})
	}
}

func decodeSessionStartOutput(t *testing.T, raw []byte) string {
	t.Helper()
	var output struct {
		AdditionalContext  string `json:"additional_context"`
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}

	if err := json.Unmarshal(raw, &output); err != nil || bytes.Count(raw, []byte("\n")) != 1 {
		t.Fatalf("decode wrapper output %q: %v", raw, err)
	}
	if output.AdditionalContext != "" || output.HookSpecificOutput.HookEventName != "SessionStart" || output.HookSpecificOutput.AdditionalContext == "" {
		t.Fatalf("non-canonical session output: %s", raw)
	}
	return output.HookSpecificOutput.AdditionalContext
}

func installTestHook(t *testing.T, root, agent string, policy Policy, mode string) string {
	t.Helper()
	path := filepath.Join(root, agent, "hooks/owner/session-start.sh")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	pkg, _ := HookPackage(policy)
	body, err := fs.ReadFile(pkg.Root, SourcePath)
	if err != nil {
		t.Fatal(err)
	}
	if mode == "replay" {
		// Wait for publication between consecutive sessions, even after replay.
		body = bytes.Replace(body, []byte("os._exit(0)  # Never"), []byte("os.read(read, 1); os._exit(0)  # Never"), 1)
	} else if mode != "" {
		// Expire the check after its child signals that the handler is ready.
		// A slow machine still reports in this session.
		body = bytes.Replace(body, []byte("HOOK_TIMEOUT = 3"), []byte("HOOK_TIMEOUT = 60"), 1)
		body = bytes.Replace(body, []byte("poll.poll(2000)"), []byte("poll.poll(50000)"), 1)
		body = bytes.Replace(body, []byte("CHECK_TIMEOUT = 60"), []byte("CHECK_TIMEOUT = 0"), 1)
		body = bytes.Replace(body, []byte("CANCEL_GRACE = 5"), []byte("CANCEL_GRACE = "+mode), 1)
		body = bytes.Replace(body, []byte("start_new_session=True)"), []byte("start_new_session=True)\n        os.read(check.stdout.fileno(), 6)"), 1)
	}
	if err := os.WriteFile(path, body, 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func session(t *testing.T, hook, acr string, policy Policy, env ...string) string {
	t.Helper()
	cmd := exec.Command("/bin/bash", hook, "--policy", string(policy))
	cmd.Env = append(append(os.Environ(), "ACR_STATE_HOME="+filepath.Dir(hook), "GROK_HOOK_EVENT=", "ACR_BIN="+acr), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() != 0 {
		t.Fatalf("session: %s, %v", stderr.String(), err)
	}
	if len(out) == 0 {
		return ""
	}
	return decodeSessionStartOutput(t, out)
}

func TestSessionPythonLauncher(t *testing.T) {
	const remedy = "Python 3.9 or later"
	for _, test := range []struct{ name, launcher, want string }{
		{"old", "/usr/bin/sed 's/(3, 9)/(99, 0)/' | /usr/bin/python3 -I -", remedy},
		{"broken", "exit 127", remedy},
		{"broken with output", "echo Python unavailable; exit 127", remedy},
		{"broken with its own path", `echo "$0"; exit 127`, remedy},
		{"broken without a newline", "printf /bin/ls; exit 127", remedy},
		{"stalled", "exec /bin/sleep 30", remedy},
		{"unable to run the hook", `if [ "$#" -gt 2 ]; then exit 127; fi; exec /usr/bin/python3 "$@"`, "freshness run --project"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			hook := installTestHook(t, root, ".claude", PolicyInstall, "")
			editTestHook(t, hook, " /usr/bin/python3;", ";")
			if err := os.WriteFile(filepath.Join(root, "python3"), []byte("#!/bin/sh\n"+test.launcher+"\n"), 0755); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			out := session(t, hook, "/bin/echo", PolicyInstall, "PATH="+root)
			if !strings.Contains(out, test.want) {
				t.Fatalf("session = %q, want %q", out, test.want)
			}
			if elapsed := time.Since(start); elapsed > 15*time.Second {
				t.Fatalf("the launcher held the session for %s", elapsed)
			}
		})
	}
}

func TestSavedNoticeAndCurrentCheckReachSuccessiveSessions(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, ".claude", PolicyInstall, "replay")
	child := filepath.Join(root, "acr")
	if err := os.WriteFile(child, []byte("#!/bin/sh\ncat \"$4/agents.yaml\" >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "agents.yaml")
	if err := os.WriteFile(project, []byte("first failure"), 0600); err != nil {
		t.Fatal(err)
	}
	// Close the actual host reader for both first delivery and replay.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	defer writer.Close()
	for _, acr := range []string{child, "true"} {
		cmd := exec.Command("/bin/bash", hook, "--policy", "install")
		cmd.Env = append(os.Environ(), "ACR_STATE_HOME="+filepath.Dir(hook), "GROK_HOOK_EVENT=", "ACR_BIN="+acr)
		cmd.Stdout = writer
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(project, []byte("second failure"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first failure", "second failure"} {
		context := session(t, hook, child, PolicyInstall)
		if !strings.HasSuffix(context, "From an earlier session's check. The project may have changed since:\n"+want) {
			t.Fatalf("session context = %q, want saved %q", context, want)
		}
		child = "true"
	}
	if out := session(t, hook, child, PolicyInstall); out != "" {
		t.Fatalf("silent check left a notice: %s", out)
	}
}

func TestSessionWithoutStandardInput(t *testing.T) {
	hook := installTestHook(t, t.TempDir(), ".claude", PolicyInstall, "")
	cmd := exec.Command("/bin/bash", "-c", `exec "$0" "$@" <&-`, "/bin/bash", hook, "--policy", "install")
	cmd.Env = append(os.Environ(), "ACR_STATE_HOME="+filepath.Dir(hook), "ACR_BIN=/bin/echo", "GROK_HOOK_EVENT=")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "freshness run --project") {
		t.Fatalf("session: %s, %v", out, err)
	}
}

func TestGrokSessionKeepsSavedNotice(t *testing.T) {
	const grokInput = `{"session_id": "current", "sessionId": "current"}`
	for _, test := range []struct {
		name, agent, input string
		env                []string
		shown              bool
		diagnostic         string
	}{
		{"Grok", ".claude", grokInput, []string{"CLAUDECODE=", "CURSOR_VERSION="}, false, ""},
		{"Grok in Claude Code", ".claude", grokInput, []string{"CLAUDECODE=1", "CURSOR_VERSION="}, false, ""},
		{"Grok in Cursor", ".claude", grokInput, []string{"CLAUDECODE=", "CURSOR_VERSION=3.9"}, false, ""},
		{"Grok with Cursor's hook", ".cursor", `{"session_id": "current"}`, []string{"CLAUDECODE=", "CURSOR_VERSION=3.9"}, false, ""},
		{"Cursor in Grok", ".cursor", `{"session_id": "other"}`, []string{"CLAUDECODE=", "CURSOR_VERSION=3.9"}, true, ""},
		{"Claude Code in Grok", ".claude", `{"session_id": "current"}`, []string{"CLAUDECODE=1", "CURSOR_VERSION="}, true, ""},
		{"Copilot in Grok", ".claude", `{"session_id": "other"}`, []string{"CLAUDECODE=", "CURSOR_VERSION="}, true, ""},
		{"Codex in Grok", ".codex", `{"session_id": "other"}`, []string{"CLAUDECODE=", "CURSOR_VERSION="}, true, ""},
		{"malformed input", ".claude", `{`, []string{"CLAUDECODE=1", "CURSOR_VERSION="}, false, "Check the hook's JSON input."},
		{"empty input", ".claude", "", []string{"CLAUDECODE=1", "CURSOR_VERSION="}, false, "Check the hook's JSON input."},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			hook := installTestHook(t, root, test.agent, PolicyInstall, "replay")
			// Save a notice by closing the host's reader.
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			reader.Close()
			defer writer.Close()
			env := append(os.Environ(), "ACR_STATE_HOME="+filepath.Dir(hook), "GROK_HOOK_EVENT=")
			save := exec.Command("/bin/bash", hook, "--policy", "install")
			save.Env = append(env, "ACR_BIN=/bin/echo")
			save.Stdout = writer
			if err := save.Run(); err != nil {
				t.Fatal(err)
			}
			nested := exec.Command("/bin/bash", hook, "--policy", "install")
			nested.Env = append(append(env, "ACR_BIN=true", "GROK_HOOK_EVENT=session_start", "GROK_SESSION_ID=current"), test.env...)
			nested.Stdin = strings.NewReader(test.input)
			var stderr bytes.Buffer
			nested.Stderr = &stderr
			out, err := nested.Output()
			if (stderr.Len() != 0) != (test.diagnostic != "") || !strings.Contains(stderr.String(), test.diagnostic) {
				t.Fatalf("diagnostic = %q, want %q", stderr.String(), test.diagnostic)
			}
			if err != nil || strings.Contains(string(out), "freshness run --project") != test.shown {
				t.Fatalf("session: %s, %v; want shown = %t", out, err, test.shown)
			}
			next := session(t, hook, "true", PolicyInstall, "GROK_HOOK_EVENT=")
			if strings.Contains(next, "freshness run --project") == test.shown {
				t.Fatalf("next session: %q", next)
			}
		})
	}
}

func TestDetachedSessionWorker(t *testing.T) {
	for _, mode := range []string{"late", "killed"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			hook := installTestHook(t, root, ".claude", PolicyInstall, "")
			child := filepath.Join(root, "acr")
			const check = `#!/usr/bin/env python3
import os, signal, sys
from pathlib import Path
signal.alarm(15)
root = Path(sys.argv[4])
(root / "ready").write_text(str(os.getppid()) + "\n")
with (root / "release").open() as gate:
    gate.read(1)
print("restart_required: Restart Codex.")
`
			if err := os.WriteFile(child, []byte(check), 0755); err != nil {
				t.Fatal(err)
			}
			// Hold acr across the host deadline. The replacement must run even
			// while the killed worker's child still has its descriptors open.
			const host = `
import fcntl, os, signal, subprocess, sys
from pathlib import Path
signal.alarm(15)
root, hook, mode = sys.argv[1:]
os.mkfifo("ready")
os.mkfifo("release")
gate = os.open("release", os.O_RDWR)
ready = os.open("ready", os.O_RDWR)
def session(acr):
    return subprocess.Popen(["/bin/bash", "-c", 'exec 5>&1; exec /bin/bash "$1"', "bash", hook],
        env=dict(os.environ, GROK_HOOK_EVENT="", ACR_STATE_HOME=root, ACR_BIN=acr),
        stdin=subprocess.PIPE, stdout=subprocess.PIPE)

def finish(proc):
    output, _ = proc.communicate(b"x" * 1048576, timeout=8)
    assert proc.returncode == 0, proc.returncode
    return output

first = session(root + "/acr")
worker = int(os.read(ready, 64))
if mode == "late":
    overlap = finish(session("/bin/echo"))
    assert not overlap, overlap
output = finish(first)
assert not output, output
lock, = Path("freshness").glob("*/*/worker.lock")
with lock.open() as barrier:
    if mode == "killed":
        os.kill(worker, signal.SIGKILL)
        fcntl.flock(barrier, fcntl.LOCK_EX)
        fcntl.flock(barrier, fcntl.LOCK_UN)
        print(finish(session("/bin/echo")).decode(), end="")
        os.write(gate, b"x")
    else:
        os.write(gate, b"x")
        fcntl.flock(barrier, fcntl.LOCK_EX)
        print(finish(session("true")).decode(), end="")
        repeat = finish(session("true"))
        assert not repeat, repeat
`
			cmd := exec.Command("python3", "-I", "-c", host, root, hook, mode)
			cmd.Dir = root
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("host: %s, %v", out, err)
			}
			got := decodeSessionStartOutput(t, out)
			want := "freshness run --project"
			if mode == "late" {
				want = "From an earlier session's check. The project may have changed since:\nrestart_required: Restart Codex."
			}
			if !strings.Contains(got, want) {
				t.Fatalf("session after %s worker: %q", mode, got)
			}
		})
	}
}

func TestStalledCheckReleasesNextSession(t *testing.T) {
	root := t.TempDir()
	path := installTestHook(t, root, ".claude", PolicyInstall, "0")
	child := filepath.Join(root, "stalled")
	const stalled = "#!/usr/bin/env python3\nimport signal\nsignal.signal(signal.SIGTERM, signal.SIG_IGN)\nprint('ready\\nchild diagnostic', flush=True)\nsignal.pause()\n"
	if err := os.WriteFile(child, []byte(stalled), 0755); err != nil {
		t.Fatal(err)
	}
	if out := session(t, path, child, PolicyInstall); !strings.Contains(out, "timed out") || !strings.Contains(out, "child diagnostic") {
		t.Fatalf("timeout notice: %q", out)
	}
	installTestHook(t, root, ".claude", PolicyInstall, "")
	if out := session(t, path, "/bin/echo", PolicyInstall); !strings.Contains(out, "freshness run --project") {
		t.Fatalf("check after timeout: %q", out)
	}
}

func TestInstallTimeoutAfterLockWrite(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, ".claude", PolicyInstall, "5")
	child := filepath.Join(root, "acr")
	const install = `#!/usr/bin/env python3
import signal
import sys
from pathlib import Path

def cancel(signum, frame):
    sys.exit("Archive download cancelled")

signal.signal(signal.SIGTERM, cancel)
lock = Path(sys.argv[4]) / ".agents" / "registry.lock"
lock.parent.mkdir()
lock.write_text("new lock\n")
print("ready", flush=True)
signal.pause()
`
	if err := os.WriteFile(child, []byte(install), 0755); err != nil {
		t.Fatal(err)
	}
	out := session(t, hook, child, PolicyInstall)
	if !strings.Contains(out, "Archive download cancelled") ||
		!strings.Contains(out, " outdated --project ") || !strings.Contains(out, " realize --project ") {
		t.Fatalf("session after interrupted install: %q", out)
	}
}

func TestFreshnessPackageNoneContributesNothing(t *testing.T) {
	t.Parallel()

	if _, ok := HookPackage(PolicyNone); ok {
		t.Fatal("HookPackage(none) returned a package")
	}
}

func editTestHook(t *testing.T, hook, old, new string) {
	t.Helper()
	body, err := os.ReadFile(hook)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(old)) {
		t.Fatalf("the hook has no %s", old)
	}
	if err := os.WriteFile(hook, bytes.Replace(body, []byte(old), []byte(new), 1), 0755); err != nil {
		t.Fatal(err)
	}
}

func TestSessionCheckWithUnlimitedOpenFiles(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "codex", PolicyOutdated, "")
	editTestHook(t, hook, `os.sysconf("SC_OPEN_MAX")`, "2**63 - 1")
	if out := session(t, hook, "/bin/echo", PolicyOutdated); !strings.Contains(out, "freshness run --project") {
		t.Fatalf("session check: %q", out)
	}
}

func TestSessionReportsUnusableWorkerLock(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "codex", PolicyOutdated, "")
	session(t, hook, "true", PolicyOutdated)
	locks, err := filepath.Glob(filepath.Join(filepath.Dir(hook), "freshness/*/*/worker.lock"))
	if err != nil || len(locks) != 1 {
		t.Fatalf("worker locks: %v, %v", locks, err)
	}
	if err := os.Remove(locks[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(locks[0], 0700); err != nil {
		t.Fatal(err)
	}
	if out := session(t, hook, "true", PolicyOutdated); !strings.Contains(out, "Check ACR_STATE_HOME permissions") {
		t.Fatalf("session without a worker lock: %q", out)
	}
}

func TestRoutineSkillLayoutNotices(t *testing.T) {
	t.Parallel()
	for message, routine := range map[string]bool{
		"Cursor loads package skills only from .claude/skills, which it reads while the setting is on, the default.": true,
		"Cursor skill settings could not be determined (permission denied). Using .cursor/skills.":                   false,
	} {
		if got := RoutineRealizationNotice(adapter.Notice{Code: adapter.CodeSkillLayout, Message: message}); got != routine {
			t.Errorf("routine = %t for %q", got, message)
		}
	}
}
