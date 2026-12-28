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
			cmd := "acr " + string(invocation.Command) + " --project " + cli.PathArgument(invocation.ProjectDirectory)
			if invocation.Command == cli.CommandReview {
				cmd = reviewCommand(invocation)
			}
			return cli.Result{}, cli.Error{ExitCode: cli.ExitOperational, Code: "skill_discovery_failed", Cause: err, Actionable: true}.WithMessage("Cannot read skills from %s. YAML error: %s\nFix the manifest, then run %s.", filepath.Join(invocation.ProjectDirectory, manifest.Filename), decode.Err, cmd)
		}
		return cli.Result{}, discoveryError(err)
	}

	original := invocation
	invocation.ProjectDirectory = dir
	rows := make([]skillRow, 0, len(paths))
	failed := false
	missingRunner := 0
	for i, skill := range paths {
		invocation.SkillPath = skill
		var result cli.Result
		var err error
		if ctx.Err() != nil {
			err = cli.Error{ExitCode: cli.ExitOperational, Code: "skill_operation_cancelled", Cause: ctx.Err(), Actionable: true}.WithMessage("not processed after interruption\nrerun to process this skill")
		} else {
			result, err = app.executeSkill(ctx, invocation, root, i+1, len(paths))
		}
		if errors.Is(err, missingClaude) {
			missingRunner++
		}
		rows = append(rows, newSkillRow(skill, result, err))
		failed = failed || err != nil
	}
	result := cli.Result{Message: renderSkillRows(rows), Value: struct {
		Skills []skillRow `json:"skills"`
	}{rows}}
	if missingRunner > 0 && missingRunner == len(rows) {
		result.Message = ""
		return result, refusal(cli.ExitOperational, "skill_review_failed", fmt.Sprintf("Claude Code is unavailable. 0 of %d skills reviewed. Install Claude Code and make claude available on PATH, then run %s.", len(rows), reviewCommand(original)), nil)
	}
	if !failed {
		return result, nil
	}
	if invocation.Command == cli.CommandLint {
		return result, refusal(cli.ExitOperational, "skill_lint_failed", "correct the reported skill lint errors and rerun acr lint", nil)
	}
	return result, refusal(cli.ExitOperational, "skill_review_failed", "address the reported skill review errors and rerun acr review with an explicit runner", nil)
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
	var findings int
	for _, row := range rows {
		if lint, ok := row.Result.(lintResult); ok {
			findings += len(lint.Findings)
		}
	}
	if findings > 0 {
		var lines strings.Builder
		fmt.Fprintf(&lines, "Total findings: %d. Skills checked: %d.\n", findings, len(rows))
		for _, row := range rows {
			if row.details != "" {
				fmt.Fprintf(&lines, "%s\n%s\n", cli.DiagnosticToken(row.Path), row.details)
			} else if row.Error != nil {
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
