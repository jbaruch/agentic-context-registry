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
	if _, err := unix.IoctlGetWinsize(int(out.Fd()), unix.TIOCGWINSZ); err != nil {
		return
	}
	p.picker = func(ctx context.Context, q Question) (answer Answer, err error) {
		if pickerRoom(q, pickerSize(int(out.Fd()))) < 1 {
			return p.askTyped(ctx, q)
		}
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

func pickerSize(fd int) unix.Winsize {
	if w, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ); err == nil && w.Col > 0 && w.Row > 0 {
		return *w
	}
	return unix.Winsize{Col: 60, Row: 24}
}

// Reserve the wrapped question, a feedback line and the keyboard controls.
func pickerRoom(q Question, size unix.Winsize) int {
	room := int(size.Row) - 2
	for line := range strings.SplitSeq(q.Prompt, "\n") {
		room -= 1 + (len(line)-1)/int(size.Col)
	}
	return room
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
	var feedback string
	help := "↑↓ " + map[bool]string{true: "Space toggle "}[multi] + "Enter " + cmp.Or(q.action, "choose") + " Esc"
	for enter := q.Prompt + "\n\x1b[?1049h"; ; enter = "" {
		window := pickerSize(fd)
		cols := int(window.Col)
		room := pickerRoom(q, window)
		lines := make([]string, len(q.Options))
		for i, o := range q.Options {
			marker := map[bool]string{true: "> ", false: "  "}[cursor == i]
			label, _, _ := strings.Cut(o.Label, " (detected, not pre-selected:")
			if multi {
				marker += map[bool]string{false: "[ ] ", true: "[x] "}[o.Selected]
				label += map[string]string{"antigravity": " - skills use sharedSkills"}[o.Value]
			}
			lines[i] = fmt.Sprintf("%.*s", cols, marker+label)
		}
		start := max(0, cursor+1-room)
		if room < 1 {
			lines = []string{fmt.Sprintf("%.*s %.*s", max(0, cols-len(feedback)-1), lines[cursor], cols-1, feedback)}
		} else {
			lines = append([]string{cmp.Or(feedback, q.Prompt)}, lines[start:min(len(lines), start+room)]...)
			lines = append(lines, fmt.Sprintf("%.*s", cols, help))
		}
		if err := p.write(enter + "\x1b[H\x1b[2J" + strings.Join(lines, "\n")); err != nil {
			return Answer{}, err
		}
		key, err := read()
		for key == 0 && err == nil && window == pickerSize(fd) {
			key, err = read()
		}
		if key == 27 && err == nil {
			if prefix, e := read(); e == nil && (prefix == '[' || prefix == 'O') {
				key, err = read()
			}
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
				feedback = ""
			}
		case '\n', '\r':
			values := q.defaults()
			if !multi {
				values = []string{q.Options[cursor].Value}
			} else if len(values) == 0 {
				feedback = "Choose at least one."
				continue
			}
			return Answer{Values: values, Cancelled: values[0] == q.Cancel}, nil
		}
	}
}
