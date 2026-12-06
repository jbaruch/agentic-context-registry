package dependency

import (
	"errors"
	"fmt"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func changeLocalAuthorizationWith(_, _ string, _ *localAuthorization, _ func() error, _ func(*localAuthorizationDirectory, string, []byte) error) error {
	return &LocalSourceError{
		Code: cli.CodeLocalAuthorizationUnwritable,
		Err:  fmt.Errorf("changing local authorization on Windows: %w", errors.ErrUnsupported),
	}
}
