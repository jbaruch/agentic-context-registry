package cli

import (
	"path/filepath"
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
	case CommandMigrate:
		args = append(args, in.Subcommand)
		fallthrough
	case CommandPublish:
		path = in.PublicationPath
	case CommandLint:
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
	if in.Command == CommandEval {
		flag("--skill", in.EvalSkill)
		flag("--runner", in.EvalRunner)
	}
	project, err := filepath.Abs(in.ProjectDirectory)
	if err != nil {
		return noProjectCommand
	}
	args = append(args, "--project", project)
	if in.Command == CommandLint {
		flag("--root", in.SkillPackageRoot)
		if in.SkillMaxLines > 0 {
			flag("--max-lines", strconv.Itoa(in.SkillMaxLines))
		}
	}
	if in.Command == CommandEval && in.EvalRepeats > 0 && (in.explicitDefaultRepeats || in.EvalRepeats != 3) {
		flag("--repeats", strconv.Itoa(in.EvalRepeats))
	}
	if in.Command == CommandMigrate && in.Subcommand == "tessl" {
		if in.NonInteractive {
			args = append(args, "--non-interactive")
		}
		if in.FreshnessExplicit {
			flag("--freshness", string(in.Freshness))
		}
		if in.VendorUnmapped {
			args = append(args, "--vendor-unmapped")
		}
		flag("--mapping-file", in.MappingFile)
		for _, mapping := range in.Mappings {
			flag("--map", mapping)
		}
		flag("--accept-reviewed-changes", in.AcceptReviewedChanges)
		if in.Finalize {
			args = append(args, "--finalize")
		}
	}
	if in.Command == CommandMigrate && in.Subcommand == "tessl-plugin" && in.ACROnly {
		args = append(args, "--acr-only")
		flag("--repository", in.Repository)
		flag("--package-version", in.PackageVersion)
		flag("--conversion-input", in.ConversionInput)
	}
	if (in.Command == CommandPublish || in.Command == CommandMigrate) && in.DryRun {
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
