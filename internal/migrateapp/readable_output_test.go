package migrateapp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/lockpolicy"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
)

var inventoryWords = []string{"Coexistence", "Finalization:", "Tool-owned", "Tessl-owned", "Unmanaged", "structured-entry", "managed-span", "Effective differences", "Planned", "sha256:"}

func requireNoInventory(t *testing.T, out string) {
	t.Helper()
	for _, internal := range inventoryWords {
		if strings.Contains(out, internal) {
			t.Errorf("text carries internal word %q:\n%s", internal, out)
		}
	}
}

func alphaRemote(t *testing.T) *multiRepoGitHub {
	t.Helper()
	return newMultiRepoGitHub(map[string][]byte{"example/alpha": hostileArchive(t, "example/alpha", map[string]string{
		"skills/review-change/SKILL.md": "# Review\n", "rules/always.md": "---\nalwaysApply: true\n---\n# A\n",
	})})
}

// A successful apply opens with its outcome and ends with one command that
// works as printed. The ownership inventory stays in JSON.
func TestAppliedMigrationReportsOutcomeAndNextCommand(t *testing.T) {
	root := seedConsumer(t)
	app := &Application{service: newService(alphaRemote(t))}
	args := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--map", "example/alpha=github:example/alpha@v1.0.0"}
	out, stderr, exit := runCLI(t, app, args...)
	if exit != 0 || stderr != "" {
		t.Fatalf("apply: %d %q", exit, stderr)
	}
	if !strings.HasPrefix(out, "Migrated 1 of 1 Tessl packages. Tessl files are untouched.\n") {
		t.Errorf("text does not open with the outcome:\n%s", out)
	}
	requireNoInventory(t, out)
	// Equivalence gaps keep removal blocked here, so the command explains why.
	if !strings.Contains(out, "Tessl cannot be removed yet. To see why, run\n") {
		t.Errorf("missing blocked next step:\n%s", out)
	}
	requireCommandLine(t, out, append(args[:len(args):len(args)], "--finalize", "--dry-run")...)

	jsonOut, stderr, exit := runCLI(t, app, append(args, "--json")...)
	if exit != 0 || !strings.Contains(jsonOut, `"toolOwned":[{`) || !strings.Contains(jsonOut, `"tesslOwned":[{`) {
		t.Errorf("JSON lost the inventory: %d %s %s", exit, jsonOut, stderr)
	}
	// A second run changes nothing and says so.
	out, _, _ = runCLI(t, app, args...)
	if !strings.HasPrefix(out, "Already migrated 1 of 1 Tessl packages. No files changed.\n") {
		t.Errorf("rerun text:\n%s", out)
	}
}

// A schemaVersion change in an existing agents.yaml is reported in one line,
// and the file on disk carries the version the line names.
func TestMigrationReportsAgentsSchemaChange(t *testing.T) {
	root := seedConsumer(t)
	writeFile(t, root, "agents.yaml", []byte("schemaVersion: 2\n"), 0o644)
	app := &Application{service: newService(newMultiRepoGitHub(nil))}
	out, stderr, exit := runCLI(t, app, "migrate", "tessl", "--project", root, "--non-interactive", "--vendor-unmapped")
	if exit != 0 {
		t.Fatalf("apply: %d %s %s", exit, out, stderr)
	}
	if !strings.Contains(out, "\nagents.yaml schemaVersion changed from 2 to 3.\n") {
		t.Errorf("schema change not reported:\n%s", out)
	}
	if written := readProjectFile(t, root, "agents.yaml"); !strings.Contains(written, "schemaVersion: 3") {
		t.Errorf("agents.yaml on disk:\n%s", written)
	}
}

// A partial migration names what moved, what was written, which package stays
// on Tessl and why, and does not repeat state ACR chose itself.
func TestPartialMigrationNamesPackageAndWrites(t *testing.T) {
	root := seedRootSkillConsumer(t)
	if output, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	remote := newMultiRepoGitHub(map[string][]byte{"zeta/normal": hostileArchive(t, "zeta/normal", map[string]string{"skills/normal/SKILL.md": "# Normal\n"})})
	app := lockpolicy.NewApplication(&Application{service: newService(remote)})
	args := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--map", "zeta/normal=github:zeta/normal@v1.0.0"}
	_, stderr, exit := runCLI(t, app, args...)
	if exit != cli.ExitOperational {
		t.Fatalf("partial exit = %d, want %d", exit, cli.ExitOperational)
	}
	for _, want := range []string{
		"acr migrate: Migrated 1 of 2 Tessl packages. Tessl files are untouched.\nWrote agents.yaml, .agents/registry.lock and ",
		"Still using Tessl: \"finsi/codex-review\". ACR cannot migrate a package-root SKILL.md.\n",
	} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stderr, "Wrote changes") || strings.Count(stderr, ".agents/.gitignore") > 1 {
		t.Errorf("file inventory leaked into the summary:\n%s", stderr)
	}
	requireCommandLine(t, stderr, args...)

	// ACR's own lock policy ignoring the lock is its decision, not a finding;
	// the JSON report keeps the data.
	_, stderr, _ = runCLI(t, app, args...)
	if strings.Contains(stderr, `NOTE gitignored_state: ".agents/registry.lock"`) {
		t.Errorf("rerun reports ACR's own ignore rule:\n%s", stderr)
	}
	_, jsonErr, _ := runCLI(t, app, append(args, "--json")...)
	if !strings.Contains(jsonErr, `"code":"gitignored_state","path":".agents/registry.lock","ignoredBy":".agents/.gitignore:`) {
		t.Errorf("JSON lost the ignore evidence:\n%s", jsonErr)
	}
}

func TestOwnIgnoreNoticeIsOmittedFromSummariesOnly(t *testing.T) {
	notes := []migrate.CoexistenceNote{
		{Code: "gitignored_state", Path: ".agents/registry.lock", IgnoredBy: ".agents/.gitignore:3"},
		{Code: "gitignored_state", Path: "agents.yaml", IgnoredBy: ".gitignore:1"},
	}
	kept := migrate.WithoutOwnIgnore(notes)
	if len(kept) != 1 || kept[0].Path != "agents.yaml" || len(notes) != 2 {
		t.Fatalf("kept = %#v", kept)
	}
}

func TestManifestConflictShowsDifferencesAndAWorkingCommand(t *testing.T) {
	pkg := seedPlugin(t)
	app := &Application{service: newService(newMultiRepoGitHub(nil))}
	base := []string{"migrate", "tessl-plugin", "--project", pkg, "--repository", "https://github.com/example/alpha"}
	if _, stderr, exit := runCLI(t, app, base...); exit != 0 {
		t.Fatalf("convert: %d %s", exit, stderr)
	}
	original := readProjectFile(t, pkg, "agent-plugin.yaml")
	mine := strings.Replace(original, "description: alpha plugin", "description: My own words.", 1)
	if mine == original {
		t.Fatalf("fixture has no description line:\n%s", original)
	}
	writeFile(t, pkg, "agent-plugin.yaml", []byte(mine), 0o644)
	// An earlier backup must survive.
	writeFile(t, pkg, "agent-plugin.yaml.bak", []byte("earlier"), 0o644)

	for _, preview := range []bool{false, true} {
		args := base
		if preview {
			args = append(slicesCloneStrings(base), "--dry-run")
		}
		_, stderr, exit := runCLI(t, app, args...)
		if exit != cli.ExitOperational {
			t.Fatalf("exit = %d: %s", exit, stderr)
		}
		wantDiff := "agent-plugin.yaml differs from the Tessl conversion. Nothing was written.\n- description: My own words.\n+ description: alpha plugin\nTo use the conversion and keep your file as agent-plugin.yaml.bak2, run\n"
		if !strings.Contains(stderr, wantDiff) {
			t.Errorf("preview=%t: stderr lacks exactly the differing lines:\n%s", preview, stderr)
		}
		if strings.Contains(stderr, "--dry-run") {
			t.Errorf("preview=%t: printed command keeps the preview flag:\n%s", preview, stderr)
		}
	}
	if readProjectFile(t, pkg, "agent-plugin.yaml") != mine {
		t.Fatal("the author's manifest changed")
	}
	// Doing what the command does converts, and keeps both files.
	if err := os.Rename(filepath.Join(pkg, "agent-plugin.yaml"), filepath.Join(pkg, "agent-plugin.yaml.bak2")); err != nil {
		t.Fatal(err)
	}
	if _, stderr, exit := runCLI(t, app, base...); exit != 0 {
		t.Fatalf("rerun after the move: %d %s", exit, stderr)
	}
	if readProjectFile(t, pkg, "agent-plugin.yaml") != original || readProjectFile(t, pkg, "agent-plugin.yaml.bak") != "earlier" || readProjectFile(t, pkg, "agent-plugin.yaml.bak2") != mine {
		t.Fatal("files after the command are not the conversion plus both backups")
	}
}

func slicesCloneStrings(values []string) []string { return append([]string(nil), values...) }

// A rule inside ACR's own info/exclude block is ACR's decision; the user's
// rules in the same file stay reported. JSON keeps both.
func TestOwnExcludeBlockNoticeIsOmittedFromSummaries(t *testing.T) {
	project := t.TempDir()
	if output, err := exec.Command("git", "-C", project, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	writeFile(t, project, ".git/info/exclude", []byte("# user\n/agents.yaml\n# BEGIN ACR WORKTREE OUTPUTS v1 [x]\n/.codex/config.toml\n# END ACR WORKTREE OUTPUTS v1 [x]\n"), 0o644)
	report := migrate.MigrationReport{}
	if err := addGitignoreNotes(project, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Notes) != 2 {
		t.Fatalf("notes = %#v", report.Notes)
	}
	kept := migrate.WithoutOwnIgnore(report.Notes)
	if len(kept) != 1 || kept[0].Path != "agents.yaml" || kept[0].IgnoredBy != ".git/info/exclude:2" {
		t.Fatalf("kept = %#v", kept)
	}
}

// A coexistence preview says what would change and prints the apply command.
func TestMigrationPreviewSaysWhatWouldChange(t *testing.T) {
	root := seedConsumer(t)
	app := &Application{service: newService(alphaRemote(t))}
	args := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--map", "example/alpha=github:example/alpha@v1.0.0"}
	out, stderr, exit := runCLI(t, app, append(args, "--dry-run")...)
	if exit != 0 || stderr != "" {
		t.Fatalf("preview: %d %q", exit, stderr)
	}
	if !strings.HasPrefix(out, "Would migrate 1 of 1 Tessl packages for claude-code. Nothing was written.\nWould write agents.yaml, .agents/registry.lock and ") {
		t.Errorf("text does not open with the outcome:\n%s", out)
	}
	requireNoInventory(t, out)
	if !strings.Contains(out, "To migrate, run\n") {
		t.Errorf("missing next step:\n%s", out)
	}
	requireCommandLine(t, out, args...)
}

// Removal preview and finalization say what goes and end with the next
// command; JSON keeps the inventory.
func TestFinalizationSaysWhatIsRemoved(t *testing.T) {
	app, root := declaredSourceApp(t, false)
	args := []string{"migrate", "tessl", "--project", root, "--non-interactive", "--freshness", "install", "--finalize"}
	out, stderr, exit := runCLI(t, app, append(args, "--dry-run")...)
	if exit != 0 || stderr != "" || !strings.HasPrefix(out, "Preview only. Would remove 5 Tessl files from .claude/skills/tessl__review, .tessl/ and tessl.json. Nothing was written or removed.\n") {
		t.Fatalf("preview: %d %q\n%s", exit, stderr, out)
	}
	requireNoInventory(t, out)
	requireCommandLine(t, out, args...)
	jsonOut, _, _ := runCLI(t, app, append(args, "--dry-run", "--json")...)
	if !strings.Contains(jsonOut, `"tesslOwned":[{`) || !strings.Contains(jsonOut, `"removed":[{`) {
		t.Errorf("JSON lost the inventory:\n%s", jsonOut)
	}

	out, stderr, exit = runCLI(t, app, args...)
	if exit != 0 || stderr != "" || !strings.HasPrefix(out, "Removed 5 Tessl files from .claude/skills/tessl__review, .tessl/ and tessl.json.\n") {
		t.Fatalf("finalize: %d %q\n%s", exit, stderr, out)
	}
	requireNoInventory(t, out)
	if !strings.Contains(out, "\nTo check the result, run\n") {
		t.Errorf("missing next step:\n%s", out)
	}
	requireCommandLine(t, out, "check", "--project", root)
}

// After finalization, nothing deleted is listed as Tessl's and no warning
// names a Tessl hook that is gone.
func TestFinalizedSummaryOmitsRemovedTesslState(t *testing.T) {
	report := migrate.MigrationReport{
		Mode: "finalized", FinalizationReady: true, Wrote: true, Mappings: []migrate.Mapping{{From: "example/alpha", Source: "github:example/alpha"}},
		Removed:    []migrate.RemovalRecord{{Path: ".tessl/plugins/example/alpha/hooks/run.sh", Operation: "delete"}, {Path: ".gitignore", Operation: "splice"}},
		TesslOwned: []migrate.OwnershipRecord{{Path: ".tessl/plugins/example/alpha", Kind: "package"}},
		Notes: []migrate.CoexistenceNote{
			{Code: "duplicate-effect", Event: "stop", Tessl: "tessl hook run --event=stop", ACR: ".claude/settings.json"},
			{Code: "git-exclusion", Path: ".git/info/exclude", Detail: "finalization updates the local Git exclusion block in the same transaction"},
			{Code: "gitignored_state", Path: "agents.yaml", IgnoredBy: ".gitignore:1"},
		},
	}
	out, ok := migrate.FormatChangeSummary(report)
	want := "Removed 2 Tessl items from .gitignore and .tessl/.\nNOTE gitignored_state: \"agents.yaml\"\n    ignored by \".gitignore:1\"\n"
	if !ok || out != want {
		t.Fatalf("summary = %t\n%s\nwant\n%s", ok, out, want)
	}
}
