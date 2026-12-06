//go:build darwin || linux

package producerconvert

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func restoreReceiptDirectory(root *os.Root, savedBase string) (err error) {
	// Anchor both single-component names to directories opened beneath root.
	checkout, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, checkout.Close()) }()
	claim, err := root.OpenFile(transactionPath, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	return renameReceiptNoReplace(int(claim.Fd()), savedBase, int(checkout.Fd()))
}
