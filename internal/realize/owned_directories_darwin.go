package realize

import "golang.org/x/sys/unix"

func ownedDirectoryIdentity(parent int, leaf string) directoryIdentity {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent, leaf, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		return directoryIdentity{}
	}
	return directoryIdentity{Device: uint64(stat.Dev), Inode: stat.Ino, BirthSeconds: stat.Btim.Sec, BirthNanos: uint32(stat.Btim.Nsec)}
}
