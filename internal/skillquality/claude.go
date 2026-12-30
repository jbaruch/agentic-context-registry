package skillquality

import (
	"context"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"io"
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
		return agentexec.ReadRestrictedClaude(r, errInvalidResponse)
	})
}
