package release

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type provisionResult struct {
	Action           string `json:"action"`
	DeployKeyTitle   string `json:"deployKeyTitle"`
	Secret           string `json:"secret"`
	SourceRepository string `json:"sourceRepository"`
	TapRepository    string `json:"tapRepository"`
	UndeletedKeyIDs  []int  `json:"undeletedDeployKeyIds"`
}

func TestProvisionTapDeployKeyCreatesCredentialOnFirstRun(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	result, _, log, secret := runProvisionScript(t, "first-run")
	if result.Action != "created" {
		t.Fatalf("action = %q, want created", result.Action)
	}
	if secret != "private-material\n" {
		t.Fatalf("stored secret did not come from generated private-key file")
	}
	if !strings.Contains(log, "gh api post") || !strings.Contains(log, "gh secret set") {
		t.Fatalf("first run did not create and store a credential:\n%s", log)
	}
	if strings.Contains(log, "gh api delete") || len(result.UndeletedKeyIDs) != 0 {
		t.Fatalf("first run reported superseded deploy keys: result=%#v\n%s", result, log)
	}
}

func TestProvisionTapDeployKeyIsIdempotent(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	result, stderr, log, secret := runProvisionScript(t, "existing")
	if result.Action != "unchanged" || result.DeployKeyTitle != "acr-release-formula" ||
		result.Secret != "HOMEBREW_TAP_DEPLOY_KEY" ||
		result.SourceRepository != "jbaruch/agentic-context-registry" ||
		result.TapRepository != "jbaruch/homebrew-agentic-context-registry" {
		t.Fatalf("result = %#v", result)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if strings.Contains(log, "ssh-keygen") || strings.Contains(log, "git ") || strings.Contains(log, "secret set") || strings.Contains(log, "--method") {
		t.Fatalf("idempotent run changed state:\n%s", log)
	}
	if !strings.Contains(log, "gh secret list") {
		t.Fatalf("idempotent run did not verify the paired secret:\n%s", log)
	}
	if secret != "" {
		t.Fatal("idempotent run replaced the secret")
	}
	if len(result.UndeletedKeyIDs) != 0 {
		t.Fatalf("undeleted key ids = %v, want empty", result.UndeletedKeyIDs)
	}
}

func TestProvisionTapDeployKeyHelpDescribesIncompleteProvisioningRepair(t *testing.T) {
	t.Parallel()

	stdout, stderr, _, _, err := invokeProvisionScript(t, "unused", "--help")
	if err != nil {
		t.Fatalf("help failed: %v", err)
	}
	if stderr != "" {
		t.Fatalf("stderr = %q, want empty", stderr)
	}
	if !strings.Contains(stdout, "deploy key without HOMEBREW_TAP_DEPLOY_KEY is repaired by rotation") {
		t.Fatalf("help omits incomplete-provisioning repair: %q", stdout)
	}
	if !strings.Contains(stdout, "jbaruch/homebrew-agentic-context-registry") {
		t.Fatalf("help omits the tap repository: %q", stdout)
	}
}

func TestProvisionTapDeployKeyRepairsKeyWithoutSecret(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	result, stderr, log, secret := runProvisionScript(t, "key-without-secret")
	if result.Action != "repaired" {
		t.Fatalf("action = %q, want repaired", result.Action)
	}
	if !strings.Contains(stderr, "Provisioning is incomplete") || !strings.Contains(stderr, "rotating the unrecoverable key") {
		t.Fatalf("stderr = %q, want incomplete-provisioning explanation", stderr)
	}
	if secret != "private-material\n" {
		t.Fatalf("stored secret = %q, want generated private key", secret)
	}
	sequence := []string{
		"gh api post",
		"git ls-remote",
		"gh secret set",
		"gh api delete 41",
	}
	position := 0
	for _, line := range strings.Split(log, "\n") {
		if position < len(sequence) && strings.HasPrefix(line, sequence[position]) {
			position++
		}
	}
	if position != len(sequence) {
		t.Fatalf("repair order =\n%s\nwant sequence %q", log, sequence)
	}
}

func TestProvisionTapDeployKeyRotatesCredentialSafely(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	result, stderr, log, secret := runProvisionScript(t, "existing", "--rotate")
	if result.Action != "rotated" {
		t.Fatalf("action = %q, want rotated", result.Action)
	}
	if secret != "private-material\n" {
		t.Fatalf("stored secret did not come from generated private-key file")
	}
	sequence := []string{
		"gh api post",
		"git ls-remote",
		"gh secret set",
		"gh api delete 41",
		"gh api delete 43",
	}
	position := 0
	for _, line := range strings.Split(log, "\n") {
		if position < len(sequence) && strings.HasPrefix(line, sequence[position]) {
			position++
		}
	}
	if position != len(sequence) {
		t.Fatalf("rotation order =\n%s\nwant sequence %q", log, sequence)
	}
	if strings.Count(log, "gh api delete ") != 2 {
		t.Fatalf("rotation did not delete exactly the two matching keys:\n%s", log)
	}
	if strings.Contains(stderr, "private-material") || strings.Contains(log, "private-material") {
		t.Fatal("private key appeared in diagnostics")
	}
	if !strings.Contains(log, "IdentitiesOnly=yes") || !strings.Contains(log, "git@github.com:jbaruch/homebrew-agentic-context-registry.git") {
		t.Fatalf("authentication was not pinned to the generated key:\n%s", log)
	}
}

func TestProvisionTapDeployKeyRefusesUnauthenticatedGitHubCLI(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	_, stderr, log, secret, err := invokeProvisionScript(t, "unauthenticated")
	if err == nil {
		t.Fatal("unauthenticated run succeeded")
	}
	if !strings.Contains(stderr, "run gh auth login --hostname github.com and retry") {
		t.Fatalf("stderr = %q, want actionable authentication guidance", stderr)
	}
	if strings.Contains(log, "api") || strings.Contains(log, "ssh-keygen") || strings.Contains(log, "git ") || strings.Contains(log, "secret set") {
		t.Fatalf("unauthenticated run continued after preflight:\n%s", log)
	}
	if secret != "" {
		t.Fatal("unauthenticated run wrote secret material")
	}
}

func TestProvisionTapDeployKeyRollsBackStagedKeyWhenSecretUpdateFails(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	stdout, stderr, log, _, err := invokeProvisionScript(t, "secret-failure", "--rotate")
	if err == nil {
		t.Fatal("secret update failure succeeded")
	}
	if !strings.Contains(stderr, "preserving the previous credential") {
		t.Fatalf("stderr = %q, want credential-preservation guidance", stderr)
	}
	if !strings.Contains(log, "gh api delete 42") {
		t.Fatalf("staged deploy key was not rolled back:\n%s", log)
	}
	if strings.Contains(log, "gh api delete 41") {
		t.Fatalf("previous deploy key was removed after secret failure:\n%s", log)
	}
	if strings.Contains(stdout, "private-material") || strings.Contains(stderr, "private-material") || strings.Contains(log, "private-material") {
		t.Fatal("private key appeared in failure diagnostics")
	}
}

func TestProvisionTapDeployKeyRollsBackStagedKeyWhenVerificationFails(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	stdout, stderr, log, secret, err := invokeProvisionScript(t, "verify-failure")
	if err == nil {
		t.Fatal("credential verification failure succeeded")
	}
	if !strings.Contains(stderr, "could not authenticate") {
		t.Fatalf("stderr = %q, want authentication failure", stderr)
	}
	if !strings.Contains(log, "gh api delete 42") {
		t.Fatalf("staged deploy key was not rolled back:\n%s", log)
	}
	if strings.Contains(log, "gh secret set") || secret != "" {
		t.Fatalf("verification failure reached secret update:\n%s", log)
	}
	if strings.Contains(stdout, "private-material") || strings.Contains(stderr, "private-material") || strings.Contains(log, "private-material") {
		t.Fatal("private key appeared in verification-failure output")
	}
}

func TestProvisionTapDeployKeyReportsSupersededKeyDeleteFailures(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	result, stderr, log, secret := runProvisionScript(t, "delete-failure", "--rotate")
	if result.Action != "rotated" || len(result.UndeletedKeyIDs) != 1 || result.UndeletedKeyIDs[0] != 41 {
		t.Fatalf("result = %#v, want successful rotation with undeleted key 41", result)
	}
	if !strings.Contains(stderr, "Warning: the new credential is active") {
		t.Fatalf("stderr = %q, want successful-rotation cleanup warning", stderr)
	}
	if !strings.Contains(log, "gh secret set") || secret != "private-material\n" {
		t.Fatalf("new credential was not stored before delete failure:\n%s", log)
	}
}

func TestProvisionTapDeployKeyCleansUpStagedKeyWhenInterrupted(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	for _, scenario := range []string{"interrupt-after-registration", "interrupt-delete-stalls"} {
		t.Run(scenario, func(t *testing.T) {
			stdout, stderr, log, secret, err := invokeProvisionScript(t, scenario, "--rotate")
			requireProvisionSIGTERM(t, err)
			for _, message := range []string{"git received TERM", "gh api delete 42"} {
				if !strings.Contains(log, message) {
					t.Fatalf("missing %q after interruption:\n%s", message, log)
				}
			}
			if strings.Contains(log, "gh api delete 41") || strings.Contains(log, "gh api delete 43") ||
				strings.Contains(log, "gh secret set") || secret != "" || stdout != "" {
				t.Fatalf("interruption changed prior provisioning or reported success:\n%s\nstdout = %q", log, stdout)
			}
			if scenario == "interrupt-delete-stalls" {
				if !strings.Contains(log, "delete stalled") || !strings.Contains(stderr, "Could not remove deploy key 42") {
					t.Fatalf("stalled rollback was not attempted and reported:\n%s\n%s", log, stderr)
				}
			}
			if path, ok := provisionLogValue(log, "ssh-keygen path="); !ok {
				t.Fatalf("generated private-key path was not recorded:\n%s", log)
			} else if _, statErr := os.Stat(filepath.Dir(path)); !os.IsNotExist(statErr) {
				t.Fatalf("temporary credential directory remains after interruption: %v", statErr)
			}
		})
	}
}

func TestProvisionTapDeployKeyInterruptsPreflightRequest(t *testing.T) {
	_, _, log, _, err := invokeProvisionScript(t, "interrupt-list")
	requireProvisionSIGTERM(t, err)
	if !strings.Contains(log, "key listing received TERM") || strings.Contains(log, "gh secret") ||
		strings.Contains(log, "ssh-keygen") || strings.Contains(log, "gh api delete") {
		t.Fatalf("interrupted preflight did not stop before changing state:\n%s", log)
	}
}

func requireProvisionSIGTERM(t *testing.T, err error) {
	t.Helper()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) {
		t.Fatalf("interrupted run error = %T %v, want process exit error", err, err)
	}
	waitStatus, ok := exitError.Sys().(syscall.WaitStatus)
	if !ok || !waitStatus.Signaled() || waitStatus.Signal() != syscall.SIGTERM {
		t.Fatalf("interrupted run status = %v, want SIGTERM termination", exitError.ProcessState)
	}
}

func provisionLogValue(log, prefix string) (string, bool) {
	for _, line := range strings.Split(log, "\n") {
		if value, ok := strings.CutPrefix(line, prefix); ok {
			return value, true
		}
	}
	return "", false
}

func TestProvisionTapDeployKeyRefusesMismatchedGitHubHostKey(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	_, stderr, log, secret, err := invokeProvisionScript(t, "host-key-mismatch")
	if err == nil {
		t.Fatal("host-key mismatch succeeded")
	}
	if !strings.Contains(stderr, "could not authenticate") {
		t.Fatalf("stderr = %q, want authentication refusal", stderr)
	}
	if !strings.Contains(log, "StrictHostKeyChecking=yes") || strings.Contains(log, "StrictHostKeyChecking=accept-new") {
		t.Fatalf("SSH host-key verification was not strict:\n%s", log)
	}
	const wantHostKeys = "known-hosts github.com ssh-ed25519 sample-ed25519-material\n" +
		"known-hosts github.com ecdsa-sha2-nistp256 sample-ecdsa-material\n"
	if !strings.Contains(log, wantHostKeys) || strings.Count(log, "known-hosts ") != 2 {
		t.Fatalf("GitHub published host keys were not supplied to SSH:\n%s", log)
	}
	if strings.Contains(log, "gh secret set") || secret != "" {
		t.Fatalf("host-key mismatch reached secret update:\n%s", log)
	}
	if !strings.Contains(log, "gh api delete 42") {
		t.Fatalf("staged deploy key was not rolled back after host-key mismatch:\n%s", log)
	}
}

func runProvisionScript(t *testing.T, scenario string, args ...string) (provisionResult, string, string, string) {
	t.Helper()
	stdout, stderr, log, secret, err := invokeProvisionScript(t, scenario, args...)
	if err != nil {
		t.Fatalf("provision script failed: %v\nstderr:\n%s\nlog:\n%s", err, stderr, log)
	}
	var result provisionResult
	if err := json.Unmarshal([]byte(stdout), &result); err != nil {
		t.Fatalf("stdout is not JSON: %v\nstdout: %s", err, stdout)
	}
	for name, output := range map[string]string{"stdout": stdout, "stderr": stderr, "call log": log} {
		if strings.Contains(output, "private-material") {
			t.Fatalf("private key appeared in %s", name)
		}
	}
	return result, stderr, log, secret
}

func invokeProvisionScript(t *testing.T, scenario string, args ...string) (string, string, string, string, error) {
	t.Helper()
	temporaryDirectory := t.TempDir()
	binDirectory := filepath.Join(temporaryDirectory, "bin")
	if err := os.Mkdir(binDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(temporaryDirectory, "calls.log")
	secretPath := filepath.Join(temporaryDirectory, "secret-input")
	readyPath := filepath.Join(temporaryDirectory, "ready")
	writeExecutable(t, filepath.Join(binDirectory, "gh"), fakeGH)
	writeExecutable(t, filepath.Join(binDirectory, "git"), fakeGit)
	writeExecutable(t, filepath.Join(binDirectory, "ssh-keygen"), fakeSSHKeygen)
	writeExecutable(t, filepath.Join(binDirectory, "ssh"), "#!/usr/bin/env bash\nset -euo pipefail\nexit 0\n")

	scriptPath := filepath.Join("..", "..", "scripts", "provision-tap-deploy-key.sh")
	shell := os.Getenv("PROVISION_TEST_BASH")
	if shell == "" {
		shell = "bash"
	}
	// The stalled fakes never finish on their own within this deadline. A run
	// must exit by the requested signal, not by the test's safety timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, shell, append([]string{scriptPath}, args...)...)
	command.WaitDelay = time.Second
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		return syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
	command.Env = append(os.Environ(),
		"PATH="+binDirectory+string(os.PathListSeparator)+os.Getenv("PATH"),
		"TMPDIR="+temporaryDirectory,
		"FAKE_GH_SCENARIO="+scenario,
		"PROVISION_TEST_LOG="+logPath,
		"PROVISION_TEST_SECRET="+secretPath,
		"PROVISION_TEST_READY="+readyPath,
	)
	var stdout strings.Builder
	var stderr strings.Builder
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	var childPID int
	var signalErr error
	if strings.HasPrefix(scenario, "interrupt-") {
		childPID, signalErr = waitForProvisionChild(ctx, readyPath)
		if signalErr == nil {
			// Signal only the provisioner, never its process group.
			signalErr = command.Process.Signal(syscall.SIGTERM)
		}
	}
	err := command.Wait()
	deadlineErr := ctx.Err()
	logContents, readErr := os.ReadFile(logPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	secretContents, readErr := os.ReadFile(secretPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	stalledPID := 0
	if value, ok := provisionLogValue(string(logContents), "delete stalled pid="); ok {
		stalledPID, readErr = strconv.Atoi(value)
		if readErr != nil {
			t.Fatalf("invalid stalled DELETE pid %q: %v", value, readErr)
		}
	}
	for _, pid := range []int{childPID, stalledPID} {
		if pid > 0 && !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			// Reap any stalled fake group on regressions, including descendants.
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("fake subprocess %d remained after provisioner exit", pid)
		}
	}
	if signalErr != nil {
		t.Fatalf("could not signal the provisioner after child startup: %v\nstderr:\n%s\nlog:\n%s", signalErr, stderr.String(), logContents)
	}
	if deadlineErr != nil {
		t.Fatalf("provisioner did not exit before test deadline: %v\nstderr:\n%s\nlog:\n%s", deadlineErr, stderr.String(), logContents)
	}
	return stdout.String(), stderr.String(), string(logContents), string(secretContents), err
}

func waitForProvisionChild(ctx context.Context, readyPath string) (int, error) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		data, err := os.ReadFile(readyPath)
		if err == nil && len(data) > 0 {
			return strconv.Atoi(strings.TrimSpace(string(data)))
		}
		if err != nil && !os.IsNotExist(err) {
			return 0, err
		}
		select {
		case <-ctx.Done():
			return 0, fmt.Errorf("waiting for fake child: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func writeExecutable(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), 0o755); err != nil {
		t.Fatal(err)
	}
}

const fakeGH = `#!/usr/bin/env bash
set -euo pipefail

# Apply the expression supplied by the provisioner to local GitHub-shaped JSON.
project_json() {
  while [[ "$#" -ge 2 ]]; do
    if [[ "$1" == "--jq" ]]; then
      exec jq -r -- "$2"
    fi
    shift
  done
  printf 'fake gh expected a --jq expression\n' >&2
  exit 64
}

printf 'gh %s\n' "$*" >> "${PROVISION_TEST_LOG}"
case "$1" in
  auth)
    if [[ "${FAKE_GH_SCENARIO}" == "unauthenticated" ]]; then
      exit 1
    fi
    ;;
  api)
    if [[ "$*" == *"--method POST"* ]]; then
      printf 'gh api post\n' >> "${PROVISION_TEST_LOG}"
      project_json "$@" <<< '{"id":42,"title":"acr-release-formula","read_only":false}'
    elif [[ "$*" == *"--method DELETE"* ]]; then
      printf 'gh api delete %s\n' "${4##*/}" >> "${PROVISION_TEST_LOG}"
      if [[ "${FAKE_GH_SCENARIO}" == "delete-failure" && "${4##*/}" == "41" ]]; then
        exit 1
      fi
      if [[ "${FAKE_GH_SCENARIO}" == "interrupt-delete-stalls" && "${4##*/}" == "42" ]]; then
        trap '' TERM
        printf 'delete stalled pid=%s\n' "$$" >> "${PROVISION_TEST_LOG}"
        exec sleep 60
      fi
    elif [[ "$*" == *"https://api.github.com/meta"* ]]; then
      project_json "$@" <<< '{"verifiable_password_authentication":true,"ssh_keys":["ssh-ed25519 sample-ed25519-material","ecdsa-sha2-nistp256 sample-ecdsa-material"],"git":["192.0.2.0/24"]}'
    elif [[ "${FAKE_GH_SCENARIO}" == "interrupt-list" ]]; then
      trap 'printf "key listing received TERM\n" >> "${PROVISION_TEST_LOG}"; exit 143' TERM
      printf '%s\n' "$$" > "${PROVISION_TEST_READY}"
      sleep 60
    else
      case "${FAKE_GH_SCENARIO}" in
        existing|secret-failure|key-without-secret|delete-failure|interrupt-after-registration|interrupt-delete-stalls)
          # Paginated responses arrive as separate arrays, with lookalike titles.
          project_json "$@" <<'JSON'
[{"id":17,"title":"unrelated","read_only":true},{"id":41,"title":"acr-release-formula","read_only":false}]
[{"id":91,"title":"acr-release-formula-old","read_only":false},{"id":43,"title":"acr-release-formula","read_only":false}]
JSON
          ;;
        *)
          project_json "$@" <<< '[{"id":17,"title":"unrelated","read_only":true}]'
          ;;
      esac
    fi
    ;;
  secret)
    if [[ "$2" == "list" ]]; then
      if [[ "${FAKE_GH_SCENARIO}" == "existing" || "${FAKE_GH_SCENARIO}" == "secret-failure" || "${FAKE_GH_SCENARIO}" == "delete-failure" ]]; then
        project_json "$@" <<< '[{"name":"UNRELATED_SETTING"},{"name":"HOMEBREW_TAP_DEPLOY_KEY"}]'
      fi
      project_json "$@" <<< '[{"name":"UNRELATED_SETTING"}]'
    else
      printf 'gh secret set\n' >> "${PROVISION_TEST_LOG}"
      command cat > "${PROVISION_TEST_SECRET}"
      if [[ "${FAKE_GH_SCENARIO}" == "secret-failure" ]]; then
        exit 1
      fi
    fi
    ;;
  *)
    exit 64
    ;;
esac
`

const fakeGit = `#!/usr/bin/env bash
set -euo pipefail
printf 'git %s ssh=%s\n' "$*" "${GIT_SSH_COMMAND:-}" >> "${PROVISION_TEST_LOG}"
known_hosts_path="${GIT_SSH_COMMAND##*UserKnownHostsFile=}"
while IFS= read -r host_key; do
  printf 'known-hosts %s\n' "${host_key}" >> "${PROVISION_TEST_LOG}"
done < "${known_hosts_path}"
if [[ "${FAKE_GH_SCENARIO}" == "interrupt-after-registration" || "${FAKE_GH_SCENARIO}" == "interrupt-delete-stalls" ]]; then
  trap 'printf "git received TERM\n" >> "${PROVISION_TEST_LOG}"; exit 143' TERM
  # Write readiness from a descendant. The parent Git fake is blocked in a
  # foreground wait, like Git waiting on SSH.
  bash -c 'printf "%s\n" "$1" > "${PROVISION_TEST_READY}"; exec sleep 60' bash "$$"
fi
if [[ "${FAKE_GH_SCENARIO}" == "host-key-mismatch" || "${FAKE_GH_SCENARIO}" == "verify-failure" ]]; then
  exit 1
fi
printf 'deadbeef\tHEAD\n'
`

const fakeSSHKeygen = `#!/usr/bin/env bash
set -euo pipefail
key_path=''
while [[ "$#" -gt 0 ]]; do
  if [[ "$1" == '-f' ]]; then
    key_path="$2"
    break
  fi
  shift
done
if [[ -z "${key_path}" ]]; then
  exit 64
fi
printf 'ssh-keygen path=%s\n' "${key_path}" >> "${PROVISION_TEST_LOG}"
printf 'private-material\n' > "${key_path}"
printf 'ssh-ed25519 public-material acr-release-formula\n' > "${key_path}.pub"
`
