//go:build linux || darwin

package setupapp

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

func (p *TerminalPrompter) enablePicker(reader any, term string) {
	in, _ := reader.(*os.File)
	out, _ := p.writer.(*os.File)
	if !p.interactive || in == nil || out == nil || term == "dumb" {
		return
	}
	size := func() unix.Winsize {
		w, err := unix.IoctlGetWinsize(int(out.Fd()), unix.TIOCGWINSZ)
		if err != nil {
			return unix.Winsize{}
		}
		return *w
	}
	if size().Col == 0 {
		return
	}
	p.picker = func(ctx context.Context, q Question) (answer Answer, err error) {
		fd := int(in.Fd())
		saved, err := unix.IoctlGetTermios(fd, readMode)
		if err != nil {
			return Answer{}, err
		}
		enterMode := func() error {
			mode := *saved
			mode.Lflag &^= unix.ICANON | unix.ECHO | unix.ISIG
			mode.Cc[unix.VMIN], mode.Cc[unix.VTIME] = 1, 0
			return unix.IoctlSetTermios(fd, writeMode, &mode)
		}
		defer func() {
			if restore := unix.IoctlSetTermios(fd, writeMode, saved); !answer.Cancelled || restore != unix.EIO && restore != unix.ENXIO {
				err = errors.Join(err, restore)
			}
		}()
		input := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		return p.selectKeys(q, size, enterMode, func(window unix.Winsize) (byte, error) {
			var source io.Reader = in
			if p.reader.Buffered() > 0 {
				source = p.reader
			} else {
				n, err := unix.Poll(input, 100)
				if err == unix.EINTR || n == 0 && err == nil {
					return 0, ctx.Err()
				}
				if err != nil || input[0].Revents != unix.POLLIN {
					return 4, err
				}
			}
			if window != size() {
				// Retain typeahead across the return to canonical mode.
				_, err := p.reader.Peek(1)
				return 0, errors.Join(err, ctx.Err())
			}
			var key [1]byte
			_, err := source.Read(key[:])
			return key[0], errors.Join(err, ctx.Err())
		})
	}
}

func (p *TerminalPrompter) selectKeys(q Question, size func() unix.Winsize, enterMode func() error, read func(unix.Winsize) (byte, error)) (answer Answer, err error) {
	multi := q.Kind == QuestionMultipleChoice
	cursor := max(0, slices.IndexFunc(q.Options, func(o Option) bool { return !multi && (o.Selected || o.Value == q.Cancel) }))
	var feedback string
	outcome := "Cancelled. Nothing was written.\n"
	help := "↑↓ " + map[bool]string{true: "Space toggle "}[multi] + "Enter " + cmp.Or(q.action, "choose") + " Esc"
	for enter := q.Prompt + "\n\x1b[?1049h"; ; enter = "" {
		window := size()
		lines := []string{q.Prompt}
		var explanation string
		for i, o := range q.Options {
			marker := map[bool]string{true: "> ", false: "  "}[cursor == i]
			label := o.Label
			if multi {
				marker += map[bool]string{false: "[ ] ", true: "[x] "}[o.Selected]
				label = strings.TrimSuffix(label, " ("+o.explanation+")")
				if cursor == i {
					explanation = o.explanation
				}
			}
			lines = append(lines, marker+label)
		}
		frame := strings.Join(append(lines, explanation, feedback, help), "\n")
		cols := max(1, int(window.Col))
		rows := 0
		for line := range strings.SplitSeq(frame, "\n") {
			rows += max(1, (utf8.RuneCountInString(line)+cols-1)/cols)
		}
		if window.Col == 0 || rows > int(window.Row) {
			if enter == "" && !multi {
				for i := range q.Options {
					q.Options[i].Selected = i == cursor
				}
			}
			outcome = ""
			return Answer{}, nil // Ask continues in canonical mode with these defaults.
		}
		if enter != "" {
			if err := enterMode(); err != nil {
				return Answer{}, err
			}
			defer func() {
				if !answer.Cancelled && len(answer.Values) > 0 {
					outcome = "Selected " + strings.Join(answer.Values, ", ") + ".\n"
				}
				err = errors.Join(err, p.write("\x1b[?1049l"+outcome))
			}()
		}
		if err := p.write(enter + "\x1b[H\x1b[2J" + frame); err != nil {
			return Answer{}, err
		}
		key, err := read(window)
		for key == 0 && err == nil && window == size() {
			key, err = read(window)
		}
		if key == 27 && err == nil {
			if prefix, e := read(window); e == nil && (prefix == '[' || prefix == 'O') {
				key, err = read(window)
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
				if q.optionsFor != nil {
					copy(q.Options, q.optionsFor(q.defaults()))
				}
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
