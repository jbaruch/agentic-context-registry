package dependency

import (
	"bytes"
	"context"
	"encoding/json"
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
		heldSource + " held at " + heldTag + " after rolling back " + rejectedTag,
		"github:owner/beyond held at " + heldTag + " after rolling back " + rejectedTag + ". v1.4.1 is available.\nRun acr resume github:owner/beyond --project '" + root + "'",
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
	want := heldSource + " held at " + heldTag + " after rolling back " + rejectedTag + ". No newer release is available."
	if strings.TrimSpace(output) != want {
		t.Fatalf("outdated = %q, want %q", output, want)
	}
}

func TestHoldJSONStdoutDistinctFromTextNotices(t *testing.T) {
	t.Parallel()

	root, remote := mixedOutdatedProject(t)
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(context.Background(), []string{"outdated", "--project", root, "--json"})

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
			if row.Hold == nil || row.ResumeCommand == "" {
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
	if got := listMessage(rows, "My Project"); strings.Contains(got, "\n") || !strings.Contains(got, "Run acr install --project 'My Project'") {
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
