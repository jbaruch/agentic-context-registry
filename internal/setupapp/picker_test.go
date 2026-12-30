//go:build darwin || linux

package setupapp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
)

func keyPrompt(keys string, out io.Writer) *TerminalPrompter {
	p := NewTerminalPrompter(strings.NewReader(""), out, true)
	stream := strings.NewReader(keys)
	p.picker = func(_ context.Context, q Question) (Answer, error) { return p.selectKeys(q, stream.ReadByte) }
	return p
}

func TestEditSavedAgentsWithKeys(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		keys    string
		want    []string
		message string
	}{
		{"\x1b[B\x1b[B \r", []string{"codex", "cursor"}, "> [x] cursor"},
		{"\x1b[B \r\x1b[A \r", []string{"claude-code"}, "Choose at least one"},
		{"\r", []string{"codex"}, "[x] codex"},
	} {
		root := storedProject(t)
		var out bytes.Buffer
		p := keyPrompt(test.keys, &out)
		inner := succeeding()
		app := installedApplication(inner, p, nil, "cursor-agent")
		_, stderr, exit := runSetupCLI(t, app, "init", "--project", root)
		if exit != 0 || !reflect.DeepEqual(loadedProject(t, root).Agents, test.want) || !strings.Contains(out.String(), test.message) || !strings.Contains(out.String(), "[ ] cursor (detected)") || !strings.Contains(out.String(), "needs sharedSkills") {
			t.Fatalf("exit %d: %s\n%s", exit, stderr, out.String())
		}
		if len(test.want) == 1 && test.want[0] == "codex" && len(inner.calls) != 0 {
			t.Fatalf("confirming the unchanged set applied %+v", inner.calls)
		}
		for _, line := range strings.Split(out.String(), "\n") {
			if utf8.RuneCountInString(line) > 60 {
				t.Errorf("wide line %q", line)
			}
		}
	}
}

func TestCancelSetupBeforeWriting(t *testing.T) {
	t.Parallel()
	for _, keys := range []string{" \x1b\x00", " \r\x03"} {
		root := t.TempDir()
		p := keyPrompt(keys, io.Discard)
		_, stderr, exit := runSetupCLI(t, installedApplication(succeeding(), p, nil), "init", "--project", root)
		if exit != cli.ExitUsage || !strings.Contains(stderr, "cancelled") || len(hashTree(t, root)) != 0 {
			t.Fatalf("exit %d: %s, files %v", exit, stderr, hashTree(t, root))
		}
	}
}

func TestFreshnessArrowChoosesOnePolicy(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	app := installedApplication(succeeding(), keyPrompt("\r\x1b[B\r", io.Discard), nil, "codex")
	_, stderr, exit := runSetupCLI(t, app, "init", "--project", root)
	if exit != 0 || loadedProject(t, root).Freshness != "outdated" {
		t.Fatalf("exit %d: %s", exit, stderr)
	}
}

func TestPickerRechecksSavedSettings(t *testing.T) {
	t.Parallel()
	root := storedProject(t)
	p := keyPrompt(" \r", io.Discard)
	app := installedApplication(succeeding(), p, nil)
	app.detect = func(context.Context, string) ([]string, error) {
		return nil, os.WriteFile(filepath.Join(root, "agents.yaml"), []byte("schemaVersion: 2\nagents: [cursor]\nfreshness: none\n"), 0644)
	}
	_, stderr, exit := runSetupCLI(t, app, "init", "--project", root)
	if exit == 0 || !strings.Contains(stderr, "agents.yaml changed") || !reflect.DeepEqual(loadedProject(t, root).Agents, []string{"cursor"}) {
		t.Fatalf("exit %d: %s", exit, stderr)
	}
}

func TestInitAppliesLockedPluginAndExplainsFailure(t *testing.T) {
	root, source := t.TempDir(), t.TempDir()
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v", out, err)
	}
	plugin := "schemaVersion: 1\nname: example/local\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/local\nartifacts:\n  skills:\n    - id: guide\n      path: guide\n"
	if err := os.Mkdir(filepath.Join(source, "guide"), 0755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{"agent-plugin.yaml": plugin, "guide/SKILL.md": "---\nname: guide\ndescription: Local guide\n---\nUse the guide.\n"} {
		if err := os.WriteFile(filepath.Join(source, path), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	app := installedApplication(realizeapp.NewApplication(nil), keyPrompt("\x1b[B\x1b[B \r", io.Discard), nil)
	if _, stderr, exit := runSetupCLI(t, app, "install", "file:"+source, "--project", root, "--agent", "codex", "--freshness", "none", "--non-interactive"); exit != 0 {
		t.Fatalf("install %d: %s", exit, stderr)
	}
	out, stderr, exit := runSetupCLI(t, app, "init", "--project", root)
	if exit != 0 || !strings.Contains(out, "cursor") || !reflect.DeepEqual(loadedProject(t, root).Agents, []string{"codex", "cursor"}) {
		t.Fatalf("exit %d: %s %s", exit, out, stderr)
	}
	if _, stderr, exit = runSetupCLI(t, app, "check", "--project", root); exit != 0 {
		t.Fatalf("check %d: %s", exit, stderr)
	}
	failed := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		return cli.Result{}, errors.New("disk full")
	})
	app = installedApplication(failed, keyPrompt(" \r", io.Discard), nil)
	_, stderr, exit = runSetupCLI(t, app, "init", "--project", root)
	if exit == 0 || !strings.Contains(stderr, "Saved claude-code, codex, cursor in agents.yaml") || !strings.Contains(stderr, "disk full") || !strings.Contains(stderr, "acr realize --project '"+root+"'") {
		t.Fatalf("apply exit %d: %s", exit, stderr)
	}
}

// The first frame proves mode switching finished before injecting each input.
func TestPickerRestoresTTY(t *testing.T) {
	t.Parallel()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	slave, err := os.OpenFile(unlockSlave(t, master), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	var typed bytes.Buffer
	if _, err := master.WriteString("codex,cursor\n"); err != nil {
		t.Fatal(err)
	}
	answer, err := NewTerminalPrompter(slave, &typed, true).Ask(t.Context(), multiChoiceQuestion())
	if err != nil || !reflect.DeepEqual(answer.Values, []string{"codex", "cursor"}) || !strings.Contains(typed.String(), "1) Claude Code") || strings.Contains(typed.String(), "\x1b[") {
		t.Fatalf("redirected diagnostics: %+v, %v, %s", answer, err, typed.String())
	}
	fd := int(slave.Fd())
	mode := func() unix.Termios {
		current, err := unix.IoctlGetTermios(fd, readMode)
		if err != nil {
			t.Fatal(err)
		}
		return *current
	}
	for _, key := range []string{"\x03", "\x1b", "\r"} {
		before := mode()
		p := NewTerminalPrompter(slave, slave, true)
		p.enablePicker(slave)
		p.writer = frameWriter(func(frame []byte) (int, error) {
			if raw := mode(); raw.Lflag&(unix.ICANON|unix.ECHO|unix.ISIG) != 0 {
				t.Fatalf("terminal still processing lines during picker: %v", raw)
			}
			if _, err := master.WriteString(key); err != nil {
				return 0, err
			}
			return len(frame), nil
		})
		answer, err := p.Ask(t.Context(), freshnessQuestion())
		// Poll lets Darwin process its pending canonical input after ICANON returns.
		if _, pollErr := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0); pollErr != nil {
			t.Fatal(pollErr)
		}
		if after := mode(); before != after || err != nil || answer.Cancelled != (key != "\r") {
			t.Fatalf("%q got %+v, %v, terminal before %+v after %+v", key, answer, err, before, after)
		}
		if key == "\r" && !reflect.DeepEqual(answer.Values, []string{"install"}) {
			t.Fatalf("policy %v", answer)
		}

	}
}

type frameWriter func([]byte) (int, error)

func (f frameWriter) Write(frame []byte) (int, error) { return f(frame) }

func TestPickerRequiresExplicitRollback(t *testing.T) {
	t.Parallel()
	for keys, want := range map[string]string{"\r": "cancel", "\x1b[B\r": "hold"} {
		answer, err := keyPrompt(keys, io.Discard).Ask(t.Context(), rollbackQuestion())
		if err != nil || answer.Cancelled != (want == "cancel") || !reflect.DeepEqual(answer.Values, []string{want}) {
			t.Fatalf("choice %+v %v", answer, err)
		}
	}
}
