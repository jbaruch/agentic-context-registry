//go:build linux || darwin

package setupapp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

func (p *TerminalPrompter) enablePicker(reader any, term string) {
	in, _ := reader.(*os.File)
	out, _ := p.writer.(*os.File)
	if !p.interactive || in == nil || out == nil || term == "dumb" {
		return
	}
	if _, err := unix.IoctlGetTermios(int(out.Fd()), readMode); err != nil {
		return
	}
	p.picker = func(ctx context.Context, q Question) (answer Answer, err error) {
		fd := int(in.Fd())
		saved, err := unix.IoctlGetTermios(fd, readMode)
		if err != nil {
			return Answer{}, err
		}
		mode := *saved
		mode.Lflag &^= unix.ICANON | unix.ECHO | unix.ISIG
		mode.Cc[unix.VMIN], mode.Cc[unix.VTIME] = 1, 0
		if err = unix.IoctlSetTermios(fd, writeMode, &mode); err != nil {
			return Answer{}, err
		}
		defer func() {
			if restore := unix.IoctlSetTermios(fd, writeMode, saved); !answer.Cancelled || restore != unix.EIO && restore != unix.ENXIO {
				err = errors.Join(err, restore)
			}
		}()
		input := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		return p.selectKeys(q, int(out.Fd()), func() (byte, error) {
			n, err := unix.Poll(input, 100)
			if err == unix.EINTR || n == 0 && err == nil {
				return 0, ctx.Err()
			}
			if err != nil || input[0].Revents != unix.POLLIN {
				return 4, err
			}
			var key [1]byte
			_, err = in.Read(key[:])
			return key[0], errors.Join(err, ctx.Err())
		})
	}
}

func (p *TerminalPrompter) selectKeys(q Question, fd int, read func() (byte, error)) (answer Answer, err error) {
	defer func() {
		outcome := "Cancelled. Nothing was written."
		if !answer.Cancelled && len(answer.Values) > 0 {
			outcome = "Selected " + strings.Join(answer.Values, ", ") + "."
		}
		err = errors.Join(err, p.write("\x1b[?1049l"+outcome+"\n"))
	}()
	multi := q.Kind == QuestionMultipleChoice
	cursor := max(0, slices.IndexFunc(q.Options, func(o Option) bool { return !multi && (o.Selected || o.Value == q.Cancel) }))
	prompt := q.Prompt
	help := "↑↓ " + map[bool]string{true: "Space toggle "}[multi] + "Enter " + cmp.Or(q.action, "choose") + " Esc"
	size := func() unix.Winsize {
		if w, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ); err == nil && w.Col > 0 && w.Row > 0 {
			return *w
		}
		return unix.Winsize{Col: 60, Row: 24}
	}
	for enter := "\x1b[?1049h"; ; enter = "" {
		window := size()
		cols, height := int(window.Col), max(2, int(window.Row))
		lines := []string{fmt.Sprintf("%.*s", cols, prompt)}
		for i, o := range q.Options {
			marker := map[bool]string{true: "> ", false: "  "}[cursor == i]
			label, _, _ := strings.Cut(o.Label, " (detected, not pre-selected:")
			if multi {
				marker += map[bool]string{false: "[ ] ", true: "[x] "}[o.Selected]
				label += map[string]string{"antigravity": " - skills use sharedSkills"}[o.Value]
			}
			lines = append(lines, fmt.Sprintf("%.*s", cols, marker+label))
		}
		if len(lines) >= height {
			lines = lines[max(0, cursor+3-height) : cursor+2]
		}
		lines = append(lines, fmt.Sprintf("%.*s", cols, help))
		if err := p.write(enter + "\x1b[H\x1b[2J" + strings.Join(lines, "\n")); err != nil {
			return Answer{}, err
		}
		key, err := read()
		for key == 0 && err == nil && window == size() {
			key, err = read()
		}
		if key == 27 && err == nil {
			if prefix, e := read(); e != nil || prefix != '[' && prefix != 'O' {
				return Answer{Cancelled: true}, nil
			}
			key, err = read()
		}
		if err != nil || key == 3 || key == 4 || key == 27 {
			return Answer{Cancelled: true}, nil
		}
		switch key {
		case 'A', 'B':
			cursor = (cursor + len(q.Options) + map[byte]int{'A': -1, 'B': 1}[key]) % len(q.Options)
		case ' ':
			if multi {
				q.Options[cursor].Selected = !q.Options[cursor].Selected
				prompt = q.Prompt
			}
		case '\n', '\r':
			values := q.defaults()
			if !multi {
				values = []string{q.Options[cursor].Value}
			} else if len(values) == 0 {
				prompt = "Choose at least one agent."
				continue
			}
			return Answer{Values: values, Cancelled: values[0] == q.Cancel}, nil
		}
	}
}
