package realizeapp

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const committedProjectText = "# Project\nkeep me\n"

// committedSharedAgents realizes codex into an AGENTS.md holding project text
// and returns the bytes that checkout would commit, with the ledger left behind.
func committedSharedAgents(t *testing.T) []byte {
	t.Helper()
	project, packageRoot, state, value := realizationFixture(t)
	state.Project.Agents = []string{"codex"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(project, "AGENTS.md"), []byte(committedProjectText), 0o644)
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	if stdout, stderr, code := runCLI(t, application, "realize", "--project", project); code != cli.ExitSuccess {
		t.Fatalf("first checkout realize exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	return readFile(t, filepath.Join(project, "AGENTS.md"))
}

// freshCheckout is another checkout of the commit: the same agents.yaml and the
// committed AGENTS.md, but no realization ledger, as in a fresh clone or a
// linked worktree of a project that keeps .agents/registry.lock uncommitted.
func freshCheckout(t *testing.T, agents []byte) (string, string, *Application) {
	t.Helper()
	project, packageRoot, state, value := realizationFixture(t)
	state.Project.Agents = []string{"codex"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(project, "AGENTS.md"), agents, 0o644)
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	return project, packageRoot, application
}

func TestFreshCheckoutRealizesCommittedSharedAgents(t *testing.T) {
	t.Parallel()
	committed := committedSharedAgents(t)
	if !bytes.HasPrefix(committed, []byte(committedProjectText)) || !bytes.Contains(committed, []byte("# Guidance\n")) {
		t.Fatalf("committed AGENTS.md = %q", committed)
	}

	t.Run("identical block", func(t *testing.T) {
		t.Parallel()
		project, _, application := freshCheckout(t, committed)
		for _, step := range []struct {
			command string
			want    int
		}{{"realize", cli.ExitSuccess}, {"check", cli.ExitSuccess}} {
			if stdout, stderr, code := runCLI(t, application, step.command, "--project", project); code != step.want {
				t.Fatalf("%s exit = %d, want %d; stdout = %q, stderr = %q", step.command, code, step.want, stdout, stderr)
			}
		}
		if got := readFile(t, filepath.Join(project, "AGENTS.md")); !bytes.Equal(got, committed) {
			t.Fatalf("AGENTS.md = %q, want the committed bytes %q", got, committed)
		}
		requireSharedAgentsLedger(t, project)
	})

	t.Run("block from an older release", func(t *testing.T) {
		t.Parallel()
		project, packageRoot, application := freshCheckout(t, committed)
		writeFixture(t, filepath.Join(packageRoot, "rules", "guidance.md"), []byte("# Guidance v2\n"), 0o644)
		if stdout, stderr, code := runCLI(t, application, "realize", "--project", project); code != cli.ExitSuccess {
			t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
		}
		want := bytes.Replace(committed, []byte("# Guidance\n"), []byte("# Guidance v2\n"), 1)
		if got := readFile(t, filepath.Join(project, "AGENTS.md")); !bytes.Equal(got, want) {
			t.Fatalf("AGENTS.md = %q, want the block rewritten in place: %q", got, want)
		}
		requireSharedAgentsLedger(t, project)
	})

	t.Run("block for an undeclared package", func(t *testing.T) {
		t.Parallel()
		const declared, foreign = "github:example/all-agents", "github:example/other"
		marker := regexp.MustCompile(`id=([0-9a-f]{64}) source=` + declared + ` artifact=(\S+) adapter=codex `).FindSubmatch(committed)
		if marker == nil {
			t.Fatalf("committed AGENTS.md has no codex marker for %s: %q", declared, committed)
		}
		oldID := string(marker[1])
		newID := adapter.CanonicalMarkdownBlockID(adapter.OwnerRef{Source: foreign, ArtifactID: string(marker[2])}, "codex")
		agents := bytes.ReplaceAll(committed, []byte(oldID), []byte(newID))
		agents = bytes.Replace(agents, []byte("source="+declared), []byte("source="+foreign), 1)
		project, _, application := freshCheckout(t, agents)
		stdout, stderr, code := runCLI(t, application, "realize", "--project", project)
		if code != cli.ExitConflict || !strings.Contains(stderr, "marker_conflict") || !strings.Contains(stderr, newID) {
			t.Fatalf("realize exit = %d, stdout = %q, stderr = %q; want marker_conflict naming %s", code, stdout, stderr, newID)
		}
		if got := readFile(t, filepath.Join(project, "AGENTS.md")); !bytes.Equal(got, agents) {
			t.Fatalf("refused realize changed AGENTS.md: %q", got)
		}
	})
}

func requireSharedAgentsLedger(t *testing.T, project string) {
	t.Helper()
	loaded, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(loaded.Lock.Realization)
	if err != nil || len(ledger.Targets) != 1 || ledger.Targets[0].Path != "AGENTS.md" || ledger.Targets[0].Ownership != realize.OwnershipShared {
		t.Fatalf("ownership ledger = %+v, %v; want shared AGENTS.md only", ledger.Targets, err)
	}
}

func TestReinstallTrackedMarkdownAfterProseRemoval(t *testing.T) {
	t.Parallel()
	project, _, application := uninstallFixture(t, []string{"codex"}, firstSource)
	state, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	initRepository(t, project)
	path := filepath.Join(project, "AGENTS.md")
	realizeProject(t, application, project)
	managed := readFile(t, path)
	writeFixture(t, path, append([]byte(committedProjectText), managed...), 0o644)
	requireRealizedAndCurrent(t, application, project)
	gitFixtureCommand(t, project, "add", "AGENTS.md")
	writeFixture(t, path, managed, 0o644)
	requireRealizedAndCurrent(t, application, project)
	requireLedgerOwnership(t, project, "AGENTS.md", realize.OwnershipShared)

	if _, err := application.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); len(bytes.TrimSpace(got)) != 0 {
		t.Fatalf("uninstall retained instructions: %q", got)
	}
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	requireRealizedAndCurrent(t, application, project)
	if got := readFile(t, path); !bytes.Contains(got, managed) {
		t.Fatalf("reinstall did not restore the managed block: %q", got)
	}
}
