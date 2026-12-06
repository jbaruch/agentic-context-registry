//go:build !darwin && !linux

package producerconvert

import (
	"errors"
	"os"
)

func restoreReceiptDirectory(_ *os.Root, _ string) error {
	return errors.ErrUnsupported
}
