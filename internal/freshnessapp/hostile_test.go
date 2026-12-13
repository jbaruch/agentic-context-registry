package freshnessapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
)

func TestHostileCLIFreshnessRunUsesStoredPolicyWhenFlagOmitted(t *testing.T) {
	t.Parallel()

	project := t.TempDir()
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Freshness: "install"},
		Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
	}
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	checker := &fakeOutdatedChecker{}
	reconciler := &fakeReconciler{}
	realizer := &fakeRealizer{}
	runner := NewRunner(freshness.Store{BaseDirectory: t.TempDir()}, func() time.Time { return runnerNow }, checker).WithInstall(reconciler, realizer)
	stdout, stderr, exitCode := runFreshnessCLI(t, &Application{runner: runner, fallback: cli.UnavailableApplication{}}, project, "", true)
	if exitCode != cli.ExitSuccess {
		t.Fatalf("exit = %d stdout=%q stderr=%q", exitCode, stdout, stderr)
	}
	if reconciler.calls != 1 || checker.calls != 0 {
		t.Fatalf("stored install policy invoked outdated=%d install=%d; agents.yaml must be the source of truth when --policy is omitted", checker.calls, reconciler.calls)
	}

	stdout, stderr, exitCode = runFreshnessCLI(t, &Application{runner: runner, fallback: cli.UnavailableApplication{}}, project, "outdated", true)
	if exitCode != cli.ExitSuccess {
		t.Fatalf("explicit outdated exit = %d stdout=%q stderr=%q", exitCode, stdout, stderr)
	}
	if reconciler.calls != 1 || checker.calls != 1 {
		t.Fatalf("explicit outdated policy invoked outdated=%d install=%d; --policy must override agents.yaml", checker.calls, reconciler.calls)
	}
}

func TestHostileRunnerSymlinkSharesThrottleAndTwoProjectsDoNot(t *testing.T) {
	t.Parallel()

	parent := t.TempDir()
	realRoot := filepath.Join(parent, "project")
	if err := os.Mkdir(realRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(parent, "alias")
	if err := os.Symlink(realRoot, alias); err != nil {
		t.Fatal(err)
	}
	store := freshness.Store{BaseDirectory: t.TempDir()}
	if err := store.Write(realRoot, runnerNow, freshness.PolicyOutdated, freshness.OutcomeOK); err != nil {
		t.Fatal(err)
	}
	checker := &fakeOutdatedChecker{}
	result, err := NewRunner(store, func() time.Time { return runnerNow.Add(freshness.Window - time.Second) }, checker).Run(context.Background(), alias, freshness.PolicyOutdated)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Throttled || checker.calls != 0 {
		t.Fatalf("symlink spelling did not share throttle: %#v calls=%d", result, checker.calls)
	}

	other := t.TempDir()
	otherChecker := &fakeOutdatedChecker{}
	otherResult, err := NewRunner(store, func() time.Time { return runnerNow.Add(freshness.Window - time.Second) }, otherChecker).Run(context.Background(), other, freshness.PolicyOutdated)
	if err != nil {
		t.Fatal(err)
	}
	if otherResult.Throttled || otherChecker.calls != 1 {
		t.Fatalf("distinct project was silenced by another project's timer: %#v calls=%d", otherResult, otherChecker.calls)
	}
}

type offlineGitHub struct{}

func (offlineGitHub) LatestRelease(context.Context, dependency.Repository) (dependency.Release, error) {
	return dependency.Release{}, &dependency.RemoteError{Err: errors.New("network unreachable")}
}

func (offlineGitHub) ReleaseByTag(context.Context, dependency.Repository, string) (dependency.Release, error) {
	return dependency.Release{}, errors.New("unexpected ReleaseByTag")
}

func (offlineGitHub) ResolveCommit(context.Context, dependency.Repository, string) (string, error) {
	return "", errors.New("unexpected ResolveCommit")
}

func (offlineGitHub) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	return nil, errors.New("unexpected DownloadArchive")
}

func (offlineGitHub) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	return nil, errors.New("unexpected DownloadReleaseAsset")
}

func TestHostileApplicationFreshnessRunOfflineJSON(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("ACR_STATE_HOME", stateHome)
	project := t.TempDir()
	state := dependency.State{
		Project: dependency.Project{
			SchemaVersion: dependency.CurrentSchemaVersion, Freshness: "outdated",
			Dependencies: []dependency.Declaration{{Source: "github:owner/plugin", Requested: "latest"}},
		},
		Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.LockedDependency{{
			Source: "github:owner/plugin", Requested: "latest", Kind: dependency.ResolutionRelease,
			ReleaseID: 1, Tag: "v1.0.0", Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0",
			ContentHash: "sha256:" + strings.Repeat("a", 64),
		}}},
	}
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, exitCode := runFreshnessCLI(t, NewApplication(offlineGitHub{}), project, "outdated", true)
	if exitCode != cli.ExitOperational {
		t.Fatalf("exit = %d stdout=%q stderr=%q", exitCode, stdout, stderr)
	}
	if strings.Count(strings.TrimSpace(stdout), "\n") != 0 {
		t.Fatalf("stdout = %q, want one JSON line", stdout)
	}
	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			Notices []cli.Notice `json:"notices"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("JSON stdout %q: %v", stdout, err)
	}
	if envelope.OK || len(envelope.Result.Notices) != 1 || envelope.Result.Notices[0].Code != CodeOffline {
		t.Fatalf("envelope = %#v", envelope)
	}
	if !strings.Contains(stderr, CodeOffline+": ") {
		t.Fatalf("stderr = %q", stderr)
	}
}

func runFreshnessCLI(t *testing.T, application cli.Application, project, policy string, jsonOut bool) (string, string, int) {
	t.Helper()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	args := []string{"freshness", "run", "--project", project}
	if policy != "" {
		args = append(args, "--policy", policy)
	}
	if jsonOut {
		args = append(args, "--json")
	}
	exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).Run(context.Background(), args)
	return stdout.String(), stderr.String(), exitCode
}
