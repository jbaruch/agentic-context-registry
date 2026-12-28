package cli

import (
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// DiagnosticToken renders untrusted data as a bounded, quoted display token.
func DiagnosticToken(value string) string { return diagnostic.Token(value) }

// AuthorCommand renders a retry from the parsed target and applicable flags.
// Callers correcting a selection edit a copy of the invocation first.
func (in Invocation) AuthorCommand() diagnostic.CommandLine {
	args := []string{"acr", string(in.Command)}
	path := in.ValidationPath
	switch in.Command {
	case CommandPublish:
		path = in.PublicationPath
	case CommandLint, CommandReview:
		path = in.SkillPath
	}
	if path != "" && !strings.HasPrefix(path, "-") {
		args = append(args, path)
	}
	flag := func(name, value string) {
		if value == "" {
			return
		}
		if strings.HasPrefix(value, "-") {
			args = append(args, name+"="+value)
		} else {
			args = append(args, name, value)
		}
	}
	switch in.Command {
	case CommandReview:
		flag("--runner", in.SkillReviewRunner)
	case CommandEval:
		flag("--skill", in.EvalSkill)
		flag("--runner", in.EvalRunner)
	}
	if in.explicitDefaultProject || in.ProjectDirectory != "." {
		flag("--project", in.ProjectDirectory)
	}
	if in.Command == CommandLint {
		flag("--root", in.SkillPackageRoot)
		if in.SkillMaxLines > 0 {
			flag("--max-lines", strconv.Itoa(in.SkillMaxLines))
		}
	}
	if in.Command == CommandEval && in.EvalRepeats > 0 && (in.explicitDefaultRepeats || in.EvalRepeats != 3) {
		flag("--repeats", strconv.Itoa(in.EvalRepeats))
	}
	if in.Command == CommandPublish && in.DryRun {
		args = append(args, "--dry-run")
	}
	if in.Output == OutputJSON {
		args = append(args, "--json")
	}
	if strings.HasPrefix(path, "-") {
		args = append(args, "--", path)
	}
	return diagnostic.ShellCommand(args...)
}
