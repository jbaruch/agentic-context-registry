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

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

func (p *TerminalPrompter) enablePicker(reader any, term string) {
	in, _ := reader.(*os.File)
	out, _ := p.writer.(*os.File)
	if !p.interactive || in == nil || out == nil || term == "dumb" {
		return
	}
	p.ask = func(ctx context.Context, q Question) (answer Answer, err error) {
		largest := q.frame(-1, "")
		window := func() unix.Winsize {
			w, err := unix.IoctlGetWinsize(int(out.Fd()), unix.TIOCGWINSZ)
			if err != nil || w.Col == 0 {
				return unix.Winsize{}
			}
			cols, rows := int(w.Col), 0
			for line := range strings.SplitSeq(largest, "\n") {
				rows += max(1, (utf8.RuneCountInString(line)+cols-1)/cols)
			}
			if rows > int(w.Row) {
				w.Row = 0
			}
			return *w
		}
		if window().Row == 0 {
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
		if err := unix.IoctlSetTermios(fd, writeMode, &mode); err != nil {
			return Answer{}, err
		}
		defer func() {
			if restore := unix.IoctlSetTermios(fd, writeMode, saved); !answer.Cancelled || restore != unix.EIO && restore != unix.ENXIO {
				err = errors.Join(err, restore)
			}
		}()
		input := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		return p.selectKeys(q, window, func() (byte, error) {
			if p.reader.Buffered() == 0 {
				n, err := unix.Poll(input, 100)
				if err == unix.EINTR || n == 0 && err == nil {
					return 0, ctx.Err()
				}
				if err != nil || input[0].Revents != unix.POLLIN {
					return 4, err
				}
			}
			key, err := p.reader.ReadByte()
			return key, errors.Join(err, ctx.Err())
		})
	}
}

// A negative cursor measures the largest frame before any key is read.
func (q Question) frame(cursor int, feedback string) string {
	multi := q.Kind == QuestionMultipleChoice
	explanation := q.longestConflict
	if cursor >= 0 {
		explanation = q.Options[cursor].explanation
	} else if q.optionsFor != nil {
		q.Options = q.optionsFor(nil) // Withheld agents have their longest labels when unchecked.
		_, feedback = q.parse("")
	}
	lines := []string{q.Prompt}
	for i, o := range q.Options {
		marker := map[bool]string{true: "> ", false: "  "}[cursor == i]
		if multi {
			marker += map[bool]string{false: "[ ] ", true: "[x] "}[o.Selected]
		}
		lines = append(lines, marker+strings.TrimSuffix(o.Label, " ("+o.explanation+")"))
	}
	help := "↑↓ " + map[bool]string{true: "Space toggle "}[multi] + "Enter " + cmp.Or(q.action, "choose") + " Esc"
	return strings.Join(append(lines, explanation, feedback, help), "\n")
}

func (p *TerminalPrompter) selectKeys(q Question, size func() unix.Winsize, read func() (byte, error)) (answer Answer, err error) {
	multi := q.Kind == QuestionMultipleChoice
	cursor := max(0, slices.IndexFunc(q.Options, func(o Option) bool { return !multi && (o.Selected || o.Value == q.Cancel) }))
	var feedback string
	var outcome string
	defer func() {
		// The command reports cancellation once, even if the terminal has gone away.
		restore := p.write("\x1b[?1049l" + outcome)
		if !answer.Cancelled || !errors.Is(restore, unix.EIO) && !errors.Is(restore, unix.ENXIO) {
			err = errors.Join(err, restore)
		}
	}()
	for enter := q.Prompt + "\n\x1b[?1049h"; ; enter = "" {
		window := size()
		const hint = "Enlarge window"
		frame := hint[:min(int(window.Col), len(hint))]
		if window.Row > 0 {
			frame = q.frame(cursor, feedback)
		}
		if err := p.write(enter + "\x1b[H\x1b[2J" + frame); err != nil {
			return Answer{}, err
		}
		key, err := read()
		for key == 0 && err == nil && window == size() {
			key, err = read()
		}
		active := window.Row > 0 && window == size()
		if key == 27 && err == nil && active {
			var prefix byte
			if prefix, err = read(); err == nil && (prefix == '[' || prefix == 'O') {
				key, err = read()
			}
		}
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, unix.EIO) && !errors.Is(err, unix.ENXIO) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return Answer{}, diagnostic.WithAdvice(fmt.Errorf("read the answer to %q: %w", q.ID, err), "rerun with --non-interactive and pass the selection as flags")
		}
		if err != nil || key == 3 || key == 4 || (active && key == 27) {
			return Answer{Cancelled: true}, nil
		}
		if !active {
			continue
		}
		switch key {
		case 'A', 'B':
			cursor = (cursor + len(q.Options) + map[byte]int{'A': -1, 'B': 1}[key]) % len(q.Options)
		case ' ':
			if multi {
				q.Options[cursor].Selected = !q.Options[cursor].Selected
				if q.optionsFor != nil {
					q.Options = q.optionsFor(q.defaults())
				}
				feedback = ""
			}
		case '\n', '\r':
			selected := q.Options[cursor].Value
			answer = Answer{Values: []string{selected}, Cancelled: selected == q.Cancel}
			if multi {
				answer, feedback = q.parse("")
				if feedback != "" {
					continue
				}
			}
			if !answer.Cancelled {
				outcome = "Selected " + strings.Join(answer.Values, ", ") + ".\n"
			}
			return answer, nil
		}
	}
}
