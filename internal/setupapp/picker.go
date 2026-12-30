//go:build linux || darwin

package setupapp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

func (p *TerminalPrompter) enablePicker(reader io.Reader) {
	in, inTTY := reader.(*os.File)
	out, outTTY := p.writer.(*os.File)
	if !inTTY || !outTTY {
		return
	}
	fd, output := int(in.Fd()), int(out.Fd())
	if _, err := unix.IoctlGetTermios(output, readMode); err != nil {
		return
	}
	p.picker = func(ctx context.Context, q Question) (answer Answer, err error) {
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
		return p.selectKeys(q, output, func() (byte, error) {
			n, err := unix.Poll(input, 100)
			if err == unix.EINTR || n == 0 && err == nil {
				return 0, ctx.Err()
			}
			if err != nil || input[0].Revents != unix.POLLIN {
				return 0, io.EOF
			}
			var key [1]byte
			_, err = in.Read(key[:])
			return key[0], errors.Join(err, ctx.Err())
		})
	}
}

func (p *TerminalPrompter) selectKeys(q Question, fd int, read func() (byte, error)) (Answer, error) {
	multi := q.Kind == QuestionMultipleChoice
	cursor := max(0, slices.IndexFunc(q.Options, func(o Option) bool { return !multi && (o.Selected || o.Value == q.Cancel) }))
	help := "↑/↓ move   " + map[bool]string{true: "Space toggle   "}[multi] + "Enter " + cmp.Or(q.action, "choose") + "   Esc cancel"
	warning := ""
	width := func() int {
		if size, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ); err == nil && size.Col > 0 {
			return int(size.Col)
		}
		return 60
	}
	for {
		cols := width()
		lines := []string{q.Prompt}
		values := q.defaults()
		for i, o := range q.Options {
			marker := map[bool]string{true: "> ", false: "  "}[cursor == i]
			label, _, _ := strings.Cut(o.Label, " (detected, not pre-selected:")
			if multi {
				marker += map[bool]string{false: "[ ] ", true: "[x] "}[o.Selected]
				if o.Value == "antigravity" {
					label += " - skills use sharedSkills"
				}
			}
			lines = append(lines, marker+label)
		}
		frame := strings.Join(lines, "\n") + "\n" + warning + help
		// Wait at the prompt's top so a resize cannot invalidate a pending cursor-up.
		rows := strings.Count(frame, "\n")
		for line := range strings.SplitSeq(frame, "\n") {
			rows += max(0, utf8.RuneCountInString(line)-1) / cols
		}
		if err := p.write(fmt.Sprintf("\r\x1b[J%s\r\x1b[%dA", frame, rows)); err != nil {
			return Answer{}, err
		}
		key, err := read()
		for key == 0 && err == nil && cols == width() {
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
				warning = ""
			}
		case '\n', '\r':
			if multi && len(values) == 0 {
				warning = "Choose at least one agent.\n"
				continue
			}
			if !multi {
				values = []string{q.Options[cursor].Value}
			}
			return Answer{Values: values, Cancelled: values[0] == q.Cancel}, p.write(fmt.Sprintf("\x1b[%dB\r\n", rows))
		}
	}
}
