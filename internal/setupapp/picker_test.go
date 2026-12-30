//go:build darwin || linux

package setupapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
)

func keyPrompt(keys string, out io.Writer) *TerminalPrompter {
	p := NewTerminalPrompter(strings.NewReader(""), out, true)
	stream := strings.NewReader(keys)
	p.picker = func(_ context.Context, q Question) (Answer, error) {
		return p.selectKeys(q, -1, stream.ReadByte)
	}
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
		if exit != 0 || !reflect.DeepEqual(loadedProject(t, root).Agents, test.want) || !strings.Contains(out.String(), test.message) || !strings.Contains(out.String(), "[ ] cursor (detected)") || !strings.Contains(out.String(), "sharedSkills") {
			t.Fatalf("exit %d: %s\n%s", exit, stderr, out.String())
		}
		if len(test.want) == 1 && test.want[0] == "codex" && len(inner.calls) != 0 {
			t.Fatalf("confirming the unchanged set applied %+v", inner.calls)
		}
		for _, line := range strings.FieldsFunc(out.String(), func(r rune) bool { return r == '\r' || r == '\n' }) {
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
	var dialog bytes.Buffer
	app := installedApplication(realizeapp.NewApplication(nil), keyPrompt("\x1b[B\x1b[B \r", &dialog), nil)
	if _, stderr, exit := runSetupCLI(t, app, "install", "file:"+source, "--project", root, "--agent", "codex", "--freshness", "none", "--non-interactive"); exit != 0 {
		t.Fatalf("install %d: %s", exit, stderr)
	}
	out, stderr, exit := runSetupCLI(t, app, "init", "--project", root)
	if exit != 0 || !strings.Contains(out, "cursor") || !reflect.DeepEqual(loadedProject(t, root).Agents, []string{"codex", "cursor"}) {
		t.Fatalf("exit %d: %s %s", exit, out, stderr)
	}
	if strings.Contains(dialog.String(), "AGENTS.md") {
		t.Fatalf("skill-only plugin prompted for an instruction host: %s", dialog.String())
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
	master, slave := openPickerPTY(t)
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
			if !bytes.Contains(frame, []byte("Esc cancel")) {
				return len(frame), nil
			}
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

func openPickerPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() })
	slave, err := os.OpenFile(unlockSlave(t, master), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	return master, slave
}

func TestPickerHangup(t *testing.T) {
	t.Parallel()
	master, slave := openPickerPTY(t)
	p := NewTerminalPrompter(slave, slave, true)
	p.enablePicker(slave)
	p.writer = frameWriter(func(frame []byte) (int, error) {
		return len(frame), master.Close()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	root := t.TempDir()
	_, stderr, exit := runSetupCLIContext(t, ctx, installedApplication(succeeding(), p, nil), "init", "--project", root)
	if ctx.Err() != nil || exit != cli.ExitUsage || !strings.Contains(stderr, "cancelled") || len(hashTree(t, root)) != 0 {
		t.Fatalf("context %v, exit %d: %s, files %v", ctx.Err(), exit, stderr, hashTree(t, root))
	}
}

func TestPickerInputEndsDuringSelection(t *testing.T) {
	t.Parallel()
	for _, failure := range []error{io.EOF, unix.EIO} {
		p := keyPrompt("", io.Discard)
		keys := strings.NewReader(" \r\x1b[")
		p.picker = func(_ context.Context, q Question) (Answer, error) {
			return p.selectKeys(q, -1, func() (byte, error) {
				if keys.Len() == 0 {
					return 0, failure
				}
				return keys.ReadByte()
			})
		}
		root := t.TempDir()
		_, stderr, exit := runSetupCLI(t, installedApplication(succeeding(), p, nil), "init", "--project", root)
		if exit != cli.ExitUsage || !strings.Contains(stderr, "cancelled") || len(hashTree(t, root)) != 0 {
			t.Fatalf("%v: exit %d: %s, files %v", failure, exit, stderr, hashTree(t, root))
		}
	}
}

func TestEmptyEnterKeepsControls(t *testing.T) {
	t.Parallel()
	var frames []string
	out := frameWriter(func(frame []byte) (int, error) {
		if bytes.Contains(frame, []byte("[ ]")) || bytes.Contains(frame, []byte("[x]")) {
			frames = append(frames, string(frame))
		}
		return len(frame), nil
	})
	_, err := keyPrompt("\r \r", out).Ask(t.Context(), agentQuestion(nil, nil, nil, nil))
	if err != nil || len(frames) < 3 || !strings.Contains(frames[1], "Choose at least one") || !strings.Contains(frames[1], "Space toggle") || !strings.Contains(frames[1], "Enter") || strings.Contains(frames[2], "Choose at least one") {
		t.Fatalf("frames %q: %v", frames, err)
	}
}

func TestPickerActions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ command, keys, action string }{
		{"init", " \r\r", "preview"},
		{"install", " \r\x03", "continue"},
	} {
		root := t.TempDir()
		var frames bytes.Buffer
		app := installedApplication(succeeding(), keyPrompt(test.keys, &frames), nil)
		args := []string{test.command, "--project", root}
		if test.command == "init" {
			args = append(args, "--dry-run")
		} else {
			args = append(args, "file:"+t.TempDir())
		}
		_, stderr, exit := runSetupCLI(t, app, args...)
		if strings.Count(frames.String(), "Enter "+test.action) != 3 || strings.Contains(frames.String(), "Enter save") || len(hashTree(t, root)) != 0 {
			t.Errorf("%s exit %d: %s, frames %s", test.command, exit, stderr, frames.String())
		}
	}
}

func TestPickerRedrawOnResize(t *testing.T) {
	t.Parallel()
	master, slave := openPickerPTY(t)
	resize := func(width uint16) {
		if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: width, Row: 36}); err != nil {
			t.Fatal(err)
		}
	}
	resize(80)
	p := NewTerminalPrompter(slave, slave, true)
	p.enablePicker(slave)
	var frames []string
	p.writer = frameWriter(func(frame []byte) (int, error) {
		if !bytes.Contains(frame, []byte("Esc cancel")) {
			return len(frame), nil
		}
		frames = append(frames, string(frame))
		switch len(frames) {
		case 1:
			resize(40)
		case 2:
			_, err := master.WriteString(" ")
			return len(frame), err
		case 3:
			resize(60)
		default:
			_, err := master.WriteString("\x03")
			return len(frame), err
		}
		return len(frame), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	q := agentQuestion(nil, []string{"claude-code"}, nil, nil)
	q.action = "save and apply"
	answer, err := p.Ask(ctx, q)
	if err != nil || !answer.Cancelled || len(frames) != 4 {
		t.Fatalf("answer %+v, err %v, frames %q", answer, err, frames)
	}
	for i, width := range []int{80, 40, 40, 60} {
		_, frame, _ := strings.Cut(frames[i], "\x1b[J")
		body, _, _ := strings.Cut(frame, "\x1b[")
		rows := 0
		for _, line := range strings.Split(body, "\n") {
			rows += max(1, (utf8.RuneCountInString(line)+width-1)/width)
		}
		if !strings.HasPrefix(body, q.Prompt) || !strings.Contains(frame, fmt.Sprintf("\x1b[%dA", rows-1)) || strings.Count(body, "> ") != 1 || strings.Contains(body, "[x] claude-code") != (i < 2) {
			t.Errorf("width %d: frame %q", width, frames[i])
		}
	}
}
