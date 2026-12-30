//go:build !darwin && !linux

package setupapp

func (*TerminalPrompter) enablePicker(any, string) {}
