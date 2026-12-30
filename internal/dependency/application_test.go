package dependency

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestApplicationInstallDefaultsToLatestAndWritesLock(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	commit := strings.Repeat("a", 40)
	remote := &fakeGitHub{
		latest:   Release{ID: 10, Tag: "v1.0.0"},
		commits:  map[string]string{"refs/tags/v1.0.0": commit},
		archives: map[string][]byte{commit: packageArchive(t, "1.0.0", "installed\n")},
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	runner := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"})

	exitCode := runner.Run(context.Background(), []string{"install", "github:owner/plugin", "--project", root, "--json"})

	if exitCode != cli.ExitSuccess || stderr.Len() != 0 {
		t.Fatalf("Run(install) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
	}
	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			Changed bool `json:"changed"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil || !envelope.OK || !envelope.Result.Changed {
		t.Fatalf("decode install output %q: envelope = %#v, err = %v", stdout.String(), envelope, err)
	}
	state, err := LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Requested != "latest" {
		t.Fatalf("project dependencies = %#v, want latest declaration", state.Project.Dependencies)
	}
	if len(state.Lock.Dependencies) != 1 || state.Lock.Dependencies[0].Commit != commit || state.Lock.Dependencies[0].ReleaseID != 10 {
		t.Fatalf("locked dependencies = %#v", state.Lock.Dependencies)
	}
}

// With no agents selected an install only locks, so the receipt says so.
func TestNamedInstallReceipt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	commit := strings.Repeat("a", 40)
	release := Release{ID: 10, Tag: "v1.0.0"}
	app := NewApplication(&fakeGitHub{
		latest:   release,
		releases: map[string]Release{release.Tag: release},
		commits:  map[string]string{"refs/tags/v1.0.0": commit},
		archives: map[string][]byte{commit: packageArchive(t, "1.0.0", "installed\n")},
	})
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"owner/plugin", "--dry-run"}, "Would lock github:owner/plugin v1.0.0 (tracks latest)"},
		{[]string{"owner/plugin@v1.0.0", "--lock-only"}, "Locked github:owner/plugin v1.0.0 (pinned)"},
		{[]string{"owner/plugin", "--if-missing"}, "Already locked github:owner/plugin v1.0.0 (pinned)"},
		{[]string{"owner/plugin"}, "Locked github:owner/plugin v1.0.0 (tracks latest)"},
	} {
		stdout, stderr, code := runApplication(t, app, append([]string{"install", "--project", root, "--non-interactive"}, tc.args...)...)
		if code != 0 || !strings.Contains(stdout, tc.want) {
			t.Errorf("%v: exit %d, stdout %q, stderr %q, want %q", tc.args, code, stdout, stderr, tc.want)
		}
	}
}

func TestRollbackInstallReceipt(t *testing.T) {
	t.Parallel()
	rejected := strings.Repeat("d", 40)
	root := latestProject(t, rejectedTag, rejected)
	app := NewApplication(rollbackRemote(t, strings.Repeat("7", 40), rejected))
	out, stderr, code := runApplication(t, app, "install", heldSource+"@"+heldTag, "--hold", "--project", root)
	if code != 0 || !strings.Contains(out, "held after rolling back "+rejectedTag) || strings.Contains(out, "Held behind a rollback barrier: "+heldSource) {
		t.Fatalf("rollback receipt: exit %d, stdout %q, stderr %q", code, out, stderr)
	}
}

func TestLocalInstallReceipt(t *testing.T) {
	root, source, _, remote := localFixture(t)
	for _, flag := range []string{"--dry-run", "--lock-only"} {
		stdout, stderr, code := runApplication(t, NewApplication(remote), "install", "file:"+source, "--project", root, flag, "--non-interactive")
		if code != 0 || !strings.Contains(stdout, "github:owner/plugin 1.0.0 from "+source) || strings.Contains(stdout, "(pinned") ||
			flag == "--dry-run" && strings.Contains(stdout, "(authorized on this machine)") {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", flag, code, stdout, stderr)
		}
	}
}

func TestChangeFollowUp(t *testing.T) {
	for _, tc := range []struct {
		command                           cli.Command
		changed, lockOnly, dryRun, follow bool
	}{
		{cli.CommandInstall, true, false, false, false},
		{cli.CommandUpdate, false, true, false, true},
		{cli.CommandInstall, true, true, true, false},
		{cli.CommandResume, true, false, false, false},
		{cli.CommandResume, false, false, false, false},
	} {
		output := changeOutput(cli.Invocation{Command: tc.command, LockOnly: tc.lockOnly, DryRun: tc.dryRun}, ChangeResult{Changed: tc.changed, proposed: &State{Project: Project{Agents: []string{"codex"}}}}, nil)
		message := output.Message
		if strings.Contains(message, "Run `acr realize`") != tc.follow {
			t.Errorf("%+v: got %q", tc, message)
		}
	}
}

func TestApplicationMalformedArchiveLeavesProjectUnchanged(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	commit := strings.Repeat("b", 40)
	remote := &fakeGitHub{
		latest:   Release{ID: 20, Tag: "v2.0.0"},
		commits:  map[string]string{"refs/tags/v2.0.0": commit},
		archives: map[string][]byte{commit: []byte("not an archive")},
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	runner := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"})

	exitCode := runner.Run(context.Background(), []string{"install", "github:owner/plugin", "--project", root, "--json"})

	if exitCode != cli.ExitOperational || stdout.Len() != 0 {
		t.Fatalf("Run(install malformed) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), `"code":"dependency_operation_failed"`) || !strings.Contains(stderr.String(), "valid GitHub tarball") {
		t.Fatalf("Run(install malformed) stderr = %q, want structured actionable error", stderr.String())
	}
	for _, relative := range []string{ProjectFilename, LockFilename} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(relative))); !os.IsNotExist(err) {
			t.Fatalf("failed install created %s: %v", relative, err)
		}
	}

	textStdout, textStderr, textExit := runApplication(t, NewApplication(remote), "install", "github:owner/plugin", "--project", root)
	if textExit != cli.ExitOperational || textStdout != "" {
		t.Fatalf("text install exit = %d, stdout = %q, stderr = %q", textExit, textStdout, textStderr)
	}
	if !strings.Contains(textStderr, "valid GitHub tarball") || !strings.Contains(textStderr, "\nReport persistent failures at https://github.com/jbaruch/agentic-context-registry/issues\n") || strings.Contains(textStderr, usageGuidance) {
		t.Fatalf("text install stderr = %q, want operational guidance without usage guidance", textStderr)
	}
	if !strings.HasPrefix(textStderr, "acr install: ") {
		t.Fatalf("text install stderr = %q, want the install diagnostic prefix", textStderr)
	}
}

func TestApplicationDowngradeRequiresAnExplicitChoice(t *testing.T) {
	t.Parallel()

	rejectedCommit := strings.Repeat("d", 40)
	root := latestProject(t, rejectedTag, rejectedCommit)
	remote := rollbackRemote(t, strings.Repeat("7", 40), rejectedCommit)
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(context.Background(), []string{"install", heldSource + "@" + heldTag, "--project", root, "--json"})

	if exitCode != cli.ExitUsage || stdout.Len() != 0 {
		t.Fatalf("Run(downgrade) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
	}
	var envelope struct {
		OK    bool `json:"ok"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil {
		t.Fatalf("decode %q: %v", stderr.String(), err)
	}
	if envelope.OK || envelope.Error.Code != "downgrade_choice_required" {
		t.Fatalf("error envelope = %#v", envelope)
	}
	if !strings.Contains(envelope.Error.Message, "--hold") || !strings.Contains(envelope.Error.Message, "--pin") {
		t.Fatalf("error message %q does not name both non-interactive choices", envelope.Error.Message)
	}
}

func TestApplicationPersistsFreshnessAfterSuccessfulInstall(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		flag   string
		policy string
	}{
		{name: "default", policy: "install"},
		{name: "outdated", flag: "outdated", policy: "outdated"},
		{name: "install", flag: "install", policy: "install"},
		{name: "none", flag: "none", policy: "none"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			args := []string{"install", "--project", root, "--non-interactive"}
			if test.flag != "" {
				args = append(args, "--freshness", test.flag)
			}
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			exitCode := cli.New(&stdout, &stderr, NewApplication(&fakeGitHub{}), cli.Build{Version: "test"}).Run(context.Background(), args)
			if exitCode != cli.ExitSuccess || stderr.Len() != 0 {
				t.Fatalf("Run(install) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
			}
			state, err := LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			if state.Project.Freshness != test.policy {
				t.Fatalf("freshness = %q, want %q", state.Project.Freshness, test.policy)
			}
		})
	}
}
