package skillquality

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"go.yaml.in/yaml/v4"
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

func executeLint(invocation cli.Invocation) (cli.Result, error) {
	return lintSkill(invocation, nil)
}

func lintSkill(invocation cli.Invocation, scoped *os.Root) (cli.Result, error) {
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
	out := lint(data, root, filepath.Dir(rel), filepath.Base(filepath.Dir(path)), invocation.SkillMaxLines)
	var message strings.Builder
	failed := false
	for _, issue := range out.Findings {
		fmt.Fprintf(&message, "line %d [%s] %s: %s\n", issue.Line, issue.Level, issue.Code, cli.DiagnosticToken(issue.Detail))
		failed = failed || issue.Level == "error"
	}
	result := cli.Result{Value: out, Message: strings.TrimSuffix(message.String(), "\n")}
	if failed {
		return result, refusal(cli.ExitOperational, "skill_lint_failed", "correct the reported skill lint errors and rerun acr lint", nil)
	}
	return result, nil
}

func inspectionRootError(path string, err error) error {
	return refusal(cli.ExitOperational, "skill_root_failed",
		fmt.Sprintf("cannot open inspection root %s; supply an accessible package directory with --root", cli.DiagnosticToken(path)), err)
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

func lint(data []byte, root *os.Root, folder, name string, maxLines int) lintResult {
	result := lintResult{Findings: []finding{}}
	add := func(level, code, detail string, line int) {
		result.Findings = append(result.Findings, finding{level, code, detail, line})
	}
	lines := normalizedLines(data)
	count := len(lines)
	result.Lines = &count
	fields, end, err := frontmatter(lines)
	if err != nil {
		add("error", "frontmatter", err.Error(), 1)
	} else {
		checkFields(fields, name, add)
	}
	if maxLines > 0 && count > maxLines {
		add("error", "line_limit", fmt.Sprintf("%d lines exceeds configured limit %d", count, maxLines), 1)
	}
	if err != nil {
		return result
	}
	body := []byte(strings.Join(lines[end+1:], "\n"))
	document := parser.New().Parse(body)
	// Goldmark keeps link destinations' source offsets and ignores code.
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
		link, ok := node.(*ast.Link)
		if entering && ok && link.Reference == nil {
			target, ok := localLink(link.Destination.Value(body))
			if ok {
				checkPath(root, folder, target, "reference", lineAt[link.Destination.Index().Start], add)
			}
		}
		return ast.WalkContinue, nil
	})
	if field, ok := fields["script"]; ok {
		value, isString := stringField(field)
		if !isString || strings.TrimSpace(value) == "" || !relativePath(value) {
			add("error", "script", "expected a relative script path", 1)
		} else {
			checkPath(root, folder, value, "script", 1, add)
		}
	}
	return result
}

func frontmatter(lines []string) (map[string]*yaml.Node, int, error) {
	if len(lines) < 2 || lines[0] != "---" {
		return nil, 0, errors.New("missing YAML frontmatter delimited by ---")
	}
	end := 1
	for end < len(lines) && lines[end] != "---" {
		end++
	}
	if end == len(lines) {
		return nil, 0, errors.New("missing closing YAML frontmatter delimiter")
	}
	decoder := yaml.NewDecoder(strings.NewReader(strings.Join(lines[1:end], "\n")))
	var doc, extra yaml.Node
	if err := decoder.Decode(&doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, 0, errors.New("frontmatter must be a valid YAML mapping")
	}
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, 0, errors.New("expected exactly one YAML frontmatter document")
	}
	if err := uniqueStringKeys(doc.Content[0]); err != nil {
		return nil, 0, err
	}
	fields := make(map[string]*yaml.Node)
	nodes := doc.Content[0].Content
	for i := 0; i < len(nodes); i += 2 {
		fields[nodes[i].Value] = nodes[i+1]
	}
	return fields, end, nil
}

func uniqueStringKeys(node *yaml.Node) error {
	if node.Kind == yaml.MappingNode {
		seen := make(map[string]bool)
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
				return fmt.Errorf("expected a string mapping key on line %d", key.Line+1)
			}
			if seen[key.Value] {
				return fmt.Errorf("duplicate YAML mapping key on line %d", key.Line+1)
			}
			seen[key.Value] = true
		}
	}
	for _, child := range node.Content {
		if err := uniqueStringKeys(child); err != nil {
			return err
		}
	}
	return nil
}

func resolve(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

func stringField(node *yaml.Node) (string, bool) {
	node = resolve(node)
	if node == nil || node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" {
		return "", false
	}
	return node.Value, true
}

var skillName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

func checkFields(fields map[string]*yaml.Node, folder string, add func(string, string, string, int)) {
	name, ok := stringField(fields["name"])
	if !ok || len(name) > 64 || !skillName.MatchString(name) {
		add("error", "name", "expected a lowercase hyphenated name of 1–64 characters", 1)
	} else if name != folder {
		add("error", "directory_name", "name must equal parent directory", 1)
	}
	for _, field := range []struct {
		key   string
		limit int
	}{{"description", 1024}, {"compatibility", 500}} {
		if node, present := fields[field.key]; present || field.key == "description" {
			value, ok := stringField(node)
			if !ok || strings.TrimSpace(value) == "" || utf8.RuneCountInString(value) > field.limit {
				add("error", field.key, fmt.Sprintf("expected a nonempty string up to %d characters", field.limit), 1)
			}
		}
	}
	if node, present := fields["metadata"]; present && !validMetadata(resolve(node)) {
		add("error", "metadata", "expected a mapping of strings to strings", 1)
	}
	for _, key := range []string{"license", "allowed-tools"} {
		if node, present := fields[key]; present {
			if _, ok := stringField(node); !ok {
				add("error", key, "expected a string", 1)
			}
		}
	}
	var extensions []string
	for key := range fields {
		switch key {
		case "name", "description", "compatibility", "metadata", "license", "allowed-tools":
		default:
			extensions = append(extensions, key)
		}
	}
	sort.Strings(extensions)
	for _, key := range extensions {
		add("info", "extension_field", key, 1)
	}
}

func validMetadata(node *yaml.Node) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	for i := 1; i < len(node.Content); i += 2 {
		if _, ok := stringField(node.Content[i]); !ok {
			return false
		}
	}
	return true
}

var scheme = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*:`)
var percentEscape = regexp.MustCompile(`%[0-9a-fA-F]{2}|%`)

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

func checkPath(root *os.Root, folder, path, kind string, line int, add func(string, string, string, int)) {
	// Keep traversal components for Root.Stat to resolve in filesystem order,
	// rather than collapsing a symlink followed by ".." with filepath.Join.
	operand := folder + string(os.PathSeparator) + filepath.FromSlash(path)
	if !filepath.IsLocal(operand) {
		add("not_checked", "outside_scope_"+kind, path, line)
		return
	}
	info, err := root.Stat(operand)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		add("error", "missing_"+kind, path, line)
	case err != nil:
		add("not_checked", kind+"_access", path, line)
	case kind == "script" && !info.Mode().IsRegular():
		add("error", "missing_script", path, line)
	}
}
