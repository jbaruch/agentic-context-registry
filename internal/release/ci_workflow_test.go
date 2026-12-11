package release

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

// exactPythonPin matches a full X.Y.Z version so dependency bumps keep the pin exact without editing this test.
var exactPythonPin = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

// ciWorkflow returns the repository's own CI workflow, the counterpart to
// releaseWorkflow for .github/workflows/checks.yml.
func ciWorkflow(t *testing.T) []byte {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "checks.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return contents
}

// workflowStepSpec is one step as these contracts read it: what the runner
// executes, and whether the step may be skipped or allowed to fail.
type workflowStepSpec struct {
	Name     string            `yaml:"name"`
	Uses     string            `yaml:"uses"`
	With     map[string]any    `yaml:"with"`
	Env      map[string]string `yaml:"env"`
	Run      string            `yaml:"run"`
	Shell    string            `yaml:"shell"`
	If       string            `yaml:"if"`
	Continue bool              `yaml:"continue-on-error"`
}

// workflowJobs is the subset of a workflow document these contracts read: the
// job dependency edges and each job's steps.
type workflowJobs struct {
	Jobs map[string]struct {
		Name        string             `yaml:"name"`
		If          string             `yaml:"if"`
		RunsOn      string             `yaml:"runs-on"`
		Permissions any                `yaml:"permissions"`
		Env         map[string]string  `yaml:"env"`
		Continue    bool               `yaml:"continue-on-error"`
		Needs       any                `yaml:"needs"`
		Steps       []workflowStepSpec `yaml:"steps"`
	} `yaml:"jobs"`
}

func parseWorkflowJobs(t *testing.T, contents []byte, source string) workflowJobs {
	t.Helper()
	var document workflowJobs
	if err := yaml.Unmarshal(contents, &document); err != nil {
		t.Fatalf("parse %s: %v", source, err)
	}
	return document
}

// TestCIQualityJobRunsPythonDiagnostics executes the quality job's own steps
// against command fixtures and decides the contract on what ran, not on how the
// YAML is spelled. A step that merely echoed the pyright command line would
// leave the fixtures untouched and fail here.
func TestCIQualityJobRunsPythonDiagnostics(t *testing.T) {
	for _, failure := range []string{
		"success", "format-failure", "vet-failure", "venv-failure", "install-failure", "checker-failure",
		"probe-control-failure", "probe-missed-defect", "probe-engine-failure", "probe-wrong-diagnostic",
	} {
		t.Run(failure, func(t *testing.T) { runCIQualityJob(t, failure) })
	}
}

// Run the quality job the way the runner does: every step in its own `bash -e`,
// stopping at the first non-zero exit, carrying whatever a step appended to
// GITHUB_PATH into the steps that follow.
//
// The test matrix installs no Python diagnostics engine. The fixture exercises
// the workflow's invocation and failure handling, while the quality job's probe
// establishes the real engine's verdict.
func runCIQualityJob(t *testing.T, failure string) {
	t.Helper()

	quality, exists := parseWorkflowJobs(t, ciWorkflow(t), "checks.yml").Jobs["quality"]
	if !exists {
		t.Fatal("checks.yml has no quality job")
	}

	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	runner := filepath.Join(root, "runner")
	neighbor := filepath.Join(runner, "pyright-probe.keep")
	for _, dir := range []string{bin, neighbor, filepath.Join(root, "internal", "adapter"), filepath.Join(root, "scripts")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	marker := filepath.Join(neighbor, "marker")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(jq, filepath.Join(bin, "jq")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"requirements-dev.txt",
		"pyrightconfig.json",
		"internal/adapter/acr-hook.py",
		"scripts/verify-pyright-probe.sh",
	} {
		body, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Every argument guard branches and exits explicitly. bash 3.2, still
	// /bin/bash on macOS runners, does not apply `set -e` to a failing `[[ ]]`,
	// so a bare guard would silently accept whatever the workflow passed.
	writeWorkflowTestCommand(t, bin, "gofmt", `#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" != '-l .' ]]; then echo "unexpected gofmt arguments: $*" >&2; exit 1; fi
printf 'format\n' >> "$TEST_LOG"
if [[ "$TEST_FAILURE" == format-failure ]]; then printf 'unformatted.go\n'; fi
`)
	writeWorkflowTestCommand(t, bin, "go", `#!/usr/bin/env bash
set -euo pipefail
case "$*" in
 'vet ./...')
   printf 'vet\n' >> "$TEST_LOG"
   if [[ "$TEST_FAILURE" == vet-failure ]]; then exit 21; fi
   ;;
 *) echo "unexpected Go command: $*" >&2; exit 1 ;;
esac
`)
	writeWorkflowTestCommand(t, bin, "python3", `#!/usr/bin/env bash
set -euo pipefail
if [[ "$#" != 3 || "$1" != -m || "$2" != venv || "$3" != "$RUNNER_TEMP/acr-python-diagnostics" ]]; then
  echo "unexpected python3 arguments: $*" >&2
  exit 1
fi
printf 'venv\n' >> "$TEST_LOG"
if [[ "$TEST_FAILURE" == venv-failure ]]; then exit 21; fi
mkdir -p "$3/bin"
cp "$TEST_BIN/pip-python" "$3/bin/python"
`)
	writeWorkflowTestCommand(t, bin, "pip-python", `#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" != '-m pip install -r requirements-dev.txt' ]]; then
  echo "unexpected pip arguments: $*" >&2
  exit 1
fi
cmp requirements-dev.txt "$TEST_REQUIREMENTS"
printf 'install\n' >> "$TEST_LOG"
if [[ "$TEST_FAILURE" == install-failure ]]; then exit 22; fi
cp "$TEST_BIN/checker" "$RUNNER_TEMP/acr-python-diagnostics/bin/pyright"
`)
	// The checker asserts its own arguments, so dropping --warnings turns the
	// zero-findings gate into a warning-tolerant one and fails the success case.
	writeWorkflowTestCommand(t, bin, "checker", `#!/usr/bin/env bash
set -euo pipefail
if [[ "$#" -lt 3 || "$1 $2 $3" != '--project pyrightconfig.json --warnings' ]]; then
  echo "unexpected pyright arguments: $*" >&2
  exit 1
fi
shift 3
case "$#" in
  0)
    printf 'checker\n' >> "$TEST_LOG"
    if [[ "$TEST_FAILURE" == checker-failure ]]; then exit 23; fi
    ;;
  1)
    if [[ "$1" != "$RUNNER_TEMP/"* ]]; then echo "expected a temporary probe path" >&2; exit 1; fi
    cmp internal/adapter/acr-hook.py "$1"
    printf 'probe-control\n' >> "$TEST_LOG"
    if [[ "$TEST_FAILURE" == probe-control-failure ]]; then
      echo "1 error, 0 warnings, 0 informations"
      echo "Could not analyze the clean probe copy." >&2
      exit 4
    fi
    echo "0 errors, 0 warnings, 0 informations"
    ;;
  2)
    if [[ "$1" != --outputjson || "$2" != "$RUNNER_TEMP/"* ]]; then
      echo "expected JSON diagnostics for a temporary probe path" >&2
      exit 1
    fi
    if [[ "$(tail -n 1 "$2")" != '_ci_pyright_probe: int = "deliberate type defect"' ]]; then
      echo "expected an injected type defect" >&2
      exit 1
    fi
    printf 'probe-defect\n' >> "$TEST_LOG"
    rule=reportAssignmentType
    case "$TEST_FAILURE" in
      probe-missed-defect) exit 0 ;;
      probe-engine-failure)
        echo "Could not parse the Pyright configuration." >&2
        exit 3
        ;;
      probe-wrong-diagnostic) rule=reportArgumentType ;;
    esac
    line_count=$(wc -l < "$2")
    jq -n --arg file "$2" --arg rule "$rule" --argjson line "$((line_count - 1))" \
      '{generalDiagnostics: [{file: $file, rule: $rule, severity: "error", range: {start: {line: $line}}}]}'
    exit 1
    ;;
  *) echo "unexpected pyright arguments: $*" >&2; exit 1 ;;
esac
`)

	requirementPath, err := filepath.Abs(filepath.Join("..", "..", "requirements-dev.txt"))
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(root, "sequence.log")
	githubPath := filepath.Join(root, "github-path")
	if err := os.WriteFile(githubPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	executed, failedStep, stdout, stderr, status := runWorkflowJobSteps(t, quality.Steps, jobEnvironment{
		root:        root,
		bin:         bin,
		runner:      runner,
		githubPath:  githubPath,
		logPath:     logPath,
		failure:     failure,
		requirement: requirementPath,
	})

	wantSuccess := failure == "success"
	if (failedStep == "") != wantSuccess {
		t.Fatalf("quality job success=%t want=%t (failed at %q)\nstdout: %s\nstderr: %s", failedStep == "", wantSuccess, failedStep, stdout, stderr)
	}
	probeResults := map[string]struct {
		status   int
		messages []string
	}{
		"success": {0, nil},
		"probe-control-failure": {4, []string{
			"1 error, 0 warnings, 0 informations", "Could not analyze the clean probe copy.",
			"Pyright clean control exited 4", "Inspect the clean probe copy diagnostics and pyrightconfig.json",
		}},
		"probe-missed-defect":    {1, []string{"accepted the deliberate type defect"}},
		"probe-engine-failure":   {3, []string{"Could not parse the Pyright configuration.", "exited 3"}},
		"probe-wrong-diagnostic": {1, []string{"reportArgumentType", "did not report the expected assignment error"}},
	}
	if want, ok := probeResults[failure]; ok {
		if status != want.status || (!wantSuccess && failedStep != "Verify Pyright detects a type defect") {
			t.Fatalf("expected Pyright probe status %d, got %d (failed at %q)\nstdout: %s\nstderr: %s", want.status, status, failedStep, stdout, stderr)
		}
		if wantSuccess {
			var report struct {
				GeneralDiagnostics []struct{ Rule string }
			}
			if err := json.Unmarshal(stdout, &report); err != nil || len(report.GeneralDiagnostics) != 1 || report.GeneralDiagnostics[0].Rule != "reportAssignmentType" {
				t.Errorf("expected one JSON assignment diagnostic report on stdout, got %q", stdout)
			}
			if len(stderr) != 0 {
				t.Errorf("expected empty stderr on success, got %q", stderr)
			}
		} else if len(stdout) != 0 {
			t.Errorf("expected empty stdout on failure, got %q", stdout)
		}
		for _, message := range want.messages {
			if !bytes.Contains(stderr, []byte(message)) {
				t.Errorf("expected Pyright probe stderr to contain %q\n%s", message, stderr)
			}
		}
	}

	entries, err := os.ReadDir(runner)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "acr-python-diagnostics" && entry.Name() != filepath.Base(neighbor) {
			t.Errorf("unexpected entry left in RUNNER_TEMP: %s", entry.Name())
		}
	}
	if contents, err := os.ReadFile(marker); err != nil || string(contents) != "keep" {
		t.Errorf("neighboring directory marker = %q, %v, want %q", contents, err, "keep")
	}

	// The fixtures' own log is the evidence. Absence of a later token is what
	// proves a failing step stopped the job rather than being stepped over.
	expected := []string{"format"}
	if failure != "format-failure" {
		expected = append(expected, "vet")
		if failure != "vet-failure" {
			expected = append(expected, "venv")
			if failure != "venv-failure" {
				expected = append(expected, "install")
				if failure != "install-failure" {
					expected = append(expected, "checker")
					if failure != "checker-failure" {
						expected = append(expected, "probe-control")
						if failure != "probe-control-failure" {
							expected = append(expected, "probe-defect")
						}
					}
				}
			}
		}
	}
	body, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(body))
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("executed order=%q want=%q\nstdout: %s\nstderr: %s", got, expected, stdout, stderr)
	}
	scripted := 0
	for _, step := range quality.Steps {
		if strings.TrimSpace(step.Run) != "" {
			scripted++
		}
	}
	if wantSuccess && executed != scripted {
		t.Fatalf("quality job ran %d of its %d scripted steps", executed, scripted)
	}
	t.Logf("%s: sequence=%s failed=%q status=%d stdout=%s stderr=%s", failure, fmt.Sprint(got), failedStep, status, stdout, stderr)
}

// jobEnvironment is the sandbox one simulated job runs inside.
type jobEnvironment struct {
	root        string
	bin         string
	runner      string
	githubPath  string
	logPath     string
	failure     string
	requirement string
}

// runWorkflowJobSteps executes each scripted step in order and returns how many
// ran, the name of the step that failed (empty when all passed), and that
// last scripted step's stdout, stderr, and exit code.
//
// PATH deliberately starts as the fixture directory plus a bare system path:
// omitting the developer's own PATH means the only pyright reachable is the one
// the install step provisions, so losing the GITHUB_PATH export surfaces as a
// failure instead of silently resolving a locally installed engine.
func runWorkflowJobSteps(t *testing.T, steps []workflowStepSpec, env jobEnvironment) (int, string, []byte, []byte, int) {
	t.Helper()

	const systemPath = "/usr/bin:/bin"
	exported := []string(nil)
	executed := 0
	var stdout, stderr bytes.Buffer
	for index, step := range steps {
		if strings.TrimSpace(step.Run) == "" {
			continue
		}
		if step.If != "" || step.Continue {
			t.Fatalf("step %q is conditional or continues on error; the gate must fail closed", step.Name)
		}
		script := filepath.Join(env.root, fmt.Sprintf("step-%02d.sh", index))
		if err := os.WriteFile(script, []byte(step.Run), 0o600); err != nil {
			t.Fatal(err)
		}
		search := append([]string{env.bin}, exported...)
		// `bash -e <script>` is the runner's own default invocation for a `run:`
		// step on Linux, so the step meets exactly the shell CI gives it.
		command := exec.Command("bash", "-e", script)
		command.Dir = env.root
		command.Env = []string{
			"PATH=" + strings.Join(append(search, systemPath), string(os.PathListSeparator)),
			"HOME=" + env.root,
			"RUNNER_TEMP=" + env.runner,
			"GITHUB_PATH=" + env.githubPath,
			"TEST_BIN=" + env.bin,
			"TEST_LOG=" + env.logPath,
			"TEST_FAILURE=" + env.failure,
			"TEST_REQUIREMENTS=" + env.requirement,
		}
		stdout.Reset()
		stderr.Reset()
		command.Stdout = &stdout
		command.Stderr = &stderr
		err := command.Run()
		executed++
		if err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				return executed, step.Name, stdout.Bytes(), stderr.Bytes(), exit.ExitCode()
			}
			t.Fatalf("run step %q: %v\nstdout: %s\nstderr: %s", step.Name, err, stdout.Bytes(), stderr.Bytes())
		}
		// The runner folds whatever the step appended to GITHUB_PATH into the
		// search path of every step after it.
		appended, err := os.ReadFile(env.githubPath)
		if err != nil {
			t.Fatal(err)
		}
		exported = nil
		for _, line := range strings.Split(string(appended), "\n") {
			if entry := strings.TrimSpace(line); entry != "" {
				exported = append([]string{entry}, exported...)
			}
		}
	}
	return executed, "", stdout.Bytes(), stderr.Bytes(), 0
}

// TestCITestJobWaitsForQualityGate keeps the cheap diagnostics job ahead of the
// expensive test matrix, per rules/code-formatting.md CI Integration.
func TestCITestJobWaitsForQualityGate(t *testing.T) {
	t.Parallel()

	test, exists := parseWorkflowJobs(t, ciWorkflow(t), "checks.yml").Jobs["test"]
	if !exists {
		t.Fatal("checks.yml has no test job")
	}
	var needs []string
	switch declared := test.Needs.(type) {
	case string:
		needs = []string{declared}
	case []any:
		for _, entry := range declared {
			name, ok := entry.(string)
			if !ok {
				t.Fatalf("test job needs entry = %#v, want a job name", entry)
			}
			needs = append(needs, name)
		}
	default:
		t.Fatalf("test job needs = %#v, want quality", test.Needs)
	}
	for _, name := range needs {
		if name == "quality" {
			return
		}
	}
	t.Fatalf("test job needs = %q, want the quality gate among them", needs)
}

// TestCIWorkflowActionsPinned holds checks.yml to the same supply-chain rule the
// release workflow already carries: every action pinned to a full commit.
func TestCIWorkflowActionsPinned(t *testing.T) {
	t.Parallel()

	assertWorkflowActionsPinned(t, string(ciWorkflow(t)))
}

func TestCIWindowsRequiresNativeEvidence(t *testing.T) {
	t.Parallel()
	jobs := parseWorkflowJobs(t, ciWorkflow(t), "checks.yml").Jobs
	job, exists := jobs["test-windows-native"]
	if !exists || job.RunsOn != "windows-2025" || job.Needs != "quality" ||
		job.If != "" || job.Continue || job.Permissions != nil || len(job.Env) != 0 {
		t.Fatal("native Windows must be an unconditional windows-2025 job after quality with inherited permissions and no environment overrides")
	}
	verifyNeeds, _ := jobs["verify"].Needs.([]any)
	if !slices.Contains(verifyNeeds, any("test-windows-native")) {
		t.Fatal("native Windows must be required by verify")
	}
	if len(job.Steps) != 9 {
		t.Fatalf("native Windows has %d steps, want checkout, Go setup, prerequisite proof, build, version, refusal, Python setup, interpreter proof and tests", len(job.Steps))
	}
	for _, step := range job.Steps {
		if step.If != "" || step.Continue || len(step.Env) != 0 {
			t.Errorf("native Windows step %q must not be conditional, allowed to fail or override the environment", step.Name)
		}
	}
	if step := job.Steps[0]; !strings.HasPrefix(step.Uses, "actions/checkout@") ||
		step.With["ref"] != "${{ github.event.pull_request.head.sha || github.sha }}" {
		t.Errorf("native Windows must check out the exact candidate revision, got %q %v", step.Uses, step.With)
	}
	if step := job.Steps[1]; !strings.HasPrefix(step.Uses, "actions/setup-go@") || step.With["go-version-file"] != "go.mod" {
		t.Errorf("native Windows must set up Go from go.mod, got %q %v", step.Uses, step.With)
	}
	if step := job.Steps[6]; !strings.HasPrefix(step.Uses, "actions/setup-python@") ||
		!exactPythonPin.MatchString(fmt.Sprint(step.With["python-version"])) || step.With["architecture"] != "x64" {
		t.Errorf("native Windows must set up pinned x64 Python, got %q %v", step.Uses, step.With)
	}
	for _, contract := range []struct {
		index    int
		required []string
	}{
		{2, []string{
			"go env -json GOHOSTOS GOHOSTARCH GOOS GOARCH", "$hostArch -ne 'X64'", "$processArch -ne 'X64'",
			"$platform.GOHOSTOS -ne 'windows'", "$platform.GOHOSTARCH -ne 'amd64'",
			"$platform.GOOS -ne 'windows'", "$platform.GOARCH -ne 'amd64'",
			"$git = (Get-Command git -CommandType Application -TotalCount 1).Source", "'git.exe'", `\.windows\.`,
			"Get-Volume -FilePath", "-ne [IO.DriveType]::Fixed", "-ne 'NTFS'", "$env:GITHUB_ENV", "TMP=", "TEMP=",
		}},
		{3, []string{`go build -trimpath -o "$env:RUNNER_TEMP/acr.exe" ./cmd/acr`}},
		{4, []string{`& "$env:RUNNER_TEMP/acr.exe" version`}},
		{5, []string{
			`git.exe -C $project.FullName init`, `'schemaVersion: 2', 'agents: [cursor]', 'freshness: none'`, `$env:ACR_STATE_HOME =`,
			`Get-Item -LiteralPath $fixture.FullName`, `Get-ChildItem -LiteralPath $fixture.FullName -Force -Recurse`,
			`$_.Refresh()`, `$_.LastWriteTimeUtc.Ticks`, `$_.Attributes`, `Get-FileHash -LiteralPath $_.FullName`,
			`[IO.Directory]::SetLastWriteTimeUtc($_.FullName, $seed)`, `[IO.Directory]::SetLastWriteTimeUtc($fixture.FullName, $seed)`,
			`$ticks -ne $expectedDirectoryTicks`, `[StringComparer]::Ordinal`, `[StringComparison]::Ordinal`,
			`$stderr = Join-Path $env:RUNNER_TEMP`,
			`$null -ne $stdout`, `Get-Content -LiteralPath $stderr -Raw`,
			`ConvertFrom-Json -NoEnumerate`, `Compare-Object`, `$exitCode -ne 1`, `-ne 'not_implemented'`,
		}},
		{7, []string{
			`$PSNativeCommandUseErrorActionPreference = $true`,
			`$python = (Get-Command python.exe -CommandType Application -TotalCount 1).Source`,
			`& $python -I -c 'import sys; print(sys.version); sys.exit(sys.version_info < (3, 9))'`,
			`$windowsPowerShell = Join-Path $env:SystemRoot 'System32\WindowsPowerShell\v1.0\powershell.exe'`,
			`& $windowsPowerShell -NoProfile -NonInteractive -Command`,
			`$PSVersionTable.PSEdition -ne ''Desktop''`, `$PSVersionTable.PSVersion.Major -ne 5`,
			`$PSVersionTable.PSVersion.Minor -ne 1`, `-not [Environment]::Is64BitProcess`, `Get-ExecutionPolicy -List`,
		}},
		{8, []string{
			`go test -count=1 -json`, `-run $selector ./internal/realize ./cmd/acr ./internal/adapter/codex`,
			`TestWindowsTransactionRefusesPathsBeforeClaim`, `TestWindowsNativeJunctionRefusal`,
			`TestWindowsDirectoryFlushHandleValidation`, `TestWindowsNativePrivateJournalAndGeneration`,
			`TestWindowsNativeSharingViolationRollsBack`, `TestWindowsNativeRemovalRollbackKeepsOriginalObject`,
			`TestWindowsNativeReadOnlyRefusal`, `TestWindowsNativeNestedDirectoryRollback`,
			`TestWindowsNativeSharedTransaction`, `TestWindowsNativeGitDrainAfterLeaderExit`,
			`'TestWindowsNativeRealizationRemovalRollback'`, `'TestWindowsNativeCodexProjectRoundTrip'`,
			`'TestWindowsNativeCodexProjectRefusals'`, `'TestWindowsNativeCodexHookProjectRoundTrip'`,
			`'TestWindowsPowerShellHookFixture'`, `'TestWindowsCodexPreToolUse'`,
			`$selector = '^(' + ($required -join '|') + ')$'`, `foreach ($test in $required)`,
			`$LASTEXITCODE -ne 0`, `$event.Action -eq 'skip'`, `if ($skipped.Count) { throw`, `-not $passed.ContainsKey($test)`,
		}},
	} {
		step := job.Steps[contract.index]
		if step.Shell != "pwsh" || step.Uses != "" || len(step.Env) != 0 {
			t.Errorf("native Windows step %q must run directly in PowerShell without environment overrides", step.Name)
		}
		for _, required := range contract.required {
			if !strings.Contains(step.Run, required) {
				t.Errorf("native Windows step %q is missing %q", step.Name, required)
			}
		}
	}
	refusal := job.Steps[5].Run
	window := strings.Join([]string{
		`$before = Get-FixtureSnapshot $fixture $seed.Ticks`,
		`$stdout = & "$env:RUNNER_TEMP/acr.exe" realize --project $project.FullName --json 2> $stderr`,
		`$exitCode = $LASTEXITCODE`,
		`$after = Get-FixtureSnapshot $fixture`,
	}, "\n")
	setup, after, found := strings.Cut(refusal, window)
	if !found || !strings.Contains(setup, `[IO.Directory]::SetLastWriteTimeUtc($fixture.FullName, $seed)`) ||
		strings.Contains(after, `SetLastWriteTimeUtc`) || strings.Count(refusal, `Get-FixtureSnapshot $fixture`) != 2 {
		t.Error("native refusal must seed before the baseline and bracket exactly one ACR invocation with no reseeding or resnapshotting")
	}
}

func TestCIVerifyRequiresEveryJob(t *testing.T) {
	t.Parallel()
	jobs := parseWorkflowJobs(t, ciWorkflow(t), "checks.yml").Jobs
	verify, exists := jobs["verify"]
	if !exists {
		t.Fatal("checks.yml has no verify job")
	}
	if verify.Name != "verify" || verify.RunsOn != "ubuntu-latest" || verify.If != "always()" {
		t.Fatalf("verify must be named verify, run on ubuntu-latest and use if: always(): %#v", verify)
	}
	if verify.Permissions != nil {
		t.Fatalf("verify must inherit the workflow's read-only permissions: %#v", verify.Permissions)
	}
	needs, ok := verify.Needs.([]any)
	if !ok || len(needs) != len(jobs)-1 {
		t.Fatalf("verify needs = %#v, want every other job", verify.Needs)
	}
	seen := make(map[string]bool)
	for _, entry := range needs {
		name, ok := entry.(string)
		if !ok || name == "verify" || seen[name] {
			t.Fatalf("invalid or duplicate verify dependency: %#v", entry)
		}
		if _, exists := jobs[name]; !exists {
			t.Fatalf("verify needs unknown job %q", name)
		}
		seen[name] = true
	}
	if len(verify.Steps) != 1 || verify.Steps[0].Uses != "" || verify.Steps[0].Run == "" || verify.Steps[0].If != "" || verify.Steps[0].Continue {
		t.Fatalf("verify must have one unconditional shell step without checkout or continue-on-error: %#v", verify.Steps)
	}
	step := verify.Steps[0]
	if step.Env["NEEDS_JSON"] != "${{ toJSON(needs) }}" {
		t.Fatalf("verify must consume the runner's needs results: %#v", step.Env)
	}
	// Execute the actual gate with all-success results, then each unsuccessful
	// result at every dependency, including the final entry in the JSON object.
	for _, result := range []string{"success", "failure", "skipped", "cancelled"} {
		for _, entry := range needs {
			job := entry.(string)
			t.Run(job+"/"+result, func(t *testing.T) {
				results := make(map[string]map[string]string)
				for name := range seen {
					results[name] = map[string]string{"result": "success"}
				}
				results[job]["result"] = result
				body, err := json.Marshal(results)
				if err != nil {
					t.Fatal(err)
				}
				command := exec.Command("bash", "-e", "-c", step.Run)
				command.Env = append(os.Environ(), "NEEDS_JSON="+string(body))
				output, err := command.CombinedOutput()
				if result == "success" {
					if err != nil {
						t.Fatalf("all-success gate failed: %v\n%s", err, output)
					}
				} else if err == nil || !strings.Contains(string(output), job) || !strings.Contains(string(output), result) {
					t.Fatalf("gate must fail and identify %s=%s: err=%v output=%s", job, result, err, output)
				}
			})
		}
	}
}

// TestWorkflowShellBlocksFailFast requires every multi-line shell block in every
// workflow to opt into all three failure modes itself. GitHub's default step
// invocation enables neither `-u` nor `pipefail`, so an unset variable or a
// failing pipeline stage otherwise passes the step silently
// (rules/error-handling.md Shell Error Handling).
func TestWorkflowShellBlocksFailFast(t *testing.T) {
	t.Parallel()

	paths, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no workflows found to inspect")
	}
	inspected := 0
	for _, path := range paths {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(path)
		for job, definition := range parseWorkflowJobs(t, contents, name).Jobs {
			for _, step := range definition.Steps {
				body := strings.TrimSpace(step.Run)
				// Single-line steps carry no continuation to guard.
				if body == "" || !strings.Contains(body, "\n") {
					continue
				}
				// A step that selects a non-bash shell needs a different prologue.
				if step.Shell != "" && step.Shell != "bash" && step.Shell != "sh" {
					continue
				}
				inspected++
				if first, _, _ := strings.Cut(body, "\n"); strings.TrimSpace(first) != "set -euo pipefail" {
					t.Errorf("%s job %q step %q begins with %q, want `set -euo pipefail`", name, job, step.Name, strings.TrimSpace(first))
				}
			}
		}
	}
	if inspected == 0 {
		t.Fatal("inspected no multi-line shell blocks; the contract would pass vacuously")
	}
}
