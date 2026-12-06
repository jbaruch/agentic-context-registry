//go:build !windows

package producerconvert

import (
	"io/fs"
	"os"
	"syscall"
)

func openProducerFileNoFollow(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func preservesReceiptOwnership(original, staged fs.FileInfo) bool {
	// Ownership grants control regardless of mode. Group identity matters when
	// setgid selects it or a different group would change who gets which bits.
	mode := staged.Mode()
	perms := mode.Perm()
	preserveGroup := mode&fs.ModeSetgid != 0 || (perms>>3)&0o7 != perms&0o7
	before, beforeOK := original.Sys().(*syscall.Stat_t)
	after, afterOK := staged.Sys().(*syscall.Stat_t)
	return beforeOK && afterOK && before.Uid == after.Uid && (!preserveGroup || before.Gid == after.Gid)
}
