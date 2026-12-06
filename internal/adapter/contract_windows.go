package adapter

import (
	"os"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func openRegularFile(root *os.Root, name string) (snapshotFile, error) {
	return realize.OpenWindowsSnapshotFile(root, name)
}
