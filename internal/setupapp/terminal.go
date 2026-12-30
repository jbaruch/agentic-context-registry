package setupapp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// maxPromptAttempts bounds how many unparsable answers one question tolerates
// before it is cancelled, so a stream of noise cannot loop forever.
const maxPromptAttempts = 3

// TerminalPrompter reads answers from an injected reader and writes questions
// to an injected writer. It never touches os.Stdin, os.Stderr, or /dev/tty:
// the picker checks the supplied files for terminal support.
type TerminalPrompter struct {
	reader      *bufio.Reader
	writer      io.Writer
	interactive bool
	picker      func(context.Context, Question) (Answer, error)
}

// NewTerminalPrompter constructs a prompter over the supplied streams.
func NewTerminalPrompter(reader io.Reader, writer io.Writer, interactive bool) *TerminalPrompter {
	p := &TerminalPrompter{reader: bufio.NewReader(reader), writer: writer, interactive: interactive}
	p.enablePicker(reader, os.Getenv("TERM"))
	return p
}

// Interactive reports whether this prompter may ask anything at all.
func (prompter *TerminalPrompter) Interactive() bool {
	return prompter.interactive
}

// Ask writes one question to the diagnostic stream and reads one answer. A
// non-interactive prompter never reads: it cancels so the caller returns its
// typed refusal instead.
//
// End of input cancels before the line is parsed, whatever the line holds and
// whatever the question offers. A stream that ends mid-question is an operator
// who is not there, so a preselected default must not stand in for an answer
// nobody gave, and a partial line without its newline is not a submitted one.
func (prompter *TerminalPrompter) Ask(ctx context.Context, question Question) (Answer, error) {
	if !prompter.interactive {
		return Answer{Cancelled: true}, nil
	}
	if prompter.picker != nil {
		return prompter.picker(ctx, question)
	}
	return prompter.askTyped(ctx, question)
}

func (prompter *TerminalPrompter) askTyped(ctx context.Context, question Question) (Answer, error) {
	for attempt := 0; attempt < maxPromptAttempts; {
		if err := prompter.render(question); err != nil {
			return Answer{}, err
		}
		line, readErr := prompter.readLine(ctx)
		if ctx.Err() != nil || errors.Is(readErr, syscall.EIO) {
			return Answer{Cancelled: true}, prompter.write("\nCancelled. Nothing was written.\n")
		}
		if errors.Is(readErr, io.EOF) {
			return Answer{Cancelled: true}, nil
		}
		if readErr != nil {
			return Answer{}, diagnostic.WithAdvice(fmt.Errorf("read the answer to %q: %w", question.ID, readErr), "rerun with --non-interactive and pass the selection as flags")
		}
		answer, feedback := question.parse(line)
		if feedback == "" {
			return answer, nil
		}
		if strings.TrimSpace(line) != "" {
			attempt++
		}
		if err := prompter.write(feedback + " Try 1.\n"); err != nil {
			return Answer{}, err
		}
	}
	return Answer{Cancelled: true}, nil
}

func (prompter *TerminalPrompter) render(question Question) error {
	var builder strings.Builder
	builder.WriteString(question.Prompt)
	builder.WriteByte('\n')
	for index, option := range question.Options {
		builder.WriteString("  " + positionLabel(index) + ") " + option.Label)
		if option.Selected {
			builder.WriteString(" [selected]")
		}
		builder.WriteByte('\n')
	}
	// Arity comes from the question's kind and the Enter shortcut from its
	// defaults. They are independent: a single-choice question can carry a
	// preselected option, and a multiple-choice question can carry none.
	if question.Kind == QuestionMultipleChoice {
		builder.WriteString("Answer with numbers or names")
	} else {
		builder.WriteString("Answer with a number or a name")
	}
	if len(question.defaults()) != 0 {
		builder.WriteString(", or press Enter to accept the selection")
	}
	builder.WriteString(", or type cancel to stop: ")
	return prompter.write(builder.String())
}

func (prompter *TerminalPrompter) write(text string) error {
	if _, err := io.WriteString(prompter.writer, text); err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("write the setup question: %w", err), "verify stderr is writable and retry")
	}
	return nil
}

func positionLabel(index int) string {
	return strconv.Itoa(index + 1)
}

func (prompter *TerminalPrompter) confirmSkillEdits(ctx context.Context, edits []*skillPlan) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var prompt strings.Builder
	for _, p := range edits {
		prompt.WriteString(diagnostic.Textf("%s — %s\n", filepath.Join(p.base, p.path, "SKILL.md"), p.editSummary))
	}
	if len(edits) == 1 {
		prompt.WriteString("SKILL.md has your edits. Replace it with the new version? [y/N] ")
	} else {
		prompt.WriteString("These files have your edits. Replace all of them with the new version? [y/N] ")
	}
	if err := prompter.write(prompt.String()); err != nil {
		return false, err
	}

	line, err := prompter.readLine(ctx)
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return false, diagnostic.WithAdvice(fmt.Errorf("read skill replacement choice: %w", err), "check terminal input and retry, or pass --replace-edited to replace your edits")
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}

// readLine lets all typed questions return as soon as the command is cancelled.
func (prompter *TerminalPrompter) readLine(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	// A terminal read can block through SIGINT. Only the read may outlive a
	// cancelled command; it cannot apply a later answer.
	type reply struct {
		line string
		err  error
	}
	replies := make(chan reply, 1)
	go func() {
		line, err := prompter.reader.ReadString('\n')
		replies <- reply{line, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case response := <-replies:
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return response.line, response.err
	}
}
