package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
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

	repeated := project.run(0, "install", v1.source, "--non-interactive").stdout
	if repeated != "Already installed github:example/alpha v1.0.0 (tracks latest).\n" {
		t.Errorf("repeated install should say once that it is current:\n%s", repeated)
	}

	github.SeedRelease(v2.fullName, v2.tag, v2.commit, v2.archive)
	updated := project.run(0, "update", "--non-interactive").output()
	if !strings.Contains(updated, "github:example/alpha v1.0.0 -> v2.0.0") || destinationLine(t, updated) == "" {
		t.Errorf("update receipt:\n%s", updated)
	}

	removed := project.run(0, "uninstall", v1.source, "--non-interactive").output()
	if !strings.Contains(removed, "Removed github:example/alpha@v2.0.0 for claude-code.") || lineWithPrefix(t, removed, "Removed from: ") != "Removed from: "+line {
		t.Errorf("uninstall receipt:\n%s", removed)
	}
	assertProjectAbsent(t, project, skill)
}

// A lock-only install that moves the lock leaves the old release's files, so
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
	if locked := project.run(0, "install", v1.source, "--lock-only", "--non-interactive").output(); !strings.Contains(locked, "v2.0.0") {
		t.Fatalf("lock-only install did not move the lock:\n%s", locked)
	}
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
	var preview struct {
		Result struct {
			Plan struct {
				Operations []struct{ Kind, Path string } `json:"operations"`
			} `json:"plan"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(project.run(0, "realize", "--dry-run", "--json").stdout), &preview); err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, operation := range preview.Result.Plan.Operations {
		// The git exclude, dependency state and ACR's own records are not files agents read.
		if operation.Kind != "preserve" && operation.Path != "agents.yaml" && operation.Path != ".agents/registry.lock" &&
			!strings.HasPrefix(operation.Path, ".git/") && !strings.HasPrefix(operation.Path, ".agents/.") {
			files++
		}
	}
	realized := project.run(0, "realize", "--non-interactive").stdout
	if want := fmt.Sprintf("Updated %d files for claude-code.\n", files); files < 2 || realized != want {
		t.Errorf("realize output %q, want %q: %+v", realized, want, preview.Result.Plan.Operations)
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
	if !strings.HasPrefix(realized, "Updated ") {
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

// Grok shows no session-start result. Init, check and the run that first
// realizes the selection each say so once with the acr outdated command;
// other commands keep it in JSON only, and a companion does not change it.
func TestGrokUpdateCheckNoticeOnlyAtSetup(t *testing.T) {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	beta := newJourneySmallPackage(t, "example/beta", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	github.SeedRelease(beta.fullName, beta.tag, beta.commit, beta.archive)
	project := newJourneyProject(t, github)
	if out, err := exec.Command("git", "-C", project.root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	line := "adapter_hook_skipped: Grok may not show package updates at session start. To check, run:\n" + cli.ProjectCommand(project.root, "acr", "outdated") + "\n"
	for _, args := range [][]string{{"init", "--agent", "codex", "--agent", "grok", "--freshness", "outdated", "--non-interactive"}, {"install", alpha.source, "--non-interactive"}, {"check"}} {
		if out := project.run(0, args...).stderr; strings.Count(out, line) != 1 || strings.Count(out, "adapter_hook_skipped") != 1 {
			t.Errorf("acr %v should say once how to check:\n%s", args, out)
		}
	}
	for _, args := range [][]string{{"install", beta.source, "--non-interactive"}, {"install", alpha.source, "--non-interactive"}, {"realize"}, {"uninstall", beta.source, "--non-interactive"}} {
		if out := project.run(0, args...).stderr; strings.Contains(out, "adapter_hook_skipped") {
			t.Errorf("acr %v repeated the Grok notice:\n%s", args, out)
		}
	}
	if out := project.run(0, "check", "--json").stdout; !strings.Contains(out, `"code":"adapter_hook_skipped"`) {
		t.Errorf("check --json dropped the notice:\n%s", out)
	}
	project.run(0, "init", "--agent", "claude-code", "--agent", "grok", "--non-interactive")
	if out := project.run(0, "realize", "--json").stdout; !strings.Contains(out, `Grok skipped github:jbaruch/agentic-context-registry hook \"freshness-session-start\"`) {
		t.Errorf("Grok ignores Claude Code's session-start output, yet realize dropped the notice:\n%s", out)
	}
}

// The update-check advice follows the engine's one gate on install too: none
// with freshness off or on --dry-run, once on the first real install.
func TestInstallSaysHowToCheckUpdatesOnce(t *testing.T) {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	for _, tc := range []struct {
		name      string
		freshness string
		args      []string
		want      int
	}{
		{"freshness none", "none", nil, 0},
		{"dry run", "outdated", []string{"--dry-run"}, 0},
		{"first install", "outdated", nil, 1},
	} {
		project := newJourneyProject(t, github)
		if out, err := exec.Command("git", "-C", project.root, "init", "-q").CombinedOutput(); err != nil {
			t.Fatalf("git init: %s: %v", out, err)
		}
		project.run(0, "init", "--agent", "claude-code", "--agent", "copilot", "--freshness", tc.freshness, "--non-interactive")
		out := project.run(0, append([]string{"install", alpha.source, "--non-interactive"}, tc.args...)...).stderr
		if got := strings.Count(out, "may not show package updates"); got != tc.want {
			t.Errorf("%s: advice printed %d times, want %d:\n%s", tc.name, got, tc.want, out)
		}
	}
}

// A file where Antigravity's legacy skill folder or its parent would be is not
// a legacy skill. Install must not fail on it, and must leave the owner's file alone.
func TestInstallIgnoresFileAtLegacySkillFolder(t *testing.T) {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackageFrom(t, "example/alpha", "1.0.0", []journeyFile{
		{path: "agent-plugin.yaml", body: "schemaVersion: 1\nname: example/alpha\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/alpha\nartifacts:\n  skills:\n    - id: review\n      path: skills/review\n"},
		{path: "skills/review/SKILL.md", body: "---\nname: review\ndescription: Review a change.\n---\nReview it.\n"},
	})
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	for _, path := range []string{".agent/skills", ".agent"} {
		t.Run(path, func(t *testing.T) {
			project := newJourneyProject(t, github)
			if out, err := exec.Command("git", "-C", project.root, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %s: %v", out, err)
			}
			legacy := filepath.Join(project.root, filepath.FromSlash(path))
			if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(legacy, []byte("mine\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			project.run(0, "init", "--agent", "antigravity", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
			for _, args := range [][]string{{"install", alpha.source, "--dry-run", "--non-interactive"}, {"install", alpha.source, "--non-interactive"}, {"check"}} {
				project.run(0, args...)
			}
			if got, err := os.ReadFile(legacy); err != nil || string(got) != "mine\n" {
				t.Errorf("owner's file changed: %q %v", got, err)
			}
		})
	}
}

// Setup without packages still looks for the Git checkout, so Copilot gets
// the acr outdated advice only outside one.
func TestBareSetupFindsGitCheckout(t *testing.T) {
	for _, checkout := range []bool{true, false} {
		project := newJourneyProject(t, newJourneyGitHub(t))
		if checkout {
			if out, err := exec.Command("git", "-C", project.root, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %s: %v", out, err)
			}
		}
		project.run(0, "init", "--agent", "cursor", "--agent", "copilot", "--freshness", "outdated", "--non-interactive")
		out := project.run(0, "realize").stderr
		if strings.Contains(out, "Copilot may not show package updates") == checkout {
			t.Errorf("Git checkout %v:\n%s", checkout, out)
		}
	}
}

// A misspelled repository gets one line naming it and the two fixes. A
// repository without that release keeps the release lookup's own error.
func TestUnknownRepositoryIsNamed(t *testing.T) {
	github := newJourneyGitHub(t)
	pkg := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	project := newJourneyProject(t, github)
	const want = "acr install: github:example/alhpa not found. Check the name, or run 'gh auth login' if it is private.\n"
	for _, source := range []string{"github:example/alhpa", "github:example/alhpa@v1.0.0"} {
		if out := project.run(1, "install", source, "--agent", "codex", "--non-interactive"); out.stderr != want {
			t.Errorf("install %s:\n%s", source, out.stderr)
		}
	}
	var refusal struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal([]byte(project.run(1, "install", "github:example/alhpa", "--agent", "codex", "--json").stderr), &refusal); err != nil {
		t.Fatal(err)
	}
	if refusal.Error.Code != "dependency_operation_failed" || !strings.HasPrefix(refusal.Error.Message, "github:example/alhpa not found.") {
		t.Errorf("JSON refusal: %+v", refusal)
	}
	if out := project.run(1, "install", pkg.source+"@v9.9.9", "--agent", "codex", "--non-interactive").stderr; strings.Contains(out, "not found. Check the name") {
		t.Errorf("a missing release was reported as a missing repository:\n%s", out)
	}
}

// Bare uninstall names each installed package as the command that removes it.
func TestBareUninstallPrintsRemovalCommands(t *testing.T) {
	github := newJourneyGitHub(t)
	pkg := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	project := receiptProject(t, github)
	project.run(0, "install", pkg.source, "--agent", "codex", "--freshness", "none", "--non-interactive")
	out := project.run(2, "uninstall").stderr
	prefix := "acr uninstall: Name the package to remove:\n"
	if !strings.HasPrefix(out, prefix) || strings.Count(out, "\n") != 2 {
		t.Fatalf("bare uninstall:\n%s", out)
	}
	if got := project.run(2, "uninstall", "--json").stderr; !strings.Contains(got, `"code":"usage"`) || !strings.Contains(got, `Installed: `) {
		t.Errorf("JSON bare uninstall changed:\n%s", got)
	}
	removed := runPrintedCommand(t, project, strings.TrimSuffix(strings.TrimPrefix(out, prefix), "\n"))
	if !strings.Contains(removed, "Removed github:example/alpha@v1.0.0") {
		t.Errorf("printed command did not remove the package:\n%s", removed)
	}
}

// JSON consumers see Copilot's unverified session-start delivery on every
// realization, not only the first.
func TestRealizeJSONKeepsCopilotHookNotice(t *testing.T) {
	project := newJourneyProject(t, newJourneyGitHub(t))
	if out, err := exec.Command("git", "-C", project.root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", out, err)
	}
	project.run(0, "init", "--agent", "claude-code", "--agent", "copilot", "--freshness", "outdated", "--non-interactive")
	for _, args := range [][]string{{"realize", "--json"}, {"realize", "--json"}, {"realize", "--dry-run", "--json"}} {
		if out := project.run(0, args...); !strings.Contains(out.stdout+out.stderr, "Copilot skipped") {
			t.Errorf("%q dropped Copilot's notice:\n%s\n%s", args, out.stdout, out.stderr)
		}
	}
}
