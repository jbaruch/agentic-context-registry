package skillquality

import (
	"context"
	"errors"
	"io"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

type claudeRunner struct {
	executable string
	input      *cli.Invocation
}

func (r claudeRunner) run(ctx context.Context, prompt []byte) ([]byte, string, error) {
	args := agentexec.RestrictedClaudeArgs()
	if r.input != nil && r.input.SkillReviewModel != "" {
		args = append(args, "--model", r.input.SkillReviewModel)
	}
	return runNativeReview(ctx, r.input, "claude", r.executable, args, prompt, func(r io.Reader) ([]byte, string, error) {
		answer, model, err := agentexec.ReadClaude(r, errInvalidResponse, nil)
		if errors.Is(err, agentexec.ErrNativeFailure) {
			return nil, "", agentexec.ErrNativeFailure
		}
		return answer, model, err
	})
}
