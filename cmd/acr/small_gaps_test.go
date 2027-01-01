package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// A project that never opted into tracked realization has nothing to verify;
// the message says so and points at the comparison that does apply.
func TestVerifyUntrackedProject(t *testing.T) {
	project := newJourneyProject(t, nil)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	before := project.snapshot()
	refusal := project.run(cli.ExitChanges, "verify").stderr
	if !strings.Contains(refusal, "This project does not track agent files, so there is nothing to verify.") ||
		!strings.Contains(refusal, "Run `"+cli.ProjectCommand(project.root, "acr", "check")+"` to compare them with the lock.") || strings.Contains(refusal, "--track") {
		t.Fatalf("verify refusal = %q", refusal)
	}
	if code := journeyError(t, project.run(cli.ExitChanges, "verify", "--json").stderr)["code"]; code != "tracked_realization_unverified" {
		t.Fatalf("verify error code = %v", code)
	}
	project.assertUnchanged(before, "verify")
}

// Uninstall without a usable SOURCE prints a removal command per installed package.
func TestUninstallNamesInstalledSources(t *testing.T) {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	if refusal := project.run(cli.ExitUsage, "uninstall").stderr; refusal != "acr uninstall: No dependencies are installed.\n" {
		t.Fatalf("uninstall in an empty project: %q", refusal)
	}
	if refusal := project.run(cli.ExitUsage, "uninstall", "--json").stderr; !strings.Contains(refusal, "usage: acr uninstall SOURCE") || !strings.Contains(refusal, "No dependencies are installed.") {
		t.Fatalf("JSON uninstall in an empty project: %q", refusal)
	}
	project.run(0, "install", alpha.source, "--non-interactive")
	before := project.snapshot()
	for _, args := range [][]string{{"uninstall"}, {"uninstall", "github:example/absent"}} {
		refusal := project.run(cli.ExitUsage, args...).stderr
		if !strings.Contains(refusal, "Name the package to remove:\nacr uninstall "+alpha.source+" --project ") || strings.Contains(refusal, "Installed: ") {
			t.Fatalf("%v refusal = %q", args, refusal)
		}
		if !strings.Contains(project.run(cli.ExitUsage, append(args, "--json")...).stderr, "Installed: "+alpha.source+".") {
			t.Fatalf("%v JSON refusal lacks the installed list", args)
		}
	}
	project.assertUnchanged(before, "uninstall refusals")
}

func TestUninstallReportsUnreadableProject(t *testing.T) {
	project := newJourneyProject(t, nil)
	if err := os.WriteFile(filepath.Join(project.root, "agents.yaml"), []byte("agents: ["), 0644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"uninstall", "--dry-run"}, {"uninstall", "--dry-run", "--json"}} {
		refusal := project.run(cli.ExitUsage, args...).stderr
		if !strings.Contains(refusal, "load agents.yaml") || !strings.Contains(refusal, "fix or remove the invalid project file and retry") || !strings.Contains(refusal, "usage: acr uninstall SOURCE") {
			t.Fatalf("%v refusal = %q", args, refusal)
		}
	}
}

// A malformed source is one line, and the local-directory hint is part of it.
func TestInstallMalformedSourceIsOneLine(t *testing.T) {
	project := newJourneyProject(t, nil)
	before := project.snapshot()
	refusal := strings.TrimSpace(project.run(cli.ExitUsage, "install", "nonsense", "--non-interactive").stderr)
	want := `acr install: "nonsense" is not a source. Use owner/repository (for example jbaruch/coding-policy) or "./nonsense" for a local directory`
	if refusal != want {
		t.Fatalf("refusal = %q, want %q", refusal, want)
	}
	if other := project.run(cli.ExitUsage, "install", "Nonsense/Path", "--non-interactive").stderr; strings.Contains(other, "review the command usage") {
		t.Fatalf("an invalid source still ends with the generic tail: %q", other)
	}
	project.assertUnchanged(before, "invalid source")
}

// A bare install in a new project cannot choose agents without a terminal, so
// it refuses before writing agents.yaml or the lock.
func TestBareInstallRefusesWithoutAgents(t *testing.T) {
	project := newJourneyProject(t, nil)
	before := project.snapshot()
	refusal := project.run(cli.ExitUsage, "install", "--non-interactive").stderr
	if !strings.Contains(refusal, "No agents selected. Nothing was written.") || !strings.Contains(refusal, cli.ProjectCommand(project.root, "acr", "init", "--agent", "NAME")) {
		t.Fatalf("bare install refusal = %q", refusal)
	}
	project.assertUnchanged(before, "bare install")
}
