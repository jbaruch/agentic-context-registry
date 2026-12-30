//go:build !darwin && !linux

package setupapp

import "io"

func (*TerminalPrompter) enablePicker(io.Reader) {}
