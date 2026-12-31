package preserve

import (
	"context"
	"errors"
	"fmt"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// ConflictError reports a preservation boundary that requires user action.
type ConflictError struct {
	Code        string
	Path        string
	Message     string
	cause       error
	EditedBlock *realize.Entry
	Shared      bool
}

func (err *ConflictError) Unwrap() error { return err.cause }

func (err *ConflictError) Error() string {
	return fmt.Sprintf("%s: %s: %s", err.Code, err.Path, err.Message)
}

// Compiler is the production preservation-aware SharedCompiler.
type Compiler struct {
	// CompareUnowned lets install compare a conflicting file to the output
	// it could create after the user moves that file. It grants no merge proof.
	CompareUnowned bool
	// An explicit install can recreate a shared config the operator moved aside.
	RebuildMissingConfig bool
}

// NewCompiler constructs the production preservation-aware compiler.
func NewCompiler() *Compiler {
	return &Compiler{}
}

// DiscoverIncludeGraph implements adapter.IncludeGraphProvider.
func (*Compiler) DiscoverIncludeGraph(project adapter.Snapshot, selectedRoots []string, candidates map[string][]byte) (adapter.InstructionIncludeGraph, error) {
	return discoverSelectedIncludeGraph(project, selectedRoots, candidates)
}

// CompileMarkdown implements adapter.SharedCompiler.
func (c *Compiler) CompileMarkdown(ctx context.Context, request adapter.MarkdownCompileRequest) (adapter.SharedCompilation, error) {
	if err := ctx.Err(); err != nil {
		return adapter.SharedCompilation{}, err
	}
	result, err := compileMarkdown(request)
	if err != nil && c.CompareUnowned && request.Target.Observed != nil && request.Target.Previous == nil {
		observed := request.Target.Observed
		request.Target.Observed = nil
		if fresh, freshErr := compileMarkdown(request); freshErr == nil {
			fresh.Proof = adapter.PreservationProof{ObservedHash: observed.Hash}
			return fresh, nil
		}
	}
	return result, err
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

// PackageRuleBlockIDs identifies complete package-rule spans, including those
// left behind when a dependency or its ledger entry has been removed.
func (*Compiler) PackageRuleBlockIDs(filename string, content []byte, agent string) ([]string, error) {
	blocks, err := parseMarkdownBlocks(filename, content)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, block := range blocks {
		if block.adapterID == agent && adapter.IsPackageRulesID(block.artifactID) {
			ids = append(ids, block.id)
		}
	}
	return ids, nil
}

// SupplementalRuleRoot reports whether the file consists entirely of ACR's
// Claude Code import and package rules added for agents that did not write
// Markdown hosts in v0.26.0.
func (*Compiler) SupplementalRuleRoot(name string, content []byte) (bool, error) {
	blocks, err := parseMarkdownBlocks(name, content)
	if err != nil || len(blocks) == 0 {
		return false, err
	}
	end := 0
	for _, block := range blocks {
		packageRules := adapter.IsPackageRulesID(block.artifactID) && (block.adapterID == "antigravity" || block.adapterID == "cursor")
		if block.start != end || !packageRules && block.artifactID != adapter.ClaudeImportArtifact {
			return false, nil
		}
		end = block.end
	}
	return end == len(content), nil
}

// CompileConfig implements adapter.SharedCompiler. Structured compilation is
// supplied by jsondoc.go and tomldoc.go.
func (c *Compiler) CompileConfig(ctx context.Context, request adapter.ConfigCompileRequest) (adapter.SharedCompilation, error) {
	if err := ctx.Err(); err != nil {
		return adapter.SharedCompilation{}, err
	}
	if request.Target.Observed == nil && request.Target.Previous != nil && (c.RebuildMissingConfig || request.Target.Previous.Ownership == realize.OwnershipGenerated) &&
		len(request.Desired) > 0 && len(request.Target.Retained) == 0 {
		request.Target.Previous = nil
	}
	result, err := compileConfig(request)
	if _, blocked := errors.AsType[adapter.BlockedOutputs](err); blocked {
		return result, err
	}
	if conflict, ok := errors.AsType[*ConflictError](err); ok && conflict.Code != CodeDuplicateConfigEntry && c.CompareUnowned && request.Target.Observed != nil && request.Target.Previous == nil {
		observed := request.Target.Observed
		request.Target.Observed = nil
		if fresh, freshErr := compileConfig(request); freshErr == nil {
			fresh.Proof = adapter.PreservationProof{ObservedHash: observed.Hash}
			return fresh, nil
		}
	}
	return result, err
}

func conflict(code, path, message string) error {
	return &ConflictError{Code: code, Path: path, Message: message}
}
