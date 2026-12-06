package adapter

import (
	"errors"
	"fmt"
	"os"
)

func openRegularFile(_ *os.Root, _ string) (snapshotFile, error) {
	return nil, fmt.Errorf("opening adapter snapshot files on Windows: %w", errors.ErrUnsupported)
}
