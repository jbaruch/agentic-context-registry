package cli

import (
	"errors"
	"testing"
)

func TestEvalUsage(t *testing.T) {
	for _, args := range [][]string{{"--repeats", "2"}, {"--repeats=6"}, {"--run"}, {"--run=false"}, {"--skill"}, {"--runner", ""}, {"--repeats", "3.5"}, {"a", "b"}, {"--max-lines", "20"}} {
		_, _, err := parseInvocation(CommandEval, args)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.ExitCode != ExitUsage {
			t.Errorf("%v: want usage error, got %v", args, err)
		}
	}
	invocation, _, err := parseInvocation(CommandEval, []string{"--json"})
	if err != nil || invocation.ValidationPath != "." || invocation.EvalRepeats != 3 || invocation.Output != OutputJSON {
		t.Fatalf("defaults = %+v %v", invocation, err)
	}
}
