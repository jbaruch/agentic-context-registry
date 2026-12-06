package producerconvert

import (
	"errors"
	"fmt"
	"os"
)

func runGitIgnoreQuery(root *os.Root, args ...string) ([]byte, error) {
	return runGitIgnoreQueryWithEnv(root, nil, args...)
}

func runGitIgnoreQueryWithEnv(_ *os.Root, _ []string, _ ...string) ([]byte, error) {
	return nil, fmt.Errorf("producer Git ignore queries on Windows: %w", errors.ErrUnsupported)
}

func openGitIgnoreSource(_ *os.Root, _ string) (*os.File, error) {
	return nil, fmt.Errorf("opening producer Git ignore sources on Windows: %w", errors.ErrUnsupported)
}
