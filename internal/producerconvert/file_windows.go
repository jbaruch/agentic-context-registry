package producerconvert

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

func openProducerFileNoFollow(_ *os.Root, _ string) (*os.File, error) {
	return nil, fmt.Errorf("opening producer files on Windows: %w", errors.ErrUnsupported)
}

// The Unix ownership check cannot establish Windows receipt ownership.
func preservesReceiptOwnership(_, _ fs.FileInfo) bool { return false }
