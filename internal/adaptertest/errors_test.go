package adaptertest

import (
	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

// These tests cover finding F5 (reviewer): Detect, fileExists, and
// dirExists converted every ReadFile/Stat failure into "absent," including
// permission and I/O errors that are not fs.ErrNotExist. Only a genuine
// missing-file error may read as absence; every other error must propagate.

// blockedSnapshot is a Snapshot whose ReadFile always returns a non-NotExist
// error, simulating a permission or I/O failure underneath the project
// tree.
type blockedSnapshot struct{ err error }

func (snapshot blockedSnapshot) ReadFile(path string) (adapter.ObservedFile, error) {
	return adapter.ObservedFile{}, snapshot.err
}
