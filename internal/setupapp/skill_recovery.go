package setupapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Lock the skills directory itself so user and project aliases serialize
// recovery with live writers. The OS releases the lock on process death.
func (p *skillPlan) lockSkills(ctx context.Context, root *os.Root) (func() error, error) {
	parent := filepath.Dir(p.path)
	info, err := root.Lstat(parent)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, skillSymlink(filepath.Join(root.Name(), parent))
	}
	dir, err := root.OpenRoot(parent)
	if err != nil {
		return nil, err
	}
	claim, err := realize.ClaimRootProjectContext(ctx, dir)
	if err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return func() error { return errors.Join(claim.Close(), dir.Close()) }, nil
}

func (p *skillPlan) previousSkills(root *os.Root) ([]string, error) {
	parent := filepath.Dir(p.path)
	children, err := skillChildren(root, parent)
	if err != nil {
		return nil, err
	}
	var previous []string
	for _, child := range children {
		if !child.IsDir() || !strings.HasPrefix(child.Name(), ".acr-") {
			continue
		}
		path := filepath.Join(parent, child.Name(), "previous")
		info, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			previous = append(previous, path)
		}
	}
	slices.Sort(previous)
	return previous, nil
}

func (p *skillPlan) recoverSkill(root *os.Root, candidates []string, markdown, reference string) error {
	previous := candidates[0]
	source := filepath.Join(root.Name(), previous)
	// Only a complete, receipt-owned install with both original directories and
	// no extra entries can be displaced. Reuse removal's checks under the lock.
	fresh := skillPlan{path: p.path, invocation: cli.Invocation{Subcommand: "remove"}}
	err := fresh.planAt(root, p.path, markdown, reference)
	if len(candidates) > 1 || err != nil || fresh.existed && (!fresh.removesTree() || len(fresh.discard) != len(skillNames)+1) {
		p.status, p.conflictPath = "blocked", source
		p.recoveryConflict = "Kept both copies."
		if len(candidates) > 1 {
			p.recoveryConflict = fmt.Sprintf("Kept all %d interrupted copies.", len(candidates))
		}
		if err != nil {
			p.recoveryConflict += fmt.Sprintf(" Cannot verify the installed skill (%v).", err)
		}
		return nil
	}
	detail := "the skill"
	if fresh.existed {
		detail = "the skill in place of the unmodified ACR installation"
	}
	if p.invocation.DryRun {
		p.recovery = fmt.Sprintf("Would restore %s from %s.", detail, source)
		return p.planAt(root, previous, markdown, reference)
	}
	if fresh.existed {
		if err := fresh.applyLocked(root, markdown, reference); err != nil {
			return diagnostic.WithAdvice(err, fmt.Sprintf("keep %s and retry recovery after checking the destination", source))
		}
	}
	if err := root.Rename(previous, p.path); err != nil {
		return diagnostic.WithAdvice(err, fmt.Sprintf("check permissions and retry to restore %s", source))
	}
	p.recovery = fmt.Sprintf("Restored %s from %s.", detail, source)
	stage := filepath.Dir(previous)
	entries, err := skillChildren(root, stage)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		if err := root.Remove(stage); err != nil {
			return diagnostic.WithAdvice(err, "check permissions and remove the empty staging directory")
		}
	} else {
		p.recovery += fmt.Sprintf(" Check the remaining files in %s.", filepath.Dir(source))
	}
	return p.planAt(root, p.path, markdown, reference)
}
