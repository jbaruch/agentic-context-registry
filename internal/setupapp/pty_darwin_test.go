package setupapp

import (
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func unlockSlave(t *testing.T, master *os.File) string {
	t.Helper()
	var name [128]byte
	for _, cmd := range []uintptr{unix.TIOCPTYGRANT, unix.TIOCPTYUNLK, unix.TIOCPTYGNAME} {
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, master.Fd(), cmd, uintptr(unsafe.Pointer(&name))); errno != 0 {
			t.Fatalf("prepare PTY %x: %s", cmd, errno)
		}
	}
	return unix.ByteSliceToString(name[:])
}
