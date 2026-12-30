package agentexec

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"
)

const StreamLimit = 2 << 20

type Stream struct {
	*bufio.Scanner
	input   *io.LimitedReader
	invalid error
	Pending error // Unresolved native attempt failure.
}

func NewStream(reader io.Reader, invalid error) Stream {
	input := &io.LimitedReader{R: reader, N: StreamLimit + 1}
	lines := bufio.NewScanner(input)
	lines.Buffer(nil, StreamLimit)
	return Stream{Scanner: lines, input: input, invalid: invalid}
}

// RememberFailure keeps the diagnosis if the retry never finishes. A generic
// retry notice must not replace a specific reason for the failure.
func (s *Stream) RememberFailure(err error) {
	if s.Pending == nil || !errors.Is(err, ErrNativeFailure) || errors.Is(err, errUnsupportedModel) {
		s.Pending = err
	}
}

// Failed keeps a specific interim diagnosis when the terminal event only
// reports a generic failure. An account failure also outlives a turn limit,
// which would let the next call start. The terminal diagnostic is otherwise authoritative.
func (s Stream) Failed(err error) error {
	if s.Pending != nil && errors.Is(err, ErrNativeFailure) && !errors.Is(err, errUnsupportedModel) ||
		errors.Is(s.Pending, ErrAccount) && errors.Is(err, ErrPromptLimit) {
		return errors.Join(s.Pending, err)
	}
	return err
}

// Finish accepts a retried turn only after it supplies its own nonempty answer.
func (s Stream) Finish(done bool, answer string) error {
	if err := s.Err(); err != nil {
		return err
	}
	if s.Pending != nil && (!done || strings.TrimSpace(answer) == "") {
		return s.Pending
	}
	if !done {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (s Stream) Scan() bool {
	return s.Scanner.Scan() && s.input.N > 0
}

func (s Stream) Err() error {
	if s.input.N == 0 || errors.Is(s.Scanner.Err(), bufio.ErrTooLong) {
		return fmt.Errorf("%w: event stream too large", s.invalid)
	}
	if s.Scanner.Err() != nil {
		return fmt.Errorf("%w: could not read complete event stream", s.invalid)
	}
	return nil
}
