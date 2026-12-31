package realize

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

type directoryIdentity struct {
	Device       uint64 `json:"device"`
	Inode        uint64 `json:"inode"`
	BirthSeconds int64  `json:"birth_seconds"`
	BirthNanos   uint32 `json:"birth_nanos"`
}

func (id directoryIdentity) usable() bool {
	return id.Inode != 0 && id.BirthSeconds > 0 && id.BirthNanos < 1e9
}

// DirectoryIdentityToken identifies the same live directory across skill setup
// and removal. An empty token means this filesystem cannot supply evidence.
func DirectoryIdentityToken(root *os.Root, path string) string {
	id := inspectOwnedDirectory(root, path)
	if !id.usable() {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d", id.Device, id.Inode, id.BirthSeconds, id.BirthNanos)
}

type directoryBinding struct {
	Path string `json:"path"`
	directoryIdentity
}

func eligibleDirectory(name string) bool {
	if ValidateRealizationPath(name) != nil {
		return false
	}
	// Keep the native container and shared surface roots themselves. These
	// surfaces are also used by other installers and the agents' own tools.
	for _, surface := range []string{
		SharedSurfaceRoot, ".agent/hooks", ".agent/skills",
		".claude/skills", ".claude/scripts", ".claude/hooks",
		".codex/skills", ".codex/scripts", ".codex/hooks",
		".cursor/skills", ".cursor/scripts", ".cursor/hooks",
		".grok/skills", ".grok/hooks",
		".github/skills", ".github/hooks",
	} {
		if strings.HasPrefix(name, surface+"/") {
			return true
		}
	}
	return false
}

func validDirectoryBindings(bindings []directoryBinding) bool {
	previous := ""
	for _, binding := range bindings {
		if binding.Path <= previous || !eligibleDirectory(binding.Path) || !binding.usable() {
			return false
		}
		previous = binding.Path
	}
	return previous != ""
}

func boundDirectories(root *os.Root, data []byte) []directoryBinding {
	var receipt AppliedReceipt
	if json.Unmarshal(data, &receipt) != nil || len(receipt.Directories) == 0 {
		return nil
	}
	if _, err := DecodeAppliedReceipt(data); err != nil {
		return nil
	}
	if checkout, ok := appliedCheckout(root); ok && checkout == receipt.Checkout {
		return receipt.Directories
	}
	return nil
}

func createdDirectoryBinding(root *os.Root, dir rootedDirectory) (directoryBinding, bool) {
	if dir.root != root || !dir.identity.usable() || !eligibleDirectory(dir.path) {
		return directoryBinding{}, false
	}
	return directoryBinding{Path: dir.path, directoryIdentity: dir.identity}, inspectOwnedDirectory(root, dir.path) == dir.identity
}

// walkDirectoryParents visits the lexical ancestors of a native target, not
// the target itself. Receipt comparisons also protect case/normalization
// aliases on filesystems where multiple spellings can name one directory.
func walkDirectoryParents(target string, visit func(string)) {
	for dir := path.Dir(target); dir != "."; dir = path.Dir(dir) {
		visit(dir)
	}
}

func directoryKey(name string) string { return norm.NFC.String(cases.Fold().String(name)) }

// Folded spellings can identify distinct directories on a case-sensitive volume.
type directorySpellings map[string][]string

func (names directorySpellings) add(name string) {
	key := directoryKey(name)
	if !slices.Contains(names[key], name) {
		names[key] = append(names[key], name)
	}
}

func (names directorySpellings) match(root *os.Root, binding directoryBinding) string {
	for _, name := range names[directoryKey(binding.Path)] {
		if name == binding.Path || inspectOwnedDirectory(root, name) == binding.directoryIdentity {
			return name
		}
	}
	return ""
}

// AppliedReceiptState prepares the existing deferred receipt operation. Only
// directories identified after successful creation add new directory evidence.
func AppliedReceiptState(before StateFile, ledger, merged Ledger) StateFile {
	before.Path, before.Mode = appliedReceiptPath, 0o644
	before.Content = nil
	before.afterApplyWithDirectories = func(root *os.Root, created []directoryBinding) ([]byte, error) {
		var shared []sharedHost
		needed := directorySpellings{}
		for _, target := range merged.Targets {
			if target.Ownership == OwnershipShared {
				shared = append(shared, sharedHost{target.Path, target.Entries})
			} else if target.Ownership == OwnershipGenerated {
				walkDirectoryParents(target.Path, needed.add)
			}
		}
		bindings := make(map[string]directoryBinding)
		for _, binding := range boundDirectories(root, before.BeforeContent) {
			bindings[binding.Path] = binding
		}
		for _, binding := range created {
			bindings[binding.Path] = binding
		}
		var observed []directoryBinding
		for name, binding := range bindings {
			if needed.match(root, binding) != "" && inspectOwnedDirectory(root, name) == binding.directoryIdentity {
				observed = append(observed, binding)
			}
		}
		slices.SortFunc(observed, func(a, b directoryBinding) int { return strings.Compare(a.Path, b.Path) })
		return encodeAppliedReceipt(root, ledger, observed, shared)
	}
	return before
}

// DirectoryCleanup is a best-effort post-commit action, never part of rollback.
type DirectoryCleanup struct {
	bindings []directoryBinding
	lock     []byte
}

// UnneededDirectories selects proven parents of the plan's physically removed
// or already absent generated outputs that no remaining output needs.
func UnneededDirectories(root *os.Root, receipt, lock []byte, before, after Ledger, plan Plan) DirectoryCleanup {
	bindings := boundDirectories(root, receipt)
	if len(bindings) == 0 {
		return DirectoryCleanup{}
	}
	removed := make(map[string]bool)
	for _, name := range plan.absentGenerated {
		removed[name] = true
	}
	for _, op := range plan.Operations {
		if op.OwnershipBefore == OwnershipGenerated && op.DeletesFile() {
			removed[op.Path] = true
		}
	}
	candidates, needed := directorySpellings{}, directorySpellings{}
	for _, target := range before.Targets {
		if !removed[target.Path] {
			walkDirectoryParents(target.Path, needed.add)
			continue
		}
		walkDirectoryParents(target.Path, candidates.add)
	}
	for _, target := range after.Targets {
		// A future file at the same path also makes removal ambiguous.
		needed.add(target.Path)
		walkDirectoryParents(target.Path, needed.add)
	}
	cleanup := DirectoryCleanup{lock: lock}
	for _, binding := range bindings {
		if needed.match(root, binding) != "" {
			continue
		}
		if candidate := candidates.match(root, binding); candidate != "" {
			binding.Path = candidate
			cleanup.bindings = append(cleanup.bindings, binding)
		}
	}
	slices.SortStableFunc(cleanup.bindings, func(a, b directoryBinding) int {
		return strings.Count(b.Path, "/") - strings.Count(a.Path, "/")
	})
	return cleanup
}

// Prune runs while the command still holds its project claim, after product
// state and any vendor cleanup or local grant update have succeeded.
func (cleanup DirectoryCleanup) Prune(project *ProjectClaim) []TransactionNote {
	if len(cleanup.bindings) == 0 {
		return nil
	}
	if err := project.check(); err != nil {
		return []TransactionNote{{Code: "directory_cleanup_skipped", Message: fmt.Sprintf("leaving empty native directories: %v", err)}}
	}
	lock, exists, err := ReadRootStateFile(project.root, ".agents/registry.lock")
	if err != nil || !exists || !bytes.Equal(lock.Content, cleanup.lock) {
		return []TransactionNote{{Code: "directory_cleanup_skipped", Message: "leaving empty native directories because the committed registry lock could not be verified"}}
	}
	var notes []TransactionNote
	for _, binding := range cleanup.bindings {
		if err := removeOwnedDirectory(project.root, binding); err != nil {
			notes = append(notes, TransactionNote{Code: "directory_cleanup_skipped", Path: binding.Path, Message: fmt.Sprintf("could not remove empty native directory %q: %v", binding.Path, err)})
		}
	}
	return notes
}
