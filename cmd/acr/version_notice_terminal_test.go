//go:build darwin || linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/versioncheck"
)

// terminalCapture drains a pseudo-terminal's master side into a buffer, so a
// command writing to the slave never blocks on a full terminal buffer, and a
// test can wait for a sentinel it writes after the command returns.
type terminalCapture struct {
	mutex   sync.Mutex
	content strings.Builder
	updates chan struct{}
}

func captureTerminal(t *testing.T, master *os.File) *terminalCapture {
	t.Helper()
	capture := &terminalCapture{updates: make(chan struct{}, 1)}
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, err := master.Read(buffer)
			if n > 0 {
				capture.mutex.Lock()
				capture.content.Write(buffer[:n])
				capture.mutex.Unlock()
				select {
				case capture.updates <- struct{}{}:
				default:
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return capture
}

// text returns everything captured before the sentinel, with the terminal's
// carriage returns folded away, once the sentinel has arrived.
func (capture *terminalCapture) text(t *testing.T, sentinel string) string {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		capture.mutex.Lock()
		current := capture.content.String()
		capture.mutex.Unlock()
		if before, _, found := strings.Cut(current, sentinel); found {
			return strings.ReplaceAll(before, "\r\n", "\n")
		}
		select {
		case <-capture.updates:
		case <-deadline:
			t.Fatalf("terminal never delivered the sentinel; captured %q", current)
		}
	}
}

// runOnTerminal executes one command with both output streams on the slave
// side of a real pseudo-terminal and the binary's own probe deciding, and
// returns the exit code and the text the terminal received.
func (harness *noticeHarness) runOnTerminal(args ...string) (int, string) {
	harness.t.Helper()
	master, slave := openTerminalPair(harness.t)
	capture := captureTerminal(harness.t, master)
	harness.probe = nil
	exit := harness.run(slave, slave, args...)
	const sentinel = "<<acr-terminal-end>>"
	if _, err := slave.WriteString(sentinel); err != nil {
		harness.t.Fatal(err)
	}
	return exit, capture.text(harness.t, sentinel)
}

// TestReleaseNoticeReachesARealTerminalAndNothingElse is the end-to-end proof
// through the binary's own termios probe: a pseudo-terminal sees the notice
// first, a --json run on the same terminal sees exactly the JSON line, and
// that line is byte-identical to the run with the check switched off.
func TestReleaseNoticeReachesARealTerminalAndNothingElse(t *testing.T) {
	harness := newNoticeHarness(t)
	harness.seedCache(noticeLatest)

	exit, text := harness.runOnTerminal("version")
	if exit != 0 || text != noticeLine+noticeVersionOutput {
		t.Fatalf("terminal run = %d, %q; want the notice before the version", exit, text)
	}

	exit, structured := harness.runOnTerminal("version", "--json")
	if exit != 0 || strings.Contains(structured, "available") || !strings.HasPrefix(structured, `{"ok":true,"command":"version"`) {
		t.Fatalf("terminal --json run = %d, %q; want the JSON envelope alone", exit, structured)
	}
	t.Setenv("ACR_VERSION_CHECK", "off")
	exit, off := harness.runOnTerminal("version", "--json")
	if exit != 0 || off != structured {
		t.Fatalf("--json with the check off = %d, %q; want byte parity with %q", exit, off, structured)
	}
	if harness.source.count() != 1 {
		t.Fatalf("the release source was reached %d times; only the eligible text run refreshes", harness.source.count())
	}
}

func TestReleaseNoticeDetectsInstallationInShippedBinary(t *testing.T) {
	build := filepath.Join(t.TempDir(), "acr")
	command := exec.Command("go", "build", "-ldflags", "-X main.version="+noticeRunningVersion+" -X main.commit="+noticeRunningCommit, "-o", build, ".")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("build ACR: %v\n%s", err, output)
	}
	binary, err := os.ReadFile(build)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name   string
		binDir string
		link   bool
		want   string
	}{
		{"symlinked GOBIN", "real-bin", true, "go install github.com/jbaruch/agentic-context-registry/cmd/acr@latest"},
		{"unrelated Cellar", "manual/Cellar/acr/1.2.3/bin", false, "download https://github.com/jbaruch/agentic-context-registry/releases/latest and verify it as described in https://github.com/jbaruch/agentic-context-registry/blob/main/docs/install.md"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, test.binDir)
			executable := filepath.Join(bin, "acr")
			if err := os.MkdirAll(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(executable, binary, 0o700); err != nil {
				t.Fatal(err)
			}
			gobin := filepath.Join(root, "go-bin")
			if test.link {
				if err := os.Symlink(bin, gobin); err != nil {
					t.Fatal(err)
				}
				executable = filepath.Join(gobin, "acr")
			}
			store := versioncheck.Store{BaseDirectory: filepath.Join(root, "state")}
			now := time.Now()
			if err := store.WriteCache(now, noticeLatest); err != nil {
				t.Fatal(err)
			}
			// A fresh attempt keeps the runtime probe entirely offline.
			if err := store.WriteAttempt(now); err != nil {
				t.Fatal(err)
			}

			outMaster, stdout := openTerminalPair(t)
			errMaster, stderr := openTerminalPair(t)
			outCapture, errCapture := captureTerminal(t, outMaster), captureTerminal(t, errMaster)
			command := exec.Command(executable, "version")
			command.Dir = root
			command.Env = []string{"ACR_STATE_HOME=" + store.BaseDirectory, "HOME=" + root, "GOBIN=" + gobin, "PATH=" + root}
			command.Stdout, command.Stderr = stdout, stderr
			if err := command.Run(); err != nil {
				t.Fatalf("acr version: %v", err)
			}
			const sentinel = "<<acr-terminal-end>>"
			for _, terminal := range []*os.File{stdout, stderr} {
				if _, err := terminal.WriteString(sentinel); err != nil {
					t.Fatal(err)
				}
			}
			if got := outCapture.text(t, sentinel); got != noticeVersionOutput {
				t.Fatalf("stdout = %q, want %q", got, noticeVersionOutput)
			}
			want := "acr 9.9.9 is available (you have 1.2.3). Upgrade: " + test.want + "\n"
			if got := errCapture.text(t, sentinel); got != want {
				t.Fatalf("stderr = %q, want %q", got, want)
			}
		})
	}
}
