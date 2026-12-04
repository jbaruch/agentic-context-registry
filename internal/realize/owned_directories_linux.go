package realize

import "golang.org/x/sys/unix"

func ownedDirectoryIdentity(parent int, leaf string) directoryIdentity {
	const required = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_BTIME
	var stat unix.Statx_t
	if err := unix.Statx(parent, leaf, unix.AT_SYMLINK_NOFOLLOW, required, &stat); err != nil || stat.Mask&required != required || stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return directoryIdentity{}
	}
	return directoryIdentity{Device: unix.Mkdev(stat.Dev_major, stat.Dev_minor), Inode: stat.Ino, BirthSeconds: stat.Btime.Sec, BirthNanos: stat.Btime.Nsec}
}
