package freshness

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestSlowSessionCheckDeliversNextSession(t *testing.T) {
	for _, changed := range []string{"", "agents.yaml", ".agents/registry.lock"} {
		t.Run("changed="+changed, func(t *testing.T) {
			root := t.TempDir()
			path := installTestHook(t, root, "")
			if err := os.MkdirAll(filepath.Join(root, ".agents"), 0755); err != nil {
				t.Fatal(err)
			}
			input := changed
			if input == "" {
				input = "agents.yaml"
			}
			input = filepath.Join(root, input)
			if err := os.WriteFile(input, []byte("broken"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			t.Setenv("ACR_TEST_INPUT", input)
			fake := filepath.Join(root, "acr")
			const check = `#!/usr/bin/env bash
set -euo pipefail
echo run >> "$0.calls"
if [ "$(cat "$ACR_TEST_INPUT")" = broken ]; then
    echo 'Invalid project configuration' >&2
    exit 1
fi
`
			if err := os.WriteFile(fake, []byte(check), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ACR_BIN", fake)
			deferSessionNotice(t, root, path)
			wantCalls := "run\n"
			if changed != "" {
				if err := os.WriteFile(input, []byte("repaired"), 0600); err != nil {
					t.Fatal(err)
				}
				wantCalls += "run\n"
			}
			out, err := exec.Command("/bin/bash", path).CombinedOutput()
			if err != nil || (changed != "" && len(out) != 0) ||
				(changed == "" && !strings.Contains(string(out), "Invalid project configuration")) {
				t.Fatalf("next session: %q, %v", out, err)
			}
			if calls, err := os.ReadFile(fake + ".calls"); err != nil || string(calls) != wantCalls {
				t.Fatalf("freshness calls = %q, %v", calls, err)
			}
		})
	}
}

func TestDeferredFailureAfterSymlinkRepair(t *testing.T) {
	for _, name := range []string{"agents.yaml", ".agents"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			hook := installTestHook(t, root, "")
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			fake := filepath.Join(root, "acr")
			const check = "#!/usr/bin/env bash\nset -euo pipefail\nif test -L \"$4/$ACR_TEST_ENTRY\"; then echo 'Replace the symlink'; exit 1; fi\n"
			if err := os.WriteFile(fake, []byte(check), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ACR_BIN", fake)
			t.Setenv("ACR_TEST_ENTRY", name)
			link := filepath.Join(root, name)
			target := filepath.Join(root, "saved")
			if name == ".agents" {
				if err := os.Mkdir(target, 0755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(target, []byte("agents: [codex]\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			deferSessionNotice(t, root, hook, "--policy", "install")
			// The repair preserves the original target and its contents.
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(target, link); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("/bin/bash", hook, "--policy", "install").CombinedOutput(); err != nil || len(out) != 0 {
				t.Fatalf("session after symlink repair: %q, %v", out, err)
			}
		})
	}
}

func TestDeferredFailureFromOlderHook(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "")
	state := t.TempDir()
	t.Setenv("ACR_STATE_HOME", state)
	t.Setenv("ACR_BIN", "false")
	project := filepath.Join(root, "agents.yaml")
	if err := os.WriteFile(project, []byte("agents: [codex]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	deferSessionNotice(t, root, hook)
	files, err := filepath.Glob(filepath.Join(state, "freshness", "*", "*", "notice"))
	if err != nil || len(files) != 1 {
		t.Fatalf("deferred notice = %v, %v", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil || record["schema_version"] != float64(3) {
		t.Fatalf("saved failure = %s, %v", raw, err)
	}
	info, err := os.Stat(project)
	if err != nil {
		t.Fatal(err)
	}
	record["schema_version"] = 2
	record["inputs"] = []any{[]int64{info.Size(), info.ModTime().UnixNano()}, map[string]int{"errno": 2}}
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files[0], raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_BIN", "/bin/echo")
	if out, err := exec.Command("/bin/bash", hook).CombinedOutput(); err != nil || !strings.Contains(string(out), "freshness run --project") || strings.Contains(string(out), "exited 1") {
		t.Fatalf("session after old failure: %q, %v", out, err)
	}
}

func TestDeferredOutdatedFailureAfterLockRepair(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "")
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	fake := filepath.Join(root, "acr")
	const check = "#!/usr/bin/env bash\nset -euo pipefail\nif test ! -e \"$4/.agents/registry.lock\"; then echo 'Could not read the lock' >&2; exit 1; fi\n"
	if err := os.WriteFile(fake, []byte(check), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_BIN", fake)
	if err := os.Mkdir(filepath.Join(root, ".agents"), 0755); err != nil {
		t.Fatal(err)
	}
	deferSessionNotice(t, root, hook, "--policy", "outdated")
	if err := os.WriteFile(filepath.Join(root, ".agents", "registry.lock"), []byte("schemaVersion: 2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/bin/bash", hook, "--policy", "outdated").CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("session after lock update: %q, %v", out, err)
	}
}

func TestDeferredUpdateWithStateWriteFailure(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "")
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	fake := filepath.Join(root, "acr")
	const check = `#!/usr/bin/env bash
set -euo pipefail
echo 'freshness_outdated: one plugin can be updated'
echo 'freshness_state_unwritable: fix ACR_STATE_HOME permissions' >&2
exit 1
`
	if err := os.WriteFile(fake, []byte(check), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_BIN", fake)
	deferSessionNotice(t, root, hook, "--policy", "outdated")
	if err := os.WriteFile(filepath.Join(root, "agents.yaml"), []byte("agents: [codex]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("/bin/bash", hook, "--policy", "outdated").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "fix ACR_STATE_HOME permissions") {
		t.Fatalf("session after state-write failure: %q, %v", out, err)
	}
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
		body = bytes.Replace(body, []byte("start_new_session=True)"), []byte("start_new_session=True)\n        check.stdout.readline()"), 1)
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
  builtin read -r release <&3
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
	const stalled = "#!/usr/bin/env python3\nimport signal\nsignal.signal(signal.SIGTERM, signal.SIG_IGN)\nprint('ready', flush=True)\nsignal.pause()\n"
	if err := os.WriteFile(child, []byte(stalled), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	t.Setenv("ACR_BIN", child)
	deferSessionNotice(t, root, path)
	t.Setenv("ACR_BIN", "/bin/echo")
	installTestHook(t, root, "")
	out, err := exec.Command("/bin/bash", path).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "timed out") {
		t.Fatalf("timeout notice: %q, %v", out, err)
	}
	out, err = exec.Command("/bin/bash", path).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "freshness run --project") {
		t.Fatalf("check after timeout: %q, %v", out, err)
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
	out, err := exec.Command("/bin/bash", hook, "--policy", "install").CombinedOutput()
	if err != nil || strings.Contains(string(out), "Archive download cancelled") ||
		!strings.Contains(string(out), "timed out") || !strings.Contains(string(out), " realize --project ") {
		t.Fatalf("session after interrupted install: %q, %v", out, err)
	}
}

func TestDeferredInstallNoticeAfterProjectChanges(t *testing.T) {
	for _, test := range []struct {
		name, output, exit string
		kept               bool
	}{
		{"applied then state write failed", "restart_required: Restart Codex.\nfreshness_state_unwritable: fix permissions", "1", true},
		{"failed before applying", "freshness_update_failed: run acr install file:../old", "1", false},
		{"hold advice only", "dependency_hold_resumable: resume example", "0", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			hook := installTestHook(t, root, "")
			child := filepath.Join(root, "acr")
			install := "#!/usr/bin/env bash\nset -euo pipefail\nmkdir \"$4/.agents\"\necho lock > \"$4/.agents/registry.lock\"\necho '" + test.output + "'\nexit " + test.exit + "\n"
			if err := os.WriteFile(child, []byte(install), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			t.Setenv("ACR_BIN", child)
			deferSessionNotice(t, root, hook, "--policy", "install")
			t.Setenv("ACR_BIN", "true")
			out, err := exec.Command("/bin/bash", hook, "--policy", "install").CombinedOutput()
			if err != nil {
				t.Fatal(err)
			}
			for _, line := range strings.Split(test.output, "\n") {
				if strings.Contains(string(out), line) != test.kept {
					t.Errorf("next session kept %q = %t: %s", line, !test.kept, out)
				}
			}
		})
	}
}

func TestOverlappingSessionPreservesRestartNotice(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, "")
	if runtime.GOOS == "darwin" {
		t.Setenv("PATH", "/usr/bin:"+os.Getenv("PATH"))
	}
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
	out, err := exec.Command("/bin/bash", hook, "--policy", "install").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "restart_required: Restart Codex.") {
		t.Fatalf("next session: %q, %v", out, err)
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
