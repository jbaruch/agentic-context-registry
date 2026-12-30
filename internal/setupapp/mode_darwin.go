package setupapp

import "golang.org/x/sys/unix"

const readMode, writeMode = unix.TIOCGETA, unix.TIOCSETA
