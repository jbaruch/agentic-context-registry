package dependency

import (
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

func cacheAccessIsPrivate(file *os.File) bool {
	defer runtime.KeepAlive(file)
	fd := file.Fd()
	var volume syscall.Statfs_t
	err := syscall.Fstatfs(int(fd), &volume)
	if !volumeEnforcesOwnership(volume.Flags, err) {
		return false
	}

	// Darwin ACLs can grant access beyond Unix mode bits. fstat64_extended
	// returns a kauth_filesec header followed by any ACL entries (sys/kauth.h).
	// Accept only a complete header explicitly reporting no entries.
	const fileSecMagic = 0x012cc16d
	const noACL = ^uint32(0)
	var security struct {
		magic        uint32
		owner, group [16]byte
		count, flags uint32
	}
	var stat syscall.Stat_t
	size := unsafe.Sizeof(security)
	_, _, errno := syscall.Syscall6(syscall.SYS_FSTAT64_EXTENDED, fd,
		uintptr(unsafe.Pointer(&stat)), uintptr(unsafe.Pointer(&security)), uintptr(unsafe.Pointer(&size)), 0, 0)
	return errno == 0 && size == unsafe.Sizeof(security) && security.magic == fileSecMagic &&
		(security.count == noACL || security.count == 0)
}

func volumeEnforcesOwnership(flags uint32, err error) bool {
	// Darwin's sys/mount.h defines MNT_IGNORE_OWNERSHIP. On these volumes
	// the reported UID does not establish ownership of the object.
	const mntIgnoreOwnership = 0x00200000
	return err == nil && flags&mntIgnoreOwnership == 0
}
