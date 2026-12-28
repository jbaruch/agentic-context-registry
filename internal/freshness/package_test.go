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
	"time"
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
			fakeBody: "#!/bin/sh\nexit 27\n", wantContext: []string{"exited 27", "freshness run --project", "--policy install"},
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
	root := t.TempDir()
	path := filepath.Join(root, ".claude/hooks/owner/session-start.sh")
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	body, err := embedded.ReadFile("session-start.sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0755); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(root, "child")
	gatePath := filepath.Join(root, "release")
	if output, err := exec.Command("mkfifo", gatePath).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo: %s, %v", output, err)
	}
	gate, err := os.OpenFile(gatePath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	if err := os.WriteFile(child, []byte("#!/bin/sh\nread -r ready < \"$ACR_TEST_GATE\" && echo 'late update'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_TEST_GATE", gatePath)
	t.Setenv("ACR_BIN", child)
	t.Setenv("ACR_STATE_HOME", t.TempDir())

	// EOF on the inherited descriptor signals that the worker has finished delivery.
	done, worker, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer done.Close()
	hook := exec.Command("/bin/bash", path)
	hook.ExtraFiles = []*os.File{worker}
	// Release a broken synchronous wrapper so its output fails the assertion.
	watchdog := time.AfterFunc(15*time.Second, func() { _, _ = gate.WriteString("release\n") })
	defer watchdog.Stop()
	out, err := hook.CombinedOutput()
	worker.Close()
	if _, writeErr := gate.WriteString("release\n"); writeErr != nil {
		t.Fatal(writeErr)
	}
	if err != nil || len(out) != 0 {
		t.Fatalf("opening session: %q, %v", out, err)
	}
	if _, err := io.Copy(io.Discard, done); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_BIN", "/bin/false")
	out, err = exec.Command("/bin/bash", path).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "late update") {
		t.Fatalf("next session: %q, %v", out, err)
	}
}

func TestFreshnessPackageNoneContributesNothing(t *testing.T) {
	t.Parallel()

	if _, ok := HookPackage(PolicyNone); ok {
		t.Fatal("HookPackage(none) returned a package")
	}
}
