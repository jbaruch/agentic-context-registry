package setupapp

import "golang.org/x/sys/unix"

func renameSkillExclusive(src int, from string, dst int, to string) error {
	return unix.RenameatxNp(src, from, dst, to, unix.RENAME_EXCL)
}

const readMode, writeMode = unix.TIOCGETA, unix.TIOCSETA
