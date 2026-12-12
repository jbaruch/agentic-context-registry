// Package lockpolicy keeps Git's treatment of .agents/registry.lock in line
// with the project's freshness policy.
//
// With freshness install every session start rewrites the lock, so it is
// runtime state and stays out of commits. With outdated or none the lock is
// the reviewed pin and has to be committable. The rule lives in
// .agents/.gitignore rather than .git/info/exclude because it has to reach
// every clone: the exclude file is private to one checkout, while a
// .gitignore beside the lock is committed with the project and outranks the
// root .gitignore for that one path without editing a line the user wrote.
package lockpolicy

import (
	"bytes"
	"errors"
	"strings"
)

const (
	// IgnorePath is the shared ignore file ACR already maintains for its
	// local receipt.
	IgnorePath = ".agents/.gitignore"
	// CommitRule re-includes the lock under a broader ignore such as
	// "/.agents/*". It can never re-include any other path.
	CommitRule = "!/registry.lock"

	ignoreRule = "/registry.lock"
	blockBegin = "# BEGIN ACR LOCK POLICY"
	blockEnd   = "# END ACR LOCK POLICY"
)

// Rewrite returns content with ACR's lock block stating the given decision.
// Bytes outside the block are preserved. A missing block is appended; an
// existing one is replaced where it stands. Marker lines that do not form
// exactly one block are refused, never guessed at.
func Rewrite(content []byte, ignore bool) ([]byte, error) {
	rule := CommitRule
	if ignore {
		rule = ignoreRule
	}
	block := []byte(blockBegin + "\n" + rule + "\n" + blockEnd + "\n")

	start, end, offset := -1, -1, 0
	for _, line := range bytes.SplitAfter(content, []byte("\n")) {
		switch strings.TrimRight(string(line), "\r\n") {
		case blockBegin:
			if start >= 0 {
				return nil, errMarkers
			}
			start = offset
		case blockEnd:
			if start < 0 || end >= 0 {
				return nil, errMarkers
			}
			end = offset + len(line)
		}
		offset += len(line)
	}
	if start >= 0 && end < 0 {
		return nil, errMarkers
	}
	if start < 0 {
		result := append([]byte(nil), content...)
		if len(result) != 0 && result[len(result)-1] != '\n' {
			result = append(result, '\n')
		}
		return append(result, block...), nil
	}
	result := append([]byte(nil), content[:start]...)
	result = append(result, block...)
	return append(result, content[end:]...), nil
}

var errMarkers = errors.New(IgnorePath + " has ACR LOCK POLICY marker lines that do not form one block; remove the stray \"" + blockBegin + "\" and \"" + blockEnd + "\" lines and run 'acr init'")
