package freshness

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
			name: "successful empty status", policy: PolicyOutdated, hookDir: ".claude",
			fakeBody: "#!/usr/bin/env bash\nset -euo pipefail\nexit 0\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pkg, _ := HookPackage(test.policy)
			body, err := fs.ReadFile(pkg.Root, SourcePath)
			if err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			path := filepath.Join(root, test.hookDir, "hooks", "owner", "session-start.sh")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, body, 0o755); err != nil {
				t.Fatal(err)
			}
			fakeACR := filepath.Join(root, "missing-acr")
			if test.fakeBody != "" {
				fakeACR = filepath.Join(root, "fake-acr")
				if err := os.WriteFile(fakeACR, []byte(test.fakeBody), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			callPath := filepath.Join(root, "call.txt")
			command := exec.Command("bash", path, "--policy", string(test.policy))
			command.Env = append(append(os.Environ(), "ACR_BIN="+fakeACR, "ACR_TEST_CALL="+callPath), test.env...)
			command.Stdin = strings.NewReader("")
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			command.Stdout = &stdout
			command.Stderr = &stderr
			if err := command.Run(); err != nil {
				t.Fatalf("wrapper exit = %v, stderr = %q", err, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("wrapper stderr = %q, want empty", stderr.String())
			}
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
				if stdout.Len() != 0 {
					t.Fatalf("wrapper stdout without status = %q", stdout.String())
				}
				return
			}
			output := decodeSessionStartOutput(t, stdout.Bytes())
			context := output.HookSpecificOutput.AdditionalContext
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
			if output.AdditionalContext != "" {
				t.Fatalf("wrapper emitted non-canonical context = %q", output.AdditionalContext)
			}
		})
	}
}

type sessionStartOutput struct {
	AdditionalContext  string `json:"additional_context"`
	HookSpecificOutput struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

func decodeSessionStartOutput(t *testing.T, raw []byte) sessionStartOutput {
	t.Helper()
	var output sessionStartOutput
	if err := json.Unmarshal(bytes.TrimSpace(raw), &output); err != nil {
		t.Fatalf("decode wrapper output %q: %v", raw, err)
	}
	return output
}

func TestSessionReportsUnsupportedPython(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "")
	shellEnv := filepath.Join(root, "old-python.sh")
	// Run the version probe with the version tuple from an older interpreter.
	const oldPython = `python3() {
  if [[ "$2" == "-c" ]]; then command python3 -I -c "import sys; sys.version_info = (3, 8); $3"; else return 1; fi
}
`
	if err := os.WriteFile(shellEnv, []byte(oldPython), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASH_ENV", shellEnv)
	out := completedSession(t, hook)
	if context := decodeSessionStartOutput(t, out).HookSpecificOutput.AdditionalContext; !strings.Contains(context, "Python 3.9 or later") {
		t.Fatalf("unsupported interpreter notice: %q", context)
	}
}

func TestSavedNoticeAndCurrentCheckReachSuccessiveSessions(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "")
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	child := filepath.Join(root, "acr")
	if err := os.WriteFile(child, []byte("#!/bin/sh\ncat \"$4/agents.yaml\" >&2\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_BIN", child)
	project := filepath.Join(root, "agents.yaml")
	if err := os.WriteFile(project, []byte("first failure"), 0600); err != nil {
		t.Fatal(err)
	}
	deferSessionNotice(t, root, hook)
	if err := os.WriteFile(project, []byte("second failure"), 0600); err != nil {
		t.Fatal(err)
	}
	// A second closed host must leave the first notice available for delivery.
	deferSessionNotice(t, root, hook)
	for _, want := range []string{"first failure", "second failure"} {
		out := completedSession(t, hook)
		context := decodeSessionStartOutput(t, out).HookSpecificOutput.AdditionalContext
		if !strings.HasSuffix(context, "From an earlier session's check. The project may have changed since:\n"+want) {
			t.Fatalf("session context = %q, want saved %q", context, want)
		}
		t.Setenv("ACR_BIN", "true")
	}
	if out := completedSession(t, hook); len(out) != 0 {
		t.Fatalf("silent check left a notice: %s", out)
	}
}

// Keep a copy of the output descriptor until the background worker exits.
func completedSession(t *testing.T, hook string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("/bin/bash", append([]string{"-c", `exec 4>&1; exec /bin/bash "$@"`, "bash", hook}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("session: %s, %v", out, err)
	}
	return out
}

func TestSessionRetriesAfterBusyProject(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "")
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	fake := filepath.Join(root, "busy-acr")
	const busy = "#!/usr/bin/env bash\nset -euo pipefail\necho 'freshness_busy: Another ACR operation is active. No check ran.' >&2\n"
	if err := os.WriteFile(fake, []byte(busy), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_BIN", fake)
	if out, err := exec.Command("/bin/bash", hook, "--policy", "install").CombinedOutput(); err != nil || len(out) != 0 {
		t.Errorf("session while busy: %q, %v", out, err)
	}
	deferSessionNotice(t, root, hook, "--policy", "install")
	t.Setenv("ACR_BIN", "/bin/echo")
	if out, err := exec.Command("/bin/bash", hook, "--policy", "install").CombinedOutput(); err != nil || !strings.Contains(string(out), "freshness run --project") {
		t.Fatalf("session after contention: %q, %v", out, err)
	}
}

func installTestHook(t *testing.T, root, cancelGrace string) string {
	t.Helper()
	path := filepath.Join(root, ".claude/hooks/owner/session-start.sh")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	body, err := embedded.ReadFile("session-start.sh")
	if err != nil {
		t.Fatal(err)
	}
	if cancelGrace != "" {
		// Expire the check after its child signals that the handler is ready.
		body = bytes.Replace(body, []byte("CHECK_TIMEOUT = 60"), []byte("CHECK_TIMEOUT = 0"), 1)
		body = bytes.Replace(body, []byte("CANCEL_GRACE = 5"), []byte("CANCEL_GRACE = "+cancelGrace), 1)
		body = bytes.Replace(body, []byte("start_new_session=True)"), []byte("start_new_session=True)\n    os.read(check.stdout.fileno(), 6)"), 1)
	}
	if err := os.WriteFile(path, body, 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func deferSessionNotice(t *testing.T, root, path string, args ...string) {
	t.Helper()
	// Simulate the deadline immediately and hold the worker until its host has
	// closed the read end. The real worker then observes EPIPE on delivery.
	shellEnv := filepath.Join(root, "deadline.sh")
	const fakeDeadline = `read() {
  local IFS=" "
  case " $* " in
    *" -t 2 "*) ;;
    *) echo "missing two-second deadline" >&2 ;;
  esac
  return 1
}
python3() {
  if [[ "$2" == "-" ]]; then builtin read -r release <&3; fi
  command python3 "$@"
}
`
	if err := os.WriteFile(shellEnv, []byte(fakeDeadline), 0600); err != nil {
		t.Fatal(err)
	}
	gate, release, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	defer release.Close()
	// EOF signals that the worker has finished publishing the deferred notice.
	done, worker, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer done.Close()
	hook := exec.Command("/bin/bash", append([]string{path}, args...)...)
	hook.Env = append(os.Environ(), "BASH_ENV="+shellEnv)
	hook.ExtraFiles = []*os.File{gate, worker}
	out, err := hook.CombinedOutput()
	worker.Close()
	if _, writeErr := release.WriteString("release\n"); writeErr != nil {
		t.Fatal(writeErr)
	}
	if err != nil || len(out) != 0 {
		t.Fatalf("opening session: %q, %v", out, err)
	}
	if _, err := io.Copy(io.Discard, done); err != nil {
		t.Fatal(err)
	}
}

func TestStalledCheckReleasesNextSession(t *testing.T) {
	root := t.TempDir()
	path := installTestHook(t, root, "0")
	child := filepath.Join(root, "stalled")
	const stalled = "#!/usr/bin/env python3\nimport signal\nsignal.signal(signal.SIGTERM, signal.SIG_IGN)\nprint('ready\\nchild diagnostic', flush=True)\nsignal.pause()\n"
	if err := os.WriteFile(child, []byte(stalled), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	t.Setenv("ACR_BIN", child)
	deferSessionNotice(t, root, path)
	t.Setenv("ACR_BIN", "/bin/echo")
	installTestHook(t, root, "")
	if out := completedSession(t, path); !strings.Contains(string(out), "timed out") || !strings.Contains(string(out), "child diagnostic") {
		t.Fatalf("timeout notice: %q", out)
	}
	if out := completedSession(t, path); !strings.Contains(string(out), "freshness run --project") {
		t.Fatalf("check after timeout: %q", out)
	}
}

func TestDeferredInstallTimeoutAfterLockWrite(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "5")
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
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	t.Setenv("ACR_BIN", child)
	deferSessionNotice(t, root, hook, "--policy", "install")
	installTestHook(t, root, "")
	t.Setenv("ACR_BIN", "true")
	out := completedSession(t, hook, "--policy", "install")
	if !strings.Contains(string(out), "Archive download cancelled") ||
		!strings.Contains(string(out), " outdated --project ") || !strings.Contains(string(out), " realize --project ") {
		t.Fatalf("session after interrupted install: %q", out)
	}
}

func TestOverlappingSessionPreservesRestartNotice(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "")
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	t.Setenv("ACR_TEST_HOOK", hook)
	child := filepath.Join(root, "first-check")
	const overlap = `#!/usr/bin/env bash
set -euo pipefail
unset BASH_ENV
ACR_BIN=/bin/echo bash "$ACR_TEST_HOOK" --policy install > "$0.overlap"
echo 'restart_required: Restart Codex.'
`
	if err := os.WriteFile(child, []byte(overlap), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_BIN", child)
	deferSessionNotice(t, root, hook, "--policy", "install")
	if out, err := os.ReadFile(child + ".overlap"); err != nil || len(out) != 0 {
		t.Errorf("overlapping session: %q, %v", out, err)
	}
	t.Setenv("ACR_BIN", "true")
	out := completedSession(t, hook, "--policy", "install")
	if !strings.Contains(string(out), "restart_required: Restart Codex.") {
		t.Fatalf("next session: %q", out)
	}
}

func TestSessionCheckTakesOverExpiredWorker(t *testing.T) {
	for _, test := range []struct{ name, uptime string }{
		{"expired", "61000000000"},
		{"reused PID after reboot", "500000000"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("ACR_TEST_FINAL_UPTIME", test.uptime)
			testExpiredClaimTakeover(t)
		})
	}
}

func testExpiredClaimTakeover(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	path := installTestHook(t, root, "")
	// Both sessions use the production clock comparison, with fixed readings.
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body = bytes.Replace(body, []byte("os.setsid()"), []byte(`time.time_ns = lambda: int(os.environ["ACR_TEST_NOW"])
time.clock_gettime_ns = lambda clock: int(os.environ["ACR_TEST_UPTIME"])
os.setsid()`), 1)
	if err := os.WriteFile(path, body, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_TEST_NOW", "1000000000")
	t.Setenv("ACR_TEST_UPTIME", "1000000000")
	t.Setenv("ACR_TEST_HOOK", path)
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	child := filepath.Join(root, "first-check")
	const overlappingSessions = `#!/usr/bin/env bash
set -euo pipefail
unset BASH_ENV
export ACR_BIN=/bin/echo
# Stamp the live claim at one second. The next supervisor sees an earlier time.
claim=("$ACR_STATE_HOME"/freshness/*/*/notice)
command python3 -c 'import os, sys; os.utime(sys.argv[1], ns=(10**9, 10**9))' "${claim[0]}"
ACR_TEST_NOW=500000000 bash "$ACR_TEST_HOOK" > "$0.live"
# After suspension, only wall time has reached the deadline.
ACR_TEST_NOW=61000000000 bash "$ACR_TEST_HOOK" > "$0.wake"
ACR_TEST_NOW=61000000000 ACR_TEST_UPTIME="$ACR_TEST_FINAL_UPTIME" bash "$ACR_TEST_HOOK" > "$0.expired"
echo 'superseded result'
`
	if err := os.WriteFile(child, []byte(overlappingSessions), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_BIN", child)
	deferSessionNotice(t, root, path)
	if out, err := os.ReadFile(child + ".live"); err != nil || len(out) != 0 {
		t.Fatalf("session with live worker: %q, %v", out, err)
	}
	if out, err := os.ReadFile(child + ".wake"); err != nil || len(out) != 0 {
		t.Fatalf("session after waking: %q, %v", out, err)
	}
	if out, err := os.ReadFile(child + ".expired"); err != nil || !strings.Contains(string(out), "freshness run --project") {
		t.Fatalf("session with expired worker: %q, %v", out, err)
	}
	t.Setenv("ACR_BIN", "true")
	if out, err := exec.Command("/bin/bash", path).CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("superseded worker published: %q, %v", out, err)
	}
}

func TestFreshnessPackageNoneContributesNothing(t *testing.T) {
	t.Parallel()

	if _, ok := HookPackage(PolicyNone); ok {
		t.Fatal("HookPackage(none) returned a package")
	}
}
