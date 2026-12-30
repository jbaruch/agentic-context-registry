//go:build !darwin && !linux

package setupapp

import "errors"

func renameSkillExclusive(int, string, int, string) error { return errors.ErrUnsupported }

func (*TerminalPrompter) enablePicker(any, string) {}
