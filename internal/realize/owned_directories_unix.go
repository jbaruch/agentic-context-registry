//go:build darwin || linux

package realize

import (
	"errors"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
)

// Open each parent without following symlinks. The callback checks and, when
// requested, removes the leaf relative to the same open parent descriptor.
func withOwnedDirectoryParent(root *os.Root, name string, use func(int, string) error) error {
	base, err := root.Open(".")
	if err != nil {
		return err
	}
	defer base.Close()
	fd := int(base.Fd())
	for component := range strings.SplitSeq(path.Dir(name), "/") {
		next, err := unix.Openat(fd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if fd != int(base.Fd()) {
			unix.Close(fd)
		}
		if err != nil {
			return err
		}
		fd = next
	}
	defer unix.Close(fd)
	return use(fd, path.Base(name))
}

func inspectOwnedDirectory(root *os.Root, name string) directoryIdentity {
	var identity directoryIdentity
	if err := withOwnedDirectoryParent(root, name, func(parent int, leaf string) error {
		identity = ownedDirectoryIdentity(parent, leaf)
		return nil
	}); err != nil {
		return directoryIdentity{}
	}
	return identity
}

func removeOwnedDirectory(root *os.Root, binding directoryBinding) error {
	err := withOwnedDirectoryParent(root, binding.Path, func(parent int, leaf string) error {
		if ownedDirectoryIdentity(parent, leaf) != binding.directoryIdentity {
			return nil
		}
		// AT_REMOVEDIR checks type and emptiness in the syscall. It cannot
		// check identity atomically with removal against a concurrent rename.
		return unix.Unlinkat(parent, leaf, unix.AT_REMOVEDIR)
	})
	if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return nil
	}
	return err
}
