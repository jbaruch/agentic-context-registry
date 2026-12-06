package dependency

import (
	"context"
	"errors"
	"os"
)

// WithPackageCache leaves caching disabled until Windows supports the
// archive cache's privacy and publication-lock requirements.
func WithPackageCache(ctx context.Context, _ *os.Root, _ bool) context.Context { return ctx }

func (*archiveCache) read(archiveKey) ([]byte, error)  { return nil, errors.ErrUnsupported }
func (*archiveCache) publish(archiveKey, []byte) error { return errors.ErrUnsupported }
