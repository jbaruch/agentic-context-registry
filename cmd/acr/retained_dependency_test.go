package main

import (
	"os"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// assertRetainedRule demands that the unrelated package's rule still occupies
// the shared Markdown host, whose mode is unchanged. The host itself
// legitimately grows the migrated package's own block, so the assertion is on
// the retained package's bytes rather than on the whole file.
func assertRetainedRule(t *testing.T, project *journeyProject, what, body string, mode os.FileMode) {
	t.Helper()
	const path = "AGENTS.md"
	host, err := os.ReadFile(project.path(path))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(host), body) {
		t.Fatalf("%s dropped the retained rule %q from %s:\n%s", what, body, path, host)
	}
	if got := journeyFileMode(t, project, path); got != mode {
		t.Fatalf("%s changed the mode of %s to %v, want %v", what, path, got, mode)
	}
}

func journeyFileMode(t *testing.T, project *journeyProject, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(project.path(path))
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func journeyDeclaration(t *testing.T, state dependency.State, source string) dependency.Declaration {
	t.Helper()
	for _, declaration := range state.Project.Dependencies {
		if declaration.Source == source {
			return declaration
		}
	}
	t.Fatalf("no declaration for %s in %#v", source, state.Project.Dependencies)
	return dependency.Declaration{}
}

func journeyLock(t *testing.T, state dependency.State, source string) dependency.LockedDependency {
	t.Helper()
	for _, locked := range state.Lock.Dependencies {
		if locked.Source == source {
			return locked
		}
	}
	t.Fatalf("no lock for %s in %#v", source, state.Lock.Dependencies)
	return dependency.LockedDependency{}
}
