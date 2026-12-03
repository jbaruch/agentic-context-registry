package producerconvert

import "golang.org/x/sys/unix"

func renameReceiptNoReplace(fromFD int, savedBase string, toFD int) error {
	return unix.RenameatxNp(fromFD, savedBase, toFD, ReceiptPath, unix.RENAME_EXCL)
}
