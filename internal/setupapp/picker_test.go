//go:build darwin || linux

package setupapp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

func testPickerSize() unix.Winsize { return unix.Winsize{Col: 80, Row: 24} }

func keyPrompt(keys string, out io.Writer) *TerminalPrompter {
	p := NewTerminalPrompter(strings.NewReader(""), out, true)
	stream := strings.NewReader(keys)
	p.ask = func(_ context.Context, q Question) (Answer, error) {
		return p.selectKeys(q, testPickerSize, stream.ReadByte)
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
		if exit != 0 || !reflect.DeepEqual(loadedProject(t, root).Agents, test.want) || !strings.Contains(out.String(), test.message) || !strings.Contains(out.String(), "[ ] cursor (detected)") || strings.Contains(out.String(), "sharedSkills") {
			t.Fatalf("exit %d: %s\n%s", exit, stderr, out.String())
		}
		if len(test.want) == 1 && test.want[0] == "codex" && len(inner.calls) != 0 {
			t.Fatalf("confirming the unchanged set applied %+v", inner.calls)
		}
		if !strings.HasSuffix(out.String(), "\x1b[?1049lSelected "+strings.Join(test.want, ", ")+".\n") {
			t.Errorf("missing selection after leaving picker: %q", out.String())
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

func TestInteractiveInitRechecksSavedSettings(t *testing.T) {
	t.Parallel()
	for name, prompt := range map[string]*TerminalPrompter{
		"picker": keyPrompt(" \r", io.Discard),
		"typed":  NewTerminalPrompter(strings.NewReader("claude-code\n"), io.Discard, true),
	} {
		t.Run(name, func(t *testing.T) {
			root := storedProject(t)
			app := installedApplication(succeeding(), prompt, nil)
			app.detect = func(context.Context, string) ([]string, error) {
				return nil, os.WriteFile(filepath.Join(root, "agents.yaml"), []byte("schemaVersion: 2\nagents: [cursor]\nfreshness: none\n"), 0644)
			}
			_, stderr, exit := runSetupCLI(t, app, "init", "--project", root)
			if exit == 0 || !strings.Contains(stderr, "agents.yaml changed") || !reflect.DeepEqual(loadedProject(t, root).Agents, []string{"cursor"}) {
				t.Fatalf("exit %d: %s", exit, stderr)
			}
		})
	}
}

func TestFirstPickerInitNamesInstall(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var frames bytes.Buffer
	app := installedApplication(realizeapp.NewApplication(nil), keyPrompt("\r\r", &frames), nil, "codex")
	out, stderr, exit := runSetupCLI(t, app, "init", "--project", root)
	if !strings.Contains(frames.String(), "Enter save and apply") {
		t.Errorf("missing final action: %s", &frames)
	}
	if exit != 0 || !strings.Contains(out, "acr install --project '"+root+"' SOURCE") {
		t.Fatalf("exit %d: %s %s", exit, out, stderr)
	}
}

func TestInitAppliesLockedPluginAndExplainsFailure(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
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
	if exit != 0 || !strings.Contains(out, "cursor") || loadedProject(t, root).Freshness != "none" || !reflect.DeepEqual(loadedProject(t, root).Agents, []string{"codex", "cursor"}) {
		t.Fatalf("exit %d: %s %s", exit, out, stderr)
	}
	if strings.Contains(dialog.String(), "AGENTS.md") {
		t.Fatalf("skill-only plugin prompted for an instruction host: %s", dialog.String())
	}
	if _, stderr, exit = runSetupCLI(t, app, "check", "--project", root); exit != 0 {
		t.Fatalf("check %d: %s", exit, stderr)
	}
	app = installedApplication(realizeapp.NewApplication(nil), keyPrompt("\r", io.Discard), nil)
	out, stderr, exit = runSetupCLI(t, app, "init", "--project", root)
	if exit != 0 || !strings.Contains(out, "current for codex, cursor") || strings.Contains(out, "acr realize") {
		t.Fatalf("unchanged init %d: %s %s", exit, out, stderr)
	}
	for _, problem := range []error{&cli.Error{Code: "realization_changes", ExitCode: cli.ExitChanges}, errors.New("cannot read receipt")} {
		check := cli.ApplicationFunc(func(_ context.Context, inv cli.Invocation) (cli.Result, error) {
			if inv.Command != cli.CommandCheck || inv.ProjectDirectory != root {
				t.Fatalf("unexpected check: %+v", inv)
			}
			return cli.Result{}, problem
		})
		out, stderr, exit = runSetupCLI(t, installedApplication(check, keyPrompt("\r", io.Discard), nil), "init", "--project", root)
		if problem.Error() == "cannot read receipt" {
			if exit == 0 || !strings.Contains(stderr, problem.Error()) {
				t.Fatalf("check error %d: %s %s", exit, out, stderr)
			}
		} else if exit != 0 || !strings.Contains(out, "acr realize --project '"+root+"'") {
			t.Fatalf("drift %d: %s %s", exit, out, stderr)
		}
	}
	failed := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		return cli.Result{}, errors.New("disk full")
	})
	edit := installedApplication(failed, NewTerminalPrompter(strings.NewReader("claude-code codex cursor\n"), io.Discard, true), nil)
	_, stderr, exit = runSetupCLI(t, edit, "init", "--project", root)
	if exit == 0 || !strings.Contains(stderr, "Saved claude-code, codex, cursor in agents.yaml") || !strings.Contains(stderr, "disk full") || !strings.Contains(stderr, "acr realize --project '"+root+"'") {
		t.Fatalf("apply exit %d: %s", exit, stderr)
	}
	_, retry, _ := strings.Cut(stderr, "After fixing the error, run acr ")
	flags, project, ok := strings.Cut(retry, " '")
	project, _, _ = strings.Cut(project, "'")
	if !ok || project != root {
		t.Fatalf("unscoped retry %q", retry)
	}
	if _, stderr, exit = runSetupCLI(t, app, append(strings.Fields(flags), project)...); exit != 0 {
		t.Fatalf("retry %q: %s", retry, stderr)
	}
}

// The first frame proves mode switching finished before injecting each input.
func TestPickerSIGTERM(t *testing.T) {
	if os.Getenv("ACR_PICKER_SIGNAL_CHILD") == "1" {
		ctx, stop := signal.NotifyContext(t.Context(), unix.SIGTERM)
		defer stop()
		p := NewTerminalPrompter(os.Stdin, os.Stdin, true)
		p.enablePicker(os.Stdin, "xterm")
		p.writer = os.Stderr
		answer, err := p.Ask(ctx, freshnessQuestion())
		if err != nil || !answer.Cancelled || ctx.Err() == nil {
			t.Fatalf("got %+v, %v, context %v", answer, err, ctx.Err())
		}
		return
	}
	t.Parallel()
	_, slave := openPickerPTY(t)
	fd := int(slave.Fd())
	before, err := unix.IoctlGetTermios(fd, readMode)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPickerSIGTERM$")
	child.Env = append(os.Environ(), "ACR_PICKER_SIGNAL_CHILD=1")
	child.Stdin = slave
	stream, err := child.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stream)
	var screen bytes.Buffer
	for !strings.Contains(screen.String(), " Esc") {
		line, err := reader.ReadString('c')
		if err != nil {
			t.Fatalf("waiting for controls: %v, %q", err, screen.String()+line)
		}
		screen.WriteString(line)
	}
	if err := child.Process.Signal(unix.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if _, err := screen.ReadFrom(reader); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err != nil {
		t.Fatalf("signal exit %v: %q", err, screen.String())
	}
	assertPickerExit(t, screen.String(), false)
	if after, err := unix.IoctlGetTermios(fd, readMode); err != nil || *after != *before {
		t.Fatalf("terminal after SIGTERM %v: %v", after, err)
	}
}

func TestTypedPromptSignals(t *testing.T) {
	if project := os.Getenv("ACR_TYPED_SIGNAL_PROJECT"); project != "" {
		ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, unix.SIGTERM, unix.SIGHUP)
		defer stop()
		before, err := unix.IoctlGetTermios(0, readMode)
		if err != nil {
			t.Fatal(err)
		}
		p := NewTerminalPrompter(os.Stdin, os.Stdin, true)
		p.enablePicker(os.Stdin, "xterm")
		p.writer = os.Stderr // Retain the transcript even if the PTY disconnects.
		app := installedApplication(dependency.NewApplication(nil), p, nil)
		exit := cli.New(os.Stdout, os.Stderr, app, cli.Build{Version: "test"}).Run(ctx,
			[]string{"install", "--project", project, "--agent", "cursor", "--lock-only"})
		// Darwin revokes a session leader's controlling terminal on exit.
		if os.Getenv("ACR_TYPED_SIGNAL_EVENT") != "disconnect" {
			if after, err := unix.IoctlGetTermios(0, readMode); err != nil || *after != *before {
				t.Fatalf("terminal after cancel: %v, %v; wanted %v", after, err, before)
			}
		}
		os.Exit(exit)
	}
	t.Parallel()
	for _, event := range []string{"Ctrl-C", "Ctrl-D", "SIGTERM", "SIGHUP", "disconnect"} {
		t.Run(event, func(t *testing.T) {
			t.Parallel()
			master, slave := openPickerPTY(t)
			fd := int(slave.Fd())
			if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Col: 40, Row: 4}); err != nil {
				t.Fatal(err)
			}
			root := storedProject(t)
			files := hashTree(t, root)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTypedPromptSignals$")
			child.Env = append(os.Environ(), "ACR_TYPED_SIGNAL_PROJECT="+root, "ACR_TYPED_SIGNAL_EVENT="+event)
			var trace bytes.Buffer
			child.Stdout = &trace
			child.Stdin = slave
			child.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
			output, err := child.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(output)
			prompt, err := reader.ReadString(':')
			if err != nil || !strings.HasSuffix(prompt, "type cancel to stop:") {
				t.Fatalf("waiting for typed confirmation: %q, %v", prompt, err)
			}
			switch event {
			case "Ctrl-C", "Ctrl-D":
				// Drain the echo so the foreground session can exit on Darwin.
				go io.Copy(io.Discard, master)
				_, err = master.Write([]byte{map[string]byte{"Ctrl-C": 3, "Ctrl-D": 4}[event]})
			case "SIGTERM":
				err = child.Process.Signal(unix.SIGTERM)
			case "SIGHUP":
				err = child.Process.Signal(unix.SIGHUP)
			case "disconnect":
				err = master.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			message, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			var exit *exec.ExitError
			if err := child.Wait(); !errors.As(err, &exit) || exit.ExitCode() != cli.ExitUsage || !bytes.Contains(message, []byte("Nothing was written")) {
				t.Fatalf("cancel exit %v, deadline %v, output %q %s", err, ctx.Err(), message, &trace)
			}
			if !reflect.DeepEqual(files, hashTree(t, root)) {
				t.Fatal("cancel changed the project")
			}
		})
	}
}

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
	for _, key := range []string{"\x03", "\x04", "\x1b", "\r", "panic"} {
		before := mode()
		var screen bytes.Buffer
		ctx := t.Context()
		p := NewTerminalPrompter(slave, slave, true)
		p.enablePicker(slave, "xterm")
		p.writer = frameWriter(func(frame []byte) (int, error) {
			screen.Write(frame)
			if !bytes.Contains(frame, []byte("Esc")) {
				return len(frame), nil
			}
			if raw := mode(); raw.Lflag&(unix.ICANON|unix.ECHO|unix.ISIG) != 0 {
				t.Fatalf("terminal still processing lines during picker: %v", raw)
			}
			if key == "panic" {
				panic("injected frame failure")
			}
			if _, err := master.WriteString(key); err != nil {
				return 0, err
			}
			return len(frame), nil
		})
		var answer Answer
		var err error
		if key == "panic" {
			func() {
				defer func() {
					if recover() != "injected frame failure" {
						t.Fatal("lost frame panic")
					}
				}()
				p.Ask(ctx, freshnessQuestion())
			}()
		} else {
			answer, err = p.Ask(ctx, freshnessQuestion())
		}
		// Poll lets Darwin process its pending canonical input after ICANON returns.
		// Go's preemption signal can interrupt even a zero-timeout poll.
		var pollErr error = unix.EINTR
		for pollErr == unix.EINTR {
			_, pollErr = unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
		}
		if pollErr != nil {
			t.Fatal(pollErr)
		}
		if after := mode(); before != after || err != nil || answer.Cancelled != (key != "\r" && key != "panic") {
			t.Fatalf("%q got %+v, %v, terminal before %+v after %+v", key, answer, err, before, after)
		}
		if key == "\r" && !reflect.DeepEqual(answer.Values, []string{"install"}) {
			t.Fatalf("policy %v", answer)
		}
		assertPickerExit(t, screen.String(), key == "\r")

	}
}

func assertPickerExit(t *testing.T, screen string, accepted bool) {
	t.Helper()
	want := ""
	if accepted {
		want = "Selected install.\n"
	}
	body, outcome, ok := strings.Cut(screen, "\x1b[?1049l")
	if !ok || !strings.Contains(body, "\n\x1b[?1049h\x1b[H\x1b[2J") || strings.Count(body, "\x1b[?1049h") != 1 || outcome != want {
		t.Errorf("unexpected picker transcript %q", screen)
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
	// File.Fd makes the slave blocking, so Darwin's last close waits about
	// 600 ms for unread output. That close can happen in a child forked by a
	// parallel test, which keeps that test's Git output pipes open meanwhile.
	t.Cleanup(func() { unix.SetNonblock(int(slave.Fd()), true); slave.Close() })
	size := testPickerSize()
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &size); err != nil {
		t.Fatal(err)
	}
	return master, slave
}

func TestPickerHangup(t *testing.T) {
	t.Parallel()
	master, slave := openPickerPTY(t)
	p := NewTerminalPrompter(slave, slave, true)
	p.enablePicker(slave, "xterm")
	var screen bytes.Buffer
	p.writer = frameWriter(func(frame []byte) (int, error) {
		if _, err := slave.Write(frame); err != nil {
			return 0, err
		}
		screen.Write(frame)
		if bytes.Contains(frame, []byte("Esc")) {
			return len(frame), master.Close()
		}
		return len(frame), nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	root := t.TempDir()
	_, stderr, exit := runSetupCLIContext(t, ctx, installedApplication(succeeding(), p, nil), "init", "--project", root)
	if !strings.Contains(screen.String(), "Esc") || strings.Count(stderr, "\n") != 1 {
		t.Fatalf("hangup at %q: %q", &screen, stderr)
	}
	if ctx.Err() != nil || exit != cli.ExitUsage || !strings.Contains(stderr, "cancelled") || len(hashTree(t, root)) != 0 {
		t.Fatalf("context %v, exit %d: %s, files %v", ctx.Err(), exit, stderr, hashTree(t, root))
	}
}

func TestPickerInputEndsDuringSelection(t *testing.T) {
	t.Parallel()
	for _, failure := range []error{io.EOF, unix.EIO} {
		var screen bytes.Buffer
		p := keyPrompt("", &screen)
		keys := strings.NewReader("\x1b[")
		p.ask = func(_ context.Context, q Question) (Answer, error) {
			return p.selectKeys(q, testPickerSize, func() (byte, error) {
				if keys.Len() == 0 {
					return 0, failure
				}
				return keys.ReadByte()
			})
		}
		root := t.TempDir()
		_, stderr, exit := runSetupCLI(t, installedApplication(succeeding(), p, nil), "init", "--project", root)
		assertPickerExit(t, screen.String(), false)
		if exit != cli.ExitUsage || !strings.Contains(stderr, "cancelled") || len(hashTree(t, root)) != 0 {
			t.Fatalf("%v: exit %d: %s, files %v", failure, exit, stderr, hashTree(t, root))
		}
	}
}

func TestPickerReportsUnexpectedReadFailure(t *testing.T) {
	t.Parallel()
	for name, keys := range map[string][]byte{"first read": nil, "after Escape": {27}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var screen bytes.Buffer
			p := keyPrompt("", &screen)
			queue := keys
			p.ask = func(_ context.Context, q Question) (Answer, error) {
				return p.selectKeys(q, testPickerSize, func() (byte, error) {
					if len(queue) == 0 {
						return 0, unix.EBADF
					}
					key := queue[0]
					queue = queue[1:]
					return key, nil
				})
			}
			root := t.TempDir()
			_, stderr, exit := runSetupCLI(t, installedApplication(succeeding(), p, nil), "init", "--project", root)
			if exit != cli.ExitOperational || strings.Contains(stderr, "cancelled") || !strings.Contains(stderr, `"agents"`) || !strings.Contains(stderr, unix.EBADF.Error()) || !strings.Contains(stderr, "--non-interactive") || len(hashTree(t, root)) != 0 {
				t.Fatalf("exit %d: %s, files %v", exit, stderr, hashTree(t, root))
			}
		})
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
	_, err := keyPrompt("\r \r", out).Ask(t.Context(), agentQuestion(nil, nil, nil, setup.Layout{}))
	if err != nil || len(frames) < 3 || !strings.Contains(frames[1], "Choose at least one") || !strings.Contains(frames[1], "Space toggle") || !strings.Contains(frames[1], "Enter") || strings.Contains(frames[2], "Choose at least one") {
		t.Fatalf("frames %q: %v", frames, err)
	}
}

func TestPickerActions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		command, keys, action, final string
		lockOnly                     bool
	}{
		{"init", " \r\r", "preview", "preview", false},
		{"install", " \r\x03", "continue", "save and apply", false},
		{"install", " \r\x03", "continue", "save", true},
	} {
		root := t.TempDir()
		var frames bytes.Buffer
		app := installedApplication(succeeding(), keyPrompt(test.keys, &frames), nil)
		args := []string{test.command, "--project", root}
		if test.command == "init" {
			args = append(args, "--dry-run")
		} else {
			args = append(args, "file:"+t.TempDir())
			if test.lockOnly {
				args = append(args, "--lock-only")
			}
		}
		_, stderr, exit := runSetupCLI(t, app, args...)
		agents, freshness, _ := strings.Cut(frames.String(), "\x1b[?1049l")
		action := "Enter " + test.action
		if !strings.Contains(agents, action) || !strings.Contains(freshness, "Enter "+test.final+" Esc") || len(hashTree(t, root)) != 0 {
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
	p.enablePicker(slave, "xterm")
	var frames []string
	p.writer = frameWriter(func(frame []byte) (int, error) {
		if !bytes.Contains(frame, []byte("Esc")) {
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
	q := agentQuestion(nil, []string{"claude-code"}, nil, setup.Layout{})
	q.action = "save and apply"
	answer, err := p.Ask(ctx, q)
	if err != nil || !answer.Cancelled || len(frames) != 4 {
		t.Fatalf("answer %+v, err %v, frames %q", answer, err, frames)
	}
	for i, frame := range frames {
		if !strings.HasPrefix(strings.TrimPrefix(frame, q.Prompt+"\n\x1b[?1049h"), "\x1b[H\x1b[2J") || strings.Count(frame, "> ") != 1 || strings.Contains(frame, "[x] claude-code") != (i < 2) {
			t.Errorf("frame %d: %q", i, frame)
		}
	}
}

func TestPickerShowsFocusedConflict(t *testing.T) {
	t.Parallel()
	master, slave := openPickerPTY(t)
	fd := int(slave.Fd())
	var screen bytes.Buffer
	p := NewTerminalPrompter(slave, slave, true)
	p.enablePicker(slave, "xterm")
	// A CLAUDE.md that does not import AGENTS.md splits Grok's rules from Claude Code's.
	layout := setup.Layout{Contents: &cli.PackageContents{Rules: true}, ProjectConflicts: func(agents []string) []adapter.SelectionConflict {
		if slices.Contains(agents, "grok") && slices.Contains(agents, "claude-code") {
			return []adapter.SelectionConflict{{Kind: adapter.ConflictGrokRuleHost, Agents: []string{"grok", "claude-code"}}}
		}
		return nil
	}}
	for _, test := range []struct {
		candidate, partner, focus, toggle, reason string
		cols, rows                                uint16
	}{
		{"grok", "claude-code", "BBBB", "AAAA BBBB", "Adding Grok would make Grok miss or duplicate rules.", 40, 24},
		{"claude-code", "grok", "", "BBBB AAAA", "Adding Claude Code would make Grok miss or duplicate rules.", 60, 24},
	} {
		t.Run(test.candidate, func(t *testing.T) {
			if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Col: test.cols, Row: test.rows}); err != nil {
				t.Fatal(err)
			}
			// Focus the withheld agent, uncheck the partner, then return to its row.
			first := len(test.focus) + 1
			keys := test.focus + test.toggle + "\x03"
			p.writer = frameWriter(func(frame []byte) (int, error) {
				screen.Write(frame)
				if bytes.Contains(frame, []byte("\x1b[?1049h")) {
					_, err := master.WriteString(keys)
					return len(frame), err
				}
				return len(frame), nil
			})
			selected, withheld := setup.Compatible([]string{"codex", test.partner}, []string{test.candidate}, layout)
			agents := setup.Union(selected, []string{test.candidate})
			screen.Reset()
			_, err := p.Ask(t.Context(), agentQuestion(agents, selected, withheld, layout))
			frames := strings.Split(screen.String(), "\x1b[2J")
			if err != nil || len(frames) <= first || !strings.Contains(frames[first], "> [ ] "+test.candidate) || !strings.Contains(frames[first], test.reason) {
				t.Fatalf("missing conflict with %s: %v, %q", test.partner, err, frames)
			}
			if last := frames[len(frames)-1]; !strings.Contains(last, "> [ ] "+test.candidate) || strings.Contains(last, "duplicate") {
				t.Fatalf("stale conflict after unchecking %s: %q", test.partner, last)
			}
		})
	}
}

func TestPickerShortTerminal(t *testing.T) {
	t.Parallel()
	master, slave := openPickerPTY(t)
	fd := int(slave.Fd())
	if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Col: 60, Row: 3}); err != nil {
		t.Fatal(err)
	}
	p := NewTerminalPrompter(slave, slave, true)
	p.enablePicker(slave, "xterm")
	var screen bytes.Buffer
	p.writer = &screen
	if _, err := master.WriteString("cursor\n"); err != nil {
		t.Fatal(err)
	}
	inner := succeeding()
	root := storedProject(t)
	_, stderr, exit := runSetupCLI(t, installedApplication(inner, p, nil), "init", "--project", root)
	if exit != 0 || !reflect.DeepEqual(loadedProject(t, root).Agents, []string{"cursor"}) || len(inner.calls) != 1 || inner.calls[0].Command != cli.CommandRealize ||
		!strings.Contains(screen.String(), "Answer with numbers or names") || strings.Contains(screen.String(), "\x1b[") {
		t.Fatalf("typed init exit %d: %s, calls %+v, prompt %q", exit, stderr, inner.calls, screen.String())
	}
}

func TestPickerFitsWholeQuestion(t *testing.T) {
	for _, size := range []unix.Winsize{{Col: 40, Row: 5}, {Col: 40, Row: 6}, {Col: 80, Row: 4}, {Col: 80, Row: 24}} {
		t.Run(fmt.Sprintf("%dx%d", size.Col, size.Row), func(t *testing.T) {
			master, slave := openPickerPTY(t)
			if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &size); err != nil {
				t.Fatal(err)
			}
			p := NewTerminalPrompter(slave, slave, true)
			p.enablePicker(slave, "xterm")
			var screen bytes.Buffer
			p.writer = frameWriter(func(frame []byte) (int, error) {
				screen.Write(frame)
				switch {
				case size.Row == 24 && bytes.Contains(frame, []byte("\x1b[?1049h")):
					_, err := master.WriteString("\r")
					return len(frame), err
				case bytes.Contains(frame, []byte(" Esc")):
					_, err := master.WriteString("\x03")
					return len(frame), err
				case bytes.Contains(frame, []byte("type cancel")):
					_, err := master.WriteString("cancel\n")
					return len(frame), err
				}
				return len(frame), nil
			})
			q := agentQuestion(nil, nil, nil, setup.Layout{})
			answer, err := p.Ask(t.Context(), q)
			large := size.Row == 24
			if large {
				frames := strings.Split(screen.String(), "\x1b[2J")
				last := frames[len(frames)-1]
				for _, visible := range []string{q.Prompt, "copilot", "Choose at least one.", "Space toggle"} {
					if !strings.Contains(last, visible) {
						t.Errorf("missing %q after empty Enter: %q", visible, last)
					}
				}
			}
			if err != nil || !answer.Cancelled || strings.Contains(screen.String(), "\x1b[?1049h") != large || strings.Contains(screen.String(), "type cancel") == large || !strings.Contains(screen.String(), "copilot") {
				t.Fatalf("%+v, %v, screen %q", answer, err, screen.String())
			}
		})
	}
}

func TestPickerGrokConflictAt60x10(t *testing.T) {
	t.Parallel()
	master, slave := openPickerPTY(t)
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: 60, Row: 10}); err != nil {
		t.Fatal(err)
	}
	p := NewTerminalPrompter(slave, slave, true)
	p.enablePicker(slave, "xterm")
	var screen bytes.Buffer
	p.writer = frameWriter(func(frame []byte) (int, error) {
		screen.Write(frame)
		switch {
		case bytes.Contains(frame, []byte("\x1b[?1049h")):
			_, err := master.WriteString(" \x1b[B\x1b[B \x1b[B\x1b[B \r")
			return len(frame), err
		case bytes.Contains(frame, []byte("type cancel")):
			_, err := master.WriteString("1 3 5\n")
			return len(frame), err
		}
		return len(frame), nil
	})
	q := agentQuestion(nil, nil, nil, setup.Layout{Contents: &cli.PackageContents{Skills: true}})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	answer, err := p.Ask(ctx, q)
	if err != nil || !reflect.DeepEqual(answer.Values, []string{"claude-code", "cursor", "grok"}) ||
		strings.Contains(screen.String(), "\x1b[?1049h") || !strings.Contains(screen.String(), "type cancel") {
		t.Fatalf("%+v, %v, screen %q", answer, err, screen.String())
	}
}

func TestPickerShrink(t *testing.T) {
	for _, key := range []string{"\x03", "\x04", "grow"} {
		t.Run(fmt.Sprintf("%q", key), func(t *testing.T) {
			master, slave := openPickerPTY(t)
			fd := int(slave.Fd())
			before, err := unix.IoctlGetTermios(fd, readMode)
			if err != nil {
				t.Fatal(err)
			}
			p := NewTerminalPrompter(slave, slave, true)
			p.enablePicker(slave, "xterm")
			var screen bytes.Buffer
			shrunk := false
			keys, marker := "\x1b[B", "> outdated"
			if key == "grow" {
				keys, marker = keys+" ", "> [x] codex"
			}
			ignored := "\x1b[B \r"
			p.writer = frameWriter(func(frame []byte) (int, error) {
				screen.Write(frame)
				switch {
				case bytes.Contains(frame, []byte("\x1b[?1049h")):
					_, err := master.WriteString(keys)
					return len(frame), err
				case !shrunk && bytes.Contains(frame, []byte(marker)):
					shrunk = true
					if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Col: 40, Row: 4}); err != nil {
						t.Fatal(err)
					}
					if key != "grow" {
						_, err := master.WriteString(key)
						return len(frame), err
					}
				case bytes.Contains(frame, []byte("Enlarge")):
					if strings.ContainsAny(strings.TrimPrefix(string(frame), "\x1b[H\x1b[2J"), "\r\n") {
						t.Fatalf("overflow: %q", frame)
					}
					if ignored != "" {
						_, err := master.WriteString(ignored[:1])
						ignored = ignored[1:]
						return len(frame), err
					}
					size := testPickerSize()
					return len(frame), unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &size)
				case shrunk && bytes.Contains(frame, []byte(" Esc")):
					_, err := master.WriteString("\r")
					return len(frame), err
				case bytes.Contains(frame, []byte("type cancel")):
					_, err := master.WriteString("\n")
					return len(frame), err
				}
				return len(frame), nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if key == "grow" {
				answer, err := p.Ask(ctx, agentQuestion(nil, nil, nil, setup.Layout{}))
				if err != nil || !reflect.DeepEqual(answer.Values, []string{"codex"}) || strings.Count(screen.String(), marker) != 2 || ignored != "" || !strings.Contains(screen.String(), "Enlarge") {
					t.Fatalf("%+v, %v, screen %q", answer, err, screen.String())
				}
			} else {
				root := t.TempDir()
				_, stderr, exit := runSetupCLIContext(t, ctx, installedApplication(succeeding(), p, nil), "init", "--project", root, "--agent", "codex")
				assertPickerExit(t, screen.String(), false)
				if !shrunk || ctx.Err() != nil || exit != cli.ExitUsage || !strings.Contains(stderr, "cancelled") || len(hashTree(t, root)) != 0 {
					t.Fatalf("exit %d: %s, screen %q, files %v", exit, stderr, screen.String(), hashTree(t, root))
				}
			}
			after, err := unix.IoctlGetTermios(fd, readMode)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("terminal before %+v after %+v: %v", before, after, err)
			}
		})
	}
}

// Exercise the same terminal EOF at each caller's confirmation boundary.
func TestConfirmationEOF(t *testing.T) {
	for _, question := range []string{"agents", "freshness", "add", "policy", "selection-conflict", "downgrade"} {
		t.Run(question, func(t *testing.T) {
			var input io.Reader = strings.NewReader("")
			if question == "agents" {
				master, slave := openPickerPTY(t)
				if _, err := master.Write([]byte{4}); err != nil {
					t.Fatal(err)
				}
				input = slave
			}
			root := t.TempDir()
			var screen bytes.Buffer
			p := NewTerminalPrompter(input, &screen, true)
			app := installedApplication(succeeding(), p, nil, "codex")
			inv := cli.Invocation{Command: cli.CommandInit, ProjectDirectory: root}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var err error
			switch question {
			case "agents", "freshness":
				if question == "freshness" {
					inv.Agents = []string{"codex"}
				}
				_, err = app.initialize(ctx, inv)
			case "add", "policy":
				_, err = app.confirmInstall(ctx, inv, "Change settings?", []string{"cursor"}, []string{"codex", "cursor"}, question == "add")
			case "downgrade":
				_, err = app.chooseDowngrade(ctx, inv)
			default:
				var host *realizeapp.SelectionOption
				host, err = app.chooseSelection(ctx, []realizeapp.SelectionOption{{Removed: []string{"antigravity"}, Agents: []string{"codex"}}}, "")
				if host != nil {
					t.Fatalf("selected option %v: %v", host, err)
				}
			}
			var failure *cli.Error
			if !errors.As(err, &failure) || failure.ExitCode != cli.ExitUsage || !strings.HasSuffix(failure.Code, "cancelled") {
				t.Fatalf("expected cancellation: %v", err)
			}
			if ctx.Err() != nil || len(hashTree(t, root)) != 0 {
				t.Fatalf("EOF at %s: %s, %v", question, &screen, ctx.Err())
			}
		})
	}
}

func TestSkillConfirmationInputEnds(t *testing.T) {
	for _, tc := range []struct {
		event, version             string
		bothEdited, fullDisconnect bool
	}{
		{event: "Ctrl-D"},
		{event: "disconnect"},
		{event: "multiple edits", bothEdited: true},
		{event: "full disconnect", fullDisconnect: true, version: "v1.0.0"},
		{event: "full disconnect with build notice", fullDisconnect: true, version: "dev"},
	} {
		t.Run(tc.event, func(t *testing.T) {
			master, slave := openPickerPTY(t)
			home := t.TempDir()
			edited := cli.BundledSkill("1") + "edit"
			writeTestFile(t, filepath.Join(home, ".cursor/skills/acr/SKILL.md"), edited)
			if tc.bothEdited {
				writeTestFile(t, filepath.Join(home, ".grok/skills/acr/SKILL.md"), edited)
			}
			before := hashTree(t, home)
			var output bytes.Buffer
			var diagnostics io.Writer = &output
			if tc.fullDisconnect {
				diagnostics = slave
			}
			p := NewTerminalPrompter(slave, frameWriter(func(frame []byte) (int, error) {
				if !bytes.Contains(frame, []byte("[y/N]")) || bytes.Contains(frame, []byte("all of them")) != tc.bothEdited {
					t.Fatalf("unexpected confirmation %q", frame)
				}
				n, err := diagnostics.Write(frame)
				if err != nil {
					return n, err
				}
				if tc.fullDisconnect || tc.event == "disconnect" {
					return n, master.Close()
				}
				_, err = master.Write([]byte{4})
				return n, err
			}), true)
			app := cli.ApplicationFunc(func(ctx context.Context, inv cli.Invocation) (cli.Result, error) {
				return RunSkill(ctx, inv, setup.Host{Home: home}, "1", p)
			})
			exit := cli.New(io.Discard, diagnostics, app, cli.Build{Version: tc.version}).Run(t.Context(), []string{"skill", "setup", "--agent", "cursor", "--agent", "grok"})
			if exit != cli.ExitUsage || !tc.fullDisconnect && !strings.Contains(output.String(), "cancelled") || !reflect.DeepEqual(before, hashTree(t, home)) {
				t.Fatalf("exit %d: %s", exit, &output)
			}
		})
	}
}

func TestManualAgentConflictRetry(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	source := scriptsPackage(t)
	for _, mode := range []string{"picker", "flags", "edit", "escape"} {
		interactive := mode != "flags"
		root := t.TempDir()
		var output bytes.Buffer
		p := NewTerminalPrompter(strings.NewReader("claude-code,cursor,grok\n\n"), &output, interactive)
		if mode == "escape" {
			p = keyPrompt("\x1b", &output)
		}
		app := NewApplication(realizeapp.NewApplication(nil), p, machineWith("codex"), unreachableGitHub{})
		args := []string{"install", "file:" + source, "--project", root, "--freshness", "none"}
		if mode == "edit" {
			if _, stderr, code := runSetupCLI(t, app, append(slices.Clone(args), "--agent", "codex", "--non-interactive")...); code != 0 {
				t.Fatal(stderr)
			}
			args = []string{"init", "--project", root}
		}
		if !interactive || mode == "escape" {
			args = append(args, "--agent", "claude-code", "--agent", "cursor", "--agent", "grok")
		}
		stdout, stderr, exit := runSetupCLI(t, app, args...)
		if mode == "escape" {
			if exit != cli.ExitUsage || !strings.Contains(output.String(), "Continue without Grok?") || strings.Contains(output.String(), "claude-code+cursor") || !strings.Contains(stderr, "cancelled") || strings.Contains(stderr, "Remove grok:") || len(hashTree(t, root)) != 0 {
				t.Fatalf("Esc exit %d: %s %s", exit, stderr, &output)
			}
			continue
		}
		if !interactive {
			_, command, found := strings.Cut(stderr, "Remove grok: acr ")
			if exit != cli.ExitConflict || !found {
				t.Fatal(stderr)
			}
			_, stderr, exit = runSetupCLI(t, app, printedSetupArgs(t, root, "acr "+strings.SplitN(command, "\n", 2)[0])...)
		}
		if exit != 0 {
			t.Fatalf("exit %d: %s, %s", exit, stderr, &output)
		}
		if mode == "edit" && !strings.HasPrefix(stdout, "Replaced codex with claude-code, cursor.") {
			t.Fatalf("editing agents did not name the replacement: %s", stdout)
		}
		saved := loadedProject(t, root)
		if !reflect.DeepEqual(saved.Agents, []string{"claude-code", "cursor"}) || saved.Freshness != "none" || len(saved.Dependencies) != 1 {
			t.Fatalf("interactive %t saved %+v", interactive, saved)
		}
	}
}

func TestPickerInstallPolicyConfirmation(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"none", "install"} {
		root := configuredProject(t, "schemaVersion: 2\nagents: [codex]\nfreshness: none\n")
		args := []string{"install", "--project", root, "--agent", "cursor", "--lock-only"}
		if policy == "install" {
			args = append(args, "--freshness", policy)
		}
		var screen bytes.Buffer
		app := installedApplication(dependency.NewApplication(nil), keyPrompt("\x1b[B\r", &screen), nil)
		_, stderr, exit := runSetupCLI(t, app, args...)
		saved := loadedProject(t, root)
		if exit != 0 || !reflect.DeepEqual(saved.Agents, []string{"codex", "cursor"}) || saved.Freshness != policy {
			t.Fatalf("exit %d: %s, saved %+v", exit, stderr, saved)
		}
		frames := strings.Split(screen.String(), "\x1b[2J")
		if len(frames) < 3 || !strings.Contains(frames[1], "> Cancel") || !strings.Contains(frames[len(frames)-1], "> Add") {
			t.Fatalf("expected focus to move from Cancel to Add: %q", screen.String())
		}
		for _, frame := range frames[1:] {
			if strings.Contains(frame, "freshness change from none to install.") != (policy == "install") || !strings.Contains(frame, "Which agents should this project use?") {
				t.Errorf("incomplete confirmation for %s: %q", policy, frame)
			}
		}
	}
}

func TestPickerKeepsMultilineExplanation(t *testing.T) {
	t.Parallel()
	q := freshnessQuestion()
	q.Prompt = "This project already has a session-start hook.\n" + q.Prompt
	var screen bytes.Buffer
	_, err := keyPrompt("\r", &screen).Ask(t.Context(), q)
	if err != nil || !strings.HasPrefix(screen.String(), q.Prompt+"\n\x1b[?1049h") {
		t.Fatalf("prompt %q: %v", screen.String(), err)
	}
}

func TestInstallConfirmationOnShortPTY(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		cols   uint16
		answer string
	}{{40, "add"}, {60, "1"}} {
		master, slave := openPickerPTY(t)
		if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: test.cols, Row: 4}); err != nil {
			t.Fatal(err)
		}
		p := NewTerminalPrompter(slave, slave, true)
		p.enablePicker(slave, "xterm")
		var screen bytes.Buffer
		p.writer = &screen
		if _, err := master.WriteString(test.answer + "\n"); err != nil {
			t.Fatal(err)
		}
		root := configuredProject(t, "schemaVersion: 2\nagents: [codex]\nfreshness: none\n")
		app := installedApplication(dependency.NewApplication(nil), p, nil)
		_, stderr, exit := runSetupCLI(t, app, "install", "--project", root, "--agent", "cursor", "--freshness", "install", "--lock-only")
		saved := loadedProject(t, root)
		if exit != 0 || !reflect.DeepEqual(saved.Agents, []string{"codex", "cursor"}) || saved.Freshness != "install" ||
			!strings.Contains(screen.String(), "Answer with a number or a name") || strings.Contains(screen.String(), "\x1b[") {
			t.Errorf("%dx4: exit %d, %s, saved %+v, prompt %q", test.cols, exit, stderr, saved, screen.String())
		}
	}
}

func TestAntigravityPickerRequirements(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		contents        *cli.PackageContents
		lockOnly, rules bool
	}{
		{"empty init", nil, false, false},
		{"skill install", &cli.PackageContents{Skills: true}, false, false},
		{"skill lock only", &cli.PackageContents{Skills: true}, true, false},
		{"rule install", &cli.PackageContents{Rules: true}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var screen bytes.Buffer
			app := installedApplication(nil, keyPrompt("BBB\x03", &screen), nil, "agy")
			inv := cli.Invocation{Command: cli.CommandInstall, ProjectDirectory: t.TempDir(), LockOnly: tc.lockOnly}
			if tc.contents == nil {
				inv.Command = cli.CommandInit
			}
			_, err := app.chooseSetup(t.Context(), inv, false, tc.contents, nil)
			_, row, found := strings.Cut(screen.String(), "] antigravity")
			row, _, _ = strings.Cut(row, "\n")
			if err == nil || !found || strings.Contains(row, "sharedSkills") || strings.Contains(row, "AGENTS.md") != tc.rules {
				t.Fatalf("row %q, error %v, screen %q", row, err, screen.String())
			}
		})
	}
}
