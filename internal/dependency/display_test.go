package dependency

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// mixedOutdatedProject declares three latest dependencies: one ordinary update,
// one held at its barrier, and one whose candidate is beyond the barrier.
func mixedOutdatedProject(t *testing.T) (string, *perSourceGitHub) {
	t.Helper()
	root := t.TempDir()
	const beyondSource = "github:owner/beyond"
	state := State{
		Project: Project{SchemaVersion: CurrentSchemaVersion, Dependencies: []Declaration{
			{Source: siblingSourc, Requested: "latest"},
			{Source: heldSource, Requested: "latest", Hold: &Hold{Pin: heldTag, Rejected: rejectedTag}},
			{Source: beyondSource, Requested: "latest", Hold: &Hold{Pin: heldTag, Rejected: rejectedTag}},
		}},
		Lock: Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{
			{Source: siblingSourc, Requested: "latest", Kind: ResolutionRelease, ReleaseID: 5, Tag: "v2.0.0",
				Commit: strings.Repeat("1", 40), PackageVersion: "2.0.0", ContentHash: "sha256:" + strings.Repeat("3", 64)},
			{Source: heldSource, Requested: "latest", Kind: ResolutionRelease, ReleaseID: 987, Tag: heldTag,
				Commit: strings.Repeat("a", 40), PackageVersion: "1.3.2", ContentHash: "sha256:" + strings.Repeat("b", 64),
				Hold: &LockHold{RejectedTag: rejectedTag, RejectedReleaseID: 1024}},
			{Source: beyondSource, Requested: "latest", Kind: ResolutionRelease, ReleaseID: 987, Tag: heldTag,
				Commit: strings.Repeat("a", 40), PackageVersion: "1.3.2", ContentHash: "sha256:" + strings.Repeat("b", 64),
				Hold: &LockHold{RejectedTag: rejectedTag, RejectedReleaseID: 1024}},
		}},
	}
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	remote := &perSourceGitHub{
		latest: map[string]Release{
			siblingSourc: {ID: 6, Tag: "v2.1.0"},
			heldSource:   {ID: 1024, Tag: rejectedTag},
			beyondSource: {ID: 2048, Tag: "v1.4.1"},
		},
		commits: map[string]string{
			siblingSourc + "@refs/tags/v2.1.0":       strings.Repeat("2", 40),
			heldSource + "@refs/tags/" + rejectedTag: strings.Repeat("d", 40),
			beyondSource + "@refs/tags/v1.4.1":       strings.Repeat("e", 40),
		},
	}
	return root, remote
}

func TestOutdatedTextSummaryCountsActionableRowsSeparately(t *testing.T) {
	t.Parallel()

	root, remote := mixedOutdatedProject(t)
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(context.Background(), []string{"outdated", "--project", root})

	if exitCode != cli.ExitSuccess {
		t.Fatalf("Run(outdated) exit = %d, stderr = %q", exitCode, stderr.String())
	}
	output := stdout.String()
	if !strings.HasPrefix(output, "2 dependencies tracking 'latest' are outdated.\n") {
		t.Fatalf("Run(outdated) stdout = %q, want the held row excluded from the count", output)
	}
	for _, want := range []string{
		siblingSourc + " v2.0.0 -> v2.1.0\nRun acr update " + siblingSourc + " --project '" + root + "'",
		heldSource + " " + heldTag + " (held after rolling back " + rejectedTag + ")",
		"github:owner/beyond " + heldTag + " (held after rolling back " + rejectedTag + "). v1.4.1 is available.\nRun acr resume github:owner/beyond --project '" + root + "'",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("outdated = %q, missing %q", output, want)
		}
	}
	if strings.Contains(output, "barrier") || strings.Contains(output, "acr update "+heldSource) || strings.Contains(output, "acr resume "+heldSource) {
		t.Errorf("unexpected hold advice in %q", output)
	}
}

func TestOutdatedTextSummaryReportsAHeldOnlyProject(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	state := State{
		Project: Project{SchemaVersion: CurrentSchemaVersion, Dependencies: []Declaration{
			{Source: heldSource, Requested: "latest", Hold: &Hold{Pin: heldTag, Rejected: rejectedTag}},
		}},
		Lock: Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{
			{Source: heldSource, Requested: "latest", Kind: ResolutionRelease, ReleaseID: 987, Tag: heldTag,
				Commit: strings.Repeat("a", 40), PackageVersion: "1.3.2", ContentHash: "sha256:" + strings.Repeat("b", 64),
				Hold: &LockHold{RejectedTag: rejectedTag, RejectedReleaseID: 1024}},
		}},
	}
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	remote := &perSourceGitHub{
		latest:  map[string]Release{heldSource: {ID: 1024, Tag: rejectedTag}},
		commits: map[string]string{heldSource + "@refs/tags/" + rejectedTag: strings.Repeat("d", 40)},
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(context.Background(), []string{"outdated", "--project", root})

	if exitCode != cli.ExitSuccess {
		t.Fatalf("Run(outdated) exit = %d, stderr = %q", exitCode, stderr.String())
	}
	output := stdout.String()
	want := heldSource + " " + heldTag + " (held after rolling back " + rejectedTag + "). No newer release is available."
	if strings.TrimSpace(output) != want {
		t.Fatalf("outdated = %q, want %q", output, want)
	}
}

func TestHoldJSONStdoutDistinctFromTextNotices(t *testing.T) {
	t.Parallel()

	root, remote := mixedOutdatedProject(t)
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, root)
	if err != nil {
		t.Fatal(err)
	}
	exitCode := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(context.Background(), []string{"outdated", "--project", relative, "--json"})

	if exitCode != cli.ExitSuccess || stderr.Len() != 0 {
		t.Fatalf("Run(outdated --json) exit = %d, stderr = %q", exitCode, stderr.String())
	}
	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			Outdated []struct {
				Source        string `json:"source"`
				Status        string `json:"status"`
				ResumeCommand string `json:"resumeCommand"`
				Notice        string `json:"notice"`
				Hold          *struct {
					Pin      string `json:"pin"`
					Rejected string `json:"rejected"`
				} `json:"hold"`
			} `json:"outdated"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode %q: %v", stdout.String(), err)
	}
	if !envelope.OK || len(envelope.Result.Outdated) != 3 {
		t.Fatalf("outdated envelope = %#v", envelope)
	}
	for _, row := range envelope.Result.Outdated {
		switch row.Status {
		case "update":
			if row.Hold != nil || row.ResumeCommand != "" {
				t.Fatalf("update row carries hold fields: %#v", row)
			}
		case "held":
			if row.Hold == nil || row.Hold.Rejected != rejectedTag || row.ResumeCommand != "" {
				t.Fatalf("held row = %#v", row)
			}
		case "beyond-barrier":
			if row.Hold == nil || row.ResumeCommand != "acr resume "+row.Source+" --project '"+root+"'" || !strings.Contains(row.Notice, row.ResumeCommand) {
				t.Fatalf("beyond-barrier row = %#v", row)
			}
		default:
			t.Fatalf("unclassified row %#v", row)
		}
	}
}

func TestDependencyCommandsQuoteProjectAndSource(t *testing.T) {
	t.Parallel()
	report := OutdatedReport{Dependencies: []OutdatedDependency{
		{Source: "github:owner/plugin#demo", Status: OutdatedUpdate, LatestTag: "v2.0.0"},
	}}
	output := outdatedMessage(report, "Sam's Project")
	if !strings.Contains(output, "not locked -> v2.0.0\nRun acr update github:owner/plugin#demo --project 'Sam'\"'\"'s Project'") {
		t.Fatalf("outdated = %q", output)
	}

}

func TestListReleaseDetails(t *testing.T) {
	t.Parallel()
	root, remote := mixedOutdatedProject(t)
	var stdout, stderr bytes.Buffer
	exit := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(t.Context(), []string{"list", "--project", root})
	if exit != cli.ExitSuccess || !strings.Contains(stdout.String(), siblingSourc+" v2.0.0 (tracks latest)\n") || strings.Contains(stdout.String(), strings.Repeat("1", 40)) {
		t.Fatalf("list exit %d, stdout %q, stderr %q", exit, stdout.String(), stderr.String())
	}
}

func TestListLocalEntry(t *testing.T) {
	project, source, service, remote := localFixture(t)
	if _, err := service.InstallLocal(t.Context(), project, source, false); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	exit := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(t.Context(), []string{"list", "--project", project})
	want := "github:owner/plugin 1.0.0 from " + source + " (authorized on this machine). Keep this machine-specific entry in agents.yaml and .agents/registry.lock out of commits."
	if exit != cli.ExitSuccess || strings.TrimSpace(stdout.String()) != want || stderr.Len() != 0 {
		t.Fatalf("list exit %d, stdout %q, stderr %q", exit, stdout.String(), stderr.String())
	}
}

func TestListShowsHeldDependenciesDistinctly(t *testing.T) {
	t.Parallel()

	root := heldProject(t, strings.Repeat("a", 40))
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := cli.New(&stdout, &stderr, NewApplication(&fakeGitHub{}), cli.Build{Version: "test"}).Run(context.Background(), []string{"list", "--project", root})

	if exitCode != cli.ExitSuccess || stderr.Len() != 0 {
		t.Fatalf("Run(list) exit = %d, stderr = %q", exitCode, stderr.String())
	}
	want := heldSource + " v1.3.2 (held after rolling back " + rejectedTag + ")"
	if strings.TrimSpace(stdout.String()) != want {
		t.Fatalf("Run(list) stdout = %q, want %q", stdout.String(), want)
	}
}

func TestListJSONCarriesTheTypedHoldOnBothSides(t *testing.T) {
	t.Parallel()

	root := heldProject(t, strings.Repeat("a", 40))
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := cli.New(&stdout, &stderr, NewApplication(&fakeGitHub{}), cli.Build{Version: "test"}).Run(context.Background(), []string{"list", "--project", root, "--json"})

	if exitCode != cli.ExitSuccess || stderr.Len() != 0 {
		t.Fatalf("Run(list --json) exit = %d, stderr = %q", exitCode, stderr.String())
	}
	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			Dependencies []struct {
				Declaration struct {
					Requested string `json:"requested"`
					Hold      *struct {
						Pin      string `json:"pin"`
						Rejected string `json:"rejected"`
						Reason   string `json:"reason"`
					} `json:"hold"`
				} `json:"declaration"`
				Locked *struct {
					Tag  string `json:"tag"`
					Hold *struct {
						RejectedTag       string `json:"rejectedTag"`
						RejectedReleaseID int64  `json:"rejectedReleaseId"`
					} `json:"hold"`
				} `json:"locked"`
			} `json:"dependencies"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode %q: %v", stdout.String(), err)
	}
	if !envelope.OK || len(envelope.Result.Dependencies) != 1 {
		t.Fatalf("list envelope = %#v", envelope)
	}
	row := envelope.Result.Dependencies[0]
	if row.Declaration.Requested != "latest" || row.Declaration.Hold == nil || row.Declaration.Hold.Pin != heldTag || row.Declaration.Hold.Rejected != rejectedTag {
		t.Fatalf("declaration = %#v", row.Declaration)
	}
	if row.Locked == nil || row.Locked.Tag != heldTag || row.Locked.Hold == nil || row.Locked.Hold.RejectedTag != rejectedTag || row.Locked.Hold.RejectedReleaseID != 1024 {
		t.Fatalf("locked = %#v", row.Locked)
	}
}

func TestChangeMessagesNameHeldAndResumedDependencies(t *testing.T) {
	t.Parallel()

	t.Run("held", func(t *testing.T) {
		root := heldProject(t, strings.Repeat("a", 40))
		remote := &fakeGitHub{latest: Release{ID: 1024, Tag: rejectedTag}, commits: map[string]string{"refs/tags/" + rejectedTag: strings.Repeat("d", 40)}}
		var stdout bytes.Buffer
		var stderr bytes.Buffer

		exitCode := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(context.Background(), []string{"install", "--project", root, "--dry-run"})

		if exitCode != cli.ExitSuccess {
			t.Fatalf("Run(install --dry-run) exit = %d, stderr = %q", exitCode, stderr.String())
		}
		if !strings.Contains(stdout.String(), "Held behind a rollback barrier: "+heldSource) {
			t.Fatalf("Run(install --dry-run) stdout = %q", stdout.String())
		}
	})

	// A dry run writes nothing, so it must describe what it would do rather
	// than report a resume that has not happened.
	t.Run("resumed", func(t *testing.T) {
		tests := []struct {
			name      string
			arguments []string
			want      string
			unwanted  string
		}{
			{
				name:      "dry run",
				arguments: []string{"--dry-run"},
				want:      "Would resume latest for " + heldSource,
				unwanted:  "Resumed latest for " + heldSource,
			},
			{
				name:     "written",
				want:     "Resumed latest for " + heldSource,
				unwanted: "Would resume latest for " + heldSource,
			},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				root := heldProject(t, strings.Repeat("a", 40))
				remote := resumeRemote(t, "v1.4.1", strings.Repeat("e", 40))
				var stdout bytes.Buffer
				var stderr bytes.Buffer
				invocation := append([]string{"resume", heldSource, "--project", root}, test.arguments...)

				exitCode := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(context.Background(), invocation)

				if exitCode != cli.ExitSuccess {
					t.Fatalf("Run(resume %v) exit = %d, stderr = %q", test.arguments, exitCode, stderr.String())
				}
				if !strings.Contains(stdout.String(), test.want) || strings.Contains(stdout.String(), test.unwanted) {
					t.Fatalf("Run(resume %v) stdout = %q, want %q and not %q", test.arguments, stdout.String(), test.want, test.unwanted)
				}
			})
		}
	})
}

func TestUnlockedDescriptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ source, request, want string }{
		{"tessl:owner/plugin", "1.2.3", "tessl:owner/plugin: not locked"},
		{"tessl:owner/plugin", "latest", "tessl:owner/plugin: not locked"},
		{"vendor:owner/plugin", "vendored", "vendor:owner/plugin: not locked"},
	} {
		row := DependencyStatus{Declaration: Declaration{Source: tc.source, Requested: tc.request}}
		got := describeDependencies("-demo", State{Project: Project{Dependencies: []Declaration{row.Declaration}}}).message()
		if !strings.Contains(got, tc.want) || !strings.Contains(got, "--project=-demo") {
			t.Errorf("%s: %s", tc.source, got)
		}
	}
}

func TestProjectControlCharactersInRecovery(t *testing.T) {
	t.Parallel()
	row := DependencyStatus{Declaration: Declaration{Source: heldSource, Requested: "latest"}}
	got := describeDependencies("-bad\nproj", State{Project: Project{Dependencies: []Declaration{row.Declaration}}}).recovery
	if strings.Contains(got, "-bad\nproj") || !strings.Contains(got, `\012`) {
		t.Fatal(got)
	}
}

func TestReleaseIdentityInReports(t *testing.T) {
	t.Parallel()
	root, remote := mixedOutdatedProject(t)
	state, err := LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	index, found := findLock(state.Lock.Dependencies, siblingSourc)
	if !found {
		t.Fatal("missing sibling lock")
	}
	locked := &state.Lock.Dependencies[index]
	const tag = "v2\nBAD\x1b"
	locked.Tag = tag
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	remote.latest[siblingSourc] = Release{ID: 6, Tag: tag}
	for _, commit := range []string{strings.Repeat("2", 40), locked.Commit} {
		remote.commits[siblingSourc+"@refs/tags/"+tag] = commit
		for _, cmd := range []string{"list", "outdated"} {
			var out, stderr bytes.Buffer
			if exit := cli.New(&out, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(t.Context(), []string{cmd, "--project", root}); exit != 0 {
				t.Fatal(stderr.String())
			}
			got := out.String()
			if strings.Contains(got, tag) || !strings.Contains(got, `v2\u000aBAD\u001b`) {
				t.Errorf("%s: %q", cmd, got)
			}
			if cmd != "outdated" {
				continue
			}
			want := "(republished release)"
			if commit != locked.Commit {
				want = "(" + locked.Commit + ") -> " + `v2\u000aBAD\u001b` + " (" + commit + ")"
			}
			if !strings.Contains(got, want) {
				t.Errorf("identity change: %s", got)
			}
		}
	}
}

func TestUnlockedHoldWithoutReleaseOrder(t *testing.T) {
	t.Parallel()
	root, remote := mixedOutdatedProject(t)
	state, err := LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	for i := range state.Project.Dependencies {
		if state.Project.Dependencies[i].Source == heldSource {
			state.Project.Dependencies[i].Hold.Rejected = "stable"
		}
	}
	state.Lock.Dependencies = nil
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, LockFilename)); err != nil {
		t.Fatal(err)
	}
	report, err := NewApplication(remote).service.OutdatedReport(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	got := outdatedMessage(report, root)
	if !strings.Contains(got, heldSource+": not locked") || strings.Contains(got, "No newer release") {
		t.Fatal(got)
	}
}

func TestChangedLocalSuppressesSiblingCommands(t *testing.T) {
	root, remote := mixedOutdatedProject(t)
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	source := t.TempDir()
	if err := ExtractPackageArchive(packageArchiveFor(t, "owner/local", "1.0.0", "original"), source); err != nil {
		t.Fatal(err)
	}
	app := NewApplication(remote)
	if _, err := app.service.InstallLocal(t.Context(), root, source, false); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "guidance.md"), []byte("edited"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	runner := cli.New(&out, &stderr, app, cli.Build{})
	for _, command := range []string{"list", "outdated"} {
		out.Reset()
		if exit := runner.Run(t.Context(), []string{command, "--project", root}); exit != 0 {
			t.Fatal(stderr.String())
		}
		if remote.latestCalls != 0 {
			t.Fatalf("%s made %d unused upstream lookups", command, remote.latestCalls)
		}
		plain := strings.TrimSpace(out.String())
		lines := strings.Split(plain, "\n")
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "github:owner/local: local files no longer match the lock") || !strings.Contains(lines[1], cli.ProjectCommand(root, "acr", "install")) {
			t.Fatal(plain)
		}
		out.Reset()
		if exit := runner.Run(t.Context(), []string{command, "--project", root, "--json"}); exit != 0 {
			t.Fatal(stderr.String())
		}
		var envelope struct {
			Result struct{ Notices []cli.Notice }
		}
		if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{`"recovery"`, "acr resume ", "resumeCommand", "acr update "} {
			if strings.Contains(out.String(), forbidden) {
				t.Fatal(out.String())
			}
		}
		if len(envelope.Result.Notices) == 0 || envelope.Result.Notices[0].Message != plain {
			t.Fatal(out.String())
		}
	}
}

func TestInstallAfterLocalReport(t *testing.T) {
	for _, name := range []string{"missing", "unauthorized", "unusable-store", "changed", "unlocked"} {
		t.Run(name, func(t *testing.T) {
			project, source, service, _ := localFixture(t)
			if err := os.WriteFile(filepath.Join(project, ProjectFilename), []byte("schemaVersion: 1\nagents: [codex]\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := service.InstallLocal(t.Context(), project, source, false); err != nil {
				t.Fatal(err)
			}
			var reason, fix string
			switch name {
			case "missing":
				if err := os.RemoveAll(source); err != nil {
					t.Fatal(err)
				}
				reason = "Restore it, or remove the dependency with " + cli.ProjectCommand(project, "acr", "uninstall", "github:owner/plugin")
				fix = "Restore the local directory"
			case "unauthorized":
				t.Setenv("ACR_STATE_HOME", t.TempDir())
				reason, fix = "not authorized", cli.ProjectCommand(project, "acr", "install", "file:"+source, "--lock-only")
			case "unusable-store":
				t.Setenv("ACR_STATE_HOME", filepath.Join(project, "state"))
				reason, fix = "local authorization store is unavailable", "Correct the authorization store location or permissions"
			case "changed":
				if err := os.WriteFile(filepath.Join(source, "guidance.md"), []byte("edit"), 0600); err != nil {
					t.Fatal(err)
				}
				reason = "local files no longer match the lock"
			case "unlocked":
				if err := os.Remove(filepath.Join(project, LockFilename)); err != nil {
					t.Fatal(err)
				}
				reason = "not locked"
			}
			checkReportInstall(t, project, reason, fix)
		})
	}
}

func TestTwoMissingDirectoriesOfferNoUninstall(t *testing.T) {
	t.Parallel()
	declare := func(name string) Declaration {
		return Declaration{Source: "github:owner/" + name, Requested: RequestedLocal, Path: name}
	}
	list := describeDependencies(t.TempDir(), State{Project: Project{Dependencies: []Declaration{declare("one"), declare("two")}}})
	if strings.Count(list.recovery, "is unavailable. Restore it\n") != 2 || strings.Contains(list.recovery, "uninstall") {
		t.Fatal(list.recovery)
	}
}

func TestInstallAfterVendoredReport(t *testing.T) {
	for _, name := range []string{"missing", "edited", "unlocked", "unlocked-missing"} {
		t.Run(name, func(t *testing.T) {
			project, lock := writeVendorFixture(t)
			state := State{Project: Project{SchemaVersion: VendorSchemaVersion, Agents: []string{"codex"}, Dependencies: []Declaration{{Source: lock.Source, Requested: "vendored"}}}, Lock: Lockfile{SchemaVersion: VendorSchemaVersion, Dependencies: []LockedDependency{lock}}}
			reason, fix := "vendored content", "restore the vendored tree from version control"
			if strings.HasPrefix(name, "unlocked") {
				state.Lock.Dependencies = nil
				reason = "not locked"
			}
			if err := WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(project, ".agents/vendor/example/orphan")
			switch name {
			case "missing", "unlocked-missing":
				if err := os.RemoveAll(path); err != nil {
					t.Fatal(err)
				}
			case "edited":
				if err := os.WriteFile(filepath.Join(path, "rules/always.md"), []byte("edit"), 0600); err != nil {
					t.Fatal(err)
				}
			default:
				fix = ""
			}
			checkReportInstall(t, project, reason, fix)
		})
	}
}

func TestInstallAfterTesslReport(t *testing.T) {
	for _, d := range []Declaration{
		{Source: "tessl:owner/one", Requested: "1.0.0"},
		{Source: "tessl:owner/one", Requested: "latest"},
		{Source: "tessl:owner/one", Requested: "latest", Hold: &Hold{Pin: "1.0.0", Rejected: "2.0.0"}},
	} {
		project := t.TempDir()
		state := State{Project: Project{SchemaVersion: TesslProjectSchemaVersion, Agents: []string{"codex"}, Freshness: "none", Dependencies: []Declaration{d}}, Lock: Lockfile{SchemaVersion: TesslLockSchemaVersion}}
		if err := WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		checkReportInstall(t, project, "not locked", cli.ProjectCommand(project, "acr", "install", d.Source+"@"+d.Requested))
	}
}

func checkReportInstall(t *testing.T, project, reason, fix string) {
	t.Helper()
	binary := localCallerBinary(t)
	run := func(command string) (string, error) {
		cmd := exec.Command(binary, command, "--project", project)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return stderr.String(), err
		}
		return strings.TrimSpace(string(out)), nil
	}
	report, err := run("list")
	lines := strings.Split(report, "\n")
	if err != nil || len(lines) < 2 || !strings.Contains(lines[0], reason) || !strings.Contains(lines[1], "was reviewed or committed, restore it first") || !strings.HasSuffix(lines[len(lines)-1], cli.ProjectCommand(project, "acr", "install")) {
		t.Fatalf("list: %v, %s", err, report)
	}
	got, err := run("install")
	if fix != "" {
		if err == nil || !strings.Contains(got, fix) {
			t.Fatalf("install: %v, %s", err, got)
		}
		return
	}
	if err != nil {
		t.Fatalf("install: %v, %s", err, got)
	}
	report, err = run("list")
	if err != nil || strings.Contains(report, "restore it first") {
		t.Fatalf("after install: %v, %s", err, report)
	}
}

func TestUnsupportedLockKindInstallAdvice(t *testing.T) {
	root, _ := mixedOutdatedProject(t)
	path := filepath.Join(root, LockFilename)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(data, []byte("kind: release"), []byte("kind: future"), 1), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(localCallerBinary(t), "install", "--project", root).CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("unsupported kind")) || !bytes.Contains(out, []byte("restore the reviewed lock or use the ACR version that wrote it")) {
		t.Fatalf("install: %v, %s", err, out)
	}
}

func TestReportsNameEveryUnlockedPin(t *testing.T) {
	project := t.TempDir()
	state := State{Project: Project{SchemaVersion: TesslProjectSchemaVersion, Dependencies: []Declaration{
		{Source: "tessl:owner/first", Requested: "1.0.0"},
		{Source: "tessl:owner/second", Requested: "2.0.0"},
	}}, Lock: Lockfile{SchemaVersion: TesslLockSchemaVersion}}
	if err := WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(project, LockFilename)); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"list", "outdated"} {
		var out, stderr bytes.Buffer
		if exit := cli.New(&out, &stderr, NewApplication(nil), cli.Build{}).Run(t.Context(), []string{command, "--project", project}); exit != 0 {
			t.Fatal(stderr.String())
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != 3 || lines[0] != "tessl:owner/first: not locked" || lines[1] != "tessl:owner/second: not locked" || !strings.HasSuffix(lines[2], cli.ProjectCommand(project, "acr", "install")) {
			t.Fatal(out.String())
		}
	}
}
