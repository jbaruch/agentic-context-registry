package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/dependencytest"
	"github.com/jbaruch/agentic-context-registry/internal/versioncheck"
)

// noticeSource is the call-counting release source the notice tests inject
// in place of GitHub.
type noticeSource struct {
	mutex   sync.Mutex
	calls   int
	release dependency.Release
	err     error
}

func (source *noticeSource) LatestRelease(_ context.Context, _ dependency.Repository) (dependency.Release, error) {
	source.mutex.Lock()
	source.calls++
	source.mutex.Unlock()
	return source.release, source.err
}

func (source *noticeSource) count() int {
	source.mutex.Lock()
	defer source.mutex.Unlock()
	return source.calls
}

// noticeHarness isolates every process-wide input the notice reads — the
// state directory, HOME, the credential, the build identity — and replaces
// the clock, the source, the install environment and the terminal probe.
// A nil probe leaves the binary's own probe in place.
type noticeHarness struct {
	t      *testing.T
	store  versioncheck.Store
	clock  *journeyClock
	source *noticeSource
	remote *dependencytest.Remote
	probe  func(io.Writer) bool
	env    versioncheck.Environment
	// extra holds further versioncheck options a test adds, applied last.
	extra []versioncheck.Option
}

const (
	noticeRunningVersion = "1.2.3"
	noticeRunningCommit  = "abc123"
	noticeLatest         = "v9.9.9"
	noticeLine           = "acr 9.9.9 is available (you have 1.2.3). Upgrade: brew upgrade jbaruch/agentic-context-registry/acr\n"
	noticeVersionOutput  = "Version 1.2.3\nCommit abc123\n"
)

func newNoticeHarness(t *testing.T) *noticeHarness {
	t.Helper()
	stateHome := t.TempDir()
	t.Setenv("ACR_STATE_HOME", stateHome)
	t.Setenv("ACR_VERSION_CHECK", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GH_TOKEN", journeyToken)
	t.Setenv("GITHUB_TOKEN", "")
	originalVersion, originalCommit := version, commit
	version, commit = noticeRunningVersion, noticeRunningCommit
	t.Cleanup(func() { version, commit = originalVersion, originalCommit })
	return &noticeHarness{
		t:      t,
		store:  versioncheck.Store{BaseDirectory: stateHome},
		clock:  newJourneyClock(),
		source: &noticeSource{release: dependency.Release{ID: 99, Tag: noticeLatest}},
		remote: dependencytest.NewRemote(),
		probe:  func(io.Writer) bool { return true },
		env:    newNoticeHomebrewEnvironment(t),
	}
}

func newNoticeHomebrewEnvironment(t *testing.T) versioncheck.Environment {
	t.Helper()
	keg := filepath.Join(t.TempDir(), "Cellar", "acr", noticeRunningVersion)
	bin := filepath.Join(keg, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keg, "INSTALL_RECEIPT.json"), []byte(`{"source":{"tap":"jbaruch/agentic-context-registry"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return versioncheck.Environment{Executable: filepath.Join(bin, "acr")}
}

func (harness *noticeHarness) options() []versioncheck.Option {
	options := []versioncheck.Option{
		versioncheck.WithClock(harness.clock.Now),
		versioncheck.WithSource(harness.source),
		versioncheck.WithEnvironment(harness.env),
		versioncheck.WithTimeout(20 * time.Millisecond),
	}
	if harness.probe != nil {
		options = append(options, versioncheck.WithTerminalProbe(harness.probe))
	}
	return append(options, harness.extra...)
}

// run executes one command through the shipped composition with the
// supplied output streams and returns the exit code.
func (harness *noticeHarness) run(stdout, stderr io.Writer, args ...string) int {
	harness.t.Helper()
	return runComposed(harness.remote, strings.NewReader(""), stdout, stderr, args, nil, harness.options())
}

// capture runs a command with separate buffers and returns both streams.
func (harness *noticeHarness) capture(args ...string) (string, string, int) {
	harness.t.Helper()
	var stdout, stderr bytes.Buffer
	exit := harness.run(&stdout, &stderr, args...)
	return stdout.String(), stderr.String(), exit
}

func (harness *noticeHarness) seedCache(latest string) {
	harness.t.Helper()
	if err := harness.store.WriteCache(harness.clock.Now().Add(-time.Hour), latest); err != nil {
		harness.t.Fatal(err)
	}
}

func (harness *noticeHarness) cacheBytes() []byte {
	harness.t.Helper()
	content, err := os.ReadFile(harness.store.CachePath())
	if err != nil {
		harness.t.Fatal(err)
	}
	return content
}

func (harness *noticeHarness) assertNoAttempt() {
	harness.t.Helper()
	if _, err := os.Lstat(harness.store.AttemptPath()); !os.IsNotExist(err) {
		harness.t.Fatalf("a refresh attempt was recorded: %v", err)
	}
}

// TestReleaseNoticeMachineFacingRunsAreByteIdenticalToTheOffSwitch is the
// second row: --json, --non-interactive and a non-terminal stream each print
// nothing extra, and stdout is the same bytes the run produces with the check
// switched off. None of them reaches the release source.
func TestReleaseNoticeMachineFacingRunsAreByteIdenticalToTheOffSwitch(t *testing.T) {
	harness := newNoticeHarness(t)
	harness.seedCache(noticeLatest)
	project := t.TempDir()
	never := func(io.Writer) bool { return false }
	var stdout, stderr bytes.Buffer
	stdoutOnly := func(writer io.Writer) bool { return writer == &stdout }
	stderrOnly := func(writer io.Writer) bool { return writer == &stderr }

	shapes := []struct {
		name  string
		args  []string
		probe func(io.Writer) bool
	}{
		{name: "json", args: []string{"version", "--json"}},
		{name: "json domain command", args: []string{"list", "--project", project, "--json"}},
		{name: "non-interactive", args: []string{"init", "--agent", "codex", "--freshness", "none", "--non-interactive", "--dry-run", "--project", project}},
		{name: "piped stdout", args: []string{"version"}, probe: stderrOnly},
		{name: "piped stderr", args: []string{"version"}, probe: stdoutOnly},
		{name: "both piped", args: []string{"version"}, probe: never},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			harness.probe = shape.probe
			if harness.probe == nil {
				harness.probe = func(io.Writer) bool { return true }
			}
			t.Setenv("ACR_VERSION_CHECK", "")
			stdout.Reset()
			stderr.Reset()
			exit := harness.run(&stdout, &stderr, shape.args...)
			checked, checkedErr := stdout.String(), stderr.String()

			t.Setenv("ACR_VERSION_CHECK", "off")
			stdout.Reset()
			stderr.Reset()
			offExit := harness.run(&stdout, &stderr, shape.args...)
			off, offErr := stdout.String(), stderr.String()

			if exit != offExit || exit != 0 {
				t.Fatalf("exit = %d with the check, %d without", exit, offExit)
			}
			if checked != off {
				t.Fatalf("stdout differs with the check on:\n on:  %q\n off: %q", checked, off)
			}
			if checkedErr != "" || offErr != "" {
				t.Fatalf("stderr = %q with the check, %q without; want both empty", checkedErr, offErr)
			}
			if checked == "" {
				t.Fatal("the shape produced no output at all, so parity proves nothing")
			}
		})
	}
	if harness.source.count() != 0 {
		t.Fatalf("machine-facing runs reached the release source %d times", harness.source.count())
	}
	harness.assertNoAttempt()
}

// TestReleaseNoticeEmptyCacheIsSilentThenRefreshesForTheNextRun is rows three
// and four: a fresh install says nothing, the refresh after the command fills
// the cache, the next run prints from it, and a second run inside the window
// performs no second fetch.
func TestReleaseNoticeEmptyCacheIsSilentThenRefreshesForTheNextRun(t *testing.T) {
	harness := newNoticeHarness(t)

	stdout, stderr, exit := harness.capture("version")
	if exit != 0 || stdout != noticeVersionOutput || stderr != "" {
		t.Fatalf("first run = %q / %q / %d; an empty cache must be silent", stdout, stderr, exit)
	}
	if harness.source.count() != 1 {
		t.Fatalf("source called %d times after the first run, want 1", harness.source.count())
	}
	cache, usable, err := harness.store.ReadCache()
	if err != nil || !usable || cache.LatestVersion != noticeLatest || cache.CheckedAt != harness.clock.Now() {
		t.Fatalf("cache after the first run = %#v, %t, %v", cache, usable, err)
	}

	stdout, stderr, exit = harness.capture("version")
	if exit != 0 || stdout != noticeVersionOutput || stderr != noticeLine {
		t.Fatalf("second run = %q / %q / %d; want the notice the refresh made possible", stdout, stderr, exit)
	}
	if harness.source.count() != 1 {
		t.Fatalf("source called %d times across two runs in one window, want 1", harness.source.count())
	}

	harness.clock.Advance(versioncheck.Window)
	harness.source.release.Tag = "v10.0.0"
	if _, _, exit := harness.capture("version"); exit != 0 {
		t.Fatalf("third run exit = %d", exit)
	}
	if harness.source.count() != 2 {
		t.Fatalf("source called %d times after the window closed, want 2", harness.source.count())
	}
	if _, stderr, _ := harness.capture("version"); stderr != "acr 10.0.0 is available (you have 1.2.3). Upgrade: brew upgrade jbaruch/agentic-context-registry/acr\n" {
		t.Fatalf("fourth run stderr = %q, want the newly cached release", stderr)
	}
}

func TestReleaseNoticeOffSwitchDisablesBothTheNoticeAndTheRefresh(t *testing.T) {
	harness := newNoticeHarness(t)
	harness.seedCache(noticeLatest)
	t.Setenv("ACR_VERSION_CHECK", "off")

	stdout, stderr, exit := harness.capture("version")
	if exit != 0 || stdout != noticeVersionOutput || stderr != "" {
		t.Fatalf("run with the check off = %q / %q / %d", stdout, stderr, exit)
	}
	if harness.source.count() != 0 {
		t.Fatalf("the switched-off check reached the release source %d times", harness.source.count())
	}
	harness.assertNoAttempt()
}
