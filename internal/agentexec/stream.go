package agentexec

import (
	"bufio"
	"errors"
	"fmt"
	"io"
)

const StreamLimit = 2 << 20

type Stream struct {
	*bufio.Scanner
	input   *io.LimitedReader
	invalid error
}

func NewStream(reader io.Reader, invalid error) Stream {
	input := &io.LimitedReader{R: reader, N: StreamLimit + 1}
	lines := bufio.NewScanner(input)
	lines.Buffer(nil, StreamLimit)
	return Stream{lines, input, invalid}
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

func (s Stream) Empty() bool { return s.input.N == StreamLimit+1 }
