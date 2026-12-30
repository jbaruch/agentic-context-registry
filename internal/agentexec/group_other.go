//go:build !unix

package agentexec

import (
	"context"
	"os/exec"
)

func ownGroup(_ context.Context, cmd *exec.Cmd) (*group, error) {
	return &group{stop: func() error { return cmd.Process.Kill() }, release: func() {}}, nil
}
