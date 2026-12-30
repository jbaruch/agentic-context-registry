//go:build !darwin && !linux

package eval

import (
	"context"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func runCheckout(context.Context, cli.Invocation, string, string) (cli.Result, error) {
	return cli.Result{}, failure("eval_runner_unavailable", "Run native evals on macOS or Linux.")
}
