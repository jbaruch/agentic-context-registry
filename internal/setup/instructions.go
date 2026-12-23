package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"os"
	"regexp"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type instructionMigration struct {
	notice string
	hosts  []string
	prose  []byte
}

func planInstructionMigration(ctx context.Context, root *os.Root, state dependency.State) (instructionMigration, error) {
	if _, err := root.Lstat(realize.ProjectInstructionsPath); err == nil {
		return instructionMigration{}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return instructionMigration{}, err
	}
	hosts := []string{"AGENTS.md", "CLAUDE.md"}
	tracked, err := realize.RootTrackedPaths(ctx, root, hosts)
	if err != nil || len(tracked) == 0 {
		return instructionMigration{}, err
	}
	var migration instructionMigration
	var contributor string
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
			if tracked[host] {
				return skipInstructionMigration(fmt.Errorf("tracked %s is missing from the working tree", host))
			}
			continue
		}
		contents[host] = file.Content
		if host == "CLAUDE.md" && claudeForwardingWrapper(file.Content) {
			continue
		}
		prose, err := preserve.MarkdownProjectPrefix(host, file.Content)
		if err != nil {
			return skipInstructionMigration(err)
		}
		if len(bytes.TrimSpace(prose)) == 0 {
			continue
		}
		if !tracked[host] {
			return skipInstructionMigration(fmt.Errorf("untracked %s contains project prose", host))
		}
		if contributor != "" {
			return skipInstructionMigration(fmt.Errorf("%s and %s both contain project prose", contributor, host))
		}
		contributor, migration.prose = host, prose
	}
	if contributor == "" {
		return instructionMigration{}, nil
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return instructionMigration{}, err
	}
	for _, host := range migration.hosts {
		content := contents[host]
		var previous *realize.Target
		for i := range ledger.Targets {
			if ledger.Targets[i].Path == host {
				previous = &ledger.Targets[i]
				break
			}
		}
		if err := preserve.VerifyMarkdownProjectOwnership(host, content, previous); err != nil {
			return skipInstructionMigration(err)
		}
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

func skipInstructionMigration(reason error) (instructionMigration, error) {
	return instructionMigration{notice: fmt.Sprintf("Skipped automatic instruction migration: %s. See docs/preservation.md#migrate-project-instructions-to-a-tracked-source", reason)}, nil
}

func instructionMigrationError(err error) error {
	return diagnostic.WithAdvice(fmt.Errorf("cannot migrate project instructions: %w", err), "consolidate manually per docs/preservation.md#migrate-project-instructions-to-a-tracked-source")
}

func instructionSourceCreatedError(err error) error {
	return fmt.Errorf("%w. %s was created. Review it and either keep it or delete it before rerunning. Keeping it skips migration", err, realize.ProjectInstructionsPath)
}

// create writes a new source exclusively and retains it after any later failure.
func (migration instructionMigration) create(root *os.Root) error {
	if err := realize.VerifyProjectRoot(root); err != nil {
		return err
	}
	file, err := root.OpenFile(realize.ProjectInstructionsPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return instructionMigrationError(err)
	}
	_, writeErr := file.Write(migration.prose)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return instructionSourceCreatedError(instructionMigrationError(err))
	}
	return nil
}
