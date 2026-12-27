package preserve

import (
	"context"
	"fmt"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

// ConflictError reports a preservation boundary that requires user action.
type ConflictError struct {
	Code    string
	Path    string
	Message string
	text    string
}

func (err *ConflictError) Error() string {
	return fmt.Sprintf("%s: %s: %s", err.Code, err.Path, err.Message)
}

// TextMessage supplies a concise alternative when the JSON diagnostic
// includes the full proposed entry.
func (err *ConflictError) TextMessage() string { return err.text }

// Compiler is the production preservation-aware SharedCompiler.
type Compiler struct{}

// NewCompiler constructs the production preservation-aware compiler.
func NewCompiler() *Compiler {
	return &Compiler{}
}

// DiscoverIncludeGraph implements adapter.IncludeGraphProvider.
func (*Compiler) DiscoverIncludeGraph(project adapter.Snapshot, selectedRoots []string, candidates map[string][]byte) (adapter.InstructionIncludeGraph, error) {
	return discoverSelectedIncludeGraph(project, selectedRoots, candidates)
}

// CompileMarkdown implements adapter.SharedCompiler.
func (*Compiler) CompileMarkdown(ctx context.Context, request adapter.MarkdownCompileRequest) (adapter.SharedCompilation, error) {
	if err := ctx.Err(); err != nil {
		return adapter.SharedCompilation{}, err
	}
	return compileMarkdown(request)
}

// MarkdownUnmanagedFragments returns the content outside managed block spans.
// Ownership validation and the final content check still run during realization.
func (*Compiler) MarkdownUnmanagedFragments(filename string, content []byte) ([][]byte, error) {
	blocks, err := parseMarkdownBlocks(filename, content)
	if err != nil {
		return nil, err
	}
	return markdownUnmanagedFragments(content, blocks), nil
}

// CompileConfig implements adapter.SharedCompiler. Structured compilation is
// supplied by jsondoc.go and tomldoc.go.
func (*Compiler) CompileConfig(ctx context.Context, request adapter.ConfigCompileRequest) (adapter.SharedCompilation, error) {
	if err := ctx.Err(); err != nil {
		return adapter.SharedCompilation{}, err
	}
	return compileConfig(request)
}

func conflict(code, path, message string) error {
	return &ConflictError{Code: code, Path: path, Message: message}
}
