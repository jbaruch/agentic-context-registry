package skillquality

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/skillfrontmatter"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
)

type finding struct {
	Level  string `json:"level"`
	Code   string `json:"code"`
	Detail string `json:"detail"`
	Line   int    `json:"line"`
}

type lintResult struct {
	Findings []finding `json:"findings"`
	Lines    *int      `json:"lines"`
}

func lintSkill(invocation cli.Invocation, scoped, project *os.Root) (cli.Result, error) {
	path := filepath.Join(invocation.ProjectDirectory, filepath.FromSlash(invocation.SkillPath))
	var err error
	if scoped == nil {
		path, err = skillFile(invocation.ProjectDirectory, invocation.SkillPath)
		if err != nil {
			return cli.Result{}, skillReadError(invocation.SkillPath, err)
		}
	}
	base := filepath.Dir(path)
	if invocation.SkillPackageRoot != "" {
		base, err = filepath.EvalSymlinks(projectPath(invocation.ProjectDirectory, invocation.SkillPackageRoot))
		if err == nil {
			base, err = filepath.Abs(base)
		}
		if err != nil {
			return cli.Result{}, inspectionRootError(invocation.SkillPackageRoot, err)
		}
	}
	rel, err := filepath.Rel(base, path)
	if err != nil || !filepath.IsLocal(rel) {
		return cli.Result{}, refusal(cli.ExitUsage, "usage", "--root must contain the supplied SKILL.md", err)
	}
	root := scoped
	if root == nil || invocation.SkillPackageRoot != "" {
		root, err = os.OpenRoot(base)
		if err != nil {
			return cli.Result{}, inspectionRootError(invocation.SkillPackageRoot, err)
		}
		defer root.Close()
	}
	readRoot, readPath := root, rel
	if scoped != nil {
		readRoot, readPath = scoped, "SKILL.md"
	}
	data, err := readSkill(readRoot, readPath)
	if err != nil {
		return cli.Result{}, skillReadError(invocation.SkillPath, err)
	}
	if invocation.SkillPackageRoot != "" {
		project = root
	} else if project == nil {
		dir, err := filepath.Abs(invocation.ProjectDirectory)
		if err == nil {
			project, err = os.OpenRoot(dir)
		}
		if err != nil {
			return cli.Result{}, inspectionRootError(invocation.ProjectDirectory, err)
		}
		defer project.Close()
	}
	out := lint(data, root, project, filepath.Dir(rel), filepath.Base(filepath.Dir(path)), invocation.SkillMaxLines)
	var message strings.Builder
	failed := false
	skillDir := filepath.Dir(path)
	checked := fmt.Sprintf(checkedLocations, skillDir, project.Name())
	for _, issue := range out.Findings {
		detail := cli.DiagnosticToken(issue.Detail)
		if issue.Code == "description" {
			detail = issue.Detail
		}
		// Quote each location separately so a long path cannot hide the next one.
		if target, ok := strings.CutSuffix(issue.Detail, checked); ok && issue.Code == "missing_reference" {
			detail = cli.DiagnosticToken(target) + fmt.Sprintf(checkedLocations, cli.DiagnosticToken(skillDir), cli.DiagnosticToken(project.Name()))
		}
		fmt.Fprintf(&message, "line %d [%s] %s: %s\n", issue.Line, issue.Level, issue.Code, detail)
		failed = failed || issue.Level == "error"
	}
	result := cli.Result{Value: out, Message: strings.TrimSuffix(message.String(), "\n")}
	if failed {
		message := "correct the reported skill lint errors"
		if scoped == nil {
			message += " and rerun " + string(invocation.AuthorCommand())
		}
		return result, refusal(cli.ExitOperational, "skill_lint_failed", message, nil)
	}
	return result, nil
}

func inspectionRootError(path string, err error) error {
	return adviceRefusal(cli.ExitOperational, "skill_root_failed",
		fmt.Sprintf("cannot open inspection root %s", cli.DiagnosticToken(path)), "supply an accessible package directory with --root", err)
}

func splitLines(data string) []string {
	if data == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(data, "\n"), "\n")
}

func normalizedLines(data []byte) []string {
	return splitLines(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(data)))
}

func lint(data []byte, root, packageRoot *os.Root, folder, name string, maxLines int) lintResult {
	result := lintResult{Findings: []finding{}}
	add := func(level, code, detail string, line int) {
		result.Findings = append(result.Findings, finding{level, code, detail, line})
	}
	lines := normalizedLines(data)
	count := len(lines)
	result.Lines = &count
	fields, end, err := skillfrontmatter.Parse(lines)
	if err != nil {
		add("error", "frontmatter", err.Error(), 1)
	} else {
		skillfrontmatter.CheckFields(fields, name, add)
	}
	if maxLines > 0 && count > maxLines {
		add("error", "line_limit", fmt.Sprintf("%d lines exceeds configured limit %d", count, maxLines), 1)
	}
	if err != nil {
		return result
	}
	body := []byte(strings.Join(lines[end+1:], "\n"))
	document := parser.New().Parse(body)
	// Goldmark keeps source offsets for link destinations and code spans.
	// Build the index once so a document with many links stays linear.
	lineAt := make([]int, len(body)+1)
	line := end + 2
	for i, b := range body {
		lineAt[i] = line
		if b == '\n' {
			line++
		}
	}
	lineAt[len(body)] = line
	// The visitor always returns nil and cannot cause a walk error.
	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Image:
			return ast.WalkSkipChildren, nil
		case *ast.Link:
			if n.Reference == nil {
				if target, ok := localLink(n.Destination.Value(body)); ok {
					checkPath(root, nil, folder, target, "reference", lineAt[n.Destination.Index().Start], add)
				}
			}
			// A path-shaped label describes the destination, not a second file.
			return ast.WalkSkipChildren, nil
		case *ast.CodeSpan:
			target := n.Value.Str(body)
			if inlineFile.MatchString(target) && fs.ValidPath(strings.TrimPrefix(target, "./")) &&
				!slices.Contains(strings.Split(target, "/"), "...") {
				checkPath(root, packageRoot, folder, target, "reference", lineAt[n.Pos()], add)
			}
		}
		return ast.WalkContinue, nil
	})
	if field, ok := fields["script"]; ok {
		value, isString := skillfrontmatter.String(field)
		if !isString || strings.TrimSpace(value) == "" || !relativePath(value) {
			add("error", "script", "expected a relative script path", field.Line+1)
		} else {
			checkPath(root, nil, folder, value, "script", field.Line+1, add)
		}
	}
	return result
}

var scheme = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)
var percentEscape = regexp.MustCompile(`%[0-9a-fA-F]{2}|%`)

// Match literal file names only. Commands, patterns and placeholders are examples.
var inlineFile = regexp.MustCompile(`^(\./)?(scripts|references)/[\pL\pN_./+@-]+$`)

func relativePath(path string) bool {
	return !strings.ContainsAny(path, "\\\x00\r\n") && !strings.HasPrefix(path, "/") && !scheme.MatchString(path)
}

func localLink(destination string) (string, bool) {
	if !relativePath(destination) {
		return "", false
	}
	if i := strings.IndexAny(destination, "?#"); i >= 0 {
		destination = destination[:i]
	}
	// Decode URL escapes without treating a literal percent as an invalid link.
	escaped := percentEscape.ReplaceAllStringFunc(destination, func(match string) string {
		if match == "%" {
			return "%25"
		}
		return match
	})
	decoded, err := url.PathUnescape(escaped)
	return decoded, err == nil && decoded != "" && relativePath(decoded)
}

const checkedLocations = " (checked skill folder %s and package root %s)"

func checkPath(root, fallback *os.Root, folder, path, kind string, line int, add func(string, string, string, int)) {
	// Keep traversal components for Root.Stat to resolve in filesystem order,
	// rather than collapsing a symlink followed by ".." with filepath.Join.
	operand := folder + string(os.PathSeparator) + filepath.FromSlash(path)
	if !filepath.IsLocal(operand) {
		add("not_checked", "outside_scope_"+kind, path, line)
		return
	}
	info, err := root.Stat(operand)
	if fallback != nil && missingPath(err) {
		info, err = fallback.Stat(filepath.FromSlash(path))
	}
	switch {
	case missingPath(err):
		if fallback != nil {
			path += fmt.Sprintf(checkedLocations, filepath.Join(root.Name(), folder), fallback.Name())
		}
		add("error", "missing_"+kind, path, line)
	case err != nil:
		add("not_checked", kind+"_access", path, line)
	case kind == "script" && !info.Mode().IsRegular():
		add("error", "missing_script", path, line)
	}
}

func missingPath(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}
