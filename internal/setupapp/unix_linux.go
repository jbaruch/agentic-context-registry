package setupapp

import "golang.org/x/sys/unix"

func renameSkillExclusive(src int, from string, dst int, to string) error {
	return unix.Renameat2(src, from, dst, to, unix.RENAME_NOREPLACE)
}

const readMode, writeMode = unix.TCGETS, unix.TCSETS
