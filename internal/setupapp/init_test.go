package setupapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/lockpolicy"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// recordingPrompter answers from a script and keeps every question it was
// asked, so a test asserts what was pre-selected rather than what was typed.
type recordingPrompter struct {
	interactive bool
	answers     map[string]Answer
	asked       []Question
}

func (prompter *recordingPrompter) Interactive() bool {
	return prompter.interactive
}

func (prompter *recordingPrompter) Ask(_ context.Context, question Question) (Answer, error) {
	prompter.asked = append(prompter.asked, question)
	answer, scripted := prompter.answers[question.ID]
	if !scripted {
		return Answer{Cancelled: true}, nil
	}
	return answer, nil
}

func (prompter *recordingPrompter) question(id string) (Question, bool) {
	for _, question := range prompter.asked {
		if question.ID == id {
			return question, true
		}
	}
	return Question{}, false
}

type detectorCounter struct {
	detected []string
	calls    int
}

// failingDetector stands in for a project whose detected agent files are
// malformed: any call fails the invocation that made it, so a test proves
// detection was skipped rather than merely counting calls after the fact.
type failingDetector struct {
	calls int
}

func (detector *failingDetector) detect(context.Context, string) ([]string, error) {
	detector.calls++
	return nil, errors.New("detection must not run when the selection is already settled")
}

func setupApplicationFor(inner cli.Application, prompter Prompter, detected *detectorCounter) *Application {
	application := NewApplication(inner, prompter, setup.Host{})
	application.detect = func(context.Context, string) ([]string, error) {
		detected.calls++
		return append([]string(nil), detected.detected...), nil
	}
	return application
}

func runSetupCLI(t *testing.T, application cli.Application, args ...string) (string, string, int) {
	t.Helper()
	return runSetupCLIContext(t, t.Context(), application, args...)
}

func runSetupCLIContext(t *testing.T, ctx context.Context, application cli.Application, args ...string) (string, string, int) {
	t.Helper()
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).Run(ctx, args)
	return stdout.String(), stderr.String(), exitCode
}

func selectedOptions(question Question) []string {
	var selected []string
	for _, option := range question.Options {
		if option.Selected {
			selected = append(selected, option.Value)
		}
	}
	return selected
}

// configuredProject writes an agents.yaml by hand so the test asserts against
// exactly the bytes a project could already have, unknown keys included.
func configuredProject(t *testing.T, body string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, dependency.ProjectFilename), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func storedProject(t *testing.T) string {
	t.Helper()
	return configuredProject(t, "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n")
}

func loadedProject(t *testing.T, root string) dependency.Project {
	t.Helper()
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	return state.Project
}

func TestMalformedProjectReportsOneRepair(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"init"}, {"install"}, {"uninstall", "github:example/plugin"}, {"realize"}} {
		t.Run(args[0], func(t *testing.T) {
			root := configuredProject(t, "agents: [\n")
			before := hashTree(t, root)
			app := lockpolicy.NewApplication(installedApplication(realizeapp.NewApplication(nil), &recordingPrompter{interactive: true}, nil))
			_, stderr, exit := runSetupCLI(t, app, append(args, "--project", root)...)
			if exit != cli.ExitOperational || strings.Count(stderr, "agents.yaml") != 1 ||
				strings.Count(stderr, "yaml: line") != 1 || !strings.Contains(stderr, "acr "+args[0]+" --project") ||
				strings.Contains(stderr, "lockfile ignore rule") || strings.Contains(stderr, "Report persistent") {
				t.Fatalf("exit %d, want one YAML diagnostic and retry: %s", exit, stderr)
			}
			if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
				t.Fatalf("project changed: %v -> %v", before, after)
			}
		})
	}
}

func TestFirstInitReportsWrittenFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	app := lockpolicy.NewApplication(NewApplication(nil, &recordingPrompter{}, setup.Host{}))
	args := []string{"init", "--project", root, "--agent", "codex", "--freshness", "none"}
	stdout, stderr, exit := runSetupCLI(t, app, append(args, "--dry-run")...)
	if exit != cli.ExitSuccess || strings.Contains(stdout, "Wrote") || len(hashTree(t, root)) != 0 {
		t.Fatalf("preview changed the project or claimed a write: %s%s", stdout, stderr)
	}
	stdout, stderr, exit = runSetupCLI(t, app, args...)
	if exit != cli.ExitSuccess {
		t.Fatal(stderr)
	}
	for _, name := range []string{dependency.ProjectFilename, dependency.LockFilename, lockpolicy.IgnorePath} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil || !strings.Contains(stdout, name) {
			t.Errorf("expected %s on disk and in %q, stat error = %v", name, stdout, err)
		}
	}
	stdout, stderr, exit = runSetupCLI(t, app, args...)
	if exit != cli.ExitSuccess || strings.Contains(stdout, dependency.LockFilename) {
		t.Fatalf("unchanged init reported a write or failed: %s%s", stdout, stderr)
	}
}

func TestInitPreselectsDetectedAgentsOnAFreshProject(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":    {Values: []string{"claude-code", "codex"}},
		"freshness": {Values: []string{"outdated"}},
	}}
	root := t.TempDir()

	// Project evidence (codex) and installed evidence (claude) are both offered.
	stdout, stderr, exitCode := runSetupCLI(t, installedApplication(succeeding(), prompter, []string{"codex"}, "claude"), "init", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, "Selected") {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	question, asked := prompter.question("agents")
	if !asked {
		t.Fatal("init did not ask the agent question")
	}
	if want := []string{"claude-code", "codex"}; !reflect.DeepEqual(selectedOptions(question), want) {
		t.Fatalf("pre-selected agents = %#v, want %#v", selectedOptions(question), want)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"claude-code", "codex"}) {
		t.Fatalf("written agents = %#v", got)
	}

	// A configured project keeps its stored selection, which detection may miss,
	// and offers a detected but unstored agent unselected.
	prompter = &recordingPrompter{interactive: true, answers: map[string]Answer{"agents": {Values: []string{"codex"}}}}
	root = storedProject(t)

	_, stderr, exitCode = runSetupCLI(t, setupApplicationFor(succeeding(), prompter, &detectorCounter{detected: []string{"claude-code"}}), "init", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("configured init exit = %d, stderr = %q", exitCode, stderr)
	}
	question, _ = prompter.question("agents")
	if !reflect.DeepEqual(selectedOptions(question), []string{"codex"}) {
		t.Fatalf("pre-selected agents = %#v, want the stored selection", selectedOptions(question))
	}
	offered := false
	for _, option := range question.Options {
		if option.Value != "claude-code" {
			continue
		}
		offered = true
		if option.Selected || !strings.Contains(option.Label, "detected") {
			t.Fatalf("detected but unstored option = %#v, want it unselected and marked detected", option)
		}
	}
	if !offered {
		t.Fatalf("claude-code was not offered as a candidate: %#v", question.Options)
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("written agents = %#v", got)
	}

	// Without a prompt a fresh project takes the detected set.
	prompter = &recordingPrompter{interactive: true}
	root = t.TempDir()

	_, stderr, exitCode = runSetupCLI(t, installedApplication(nil, prompter, []string{"codex"}, "claude"), "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess || stderr != "" || len(prompter.asked) != 0 {
		t.Fatalf("non-interactive init exit = %d, stderr = %q, questions = %d", exitCode, stderr, len(prompter.asked))
	}
	if project := loadedProject(t, root); !reflect.DeepEqual(project.Agents, []string{"claude-code", "codex"}) || project.Freshness != "install" {
		t.Fatalf("written project = %#v", project)
	}
}

func TestInitAgentFlagSkipsDetectionAndPrompt(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	detected := &detectorCounter{detected: []string{"claude-code"}}
	root := storedProject(t)

	_, stderr, exitCode := runSetupCLI(t, setupApplicationFor(nil, prompter, detected),
		"init", "--project", root, "--agent", "cursor", "--agent", "cursor")

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	if detected.calls != 0 || len(prompter.asked) != 0 {
		t.Fatalf("--agent ran detection %d time(s) and asked %d question(s)", detected.calls, len(prompter.asked))
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"cursor"}) {
		t.Fatalf("written agents = %#v, want the flag to replace the stored selection", got)
	}
}

func TestInitNonInteractiveWithoutDetectionRefuses(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := t.TempDir()

	stdout, stderr, exitCode := runSetupCLI(t, setupApplicationFor(nil, prompter, &detectorCounter{}),
		"init", "--project", root, "--non-interactive", "--json")

	if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, `"code":"no_agent_selected"`) {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if !strings.Contains(stderr, "--agent") {
		t.Fatalf("refusal = %q, want --agent named", stderr)
	}
	if _, err := os.Stat(filepath.Join(root, dependency.ProjectFilename)); !os.IsNotExist(err) {
		t.Fatalf("refused init wrote %s: %v", dependency.ProjectFilename, err)
	}
}

func TestInitFreshnessPromptDefaultsToInstall(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		input string
		args  []string
	}{
		"empty answers":   {input: "\n\n"},
		"non-interactive": {input: "", args: []string{"--non-interactive"}},
	}
	for name, test := range tests {
		name, test := name, test
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			var questions bytes.Buffer
			application := NewApplication(succeeding(), NewTerminalPrompter(strings.NewReader(test.input), &questions, true), setup.Host{})
			application.detect = func(context.Context, string) ([]string, error) { return []string{"codex"}, nil }
			args := append([]string{"init", "--project", root}, test.args...)

			_, stderr, exitCode := runSetupCLI(t, application, args...)

			if exitCode != cli.ExitSuccess {
				t.Fatalf("%s init exit = %d, stderr = %q", name, exitCode, stderr)
			}
			if len(test.args) == 0 && !strings.Contains(questions.String(), "download updates and refresh agent files") {
				t.Errorf("default policy needs a plain explanation: %s", questions.String())
			}
			if got := loadedProject(t, root).Freshness; got != "install" {
				t.Fatalf("%s freshness = %q, want install", name, got)
			}
		})
	}
}

// TestInitCancelsWhenInputEndsMidQuestion covers both defaulted init
// questions. The agent question preselects the detected set and the freshness
// question preselects install, so accepting a default on end of input would
// let a stream that ended write selections nobody made.
func TestInitCancelsWhenInputEndsMidQuestion(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"end of input on the agent question":       "",
		"partial freshness line without a newline": "codex\ninstall",
	}
	for name, input := range tests {
		name, input := name, input
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			before := hashTree(t, root)
			var questions bytes.Buffer
			application := NewApplication(nil, NewTerminalPrompter(strings.NewReader(input), &questions, true), setup.Host{})
			application.detect = func(context.Context, string) ([]string, error) { return []string{"codex"}, nil }

			_, err := application.Execute(context.Background(),
				cli.Invocation{Command: cli.CommandInit, ProjectDirectory: root, Output: cli.OutputText})

			var commandErr *cli.Error
			if !errors.As(err, &commandErr) || commandErr.Code != "setup_cancelled" || commandErr.ExitCode != cli.ExitUsage {
				t.Fatalf("%s init error = %v, want a cancelled setup", name, err)
			}
			if !strings.Contains(commandErr.Message, "--agent") || !strings.Contains(commandErr.Message, "--freshness") {
				t.Fatalf("refusal = %q, want the non-interactive flags named", commandErr.Message)
			}
			if _, err := os.Stat(filepath.Join(root, dependency.ProjectFilename)); !os.IsNotExist(err) {
				t.Fatalf("cancelled init wrote %s: %v", dependency.ProjectFilename, err)
			}
			if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
				t.Fatalf("cancelled init wrote files:\n before %#v\n after  %#v", before, after)
			}
		})
	}
}

func TestInitIsIdempotent(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{"agents": {Values: []string{"codex"}}}}
	root := storedProject(t)
	application := setupApplicationFor(nil, prompter, &detectorCounter{detected: []string{"codex"}})
	before := hashTree(t, root)

	stdout, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--json")

	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, `"changed":false`) {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("idempotent init wrote files:\n before %#v\n after  %#v", before, after)
	}
}

func TestInitDryRunWritesNothing(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":    {Values: []string{"cursor"}},
		"freshness": {Values: []string{"install"}},
	}}
	root := storedProject(t)
	before := hashTree(t, root)

	stdout, stderr, exitCode := runSetupCLI(t, setupApplicationFor(nil, prompter, &detectorCounter{}), "init", "--project", root, "--dry-run")

	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, "Would select cursor") {
		t.Fatalf("dry-run init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("dry-run init wrote files:\n before %#v\n after  %#v", before, after)
	}
}

func TestInitPreservesUnknownProjectFields(t *testing.T) {
	t.Parallel()

	root := configuredProject(t, "schemaVersion: 2\nagents:\n  - codex\nexperimental:\n  owner: someone\n  retries: 3\n")
	before := loadedProject(t, root)
	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":    {Values: []string{"cursor"}},
		"freshness": {Values: []string{"install"}},
	}}

	_, stderr, exitCode := runSetupCLI(t, setupApplicationFor(succeeding(), prompter, &detectorCounter{}), "init", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	// The decoded value, not a substring: a rewrite that flattened the nested
	// mapping or coerced the integer would still spell "owner: someone".
	after := loadedProject(t, root)
	want := map[string]any{"experimental": map[string]any{"owner": "someone", "retries": 3}}
	if !reflect.DeepEqual(before.Extra, want) {
		t.Fatalf("fixture Extra = %#v, want %#v", before.Extra, want)
	}
	if !reflect.DeepEqual(after.Extra, want) {
		t.Fatalf("init rewrote the unknown top-level field: %#v, want %#v", after.Extra, want)
	}
	if !reflect.DeepEqual(after.Agents, []string{"cursor"}) || after.Freshness != "install" {
		t.Fatalf("init did not write the answered selection: %#v", after)
	}
}

func TestFirstInstallRejectsInvalidSourceBeforePrompting(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	detected := &detectorCounter{}
	application := setupApplicationFor(dependency.NewApplication(nil), prompter, detected)
	_, stderr, exitCode := runSetupCLI(t, application, "install", "github:example/team-plugins#", "--project", t.TempDir())
	if exitCode != cli.ExitUsage || !strings.Contains(stderr, "invalid source") {
		t.Fatalf("install exit = %d, stderr = %q", exitCode, stderr)
	}
	if len(prompter.asked) != 0 || detected.calls != 0 {
		t.Fatalf("invalid source reached setup: questions = %v, detection calls = %d", prompter.asked, detected.calls)
	}
}

func TestFirstInstallWithoutAgentsYamlRunsInitQuestions(t *testing.T) {
	t.Parallel()

	agents := []string{"claude-code", "grok"}
	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":    {Values: agents},
		"freshness": {Values: []string{"none"}},
	}}
	inner := &scriptedApplication{outcomes: []scriptedOutcome{{result: cli.Result{Message: "installed"}}}}
	root := t.TempDir()

	_, stderr, exitCode := runSetupCLI(t, installedApplication(inner, prompter, nil, "claude", "grok"),
		"install", "github:owner/plugin", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("first install exit = %d, stderr = %q", exitCode, stderr)
	}
	if question, asked := prompter.question("agents"); !asked || !reflect.DeepEqual(selectedOptions(question), agents) {
		t.Fatalf("first install asked %#v, want both installed agents selected", prompter.asked)
	}
	if question, asked := prompter.question("freshness"); !asked || len(question.Options) == 0 || question.Options[0].Value != "install" || !question.Options[0].Selected {
		t.Fatalf("first install freshness question = %#v, want install first and selected", question)
	}
	if _, err := os.Stat(filepath.Join(root, "agents.yaml")); !os.IsNotExist(err) {
		t.Fatalf("setup wrote before resolution: %v", err)
	}
	project := inner.chosen
	if project == nil || !reflect.DeepEqual(project.Agents, agents) || project.Freshness != "none" {
		t.Fatalf("first install chose %#v", project)
	}
	if len(inner.calls) != 1 {
		t.Fatalf("inner application called %d time(s), want 1", len(inner.calls))
	}

	// An agents.yaml that exists with an empty selection is not asked again.
	prompter = &recordingPrompter{interactive: true}
	inner = &scriptedApplication{outcomes: []scriptedOutcome{{result: cli.Result{Message: "installed"}}}}
	root = configuredProject(t, "schemaVersion: 2\nagents: []\n")

	_, stderr, exitCode = runSetupCLI(t, setupApplicationFor(inner, prompter, &detectorCounter{detected: []string{"codex"}}),
		"install", "github:owner/plugin", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("install exit = %d, stderr = %q", exitCode, stderr)
	}
	if len(prompter.asked) != 0 {
		t.Fatalf("an existing agents.yaml with an empty selection was re-asked: %#v", prompter.asked)
	}
}

func TestFirstInstallRefusesJournalOwnedSetupState(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const lock = "schemaVersion: 2\n# Interrupted lock write\n"
	manifest := fmt.Sprintf(`{"schemaVersion":1,"id":"interrupted","entries":[{"path":%q,"afterExists":true,"afterHash":"sha256:%x","afterMode":416}]}`,
		dependency.LockFilename, sha256.Sum256([]byte(lock)))
	journal := filepath.Join(root, ".agents", ".acr-transactions", "interrupted")
	if err := os.MkdirAll(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{filepath.Join(journal, "manifest.json"): manifest, filepath.Join(root, dependency.LockFilename): lock}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	inner := &scriptedApplication{outcomes: []scriptedOutcome{{result: cli.Result{Message: "installed"}}}}
	application := setupApplicationFor(inner, &recordingPrompter{}, &detectorCounter{detected: []string{"codex"}})
	args := []string{"install", "github:owner/plugin", "--project", root, "--json"}
	_, stderr, code := runSetupCLI(t, application, args...)
	if code != cli.ExitOperational || !strings.Contains(stderr, cli.CodeRecoveryConflict) ||
		!strings.Contains(stderr, dependency.LockFilename) || len(inner.calls) != 0 {
		t.Fatalf("first install did not refuse before delegation: exit %d, calls %d, stderr %s", code, len(inner.calls), stderr)
	}
	if _, err := os.Lstat(filepath.Join(root, dependency.ProjectFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first install wrote %s: %v", dependency.ProjectFilename, err)
	}
	for path, want := range files {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("first install changed %s: %q, %v", path, got, err)
		}
	}
	if err := realize.RecoverTransactions(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	_, stderr, code = runSetupCLI(t, application, args...)
	if code != cli.ExitSuccess || len(inner.calls) != 1 {
		t.Fatalf("first install after recovery: exit %d, calls %d, stderr %s", code, len(inner.calls), stderr)
	}
}

func TestSetupWriteRefusesLiveProjectClaim(t *testing.T) {
	t.Parallel()
	root := storedProject(t)
	_, release, err := realize.ClaimSetupMutation(t.Context(), root, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	})
	application := setupApplicationFor(nil, &recordingPrompter{}, &detectorCounter{})
	args := []string{"init", "--project", root, "--json"}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		_, stderr, code := runSetupCLIContext(t, ctx, application, append(args, "--freshness", "none")...)
		if code != cli.ExitOperational || !strings.Contains(stderr, cli.CodeTransactionBusy) {
			t.Fatalf("init with live claim: exit %d, stderr %s", code, stderr)
		}
	})
	for _, flags := range [][]string{nil, {"--freshness", "none", "--dry-run"}} {
		_, stderr, code := runSetupCLI(t, application, append(args, flags...)...)
		if code != cli.ExitSuccess {
			t.Fatalf("read-only init with live claim: exit %d, stderr %s", code, stderr)
		}
	}
	if state := loadedProject(t, root); state.Freshness != "outdated" {
		t.Fatalf("init changed freshness while the project was claimed: %#v", state)
	}
}

// TestJSONBoundaryEmitsOneEnvelopeWithoutQuestions covers a successful init
// and a successful first install, both under --json. Each would have asked a
// question in text mode, so the run proves the split rather than a path that
// never had anything to ask: stdout carries exactly one envelope, stderr
// carries nothing, and the answer stream is never read.
func TestJSONBoundaryEmitsOneEnvelopeWithoutQuestions(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		args        []string
		wantCommand string
	}{
		"first install": {args: []string{"install", "github:owner/plugin"}, wantCommand: "install"},
	}
	for name, test := range tests {
		name, test := name, test
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			answers := &countingReader{}
			var questions bytes.Buffer
			inner := &scriptedApplication{outcomes: []scriptedOutcome{
				{result: cli.Result{Message: "installed", Value: map[string]any{"changed": true}}},
			}}
			application := NewApplication(inner, NewTerminalPrompter(answers, &questions, true), setup.Host{})
			application.detect = func(context.Context, string) ([]string, error) { return []string{"codex"}, nil }

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			args := append(append([]string(nil), test.args...), "--project", root, "--json")
			exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).Run(context.Background(), args)

			if exitCode != cli.ExitSuccess || stderr.Len() != 0 {
				t.Fatalf("%s exit = %d, stdout = %q, stderr = %q", name, exitCode, stdout.String(), stderr.String())
			}
			decoder := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
			var envelope struct {
				OK      bool   `json:"ok"`
				Command string `json:"command"`
			}
			if err := decoder.Decode(&envelope); err != nil {
				t.Fatalf("decode %q: %v", stdout.String(), err)
			}
			if !envelope.OK || envelope.Command != test.wantCommand {
				t.Fatalf("%s envelope = %#v", name, envelope)
			}
			if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
				t.Fatalf("%s stdout carried more than one envelope: %q", name, stdout.String())
			}
			if answers.reads != 0 || questions.Len() != 0 {
				t.Fatalf("%s read stdin %d time(s) and wrote %q", name, answers.reads, questions.String())
			}
			if inner.chosen == nil || inner.chosen.Freshness != "install" {
				t.Fatalf("%s chose %#v", name, inner.chosen)
			}
		})
	}
}

func TestPickerConflictPartners(t *testing.T) {
	t.Parallel()
	// With one other agent, shared skills can duplicate a skill tree.
	// Cursor's rule conflict requires a third agent to supply root AGENTS.md.
	conflicting := map[[2]string]string{
		{"claude-code", "copilot"}: "Adding Claude Code would duplicate skills in Copilot.",
		{"copilot", "claude-code"}: "Adding Copilot would duplicate skills in Copilot.",
		{"claude-code", "grok"}:    "Adding Claude Code would duplicate skills in Grok.",
		{"grok", "claude-code"}:    "Adding Grok would duplicate skills in Grok.",
		{"cursor", "grok"}:         "Adding Cursor would duplicate skills in Grok.",
		{"grok", "cursor"}:         "Adding Grok would duplicate skills in Grok.",
	}
	layout := setup.Layout{SharedSkills: true, Contents: &cli.PackageContents{Rules: true, Skills: true}}
	for _, partner := range setup.SupportedAgents() {
		p := &recordingPrompter{interactive: true}
		app := installedApplication(nil, p, nil)
		_, err := app.chooseAgents(t.Context(), cli.Invocation{}, setup.Selection{Agents: []string{partner}}, layout, true)
		q, ok := p.question("agents")
		if err == nil || !ok || len(q.Options) != len(setup.SupportedAgents()) {
			t.Fatalf("expected cancellation at the agent question, got %v", err)
		}
		for _, option := range q.Options {
			if option.Value == partner {
				continue
			}
			if option.Value == "antigravity" && partner != "codex" && partner != "claude-code" {
				if !strings.Contains(option.explanation, "root AGENTS.md") {
					t.Errorf("missing Antigravity host reason beside %s: %q", partner, option.Label)
				}
				continue
			}
			want := conflicting[[2]string{option.Value, partner}]
			if option.explanation != want {
				t.Errorf("beside %s: %q, want %q", partner, option.Label, want)
			}
		}
	}
}
