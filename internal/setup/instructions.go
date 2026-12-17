package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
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
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return instructionMigration{}, err
	}
	var migration instructionMigration
	var contributor string
	for _, host := range hosts {
		if !tracked[host] {
			continue
		}
		migration.hosts = append(migration.hosts, host)
		file, exists, err := realize.ReadRootStateFile(root, host)
		if err != nil {
			return instructionMigration{}, instructionMigrationError(err)
		}
		if !exists {
			continue
		}
		var previous *realize.Target
		for i := range ledger.Targets {
			if ledger.Targets[i].Path == host {
				previous = &ledger.Targets[i]
				break
			}
		}
		prose, err := preserve.MarkdownProjectPrefix(host, file.Content, previous)
		if err != nil {
			return instructionMigration{}, instructionMigrationError(err)
		}
		if len(bytes.TrimSpace(prose)) == 0 || host == "CLAUDE.md" && claudeForwardingWrapper(file.Content) {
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
	if _, err := root.Lstat(realize.ProjectInstructionsPath); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = fmt.Errorf("%s already exists and %s still contains project prose", realize.ProjectInstructionsPath, contributor)
		}
		return instructionMigration{}, instructionMigrationError(err)
	}
	return migration, nil
}

func claudeForwardingWrapper(content []byte) bool {
	switch strings.TrimRight(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n") {
	case "@AGENTS.md", "# Claude Code Instructions\n@AGENTS.md", "# Claude Code Instructions\n\n@AGENTS.md":
		return true
	}
	return false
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
	rollback := func() error {
		current, err := root.Lstat(filename)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if created == nil || !os.SameFile(created, current) {
			return fmt.Errorf("%s changed during setup; review it before retrying", filename)
		}
		return root.Remove(filename)
	}
	var writeErr error
	if statErr == nil {
		_, writeErr = file.Write(migration.prose)
	}
	if err := errors.Join(statErr, writeErr, file.Close()); err != nil {
		return nil, instructionMigrationError(errors.Join(err, rollback()))
	}
	return rollback, nil
}
