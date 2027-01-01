package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// receiptProject is a journey project whose path has a space and an apostrophe,
// the shape that exposes a receipt or recovery command quoted by hand.
func receiptProject(t *testing.T, github *journeyGitHub) *journeyProject {
	t.Helper()
	project := newJourneyProject(t, github)
	project.root = filepath.Join(project.root, "my project's dir")
	if err := os.Mkdir(project.root, 0o755); err != nil {
		t.Fatal(err)
	}
	return project
}

// lineWithPrefix returns the line of output that starts with prefix.
func lineWithPrefix(t *testing.T, output, prefix string) string {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, prefix) {
			return line
		}
	}
	t.Fatalf("no line starts with %q in:\n%s", prefix, output)
	return ""
}

// destinationLine returns the one line that names where the run wrote.
func destinationLine(t *testing.T, output string) string {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, ".claude/ (") {
			return line
		}
	}
	t.Fatalf("no destination line in:\n%s", output)
	return ""
}

func TestReceiptsNamePackageVersionAndDestination(t *testing.T) {
	github := newJourneyGitHub(t)
	v1 := newJourneyPackage(t, "example/alpha", "1.0.0")
	v2 := newJourneyPackage(t, "example/alpha", "2.0.0")
	github.SeedRelease(v1.fullName, v1.tag, v1.commit, v1.archive)
	project := receiptProject(t, github)
	skill := nativeSkillDirectory(".claude", v1.fullName, "advocate")
	project.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")

	installed := project.run(0, "install", v1.source, "--non-interactive").output()
	if !strings.Contains(installed, "Installed github:example/alpha v1.0.0 (tracks latest).") {
		t.Errorf("install receipt:\n%s", installed)
	}
	line := destinationLine(t, installed)
	if strings.Contains(installed, skill) {
		t.Errorf("install lists a file instead of a count:\n%s", installed)
	}

	project.run(0, "uninstall", v1.source, "--non-interactive")
	project.run(0, "install", v1.source, "--lock-only", "--non-interactive")
	if realized := project.run(0, "install", v1.source, "--non-interactive").output(); !strings.Contains(realized, "\nInstalled github:example/alpha") && !strings.HasPrefix(realized, "Installed github:example/alpha") {
		t.Errorf("first files after a lock-only install:\n%s", realized)
	}

	repeated := project.run(0, "install", v1.source, "--non-interactive").output()
	if !strings.Contains(repeated, "Already installed github:example/alpha v1.0.0 (tracks latest).") || strings.Contains(repeated, ".claude/ (") {
		t.Errorf("repeated install receipt:\n%s", repeated)
	}

	// Restoring a deleted output is work, whether the package owns the file
	// alone or shares it with the project's instructions.
	for _, deleted := range []string{skill + "/SKILL.md", "CLAUDE.md"} {
		if err := os.Remove(project.path(deleted)); err != nil {
			t.Fatal(err)
		}
		before := project.snapshot()
		preview := project.run(0, "install", v1.source, "--dry-run", "--non-interactive").output()
		if !strings.HasPrefix(preview, "Would install github:example/alpha v1.0.0 (tracks latest).") {
			t.Errorf("preview of restoring %s:\n%s", deleted, preview)
		}
		project.assertUnchanged(before, "install preview")
		restored := project.run(0, "install", v1.source, "--non-interactive").output()
		if !strings.HasPrefix(restored, "Installed github:example/alpha v1.0.0 (tracks latest).") {
			t.Errorf("install that restored %s:\n%s", deleted, restored)
		}
		if _, err := os.Stat(project.path(deleted)); err != nil {
			t.Errorf("install did not restore %s: %v", deleted, err)
		}
	}

	github.SeedRelease(v2.fullName, v2.tag, v2.commit, v2.archive)
	updated := project.run(0, "update", "--non-interactive").output()
	if !strings.Contains(updated, "github:example/alpha v1.0.0 -> v2.0.0") || destinationLine(t, updated) == "" {
		t.Errorf("update receipt:\n%s", updated)
	}

	removed := project.run(0, "uninstall", v1.source, "--non-interactive").output()
	if !strings.Contains(removed, "Removed github:example/alpha@v2.0.0 for claude-code.") || destinationLine(t, removed) != line {
		t.Errorf("uninstall receipt:\n%s", removed)
	}
	assertProjectAbsent(t, project, skill)
}

// A lock-only update that moves the lock leaves the old release's files, so
// the install that writes the new release's files says Installed.
func TestInstallAfterLockOnlyBumpSaysInstalled(t *testing.T) {
	github := newJourneyGitHub(t)
	v1 := newJourneyPackage(t, "example/alpha", "1.0.0")
	v2 := newJourneyPackage(t, "example/alpha", "2.0.0")
	github.SeedRelease(v1.fullName, v1.tag, v1.commit, v1.archive)
	project := receiptProject(t, github)
	project.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
	project.run(0, "install", v1.source, "--non-interactive")
	github.SeedRelease(v2.fullName, v2.tag, v2.commit, v2.archive)
	if locked := project.run(0, "update", "--lock-only", "--non-interactive").output(); !strings.Contains(locked, "v2.0.0") {
		t.Fatalf("lock-only update did not move the lock:\n%s", locked)
	}
	before := project.snapshot()
	preview := project.run(0, "install", v1.source, "--dry-run", "--non-interactive").output()
	if !strings.HasPrefix(preview, "Would install github:example/alpha v2.0.0 (tracks latest).") {
		t.Errorf("preview of installing v2's files:\n%s", preview)
	}
	project.assertUnchanged(before, "install preview")
	installed := project.run(0, "install", v1.source, "--non-interactive").output()
	if !strings.HasPrefix(installed, "Installed github:example/alpha v2.0.0 (tracks latest).") || destinationLine(t, installed) == "" {
		t.Errorf("install that wrote v2's files:\n%s", installed)
	}
}

// A second package beside an existing one gets a receipt for its own content.
func TestReceiptNamesOnlyTheInstalledPackage(t *testing.T) {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	beta := newJourneyPackage(t, "example/beta", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	github.SeedRelease(beta.fullName, beta.tag, beta.commit, beta.archive)
	project := receiptProject(t, github)
	project.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
	first := destinationLine(t, project.run(0, "install", alpha.source, "--non-interactive").output())
	installed := project.run(0, "install", beta.source, "--non-interactive").output()
	if !strings.Contains(installed, "Installed github:example/beta v1.0.0") || strings.Contains(installed, "alpha") {
		t.Errorf("second install receipt:\n%s", installed)
	}
	if got := destinationLine(t, installed); got != first {
		t.Errorf("second package destinations = %q, want the same shape as %q", got, first)
	}

	// Files written for alpha do not make beta newly installed.
	project.run(0, "uninstall", alpha.source, "--non-interactive")
	project.run(0, "install", alpha.source, "--lock-only", "--non-interactive")
	repeated := project.run(0, "install", beta.source, "--non-interactive").output()
	if !strings.Contains(repeated, "Already installed github:example/beta v1.0.0") || destinationLine(t, repeated) != first {
		t.Errorf("repeat that wrote alpha's files:\n%s", repeated)
	}
}

// A plain realize reports only the change count, never a package receipt.
func TestRealizeNamesNoDestinations(t *testing.T) {
	github := newJourneyGitHub(t)
	pkg := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	project := receiptProject(t, github)
	project.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
	project.run(0, "install", pkg.source, "--lock-only", "--non-interactive")
	realized := project.run(0, "realize", "--non-interactive").output()
	if !strings.HasPrefix(realized, "Applied ") || strings.Contains(realized, ".claude/ (") {
		t.Errorf("realize output:\n%s", realized)
	}
}

// A lock-only install prints the command that finishes it. Run it from another
// directory the way a user pastes it, and expect the receipt it leads to.
func TestReceiptRecoveryCommandRunsFromAnotherDirectory(t *testing.T) {
	github := newJourneyGitHub(t)
	pkg := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	project := receiptProject(t, github)
	project.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")

	locked := project.run(0, "install", pkg.source, "--lock-only", "--non-interactive").output()
	if !strings.Contains(locked, "Locked github:example/alpha v1.0.0 (tracks latest).") {
		t.Fatalf("lock-only receipt:\n%s", locked)
	}
	command := strings.TrimSuffix(strings.TrimPrefix(lineWithPrefix(t, locked, "Run `acr realize"), "Run `"), "` to materialize locked artifacts.")
	realized := runPrintedCommand(t, project, command)
	if !strings.HasPrefix(realized, "Applied ") {
		t.Errorf("printed realize command did not apply the package: %s", realized)
	}
}

// runPrintedCommand splits a printed "acr ..." command with the shell, so the
// words are exactly what a user's shell would pass, and runs it from another
// directory against the same project fixture.
func runPrintedCommand(t *testing.T, project *journeyProject, command string) string {
	t.Helper()
	rest, found := strings.CutPrefix(command, "acr ")
	if !found {
		t.Fatalf("printed command %q does not start with acr", command)
	}
	split, err := exec.Command("sh", "-c", `printf '%s\0' `+rest).Output()
	if err != nil {
		t.Fatalf("shell cannot read the printed command %q: %v", command, err)
	}
	words := strings.Split(strings.TrimSuffix(string(split), "\x00"), "\x00")
	run := exec.Command(os.Args[0], append([]string{"--"}, words...)...)
	run.Dir = t.TempDir()
	run.Env = append(os.Environ(), journeySubprocessEndpoint+"="+project.github.Endpoint())
	var stdout, stderr bytes.Buffer
	run.Stdout, run.Stderr = &stdout, &stderr
	if err := run.Run(); err != nil {
		t.Fatalf("printed command %q failed: %v\nstdout: %s\nstderr: %s", command, err, stdout.String(), stderr.String())
	}
	return stdout.String() + stderr.String()
}

// An agent switch names what it deleted apart from what it wrote.
func TestReceiptSeparatesRemovedDestinations(t *testing.T) {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "install", alpha.source, "--non-interactive")
	project.run(0, "init", "--agent", "claude-code", "--non-interactive")
	for _, run := range []struct {
		args []string
		verb string
	}{{[]string{"install", "--dry-run"}, "\nWould remove: "}, {[]string{"install"}, "\nRemoved: "}} {
		written, removed, found := strings.Cut(project.run(0, append(run.args, "--non-interactive")...).stdout, run.verb)
		if !found || !strings.Contains(written, ".claude/ (") || strings.Contains(written, ".codex/ (") || !strings.Contains(removed, ".codex/ (") || strings.Contains(removed, ".claude/ (") {
			t.Errorf("%v: written %q, removed %q", run.args, written, removed)
		}
	}
}
