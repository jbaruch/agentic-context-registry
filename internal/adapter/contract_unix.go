//go:build !windows

package adapter

import (
	"os"
	"syscall"
)

func openRegularFile(root *os.Root, path string) (snapshotFile, error) {
	return root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}
