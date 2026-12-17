package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type instructionMigration struct {
	hosts []string
	prose []byte
}

func planInstructionMigration(ctx context.Context, root *os.Root, state dependency.State) (instructionMigration, error) {
	hosts := []string{"AGENTS.md", "CLAUDE.md"}
	tracked, err := realize.RootTrackedPaths(ctx, root, hosts)
	if err != nil || len(tracked) == 0 {
		return instructionMigration{}, err
	}
	var migration instructionMigration
	var contributor, untrackedProse string
	contents := make(map[string][]byte, len(hosts))
	for _, host := range hosts {
		if tracked[host] {
			migration.hosts = append(migration.hosts, host)
		}
		file, exists, err := realize.ReadRootStateFile(root, host)
		if err != nil {
			return instructionMigration{}, instructionMigrationError(err)
		}
		if !exists {
			continue
		}
		contents[host] = file.Content
		if host == "CLAUDE.md" && claudeForwardingWrapper(file.Content) {
			continue
		}
		prose, err := preserve.MarkdownProjectPrefix(host, file.Content)
		if err != nil {
			return instructionMigration{}, instructionMigrationError(err)
		}
		if len(bytes.TrimSpace(prose)) == 0 {
			continue
		}
		if !tracked[host] {
			untrackedProse = host
			continue
		}
		if contributor != "" {
			return instructionMigration{}, instructionMigrationError(fmt.Errorf("%s and %s both contain project prose", contributor, host))
		}
		contributor, migration.prose = host, prose
	}
	if contributor == "" {
		return instructionMigration{}, nil
	}
	if untrackedProse != "" {
		return instructionMigration{}, instructionMigrationError(fmt.Errorf("untracked %s contains project prose", untrackedProse))
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return instructionMigration{}, err
	}
	for _, host := range migration.hosts {
		content, exists := contents[host]
		if !exists {
			return instructionMigration{}, instructionMigrationError(fmt.Errorf("tracked %s is missing from the working tree", host))
		}
		var previous *realize.Target
		for i := range ledger.Targets {
			if ledger.Targets[i].Path == host {
				previous = &ledger.Targets[i]
				break
			}
		}
		if err := preserve.VerifyMarkdownProjectOwnership(host, content, previous); err != nil {
			return instructionMigration{}, instructionMigrationError(err)
		}
	}
	if _, err := root.Lstat(realize.ProjectInstructionsPath); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = fmt.Errorf("%s already exists and %s still contains project prose", realize.ProjectInstructionsPath, contributor)
		}
		return instructionMigration{}, instructionMigrationError(err)
	}
	return migration, nil
}

var markdownHeading = regexp.MustCompile(`^#{1,6}([ 	]|$)`)

func claudeForwardingWrapper(content []byte) bool {
	text := strings.TrimSpace(string(content))
	if text == "@AGENTS.md" {
		return true
	}
	heading, rest, found := strings.Cut(text, "\n")
	return found && markdownHeading.MatchString(strings.TrimSuffix(heading, "\r")) && strings.TrimSpace(rest) == "@AGENTS.md"
}

func instructionMigrationError(err error) error {
	return fmt.Errorf("cannot migrate project instructions: %w; consolidate manually per docs/preservation.md#migrate-project-instructions-to-a-tracked-source", err)
}

// create publishes the source exclusively and returns cleanup for a failed
// setup state write. The setup claim covers both writes.
func (migration instructionMigration) create(root *os.Root) (func() error, error) {
	if err := realize.VerifyProjectRoot(root); err != nil {
		return nil, err
	}
	filename := realize.ProjectInstructionsPath
	file, err := root.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, instructionMigrationError(err)
	}
	created, statErr := file.Stat()
	written := 0
	rollback := func() error {
		current, err := root.Lstat(filename)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if created == nil || !os.SameFile(created, current) || created.Mode() != current.Mode() {
			return fmt.Errorf("%s changed during setup; review it before retrying", filename)
		}
		content, err := root.ReadFile(filename)
		if err != nil {
			return fmt.Errorf("verify %s before rollback: %w", filename, err)
		}
		if !bytes.Equal(content, migration.prose[:written]) {
			return fmt.Errorf("%s changed during setup; review it before retrying", filename)
		}
		return root.Remove(filename)
	}
	var writeErr error
	if statErr == nil {
		written, writeErr = file.Write(migration.prose)
	}
	if err := errors.Join(statErr, writeErr, file.Close()); err != nil {
		return nil, instructionMigrationError(errors.Join(err, rollback()))
	}
	return rollback, nil
}
