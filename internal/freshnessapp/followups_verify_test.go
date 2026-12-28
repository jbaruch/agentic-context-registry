package freshnessapp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
)

func TestFollowupsProjectStateFailuresEmitJSONNoticeAndThrottleWrite(t *testing.T) {
	t.Parallel()

	project := filepath.Join(t.TempDir(), "Session Demo")
	if err := os.Mkdir(project, 0755); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, project, dependency.ProjectFilename, "schemaVersion: 2\nagents: [}\n")
	store := freshness.Store{BaseDirectory: t.TempDir()}
	service := dependency.NewService(dependency.NewResolver(offlineGitHub{}))
	application := &Application{
		runner:   NewRunner(store, func() time.Time { return runnerNow }, service).WithInstall(service, &fakeRealizer{}),
		fallback: cli.UnavailableApplication{},
	}

	stdout, stderr, exitCode := runFreshnessCLI(t, application, project, "", true)

	if exitCode != cli.ExitOperational {
		t.Fatalf("exit = %d stdout=%q stderr=%q, want operational fail-open", exitCode, stdout, stderr)
	}
	if strings.TrimSpace(stdout) == "" {
		t.Fatalf("stdout empty, want one JSON envelope; stderr=%q", stderr)
	}
	if strings.Count(strings.TrimSpace(stdout), "\n") != 0 {
		t.Fatalf("stdout = %q, want exactly one JSON line", stdout)
	}
	if strings.TrimSpace(stderr) == "" {
		t.Fatalf("stderr empty, want an actionable notice; stdout=%q", stdout)
	}
	var envelope struct {
		OK      bool   `json:"ok"`
		Command string `json:"command"`
		Result  struct {
			Policy  freshness.Policy `json:"policy"`
			Notices []cli.Notice     `json:"notices"`
		} `json:"result"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("stdout is not a JSON envelope %q: %v; stderr=%q", stdout, err, stderr)
	}
	if envelope.Error != nil {
		t.Fatalf("JSON error envelope on stdout = %#v; want a result envelope. stderr=%q", envelope.Error, stderr)
	}
	if envelope.OK || envelope.Command != "freshness" || envelope.Result.Policy != freshness.PolicyInstall || len(envelope.Result.Notices) != 1 {
		t.Fatalf("envelope = %#v, want one fail-open freshness notice under the default install policy", envelope)
	}
	notice := envelope.Result.Notices[0]
	if notice.Code != CodeUpdateFailed || notice.Message == "" {
		t.Fatalf("notice = %#v, want an actionable %s message", notice, CodeUpdateFailed)
	}
	if !strings.Contains(stderr, notice.Code+": ") || !strings.Contains(stderr, "agents.yaml near line 2") || !strings.Contains(stderr, "No project files changed") || !strings.Contains(stderr, "acr outdated --project '"+project+"'") {
		t.Fatalf("stderr = %q, want the %s notice with the file, line, and read-only follow-up on the diagnostic stream", stderr, notice.Code)
	}

	state, usable, err := store.Read(project)
	if err != nil {
		t.Fatalf("throttle-state read error = %v; envelope=%#v stderr=%q", err, envelope, stderr)
	}
	if !usable || state.LastCheckedAt != runnerNow || state.LastPolicy != freshness.PolicyInstall || state.LastOutcome != freshness.OutcomeFailed {
		t.Fatalf("throttle state = %#v, usable = %t; want a recorded failed install attempt", state, usable)
	}

	application.runner = NewRunner(store, func() time.Time { return runnerNow.Add(time.Second) }, service).WithInstall(service, &fakeRealizer{})
	stdout, stderr, exitCode = runFreshnessCLI(t, application, project, "", true)
	if exitCode != cli.ExitOperational || !strings.Contains(stderr, "agents.yaml near line 2") {
		t.Fatalf("second run exit = %d stdout = %q stderr = %q", exitCode, stdout, stderr)
	}
	var throttled struct {
		OK     bool `json:"ok"`
		Result struct {
			Throttled   bool   `json:"throttled"`
			LastOutcome string `json:"lastOutcome"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(stdout), &throttled); err != nil || throttled.OK || !throttled.Result.Throttled || throttled.Result.LastOutcome != "failed" {
		t.Fatalf("second envelope = %#v, error = %v; want the saved failure", throttled, err)
	}
}

func TestMissingInstallConfigurationLeavesProjectEmpty(t *testing.T) {
	project := t.TempDir()
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	before := hashProjectTree(t, project)
	_, message, exit := runFreshnessCLI(t, NewApplication(offlineGitHub{}), project, "install", false)
	if exit != cli.ExitOperational || !strings.Contains(message, "setup") || !strings.Contains(message, "acr init --project '") || strings.Contains(message, "acr install") || hashProjectTree(t, project) != before {
		t.Fatalf("exit %d: %s", exit, message)
	}
}

func TestMalformedOutdatedRetryStillFails(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	project := t.TempDir()
	writeProjectFile(t, project, "agents.yaml", "schemaVersion: 2\nagents: [}\n")
	app := NewApplication(offlineGitHub{}, WithClock(func() time.Time { return runnerNow }))
	for _, repeat := range []bool{false, true} {
		stdout, stderr, exit := runFreshnessCLI(t, app, project, "outdated", true)
		var response struct {
			OK     bool
			Result struct {
				Throttled   bool
				LastOutcome string
			}
		}
		if err := json.Unmarshal([]byte(stdout), &response); err != nil {
			t.Fatal(err)
		}
		if exit != 1 || response.OK || response.Result.Throttled != repeat || (repeat && response.Result.LastOutcome != "failed") || !strings.Contains(stderr, "agents.yaml near line 2") {
			t.Errorf("repeat=%t exit=%d: %s", repeat, exit, stdout)
		}
	}
}
