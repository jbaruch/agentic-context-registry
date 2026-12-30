package skillquality

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

type skillRow struct {
	Path    string      `json:"path"`
	Result  any         `json:"result,omitempty"`
	Error   *skillError `json:"error,omitempty"`
	details string
}

type skillError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func newSkillRow(path string, result cli.Result, err error) skillRow {
	row := skillRow{Path: path, Result: result.Value, details: result.Message}
	if err != nil {
		code := "operation_failed"
		var issue *cli.Error
		if errors.As(err, &issue) {
			code = issue.Code
		}
		row.Error = &skillError{Code: code, Message: err.Error()}
	}
	return row
}

func (app application) executeProject(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	dir, err := filepath.Abs(invocation.ProjectDirectory)
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return cli.Result{}, discoveryError(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return cli.Result{}, discoveryError(err)
	}
	defer root.Close()
	paths, err := projectSkills(root)
	if err != nil {
		var decode *manifest.DecodeError
		if errors.As(err, &decode) {
			var retry diagnostic.CommandLine
			if invocation.Command == cli.CommandReview {
				retry = diagnostic.CommandLine(cli.RecoveryCommand(ctx, cli.CommandReview, nil))
			} else {
				retry = invocation.AuthorCommand()
			}
			return cli.Result{}, cli.Error{ExitCode: cli.ExitOperational, Code: "skill_discovery_failed", Cause: err, Actionable: true}.WithMessage("Cannot read skills from %s. YAML error: %s\nFix the manifest, then run %s", filepath.Join(invocation.ProjectDirectory, manifest.Filename), decode.Err, retry)
		}
		return cli.Result{}, discoveryError(err)
	}

	if invocation.Command == cli.CommandReview && len(paths) > cli.MaxProjectReviewSkills {
		return cli.Result{}, refusal(cli.ExitOperational, "skill_review_failed",
			fmt.Sprintf("found %d skills (review limit %d); pass a skill path", len(paths), cli.MaxProjectReviewSkills), nil)
	}

	original := invocation
	invocation.ProjectDirectory = dir
	rows := make([]skillRow, 0, len(paths))
	failed := false
	var stopped error
	var missing error
	onlyReadOrLookupFailures := true
	for i, skill := range paths {
		invocation.SkillPath = skill
		var result cli.Result
		var err error
		if ctx.Err() != nil {
			err = cli.Error{ExitCode: cli.ExitOperational, Code: "skill_operation_cancelled", Cause: ctx.Err(), Actionable: true}.WithMessage("not processed after interruption\nrerun to process this skill")
		} else {
			result, err = app.executeSkill(ctx, invocation, root, i+1, len(paths), stopped)
			// A timeout or tool attempt can belong to one skill. Anything else that
			// makes the runner unavailable would repeat for every skill.
			if errors.Is(err, errExecutableUnavailable) {
				stopped = err
			} else if issue, ok := errors.AsType[*cli.Error](err); stopped == nil && ok && issue.Code == "review_runner_unavailable" &&
				!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errCodexActivity) {
				stopped = refusal(cli.ExitOperational, "review_runner_unavailable", "not reviewed because the selected runner failed for "+cli.DiagnosticToken(skill), nil)
			}
		}
		row := newSkillRow(skill, result, err)
		if errors.Is(err, errExecutableUnavailable) {
			missing = err
		} else if row.Error == nil || row.Error.Code != "skill_read_failed" {
			onlyReadOrLookupFailures = false
		}
		rows = append(rows, row)
		failed = failed || err != nil
	}
	result := cli.Result{Message: renderSkillRows(rows), Value: struct {
		Skills []skillRow `json:"skills"`
	}{rows}}
	if missing != nil && onlyReadOrLookupFailures && ctx.Err() == nil {
		var repairs strings.Builder
		for _, row := range rows {
			if row.Error != nil && row.Error.Code == "skill_read_failed" {
				fmt.Fprintln(&repairs, row.Error.Message)
			} else {
				fmt.Fprintf(&repairs, "%s: not reviewed\n", diagnostic.Escape(row.Path))
			}
		}
		result.Message = repairs.String()
		return result, refusal(cli.ExitOperational, "skill_review_failed", fmt.Sprintf("0 of %d skills reviewed. %s, then retry: %s", len(rows), missing, cli.RecoveryCommand(ctx, cli.CommandReview, nil)), nil)
	}
	if !failed {
		return result, nil
	}
	if invocation.Command == cli.CommandLint {
		return result, refusal(cli.ExitOperational, "skill_lint_failed", "correct the reported skill lint errors and rerun "+string(original.AuthorCommand()), nil)
	}
	retry := "address the reported skill review errors, then retry: " + cli.RecoveryCommand(ctx, cli.CommandReview, nil)
	return result, refusal(cli.ExitOperational, "skill_review_failed", retry, nil)
}

func discoveryError(err error) error {
	return cli.Error{ExitCode: cli.ExitOperational, Code: "skill_discovery_failed", Cause: err, Actionable: true}.WithMessage("cannot discover project skills (%s)\ncheck project access and fix agent-plugin.yaml if present", cli.DiagnosticToken(err.Error()))
}

func projectSkills(root *os.Root) ([]string, error) {
	var paths []string
	if _, err := root.Lstat(manifest.Filename); err == nil {
		dirs, err := manifest.LoadSkillPaths(root)
		if err != nil {
			return nil, err
		}
		for _, dir := range dirs {
			paths = append(paths, path.Join(dir, "SKILL.md"))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	} else {
		err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() && name != "." && skipSkillDirectory(entry.Name()) {
				return fs.SkipDir
			}
			if !entry.IsDir() && entry.Name() == "SKILL.md" {
				paths = append(paths, name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

func skipSkillDirectory(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	switch name {
	case "node_modules", "vendor", "build", "dist":
		return true
	}
	return false
}

func renderSkillRows(rows []skillRow) string {
	var findings, checked int
	for _, row := range rows {
		if lint, ok := row.Result.(lintResult); ok {
			checked++
			findings += len(lint.Findings)
		}
	}
	if findings > 0 {
		var lines strings.Builder
		fmt.Fprintf(&lines, "Total findings: %d. Skills checked: %d.\n", findings, checked)
		for _, row := range rows {
			if row.details != "" {
				fmt.Fprintf(&lines, "%s\n%s\n", cli.DiagnosticToken(row.Path), row.details)
			} else if row.Error != nil {
				if row.Error.Code != "skill_read_failed" {
					fmt.Fprintf(&lines, "%s\n", cli.DiagnosticToken(row.Path))
				}
				fmt.Fprintf(&lines, "%s: %s\n", row.Error.Code, row.Error.Message)
			} else {
				fmt.Fprintf(&lines, "%s: ok\n", cli.DiagnosticToken(row.Path))
			}
		}
		return strings.TrimSpace(lines.String())
	}
	if len(rows) == 0 {
		return "No project skills found."
	}
	var output strings.Builder
	table := tabwriter.NewWriter(&output, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "SKILL\tSTATUS")
	for _, row := range rows {
		status := "ok"
		switch {
		case row.Error != nil:
			status = row.Error.Code
		default:
			if review, ok := row.Result.(reviewResult); ok {
				status = "unscored"
				if review.Total != nil {
					status = fmt.Sprintf("%d/%d", *review.Total, review.MaxTotal)
				}
			}
		}
		fmt.Fprintf(table, "%s\t%s\n", cli.DiagnosticToken(row.Path), status)
	}
	// A strings.Builder never returns a write error.
	_ = table.Flush()
	for _, row := range rows {
		if row.details != "" || row.Error != nil {
			fmt.Fprintf(&output, "\n%s\n", cli.DiagnosticToken(row.Path))
			if row.details != "" {
				fmt.Fprintln(&output, row.details)
			} else {
				fmt.Fprintln(&output, row.Error.Message)
			}
		}
	}
	return strings.TrimSuffix(output.String(), "\n")
}
