package realizeapp

import "golang.org/x/sys/unix"

// Darwin exposes the directory's volume setting as _PC_CASE_SENSITIVE in sys/unistd.h.
func skillDirectoryFoldsCase(dir string) (bool, error) {
	const pcCaseSensitive = 11
	value, err := unix.Pathconf(dir, pcCaseSensitive)
	return value == 0, err
}
