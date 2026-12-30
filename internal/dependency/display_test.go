package dependency

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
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
	rows := []DependencyStatus{{Declaration: Declaration{Source: heldSource, Requested: "latest"}}}
	if got := (dependencyList{rows: rows}).message("My Project"); strings.Contains(got, "\n") || !strings.Contains(got, "Run acr install --project 'My Project'") {
		t.Fatalf("list = %q", got)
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
		{"tessl:owner/plugin", "1.2.3", "acr install tessl:owner/plugin@1.2.3"},
		{"tessl:owner/plugin", "latest", "acr install tessl:owner/plugin@latest"},
		{"vendor:owner/plugin", "vendored", "vendored (not locked)"},
	} {
		row := DependencyStatus{Declaration: Declaration{Source: tc.source, Requested: tc.request}}
		got := describeDependencies("-demo", State{Project: Project{Dependencies: []Declaration{row.Declaration}}}).message("-demo")
		if !strings.Contains(got, tc.want) || !strings.Contains(got, "--project=-demo") {
			t.Errorf("%s: %s", tc.source, got)
		}
	}
}

func TestProjectControlCharactersInRecovery(t *testing.T) {
	t.Parallel()
	row := DependencyStatus{Declaration: Declaration{Source: heldSource, Requested: "latest"}}
	got := (dependencyList{rows: []DependencyStatus{row}}).message("-bad\nproj")
	if strings.Contains(got, "\n") || !strings.Contains(got, "--project=") || !strings.Contains(got, `\012`) {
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
	if !strings.Contains(got, heldSource+" (not locked)") || strings.Contains(got, "No newer release") || !strings.Contains(got, "stable") {
		t.Fatal(got)
	}
}

func TestLocalReportsShareInstalledAndRecoveryDetails(t *testing.T) {
	project, source, service, remote := localFixture(t)
	named := filepath.Join(source, "My Plugin")
	if err := os.Mkdir(named, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ExtractPackageArchive(packageArchive(t, "1.0.0", "original\n"), named); err != nil {
		t.Fatal(err)
	}
	if _, err := service.InstallLocal(t.Context(), project, named, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(named, named+".moved"); err != nil {
		t.Fatal(err)
	}
	list, err := loadDependencyList(project)
	if err != nil {
		t.Fatal(err)
	}
	if got := list.message(project); !strings.Contains(got, "local_source_unavailable") || !strings.Contains(got, "Restore the local directory") {
		t.Errorf("moved directory: %s", got)
	}
	if err := os.Rename(named+".moved", named); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_STATE_HOME", filepath.Join(project, "state"))
	list, err = loadDependencyList(project)
	if err != nil {
		t.Fatal(err)
	}
	if got := list.message(project); !strings.Contains(got, "ACR_STATE_HOME must be outside the project") || strings.Contains(got, "acr install") {
		t.Errorf("unusable store: %s", got)
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	for _, version := range []string{"1.0.0", "not locked"} {
		if version == "not locked" {
			if err := os.Remove(filepath.Join(project, LockFilename)); err != nil {
				t.Fatal(err)
			}
		}
		for _, cmd := range []string{"list", "outdated"} {
			var out, stderr bytes.Buffer
			if exit := cli.New(&out, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(t.Context(), []string{cmd, "--project", project}); exit != 0 {
				t.Fatal(stderr.String())
			}
			for _, want := range []string{version, "not authorized", "acr install 'file:" + named + "' --project '" + project + "'", "local_source_unauthorized"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("%s: missing %q in %q", cmd, want, out.String())
				}
			}
		}
	}
}

func TestRecoveryForTwoExactTesslPins(t *testing.T) {
	t.Parallel()
	project := t.TempDir()
	state := State{Project: Project{SchemaVersion: CurrentSchemaVersion, Freshness: "install", Dependencies: []Declaration{
		{Source: "tessl:owner/one", Requested: "1.0.0"},
		{Source: "tessl:owner/two", Requested: "2.0.0"},
	}}, Lock: Lockfile{SchemaVersion: CurrentSchemaVersion}}
	if err := WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(project, LockFilename)); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if exit := cli.New(&out, &stderr, NewApplication(nil), cli.Build{}).Run(t.Context(), []string{"list", "--project", project}); exit != 0 {
		t.Fatal(stderr.String())
	}
	if got := out.String(); strings.Contains(got, "acr install ") || strings.Count(got, LockFilename) != 1 ||
		!strings.Contains(got, "1.0.0") || !strings.Contains(got, "2.0.0") {
		t.Fatalf("missing project-wide lock recovery: %s", got)
	}
}

// These fixture operands contain no spaces. Preserve the quoted project as one argument.
func runPrintedSteps(t *testing.T, runner *cli.Runner, root, output string) {
	t.Helper()
	for line := range strings.SplitSeq(output, "\n") {
		command := strings.TrimPrefix(line, "Run ")
		if !strings.HasPrefix(command, "acr ") {
			continue
		}
		prefix, path, ok := strings.Cut(command, " --project ")
		if !ok || path != "'"+root+"'" {
			t.Fatalf("unexpected target in %q", command)
		}
		args := append(strings.Fields(strings.TrimPrefix(prefix, "acr ")), "--project", strings.Trim(path, "'"))
		if exit := runner.Run(t.Context(), args); exit != 0 {
			t.Fatalf("%s exited %d", command, exit)
		}
	}
}

func TestRecoveryForTwoUnauthorizedLocals(t *testing.T) {
	project, first, service, remote := localFixture(t)
	if err := os.WriteFile(filepath.Join(project, ProjectFilename), []byte("schemaVersion: 1\nagents: [codex]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	second := t.TempDir()
	if err := ExtractPackageArchive(packageArchiveFor(t, "owner/sibling", "2.0.0", "sibling"), second); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{first, second} {
		if _, err := service.InstallLocal(t.Context(), project, path, false); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	var out, stderr bytes.Buffer
	check := func(context.Context, *os.Root, *Project, []adapter.Package, cli.Command) error { return nil }
	runner := cli.New(&out, &stderr, NewApplicationWithPreflight(remote, check), cli.Build{})
	var recovery string
	firstStep := cli.ProjectCommand(project, cli.CommandInstall, "file:"+first, "--lock-only")
	secondStep := cli.ProjectCommand(project, cli.CommandInstall, "file:"+second)
	// The sibling checkout now contains a different package. Follow the
	// identity check and restore the right checkout before authorizing it.
	if err := os.Rename(second, second+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(second, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ExtractPackageArchive(packageArchiveFor(t, "owner/other", "1.0.0", "different"), second); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"list", "outdated"} {
		out.Reset()
		if exit := runner.Run(t.Context(), []string{command, "--project", project}); exit != 0 {
			t.Fatal(stderr.String())
		}
		if got := out.String(); !strings.Contains(got, firstStep+"\n"+secondStep) || strings.Count(got, "acr install ") != 2 || strings.Contains(got, "acr uninstall") || strings.Count(got, "local_source_unauthorized") != 2 {
			t.Fatalf("%s recovery: %s", command, got)
		}
		out.Reset()
		if exit := runner.Run(t.Context(), []string{command, "--project", project, "--json"}); exit != 0 {
			t.Fatal(stderr.String())
		}
		var envelope struct{ Result struct{ Recovery string } }
		if err := json.Unmarshal(out.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		recovery = envelope.Result.Recovery
		if !strings.Contains(envelope.Result.Recovery, firstStep+"\n"+secondStep) || strings.Count(out.String(), "acr install ") != 2 {
			t.Fatalf("%s JSON recovery: %s", command, out.String())
		}
	}
	if !strings.Contains(recovery, "verify each local manifest") || strings.Index(recovery, "verify") > strings.Index(recovery, firstStep) || !strings.Contains(recovery, "correct mismatches") {
		t.Fatalf("missing identity check before authorization: %s", recovery)
	}
	if err := os.Rename(second, second+".wrong"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(second+".saved", second); err != nil {
		t.Fatal(err)
	}
	runPrintedSteps(t, runner, project, recovery)
	statuses, err := service.List(project)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range statuses {
		if status.localAuthErr != nil || status.Locked == nil {
			t.Fatalf("recovery left %s unresolved: %v", status.Declaration.Source, status.localAuthErr)
		}
	}
}

// Tessl uses the default HTTP transport. Keep the fixture serial and offline.
func TestProjectResolutionRecovery(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{
		".tessl-plugin/plugin.json": `{"name":"acme/demo","version":"1.2.3","rules":["rules/review.md"]}`,
		"rules/review.md":           "Review the change.\n",
	} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		media := req.Header.Get("Accept")
		body := archive.Bytes()
		if media == "application/json" {
			body = []byte(`{"links":{"next":null},"data":[{"attributes":{"version":"2.1.0","archived":false}}]}`)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})

	exact := Declaration{Source: "tessl:acme/demo", Requested: "1.2.3"}
	held := Declaration{Source: exact.Source, Requested: "latest", Hold: &Hold{Pin: "1.0.0", Rejected: "2.0.0"}}
	local := Declaration{Source: "github:owner/local", Requested: RequestedLocal, Path: "local"}
	for _, tc := range []struct {
		name  string
		extra []Declaration
		want  string
	}{
		{"unauthorized", []Declaration{local}, "acr install file:local"},
		{"missing", []Declaration{local}, "acr uninstall " + local.Source},
		{"exact", []Declaration{exact}, "acr install tessl:acme/demo@1.2.3"},
		{"held", []Declaration{held}, "Restore the reviewed"},
		{"both", []Declaration{local, exact}, "--lock-only"},
		{"clear", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			root, remote := mixedOutdatedProject(t)
			remote.archives = map[string][]byte{
				strings.Repeat("2", 40): packageArchiveFor(t, "owner/sibling", "2.1.0", "new"),
				strings.Repeat("e", 40): packageArchiveFor(t, "owner/beyond", "1.4.1", "new"),
			}
			state, err := LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			state.Project.SchemaVersion = TesslProjectSchemaVersion
			state.Project.Freshness = "outdated"
			state.Project.Dependencies = append(state.Project.Dependencies, tc.extra...)
			if err := WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			if tc.name == "unauthorized" || tc.name == "both" {
				path := filepath.Join(root, local.Path)
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
				if err := ExtractPackageArchive(packageArchiveFor(t, "owner/local", "1.0.0", "local"), path); err != nil {
					t.Fatal(err)
				}
			}
			var out, stderr bytes.Buffer
			runner := cli.New(&out, &stderr, NewApplication(remote), cli.Build{})
			run := func(args ...string) string {
				t.Helper()
				out.Reset()
				if exit := runner.Run(t.Context(), append(args, "--project", root)); exit != 0 {
					t.Fatalf("%v: %s", args, stderr.String())
				}
				return out.String()
			}
			var steps string
			for _, command := range []string{"list", "outdated"} {
				plain, raw := run(command), run(command, "--json")
				var envelope struct{ Result struct{ Recovery string } }
				if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
					t.Fatal(err)
				}
				steps = envelope.Result.Recovery
				if tc.want == "" {
					if steps != "" || command == "outdated" && (!strings.Contains(plain, "Run acr update ") || !strings.Contains(plain, "Run acr resume ") || !strings.Contains(raw, "resumeCommand")) {
						t.Fatalf("lost row actions: %s / %s", plain, raw)
					}
					steps = plain
					continue
				}
				if !strings.Contains(steps, tc.want) || !strings.HasSuffix(strings.TrimSpace(plain), steps) ||
					strings.Contains(plain, "Run acr ") || strings.Contains(raw, "resumeCommand") || strings.Contains(raw, "acr resume ") || strings.Contains(raw, "acr update ") {
					t.Fatalf("unsafe %s advice: %s / %s", command, plain, raw)
				}
				if tc.name == "held" && (strings.Contains(plain, "acr install ") || strings.Contains(raw, "acr install ")) {
					t.Fatal(plain)
				}
				if slices.ContainsFunc(tc.extra, func(d Declaration) bool { return strings.HasPrefix(d.Source, "tessl:") }) && (!strings.HasPrefix(steps, "Restore the reviewed") || tc.name != "held" && !strings.Contains(steps, "accepts new content")) {
					t.Fatal(steps)
				}
			}
			if tc.name == "missing" {
				return
			} // The realization application runs the removal alternative.
			if tc.name == "held" {
				state.Lock.SchemaVersion = TesslLockSchemaVersion
				state.Lock.Dependencies = append(state.Lock.Dependencies, LockedDependency{
					Source: held.Source, Requested: held.Requested, Kind: ResolutionVersion, PackageVersion: held.Hold.Pin,
					ContentHash: "sha256:" + strings.Repeat("b", 64), Hold: &LockHold{RejectedTag: held.Hold.Rejected},
				})
				if err := WriteState(root, state); err != nil {
					t.Fatal(err)
				}
			}
			runPrintedSteps(t, runner, root, steps)
			final := run("outdated", "--json")
			if strings.Contains(final, `"recovery"`) || tc.name == "clear" && (strings.Contains(final, `"status":"update"`) || strings.Contains(final, "resumeCommand")) {
				t.Fatalf("still blocked or outdated: %s, %s", final, stderr.String())
			}
		})
	}
}
