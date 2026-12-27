package realizeapp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// A pulled root bundle can replace the committed Cursor targets before this
// checkout retires its files. Derive the old names from the locked rules.
// Require both the exact former projection and the original file generation.
func migratedCursorRules(ctx context.Context, root *os.Root, packages []adapter.Package, committed, bound realize.Ledger) (realize.Ledger, error) {
	retire := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}
	if _, err := root.Lstat(".cursor/rules"); errors.Is(err, os.ErrNotExist) {
		return retire, nil
	} else if err != nil {
		return retire, err
	}
	rootRules := map[string]bool{}
	owned := map[string]bool{}
	for _, target := range committed.Targets {
		owned[target.Path] = true
		if target.Path == "AGENTS.md" {
			for _, entry := range target.Entries {
				if entry.ArtifactKind == realize.ArtifactManagedBlock && adapter.IsPackageRulesID(entry.ArtifactID) {
					rootRules[entry.Source] = true
				}
			}
		}
	}
	for _, pkg := range packages {
		if !rootRules[pkg.Source] {
			continue
		}
		for _, rule := range pkg.Manifest.Artifacts.Rules {
			name, err := adapter.NativeArtifactFilename(pkg.Source, rule.ID, ".mdc")
			if err != nil {
				return retire, err
			}
			filename := path.Join(".cursor/rules", name)
			if owned[filename] {
				continue
			}
			info, err := root.Lstat(filename)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return retire, err
			}
			idx := slices.IndexFunc(bound.Targets, func(t realize.Target) bool { return t.Path == filename })
			if idx < 0 || !info.Mode().IsRegular() {
				return retire, unverifiedCursorRule(filename)
			}
			target := bound.Targets[idx]
			if target.Ownership != realize.OwnershipGenerated || target.Mode != 0644 || len(target.Entries) != 1 {
				return retire, unverifiedCursorRule(filename)
			}
			entry := target.Entries[0]
			if entry.Adapter != "cursor" || entry.ArtifactKind != realize.ArtifactFile || entry.Source != pkg.Source || entry.ArtifactID != rule.ID || entry.SourcePath != rule.Path {
				return retire, unverifiedCursorRule(filename)
			}
			matches, err := matchesLegacyCursorRule(pkg, rule, target.OutputHash)
			if err != nil {
				return retire, err
			}
			if !matches {
				return retire, unverifiedCursorRule(filename)
			}
			retire.Targets = append(retire.Targets, target)
		}
	}
	if len(retire.Targets) != 0 {
		index, err := realize.RootTrackedPaths(ctx, root, []string{"."})
		if err != nil {
			return retire, err
		}
		for _, target := range retire.Targets {
			exact, err := realize.ExactTargetSpelling(root, target.Path, index)
			if err != nil {
				return retire, err
			}
			if !exact || index[target.Path] {
				return retire, &realize.ConflictError{Operations: []realize.Operation{{
					Kind: realize.OperationConflict, Path: target.Path,
					Reason: "legacy rule is tracked or has an alias",
					Advice: "review its working copy and index entry, move the legacy rule outside .cursor/rules, and retry",
				}}}
			}
		}
	}
	return retire, nil
}

func unverifiedCursorRule(filename string) error {
	return &realize.ConflictError{Operations: []realize.Operation{{
		Kind: realize.OperationConflict, Path: filename,
		Reason: "cannot verify the former Cursor projection for the package rule now in AGENTS.md",
		Advice: "review the legacy rule, move it outside .cursor/rules, and retry",
	}}}
}

func matchesLegacyCursorRule(pkg adapter.Package, rule manifest.RuleArtifact, hash string) (bool, error) {
	file, err := adapter.ReadPackageFile(pkg, rule.Path)
	if err != nil {
		return false, err
	}
	body, err := adapter.StripLeadingFrontmatter(file.Content)
	if err != nil {
		return false, err
	}
	header := "---\nalwaysApply: true\n---\n"
	switch rule.Activation.Mode {
	case manifest.ActivationAlways:
	case manifest.ActivationPaths:
		var globs []string
		for _, glob := range rule.Activation.Paths {
			globs = append(globs, strconv.Quote(glob))
		}
		header = "---\nglobs: [" + strings.Join(globs, ", ") + "]\nalwaysApply: false\n---\n"
	default:
		return false, fmt.Errorf("unknown rule activation %q", rule.Activation.Mode)
	}
	for _, tree := range []string{".cursor/skills", ".claude/skills", ".codex/skills", ".grok/skills", realize.SharedSurfaceRoot} {
		refs, err := adapter.PackageSkillReferences(pkg, tree)
		if err != nil {
			return false, err
		}
		content := append([]byte(header), adapter.RebaseMarkdownReferences(body, refs)...)
		if fmt.Sprintf("sha256:%x", sha256.Sum256(content)) == hash {
			return true, nil
		}
	}
	return false, nil
}
