package publish

import (
	"context"
	"errors"
	"fmt"
)

func runGit(ctx context.Context, _ string, _ ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("running publication Git queries on Windows: %w", errors.ErrUnsupported)
}
