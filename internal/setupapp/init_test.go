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

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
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
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).Run(context.Background(), args)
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

func TestInitPreselectsDetectedAgentsOnAFreshProject(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":    {Values: []string{"codex"}},
		"freshness": {Values: []string{"outdated"}},
	}}
	detected := &detectorCounter{detected: []string{"codex"}}
	root := t.TempDir()

	stdout, stderr, exitCode := runSetupCLI(t, setupApplicationFor(nil, prompter, detected), "init", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, "Selected codex") {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	question, asked := prompter.question("agents")
	if !asked {
		t.Fatal("init did not ask the agent question")
	}
	if !reflect.DeepEqual(selectedOptions(question), []string{"codex"}) {
		t.Fatalf("pre-selected agents = %#v, want the detected set", selectedOptions(question))
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("written agents = %#v", got)
	}
}

func TestInitPreselectsStoredAgentsOverDetection(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{"agents": {Values: []string{"codex"}}}}
	detected := &detectorCounter{detected: []string{"claude-code", "codex"}}
	root := storedProject(t)

	_, stderr, exitCode := runSetupCLI(t, setupApplicationFor(nil, prompter, detected), "init", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	question, _ := prompter.question("agents")
	if !reflect.DeepEqual(selectedOptions(question), []string{"codex"}) {
		t.Fatalf("pre-selected agents = %#v, want the stored selection", selectedOptions(question))
	}
}

func TestInitOffersDetectedButUnstoredAgentsUnselected(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{"agents": {Values: []string{"codex"}}}}
	detected := &detectorCounter{detected: []string{"claude-code", "codex"}}

	_, _, exitCode := runSetupCLI(t, setupApplicationFor(nil, prompter, detected), "init", "--project", storedProject(t))

	if exitCode != cli.ExitSuccess {
		t.Fatalf("init exit = %d", exitCode)
	}
	question, _ := prompter.question("agents")
	for _, option := range question.Options {
		if option.Value != "claude-code" {
			continue
		}
		if option.Selected {
			t.Fatal("a detected but unstored agent was pre-selected")
		}
		if !strings.Contains(option.Label, "detected") {
			t.Fatalf("detected candidate label = %q, want it marked as detected", option.Label)
		}
		return
	}
	t.Fatalf("claude-code was not offered as a candidate: %#v", question.Options)
}

func TestInitKeepsStoredAgentsThatDetectionMisses(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{"agents": {Values: []string{"codex"}}}}
	detected := &detectorCounter{}
	root := storedProject(t)

	_, _, exitCode := runSetupCLI(t, setupApplicationFor(nil, prompter, detected), "init", "--project", root)

	if exitCode != cli.ExitSuccess {
		t.Fatalf("init exit = %d", exitCode)
	}
	question, _ := prompter.question("agents")
	if !reflect.DeepEqual(selectedOptions(question), []string{"codex"}) {
		t.Fatalf("pre-selected agents = %#v, want the stored selection detection missed", selectedOptions(question))
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("written agents = %#v", got)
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

func TestInitNonInteractiveTakesDetectedSetOnAFreshProject(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	detected := &detectorCounter{detected: []string{"codex"}}
	root := t.TempDir()

	_, stderr, exitCode := runSetupCLI(t, setupApplicationFor(nil, prompter, detected), "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("init exit = %d, stderr = %q", exitCode, stderr)
	}
	if len(prompter.asked) != 0 {
		t.Fatalf("--non-interactive asked %d question(s)", len(prompter.asked))
	}
	project := loadedProject(t, root)
	if !reflect.DeepEqual(project.Agents, []string{"codex"}) || project.Freshness != "outdated" {
		t.Fatalf("written project = %#v", project)
	}
}

// TestInitNonInteractiveKeepsTheStoredSelection drives a detector that fails
// whenever it is called. A configured project that cannot prompt has nothing
// for detection to contribute, so a detector reachable here would let a
// malformed detected agent file fail an init that only echoes what is stored.
func TestInitNonInteractiveKeepsTheStoredSelection(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	root := storedProject(t)
	detector := &failingDetector{}
	application := NewApplication(nil, prompter, setup.Host{})
	application.detect = detector.detect

	stdout, stderr, exitCode := runSetupCLI(t, application, "init", "--project", root, "--non-interactive")

	if exitCode != cli.ExitSuccess || !strings.Contains(stdout, "already selects codex") {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if detector.calls != 0 || len(prompter.asked) != 0 {
		t.Fatalf("non-interactive init on a configured project ran detection %d time(s) and asked %d question(s)",
			detector.calls, len(prompter.asked))
	}
	if got := loadedProject(t, root).Agents; !reflect.DeepEqual(got, []string{"codex"}) {
		t.Fatalf("stored agents = %#v, want detection to contribute nothing", got)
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
		"first option":    {input: "\n1\n"},
		"non-interactive": {input: "", args: []string{"--non-interactive"}},
	}
	for name, test := range tests {
		name, test := name, test
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			var questions bytes.Buffer
			application := NewApplication(nil, NewTerminalPrompter(strings.NewReader(test.input), &questions, true), setup.Host{})
			application.detect = func(context.Context, string) ([]string, error) { return []string{"codex"}, nil }
			args := append([]string{"init", "--project", root}, test.args...)

			_, stderr, exitCode := runSetupCLI(t, application, args...)

			if exitCode != cli.ExitSuccess {
				t.Fatalf("%s init exit = %d, stderr = %q", name, exitCode, stderr)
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
		"end of input on the freshness question":   "codex\n",
		"partial agent line without a newline":     "codex",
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

	_, stderr, exitCode := runSetupCLI(t, setupApplicationFor(nil, prompter, &detectorCounter{}), "init", "--project", root)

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

	prompter := &recordingPrompter{interactive: true, answers: map[string]Answer{
		"agents":    {Values: []string{"codex"}},
		"freshness": {Values: []string{"none"}},
	}}
	inner := &scriptedApplication{outcomes: []scriptedOutcome{{result: cli.Result{Message: "installed"}}}}
	root := t.TempDir()

	_, stderr, exitCode := runSetupCLI(t, setupApplicationFor(inner, prompter, &detectorCounter{detected: []string{"codex"}}),
		"install", "github:owner/plugin", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("first install exit = %d, stderr = %q", exitCode, stderr)
	}
	if _, asked := prompter.question("agents"); !asked {
		t.Fatalf("first install asked %#v, want the agent question", prompter.asked)
	}
	if question, asked := prompter.question("freshness"); !asked || len(question.Options) == 0 || question.Options[0].Value != "install" || !question.Options[0].Selected {
		t.Fatalf("first install freshness question = %#v, want install first and selected", question)
	}
	project := loadedProject(t, root)
	if !reflect.DeepEqual(project.Agents, []string{"codex"}) || project.Freshness != "none" {
		t.Fatalf("first install wrote %#v", project)
	}
	if len(inner.calls) != 1 {
		t.Fatalf("inner application called %d time(s), want 1", len(inner.calls))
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
	_, release, err := realize.ClaimSetupMutation(root, false)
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
	_, stderr, code := runSetupCLI(t, application, append(args, "--freshness", "none")...)
	if code != cli.ExitOperational || !strings.Contains(stderr, cli.CodeTransactionBusy) {
		t.Fatalf("init with live claim: exit %d, stderr %s", code, stderr)
	}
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

func TestFirstInstallDoesNotRepromptWhenAgentsListIsEmpty(t *testing.T) {
	t.Parallel()

	prompter := &recordingPrompter{interactive: true}
	inner := &scriptedApplication{outcomes: []scriptedOutcome{{result: cli.Result{Message: "installed"}}}}
	root := configuredProject(t, "schemaVersion: 2\nagents: []\n")

	_, stderr, exitCode := runSetupCLI(t, setupApplicationFor(inner, prompter, &detectorCounter{detected: []string{"codex"}}),
		"install", "github:owner/plugin", "--project", root)

	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("install exit = %d, stderr = %q", exitCode, stderr)
	}
	if len(prompter.asked) != 0 {
		t.Fatalf("an existing agents.yaml with an empty selection was re-asked: %#v", prompter.asked)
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
		"init":          {args: []string{"init"}, wantCommand: "init"},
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
			if loadedProject(t, root).Freshness != "outdated" {
				t.Fatalf("%s did not settle the project: %#v", name, loadedProject(t, root))
			}
		})
	}
}
