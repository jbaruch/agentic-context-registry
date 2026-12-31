package realizeapp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/cursor"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// A pulled root bundle can replace the committed Cursor targets before this
// checkout retires its files. Inspect the namespace even when a rule ID changed.
// Require both the exact former projection and the original file generation.
func migratedCursorRules(ctx context.Context, root *os.Root, packages []adapter.Package, committed, bound realize.Ledger, intents []realize.Intent, projectAgents []string) (realize.Ledger, error) {
	retire := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}
	grokActive := slices.Contains(projectAgents, "grok")
	readsCursorRules := grokActive || slices.Contains(projectAgents, "cursor")
	hosts := []string{adapter.AntigravityRuleFile}
	// Compare the stored directory entry when the planner emits a case alias.
	alias := func(name string) bool {
		return name != adapter.AntigravityRuleFile && strings.EqualFold(name, adapter.AntigravityRuleFile)
	}
	if slices.ContainsFunc(committed.Targets, func(t realize.Target) bool { return alias(t.Path) }) ||
		slices.ContainsFunc(intents, func(i realize.Intent) bool { return alias(i.Path) }) {
		rootHost, err := adapter.SharedRuleRoot(adapter.SnapshotFromRoot(root))
		if err != nil {
			return retire, err
		}
		hosts = []string{rootHost}
	}
	if grokActive && slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Rules) > 0 }) {
		grokHosts, err := adapter.GrokInstructionHosts(adapter.SnapshotFromRoot(root))
		if err != nil {
			return retire, err
		}
		hosts = append(hosts, grokHosts...)
	}
	rootRules := map[string]bool{}
	owned := map[string]bool{}
	for _, target := range committed.Targets {
		owned[target.Path] = true
		if slices.Contains(hosts, target.Path) {
			for _, entry := range target.Entries {
				if entry.ArtifactKind == realize.ArtifactManagedBlock && adapter.IsPackageRulesID(entry.ArtifactID) {
					rootRules[entry.Source] = true
				}
			}
		}
	}
	for _, intent := range intents {
		if slices.Contains(hosts, intent.Path) && intent.Action == realize.ActionEnsure {
			for _, entry := range intent.Entries {
				if entry.ArtifactKind == realize.ArtifactManagedBlock && adapter.IsPackageRulesID(entry.ArtifactID) {
					rootRules[entry.Source] = true
				}
			}
		}
	}
	if len(rootRules) == 0 {
		return retire, nil
	}
	inside, err := localMigrationTree(root, ".cursor/rules")
	if err != nil || !inside && !readsCursorRules {
		return retire, err
	}
	var files []fs.DirEntry
	if inside {
		files, err = fs.ReadDir(root.FS(), ".cursor/rules")
	} else {
		// Cursor also reads linked external rules. Inspect names only.
		files, err = os.ReadDir(filepath.Join(root.Name(), ".cursor", "rules"))
	}
	if errors.Is(err, fs.ErrNotExist) {
		return retire, nil
	}
	if err != nil {
		return retire, err
	}
	bindings := make(map[string]realize.Target, len(bound.Targets))
	for _, target := range bound.Targets {
		bindings[target.Path] = target
	}
	var conflicts realize.ConflictError
	for _, pkg := range packages {
		if !rootRules[pkg.Source] {
			continue
		}
		prefix, err := adapter.NativeArtifactName(pkg.Source, "")
		if err != nil {
			return retire, err
		}
		rules := map[string]manifest.RuleArtifact{}
		for _, rule := range pkg.Manifest.Artifacts.Rules {
			name, err := adapter.NativeArtifactFilename(pkg.Source, rule.ID, ".mdc")
			if err != nil {
				return retire, err
			}
			rules[name] = rule
		}
		for _, file := range files {
			name := file.Name()
			filename := path.Join(".cursor/rules", name)
			if owned[filename] || !strings.HasSuffix(name, ".mdc") {
				continue
			}
			target, boundFile := bindings[filename]
			if !readsCursorRules && !boundFile {
				continue
			}
			rule, current := rules[name]
			fromPackage := len(target.Entries) == 1 && target.Entries[0].Source == pkg.Source
			if !current && !strings.HasPrefix(name, prefix) && !fromPackage {
				continue
			}
			if !inside || !boundFile || !file.Type().IsRegular() {
				conflicts.Operations = append(conflicts.Operations, unverifiedCursorRule(filename))
				continue
			}
			if target.Ownership != realize.OwnershipGenerated || target.Mode != 0644 || len(target.Entries) != 1 {
				conflicts.Operations = append(conflicts.Operations, unverifiedCursorRule(filename))
				continue
			}
			entry := target.Entries[0]
			oldName, err := adapter.NativeArtifactFilename(pkg.Source, entry.ArtifactID, ".mdc")
			if err != nil {
				return retire, err
			}
			if entry.Adapter != "cursor" || entry.ArtifactKind != realize.ArtifactFile || entry.Source != pkg.Source || name != oldName {
				conflicts.Operations = append(conflicts.Operations, unverifiedCursorRule(filename))
				continue
			}
			if !current {
				idx := slices.IndexFunc(pkg.Manifest.Artifacts.Rules, func(r manifest.RuleArtifact) bool { return r.Path == entry.SourcePath })
				if idx < 0 {
					conflicts.Operations = append(conflicts.Operations, unverifiedCursorRule(filename))
					continue
				}
				rule = pkg.Manifest.Artifacts.Rules[idx]
			}
			if entry.SourcePath != rule.Path {
				conflicts.Operations = append(conflicts.Operations, unverifiedCursorRule(filename))
				continue
			}
			matches, err := matchesLegacyCursorRule(pkg, rule, target.OutputHash)
			if err != nil {
				return retire, err
			}
			if !matches {
				conflicts.Operations = append(conflicts.Operations, unverifiedCursorRule(filename))
				continue
			}
			retire.Targets = append(retire.Targets, target)
		}
	}
	if len(conflicts.Operations) != 0 {
		return retire, &conflicts
	}
	return retire, checkLegacyIndex(ctx, root, retire.Targets)
}

func checkLegacyIndex(ctx context.Context, root *os.Root, targets []realize.Target) error {
	if len(targets) == 0 {
		return nil
	}
	index, err := realize.RootTrackedPaths(ctx, root, []string{"."})
	if err != nil {
		return err
	}
	for _, target := range targets {
		exact, err := realize.ExactTargetSpelling(root, target.Path, index)
		if err != nil {
			return err
		}
		if !exact || index[target.Path] {
			return &realize.ConflictError{Operations: []realize.Operation{{
				Kind: realize.OperationConflict, Path: target.Path,
				Reason: "legacy file is tracked or has an alias",
				Advice: "review its working copy and index entry, move the legacy file outside the discovery tree, and retry",
			}}}
		}
	}
	return nil
}

func unverifiedCursorRule(filename string) realize.Operation {
	return realize.Operation{
		Kind: realize.OperationConflict, Path: filename,
		Reason: "cannot verify the former Cursor projection for the package rule in its replacement instruction host",
		Advice: "a package update can change the expected content; review the listed legacy rules, move them outside .cursor/rules, and retry",
	}
}

func matchesLegacyCursorRule(pkg adapter.Package, rule manifest.RuleArtifact, hash string) (bool, error) {
	for _, tree := range []string{".cursor/skills", ".claude/skills", ".codex/skills", ".grok/skills", realize.SharedSurfaceRoot} {
		refs, err := adapter.PackageSkillReferences(pkg, tree)
		if err != nil {
			return false, err
		}
		content, err := cursor.RuleContent(pkg, rule, refs)
		if err != nil {
			return false, err
		}
		if fmt.Sprintf("sha256:%x", sha256.Sum256(content)) == hash {
			return true, nil
		}
	}
	return false, nil
}

// A pulled or rebuilt lock can omit the old native targets. The plan identifies
// their replacements, and only this checkout's receipt can prove ownership.
func migratedSkillFiles(ctx context.Context, root *os.Root, packages []adapter.Package, committed, bound realize.Ledger, intents []realize.Intent, agent, replacementRoot string) ([]realize.Target, error) {
	nativeRoot := adapter.OwnSkillTree(agent)
	prefix := nativeRoot + "/"
	bindings := map[string]realize.Target{}
	for _, target := range bound.Targets {
		if strings.HasPrefix(target.Path, prefix) {
			bindings[target.Path] = target
		}
	}
	// Cursor and Grok inspect unowned descriptors during discovery, including
	// their aliases. Only receipt-backed retirements need this migration there.
	if len(bindings) == 0 && (agent == "cursor" || agent == "grok") {
		return nil, nil
	}
	if inside, err := localMigrationTree(root, nativeRoot); err != nil || !inside {
		return nil, err
	}
	locked := map[string]bool{}
	for _, target := range committed.Targets {
		locked[target.Path] = true
	}
	replacements := map[string][]realize.Entry{}
	for _, intent := range intents {
		if intent.Action == realize.ActionEnsure && strings.HasPrefix(intent.Path, replacementRoot+"/") {
			replacements[intent.Path] = intent.Entries
		}
	}
	files, err := adapter.ProjectSkillFiles(packages, nativeRoot)
	if err != nil {
		return nil, err
	}
	var retired []realize.Target
	var conflicts realize.ConflictError
	for _, file := range files {
		target, bound := bindings[file.Target]
		if locked[file.Target] {
			continue
		}
		replacement := path.Join(replacementRoot, strings.TrimPrefix(file.Target, prefix))
		matches := func(entry realize.Entry) bool {
			return entry.Source == file.Owner.Source && entry.ArtifactID == file.Owner.ArtifactID &&
				entry.SourcePath == file.Owner.SourcePath && entry.ArtifactKind == realize.ArtifactFile
		}
		if !slices.ContainsFunc(replacements[replacement], matches) {
			continue
		}
		if !bound || len(target.Entries) != 1 || !matches(target.Entries[0]) ||
			target.Entries[0].Adapter != agent || target.Ownership != realize.OwnershipGenerated ||
			target.Mode != uint32(file.Mode) || target.OutputHash != fmt.Sprintf("sha256:%x", sha256.Sum256(file.Content)) {
			// A file where a parent directory belongs holds no legacy skill; the
			// write step names it as the blocking entry.
			if _, err := root.Lstat(file.Target); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
				continue
			} else if err != nil {
				return nil, err
			}
			alias, err := sameSkillPath(root, file.Target, replacement)
			if err != nil {
				return nil, err
			}
			if alias {
				continue
			}
			conflicts.Operations = append(conflicts.Operations, realize.Operation{
				Kind: realize.OperationConflict, Path: file.Target, Reason: "cannot verify the former " + agent + " skill file",
				Advice: "a package update can change the expected content; review the listed legacy files, move them outside " + nativeRoot + ", and retry",
			})
			continue
		}
		retired = append(retired, target)
	}
	if len(conflicts.Operations) != 0 {
		return nil, &conflicts
	}
	if err := checkLegacyIndex(ctx, root, retired); err != nil {
		return nil, err
	}
	return retired, nil
}

// External discovery directories cannot contain a checkout-owned migration target.
func localMigrationTree(root *os.Root, tree string) (bool, error) {
	_, statErr := root.Stat(tree)
	if statErr == nil || errors.Is(statErr, fs.ErrNotExist) || errors.Is(statErr, syscall.ENOTDIR) {
		return statErr == nil, nil
	}
	project, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return false, err
	}
	target, err := filepath.EvalSymlinks(filepath.Join(project, filepath.FromSlash(tree)))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	relative, err := filepath.Rel(project, target)
	if err == nil && !filepath.IsLocal(relative) {
		return false, nil
	}
	return false, statErr
}
