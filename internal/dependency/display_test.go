package dependency

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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
	want := "github:owner/plugin 1.0.0 from " + source + " (authorized on this machine)\nKeep machine-specific entries in " + ProjectFilename + " and " + LockFilename + " out of commits."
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
		got := projectNextSteps("-demo", State{Project: Project{Dependencies: []Declaration{row.Declaration}}}, false).message()
		if !strings.Contains(got, tc.want) || !strings.Contains(got, "--project=-demo") {
			t.Errorf("%s: %s", tc.source, got)
		}
	}
}

func TestProjectControlCharactersInRecovery(t *testing.T) {
	t.Parallel()
	row := DependencyStatus{Declaration: Declaration{Source: heldSource, Requested: "latest"}}
	got := projectNextSteps("-bad\nproj", State{Project: Project{Dependencies: []Declaration{row.Declaration}}}, false).recovery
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
		if len(lines) < 4 || !strings.Contains(plain, heldSource+" ") || !strings.HasPrefix(lines[0], "github:owner/local: local files changed") || !strings.Contains(lines[1], "also updates packages tracking latest. To repair, run "+cli.ProjectCommand(root, "acr", "install")) {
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
		if len(envelope.Result.Notices) == 0 || envelope.Result.Notices[0].Message != strings.Join(lines[:2], "\n") {
			t.Fatal(out.String())
		}
	}
}

func TestTwoMissingDirectoriesOfferNoUninstall(t *testing.T) {
	t.Parallel()
	declare := func(name string) Declaration {
		return Declaration{Source: "github:owner/" + name, Requested: RequestedLocal, Path: name}
	}
	list := projectNextSteps(t.TempDir(), State{Project: Project{Dependencies: []Declaration{declare("one"), declare("two")}}}, false)
	if strings.Count(list.recovery, "is missing or inaccessible.") != 2 || strings.Contains(list.recovery, "uninstall") {
		t.Fatal(list.recovery)
	}
}

func TestListRepair(t *testing.T) {
	binary := localCallerBinary(t)
	t.Setenv("PATH", filepath.Dir(binary)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(t.TempDir())
	for _, agents := range [][]string{nil, {"codex"}} {
		for _, tc := range []struct {
			name, reason, prerequisite string
		}{
			{"local missing", "is missing", "Restore the local directory"},
			{"local missing rule", "guidance.md", "Fix the local package"},
			{"local renamed", "manifest identifies", "Restore the original package name"},
			{"local edited", "local files changed", ""},
			{"local unauthorized", "not authorized", ""},
			{"local edited sibling", "local files changed", ""},
			{"local unlocked", "not locked", ""},
			{"local unusable store", "authorization store is unavailable", "Correct the authorization store location or permissions"},
			{"vendor missing", "vendored content", "restore the vendored tree from version control"},
			{"vendor edited", "vendored content", "restore the vendored tree from version control"},
			{"vendor unlocked project version", "not locked", ""},
			{"vendor unlocked", "not locked", ""},
			{"vendor unlocked missing rule", "not locked", "restore the vendored tree from version control"},
			{"vendor unlocked missing", "not locked", "restore the vendored tree from version control"},
		} {
			t.Run(tc.name+"/"+strings.Join(agents, ""), func(t *testing.T) {
				t.Setenv("ACR_STATE_HOME", t.TempDir())
				var project, path, originalStore string
				if strings.HasPrefix(tc.name, "vendor") {
					var lock LockedDependency
					project, lock = writeVendorFixture(t)
					state := State{
						Project: Project{SchemaVersion: VendorSchemaVersion, Agents: agents, Dependencies: []Declaration{{Source: lock.Source, Requested: "vendored"}}},
						Lock:    Lockfile{SchemaVersion: VendorSchemaVersion, Dependencies: []LockedDependency{lock}},
					}
					if strings.Contains(tc.name, "unlocked") {
						state.Lock.Dependencies = nil
					}
					if err := WriteState(project, state); err != nil {
						t.Fatal(err)
					}
					path = filepath.Join(project, ".agents/vendor/example/orphan")
					if tc.name == "vendor unlocked project version" {
						writeLocalTestFile(t, project, "tessl.json", `{"dependencies":{"example/orphan":{"version":"legacy"}}}`, 0644)
						writeLocalTestFile(t, path, ".tessl-plugin/plugin.json", `{"name":"example/orphan","rules":["rules"]}`, 0644)
					}
					if tc.name == "vendor unlocked missing rule" {
						writeLocalTestFile(t, path, ".tessl-plugin/plugin.json", `{"version":"legacy","rules":["rules/always.md"]}`, 0644)
						path = filepath.Join(path, "rules/always.md")
					}
					if tc.name == "vendor edited" {
						writeLocalTestFile(t, path, "rules/always.md", "edited", 0644)
					}
				} else {
					var service *Service
					project, path, service, _ = localFixture(t)
					if len(agents) > 0 {
						writeLocalTestFile(t, project, ProjectFilename, "schemaVersion: 1\nagents: [codex]\n", 0600)
					}
					if tc.name == "local edited sibling" {
						sibling := filepath.Join(t.TempDir(), "acr tests")
						if err := os.Mkdir(sibling, 0700); err != nil {
							t.Fatal(err)
						}
						if err := ExtractPackageArchive(packageArchiveFor(t, "owner/sibling", "1.0.0", "original\n"), sibling); err != nil {
							t.Fatal(err)
						}
						if _, err := service.InstallLocal(t.Context(), project, sibling, false); err != nil {
							t.Fatal(err)
						}
						t.Setenv("ACR_STATE_HOME", t.TempDir())
					}
					if _, err := service.InstallLocal(t.Context(), project, path, false); err != nil {
						t.Fatal(err)
					}
					switch tc.name {
					case "local missing rule":
						path = filepath.Join(path, "guidance.md")
					case "local renamed":
						path = filepath.Join(path, "agent-plugin.yaml")
					case "local edited", "local edited sibling":
						writeLocalTestFile(t, path, "guidance.md", "edited", 0644)
					case "local unauthorized":
						t.Setenv("ACR_STATE_HOME", t.TempDir())
					case "local unusable store":
						originalStore = os.Getenv("ACR_STATE_HOME")
						t.Setenv("ACR_STATE_HOME", filepath.Join(project, "state"))
					case "local unlocked":
						if err := os.Remove(filepath.Join(project, LockFilename)); err != nil {
							t.Fatal(err)
						}
					}
				}
				backup := filepath.Join(t.TempDir(), "original")
				if strings.Contains(tc.name, "missing") || tc.name == "local renamed" {
					if err := os.Rename(path, backup); err != nil {
						t.Fatal(err)
					}
				}
				if tc.name == "local renamed" {
					data, err := os.ReadFile(backup)
					if err != nil {
						t.Fatal(err)
					}
					writeLocalTestFile(t, filepath.Dir(path), filepath.Base(path), strings.ReplaceAll(string(data), "owner/plugin", "owner/renamed"), 0644)
				}
				run := func(exit int, args ...string) string {
					t.Helper()
					cmd := exec.Command(binary, append(args, "--project", project)...)
					var stdout, stderr bytes.Buffer
					cmd.Stdout, cmd.Stderr = &stdout, &stderr
					err := cmd.Run()
					if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != exit {
						t.Fatalf("%v: %v\n%s%s", args, err, &stdout, &stderr)
					}
					if slices.Contains(args, "--json") && stdout.Len() > 0 {
						return stdout.String()
					}
					return strings.TrimSpace(stdout.String() + stderr.String())
				}
				report := run(0, "list")
				if other := run(0, "outdated"); other != report {
					t.Fatalf("outdated: %s; list: %s", other, report)
				}
				state, err := LoadState(project)
				if err != nil {
					t.Fatal(err)
				}
				for _, d := range state.Project.Dependencies {
					row := d.Source + " "
					if d.Requested == "vendored" && len(state.Lock.Dependencies) != 0 {
						row += "vendored legacy"
					}
					if d.Requested == RequestedLocal && len(state.Lock.Dependencies) != 0 {
						row += "1.0.0 from "
					}
					if !strings.Contains(report, "\n"+row) {
						t.Fatal(report)
					}
				}
				if strings.HasPrefix(tc.name, "local") && strings.Count(report, "out of commits.") != 1 {
					t.Fatal(report)
				}
				report, _, _ = strings.Cut(report, "\n\n")
				if !strings.Contains(report, tc.reason) || !strings.Contains(report, tc.prerequisite) {
					t.Fatal(report)
				}

				checkAdvice := func(exit int, args ...string) {
					t.Helper()
					got := run(exit, args...)
					if !strings.Contains(got, report) {
						t.Fatalf("%v advice differs from list:\n%s\nwant:\n%s", args, got, report)
					}
				}
				checkJSON := func(exit int, args ...string) {
					t.Helper()
					got := run(exit, append(args, "--json")...)
					var envelope struct {
						Result struct {
							Notices  []cli.Notice
							FollowUp string
						}
						Error struct{ Message string }
					}
					if err := json.Unmarshal([]byte(got), &envelope); err != nil {
						t.Fatal(err, got)
					}
					for _, notice := range envelope.Result.Notices {
						if strings.HasSuffix(notice.Message, strings.ReplaceAll(report, "\n", "; ")) {
							return
						}
					}
					if envelope.Result.FollowUp != report && !strings.HasSuffix(envelope.Error.Message, strings.ReplaceAll(report, "\n", "; ")) {
						t.Fatalf("%v JSON advice differs from list: %s", args, got)
					}
				}
				checkAdvice(0, "freshness", "run", "--policy", "outdated")
				if tc.name != "local unusable store" {
					// This local authorization succeeds without repairing any sibling.
					other := t.TempDir()
					if err := ExtractPackageArchive(packageArchiveFor(t, "owner/other", "1.0.0", "other\n"), other); err != nil {
						t.Fatal(err)
					}
					checkAdvice(0, "install", "file:"+other, "--lock-only")
					if strings.HasPrefix(tc.name, "local") && tc.name != "local unauthorized" && strings.Count(run(0, "list"), "out of commits.") != 1 {
						t.Fatal("repeated local reminder")
					}
					checkAdvice(0, "uninstall", "github:owner/other", "--lock-only")
					checkJSON(0, "install", "file:"+other, "--lock-only")
				}
				if tc.name == "local edited" && len(agents) == 0 {
					got := run(1, "freshness", "run", "--policy", "install")
					if !strings.Contains(got, LockFilename) || !strings.Contains(got, "no agent") || strings.Contains(got, "install --dry-run") || strings.Contains(run(0, "list"), tc.reason) {
						t.Fatal(got)
					}
					return
				}
				if tc.prerequisite != "" || strings.Contains(report, "To authorize and refresh") || tc.name == "local unauthorized" {
					before := localStateBytes(t, project)
					checkAdvice(1, "install")
					if tc.name == "local unauthorized" || tc.name == "vendor missing" {
						const source = "tessl:acme/new@1.2.3"
						got := run(1, "install", source, "--dry-run")
						if !strings.Contains(got, report) || strings.Count(got, source) != 1 ||
							!strings.HasSuffix(got, "acr install --dry-run --project '"+project+"' -- "+source) {
							t.Errorf("expected the on-disk repairs then the original install: %s", got)
						}
					}
					checkJSON(1, "install", "--lock-only")
					checkAdvice(1, "freshness", "run", "--policy", "install")
					got := run(1, "freshness", "run", "--policy", "install")
					if !strings.Contains(got, "The last update check failed. No new check ran.\n"+report) {
						t.Errorf("throttled repair: %s", got)
					}
					checkJSON(1, "freshness", "run", "--policy", "install")
					if after := localStateBytes(t, project); !slices.Equal(before, after) {
						t.Fatalf("refusal changed dependency state: %v", after)
					}
				}
				switch tc.name {
				case "local missing rule", "local renamed", "local missing", "vendor missing", "vendor unlocked missing", "vendor unlocked missing rule":
					if tc.name == "local renamed" {
						if err := os.Remove(path); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Rename(backup, path); err != nil {
						t.Fatal(err)
					}
				case "vendor edited":
					writeLocalTestFile(t, path, "rules/always.md", "Always.\n", 0644)
				case "local unusable store":
					t.Setenv("ACR_STATE_HOME", originalStore)
				}
				lines := strings.Split(report, "\n")
				_, install, ok := strings.Cut(lines[len(lines)-1], "To repair, run ")
				want := cli.ProjectCommand(project, "acr", "install")
				if tc.name == "local unauthorized" {
					want = cli.ProjectCommand(project, "acr", "install", "file:"+path)
					if strings.Count(report, "acr install") != 1 {
						t.Fatal(report)
					}
				}
				if !ok || install != want {
					t.Fatal(report)
				}
				execute := func(command string) string {
					t.Helper()
					out, err := exec.Command("sh", "-c", command).CombinedOutput()
					if err != nil {
						t.Fatalf("%s: %v, %s", command, err, out)
					}
					return string(out)
				}
				if tc.name == "local edited sibling" {
					authorize, ok := strings.CutPrefix(lines[len(lines)-2], "1. To authorize and refresh this directory, run ")
					if !ok || !strings.Contains(authorize, "--lock-only") || !strings.HasPrefix(lines[len(lines)-1], "2. ") {
						t.Fatal(report)
					}
					result := execute(authorize)
					advice, _, _ := strings.Cut(run(0, "list"), "\n\n")
					if !strings.Contains(result, advice) || strings.Contains(result, "acr realize") {
						t.Fatal(result)
					}
				}
				execute(install)
				if tc.name == "local unauthorized" {
					result := run(0, "install", "file:"+path, "--lock-only")
					_, rest, offered := strings.Cut(result, "Run `")
					if offered != (len(agents) > 0) {
						t.Fatal(result)
					}
					if offered {
						command, _, _ := strings.Cut(rest, "`")
						execute(command)
					}
				}
				healthy := " (authorized on this machine)"
				if strings.HasPrefix(tc.name, "vendor") {
					healthy = "vendored legacy sha256:"
				}
				if after := run(0, "list"); strings.Contains(after, "To repair, run ") || !strings.Contains(after, healthy) {
					t.Fatalf("after repair: %s", after)
				}
			})
		}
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
		for _, instruction := range []string{
			"tessl:owner/first: not locked", "tessl:owner/second: not locked",
			cli.ProjectCommand(project, "acr", "install", "tessl:owner/first@1.0.0", "--lock-only"),
			cli.ProjectCommand(project, "acr", "install", "tessl:owner/second@2.0.0", "--lock-only"),
			"To repair, run " + cli.ProjectCommand(project, "acr", "install"),
		} {
			index := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, instruction) })
			if index < 0 {
				t.Fatalf("missing or out-of-order %q in %s", instruction, out.String())
			}
			lines = lines[index+1:]
		}
	}
}
