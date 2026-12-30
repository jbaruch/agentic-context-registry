//go:build linux || darwin

package setupapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

func (p *TerminalPrompter) enablePicker(reader io.Reader) {
	input, inTTY := reader.(*os.File)
	output, outTTY := p.writer.(*os.File)
	if inTTY && outTTY {
		if _, err := unix.IoctlGetTermios(int(output.Fd()), readMode); err == nil {
			p.picker = func(ctx context.Context, q Question) (Answer, error) { return p.pick(ctx, q, int(input.Fd())) }
		}
	}
}

func (p *TerminalPrompter) pick(ctx context.Context, q Question, fd int) (answer Answer, err error) {
	saved, err := unix.IoctlGetTermios(fd, readMode)
	if err != nil {
		return Answer{}, err
	}
	mode := *saved
	mode.Lflag &^= unix.ICANON | unix.ECHO | unix.ISIG
	mode.Cc[unix.VMIN], mode.Cc[unix.VTIME] = 0, 1
	if err = unix.IoctlSetTermios(fd, writeMode, &mode); err != nil {
		return Answer{}, err
	}
	defer func() { err = errors.Join(err, unix.IoctlSetTermios(fd, writeMode, saved)) }()
	// VTIME bounds a lone Escape and lets signal cancellation stop an idle read.
	return p.selectKeys(q, func() (byte, error) {
		var key [1]byte
		_, err := unix.Read(fd, key[:])
		return key[0], errors.Join(err, ctx.Err())
	})
}

func (p *TerminalPrompter) selectKeys(q Question, read func() (byte, error)) (Answer, error) {
	multi := q.Kind == QuestionMultipleChoice
	cursor := max(0, slices.IndexFunc(q.Options, func(o Option) bool { return !multi && (o.Selected || o.Value == q.Cancel) }))
	help := "↑/↓ move   Enter choose   Esc cancel"
	if multi {
		help = "↑/↓ move   Space toggle   Enter " + q.action + "   Esc cancel"
	} else if q.ID == "freshness" {
		help = "↑/↓ move   Enter save selection   Esc cancel"
	}
	redraw := q.Prompt + "\n"
	for {
		var lines []string
		values := q.defaults()
		for i, o := range q.Options {
			marker, label := "  ", o.Label
			if cursor == i {
				marker = "> "
			}
			if multi {
				marker += map[bool]string{false: "[ ] ", true: "[x] "}[o.Selected]
				label, _, _ = strings.Cut(label, " (detected, not pre-selected:")
				for _, conflict := range q.layout.Conflicts(setup.Union(values, []string{o.Value})) {
					if contains(conflict.Agents, o.Value) {
						label = o.Value + " - " + explain(conflict, q.layout.Contents).label
						break
					}
				}
			}
			for len(label) > 52 && strings.Contains(label[:52], " ") {
				at := strings.LastIndexByte(label[:52], ' ')
				lines = append(lines, marker+label[:at])
				marker, label = "      ", label[at+1:]
			}
			lines = append(lines, marker+label)
		}
		if err := p.write(redraw + strings.Join(lines, "\n") + "\n" + help + "\n"); err != nil {
			return Answer{}, err
		}
		redraw = fmt.Sprintf("\x1b[%dA\r\x1b[J", len(lines)+1)
		key, err := read()
		for key == 0 && err == nil {
			key, err = read()
		}
		if key == 27 && err == nil {
			key, err = read()
			if key == '[' || key == 'O' {
				key, err = read()
			} else {
				key = 27
			}
		}
		if err != nil {
			return Answer{}, err
		}
		switch key {
		case 3, 4, 27:
			return Answer{Cancelled: true}, nil
		case 'A':
			cursor = (cursor + len(q.Options) - 1) % len(q.Options)
		case 'B':
			cursor = (cursor + 1) % len(q.Options)
		case ' ':
			if multi {
				q.Options[cursor].Selected = !q.Options[cursor].Selected
			}
		case '\n', '\r':
			if !multi {
				choice := q.Options[cursor].Value
				return Answer{Values: []string{choice}, Cancelled: choice == q.Cancel}, nil
			}
			if len(values) > 0 {
				return Answer{Values: values}, nil
			}
			help = "Choose at least one agent, or Esc to cancel."
		}
	}
}
