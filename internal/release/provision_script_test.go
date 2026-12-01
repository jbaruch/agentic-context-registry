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

	stdout, stderr, _, _, _, err := invokeProvisionScript(t, "unused", "--help")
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
	if !strings.Contains(stdout, "Local temporary-directory removal is limited to five seconds") {
		t.Fatalf("help omits the local removal limit: %q", stdout)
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

	_, stderr, log, secret, _, err := invokeProvisionScript(t, "unauthenticated")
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

func TestProvisionTapDeployKeyPreservesKeysWhenUploadOutcomeIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		binding  string
		priorIDs string
	}{
		{"interrupt-upload-before-write", "41", "41,43"},
		{"interrupt-upload-after-write", "42", "41,43"},
		{"secret-failure", "42", "41,43"},
		{"secret-failure-no-prior", "42", "none"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			stdout, stderr, log, input, binding, err := invokeProvisionScript(t, tc.scenario, "--rotate")
			if strings.HasPrefix(tc.scenario, "interrupt-") {
				requireProvisionSIGTERM(t, err)
				if !strings.Contains(log, "secret upload received TERM") {
					t.Fatalf("secret uploader did not receive TERM:\n%s", log)
				}
			} else {
				requireProvisionExitCode(t, err, 1)
			}
			if input != "private-material\n" || binding != tc.binding {
				t.Fatalf("input captured = %t, remote secret binding = %q, want %q", input == "private-material\n", binding, tc.binding)
			}
			if stdout != "" || strings.Contains(log, "gh api delete ") {
				t.Fatalf("unconfirmed upload deleted a key or reported success:\n%s\nstdout = %q", log, stdout)
			}
			for _, message := range []string{
				"Outcome unknown for HOMEBREW_TAP_DEPLOY_KEY upload to jbaruch/agentic-context-registry",
				"staged deploy key 42 and prior deploy key IDs (" + tc.priorIDs + ") in jbaruch/homebrew-agentic-context-registry",
				"Do not delete these keys or retry without --rotate", "can report unchanged",
				"Coordinate with the release owner to avoid overlapping rotations", "Once this attempt is settled, use --rotate",
				"verify tap authentication", "inspect any undeleted IDs", "Secret presence does not identify the active key",
			} {
				if !strings.Contains(stderr, message) {
					t.Fatalf("missing recovery guidance %q in:\n%s", message, stderr)
				}
			}
			if strings.Contains(stderr, "private-material") || strings.Contains(log, "private-material") {
				t.Fatal("private key appeared in failure diagnostics")
			}
			requireProvisionTemporaryDirectoryRemoved(t, log)
		})
	}
}

func TestProvisionTapDeployKeyRollsBackStagedKeyWhenVerificationFails(t *testing.T) {
	// Go finishes sequential tests before releasing parallel tests, so no sibling
	// can fork while an executable's write descriptor is open (Linux ETXTBSY).

	for _, scenario := range []string{"verify-failure", "verify-failure-delete-failure"} {
		t.Run(scenario, func(t *testing.T) {
			stdout, stderr, log, secret, _, err := invokeProvisionScript(t, scenario)
			requireProvisionExitCode(t, err, 1)
			if !strings.Contains(stderr, "could not authenticate") {
				t.Fatalf("stderr = %q, want authentication failure", stderr)
			}
			if strings.Count(log, "gh api delete ") != 1 || !strings.Contains(log, "gh api delete 42\n") {
				t.Fatalf("expected exactly one rollback attempt for staged key 42:\n%s", log)
			}
			if scenario == "verify-failure-delete-failure" && !strings.Contains(stderr, "Could not remove deploy key 42") {
				t.Fatalf("failed rollback was not reported:\n%s", stderr)
			}
			if strings.Contains(log, "gh secret set") || secret != "" || stdout != "" {
				t.Fatalf("verification failure reached secret update or reported success:\n%s", log)
			}
			if strings.Contains(stderr, "private-material") || strings.Contains(log, "private-material") {
				t.Fatal("private key appeared in verification-failure output")
			}
			requireProvisionTemporaryDirectoryRemoved(t, log)
		})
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
			stdout, stderr, log, secret, _, err := invokeProvisionScript(t, scenario, "--rotate")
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
			requireProvisionTemporaryDirectoryRemoved(t, log)
		})
	}
}

func TestProvisionTapDeployKeyInterruptsPreflightRequest(t *testing.T) {
	_, _, log, _, _, err := invokeProvisionScript(t, "interrupt-list")
	requireProvisionSIGTERM(t, err)
	if !strings.Contains(log, "key listing received TERM") || strings.Contains(log, "gh secret") ||
		strings.Contains(log, "ssh-keygen") || strings.Contains(log, "gh api delete") {
		t.Fatalf("interrupted preflight did not stop before changing state:\n%s", log)
	}
}

func TestProvisionTapDeployKeyReconcilesUnconfirmedRegistration(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		rollback bool
	}{
		{"interrupt-register-complete", true},
		{"interrupt-register-partial", false},
		{"interrupt-register-empty", false},
		{"register-failure-with-id", true},
		{"register-response-partial", false},
		{"register-response-path", false},
		{"register-response-multiple", false},
		{"register-response-extra-line", false},
		{"register-response-prior", false},
		{"register-response-zero", false},
		{"register-response-nul", false},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			stdout, stderr, log, input, binding, err := invokeProvisionScript(t, tc.scenario, "--rotate")
			if strings.HasPrefix(tc.scenario, "interrupt-") {
				requireProvisionSIGTERM(t, err)
				if !strings.Contains(log, "registration received TERM") {
					t.Fatalf("registration child did not receive TERM:\n%s", log)
				}
			} else {
				requireProvisionExitCode(t, err, 1)
			}
			if stdout != "" || input != "" || binding != "41" ||
				strings.Contains(log, "git ls-remote") || strings.Contains(log, "gh secret set") {
				t.Fatalf("unconfirmed registration changed the binding, proceeded to verify/upload, or reported success:\n%s\nstdout = %q, binding = %q", log, stdout, binding)
			}
			if tc.rollback {
				if strings.Count(log, "gh api delete ") != 1 || !strings.Contains(log, "gh api delete 42\n") {
					t.Fatalf("expected one rollback of only new deploy key 42:\n%s", log)
				}
			} else {
				if strings.Contains(log, "gh api delete ") {
					t.Fatalf("unusable response triggered a DELETE:\n%s", log)
				}
				for _, message := range []string{
					"Deploy key registration may have succeeded",
					"inspect exact-title acr-release-formula deploy keys in jbaruch/homebrew-agentic-context-registry",
					"compare with preflight IDs (41,43)",
				} {
					if !strings.Contains(stderr, message) {
						t.Fatalf("missing reconciliation guidance %q in:\n%s", message, stderr)
					}
				}
			}
			if strings.Contains(stderr, "raw-response-marker") {
				t.Fatal("raw registration response appeared in diagnostics")
			}
			requireProvisionTemporaryDirectoryRemoved(t, log)
		})
	}
}

func TestProvisionTapDeployKeyKeepsAcknowledgedKeyWhenOldKeyCleanupIsInterrupted(t *testing.T) {
	for _, tc := range []struct {
		scenario  string
		attempted []string
		remaining string
	}{
		{"interrupt-after-upload", []string{"41"}, "41,43"},
		{"interrupt-after-upload-second-delete", []string{"41", "43"}, "43"},
		{"interrupt-after-upload-after-failure", []string{"41", "43"}, "41,43"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			stdout, stderr, log, _, binding, err := invokeProvisionScript(t, tc.scenario, "--rotate")
			requireProvisionSIGTERM(t, err)
			if binding != "42" || !strings.Contains(log, "old key cleanup received TERM") ||
				strings.Count(log, "gh api delete ") != len(tc.attempted) {
				t.Fatalf("interrupted cleanup did not leave key 42 active or made unexpected DELETE attempts:\n%s\nbinding = %q", log, binding)
			}
			for _, id := range tc.attempted {
				if !strings.Contains(log, "gh api delete "+id+"\n") {
					t.Fatalf("missing DELETE attempt for key %s:\n%s", id, log)
				}
			}
			if stdout != "" || strings.Contains(stderr, "Outcome unknown") {
				t.Fatalf("interrupted cleanup misreported the outcome:\nstdout = %q\nstderr = %q", stdout, stderr)
			}
			for _, message := range []string{
				"Deploy key 42 is active (secret upload acknowledged)",
				"Superseded deploy key IDs not confirmed deleted (" + tc.remaining + ")",
				"Inspect those IDs in jbaruch/homebrew-agentic-context-registry before retrying",
			} {
				if !strings.Contains(stderr, message) {
					t.Fatalf("missing cleanup guidance %q in:\n%s", message, stderr)
				}
			}
			requireProvisionTemporaryDirectoryRemoved(t, log)
		})
	}
}

func TestProvisionTapDeployKeyReportsUnconfirmedLocalRemoval(t *testing.T) {
	for _, tc := range []struct {
		scenario    string
		exitCode    int
		binding     string
		deleteCount int
	}{
		{"interrupt-rm-after-upload", -1, "42", 0},
		{"interrupt-rm-after-rollback", -1, "", 1},
		{"rm-stalls-after-upload", 1, "42", 0},
		{"rm-fails", 0, "42", 0},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			stdout, stderr, log, _, binding, err := invokeProvisionScript(t, tc.scenario, "--rotate")
			switch tc.exitCode {
			case -1:
				requireProvisionSIGTERM(t, err)
				if strings.Count(log, "rm received TERM\n") != 1 {
					t.Fatalf("local removal did not receive TERM exactly once:\n%s", log)
				}
			case 0:
				var result provisionResult
				if err != nil || json.Unmarshal([]byte(stdout), &result) != nil || result.Action != "rotated" {
					t.Fatalf("local removal failure changed the successful result: %v, %q", err, stdout)
				}
			default:
				requireProvisionExitCode(t, err, tc.exitCode)
			}
			if tc.exitCode != 0 && stdout != "" {
				t.Fatalf("unconfirmed provisioning reported success: %q", stdout)
			}
			if binding != tc.binding || strings.Count(log, "gh api delete ") != tc.deleteCount ||
				(tc.deleteCount != 0 && !strings.Contains(log, "gh api delete 42\n")) {
				t.Fatalf("local removal changed remote recovery: binding = %q\n%s", binding, log)
			}
			if strings.HasSuffix(tc.scenario, "-after-upload") && !strings.Contains(stderr, "Outcome unknown for HOMEBREW_TAP_DEPLOY_KEY upload") {
				t.Fatalf("missing unknown-upload recovery guidance:\n%s", stderr)
			}
			keyPath, ok := provisionLogValue(log, "ssh-keygen path=")
			if !ok {
				t.Fatalf("generated fixture path was not recorded:\n%s", log)
			}
			directory := filepath.Dir(keyPath)
			if strings.Count(log, "rm path=") != 1 || !strings.Contains(log, "rm path="+directory+"\n") {
				t.Fatalf("cleanup must attempt local removal once on its own directory:\n%s", log)
			}
			warning := "Could not remove local key material. Inspect and remove " + directory + " before retrying.\n"
			if strings.Count(stderr, warning) != 1 || strings.Contains(stdout+stderr+log, "private-material") {
				t.Fatal("local cleanup diagnostics must report the directory once without disclosing material")
			}
			if _, err := os.Stat(keyPath); err != nil {
				t.Fatalf("inert fixture did not retain the interrupted or failed removal target: %v", err)
			}
		})
	}
}

func TestProvisionTapDeployKeyInterruptsRollbackDuringCleanup(t *testing.T) {
	stdout, stderr, log, _, _, err := invokeProvisionScript(t, "interrupt-rollback-delete", "--rotate")
	requireProvisionSIGTERM(t, err)
	if stdout != "" || !strings.Contains(log, "rollback delete received TERM\n") ||
		strings.Count(log, "gh api delete ") != 1 || !strings.Contains(log, "gh api delete 42\n") ||
		!strings.Contains(stderr, "Could not remove deploy key 42") || strings.Contains(log, "gh secret set") {
		t.Fatalf("interrupted rollback should report the unconfirmed staged DELETE without retrying:\n%s\n%s", log, stderr)
	}
	if strings.Count(log, "rm path=") != 1 || strings.Contains(stderr, "Could not remove local key material") {
		t.Fatalf("interrupted rollback should continue to one successful local removal:\n%s\n%s", log, stderr)
	}
	requireProvisionTemporaryDirectoryRemoved(t, log)
}

func TestProvisionTapDeployKeyInterruptsTemporaryDirectoryCreation(t *testing.T) {
	stdout, _, log, _, _, err := invokeProvisionScript(t, "interrupt-mkdir")
	requireProvisionSIGTERM(t, err)
	path, ok := provisionLogValue(log, "mkdir unconfirmed path=")
	if !ok || log != "mkdir unconfirmed path="+path+"\nmkdir received TERM\n" || stdout != "" {
		t.Fatalf("interrupted mkdir did not stop before preflight:\n%s\nstdout = %q", log, stdout)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("cleanup touched a directory whose creation was not confirmed: %v", err)
	}
}

func TestProvisionTapDeployKeyLeavesCollidingPathUntouched(t *testing.T) {
	stdout, stderr, log, _, _, err := invokeProvisionScript(t, "mkdir-collision")
	requireProvisionExitCode(t, err, 1)
	if stdout != "" || !strings.Contains(stderr, "Could not create a private temporary directory") || strings.Contains(log, "gh ") {
		t.Fatalf("collision did not stop provisioning:\n%s\nstdout = %q\nstderr = %q", log, stdout, stderr)
	}
	path, ok := provisionLogValue(log, "mkdir collided path=")
	if !ok {
		t.Fatal("fixture did not create a temporary path collision")
	}
	data, err := os.ReadFile(filepath.Join(path, "owner-marker"))
	if err != nil || string(data) != "occupied\n" {
		t.Fatalf("colliding path was changed or removed: %q, %v", data, err)
	}
}

func requireProvisionTemporaryDirectoryRemoved(t *testing.T, log string) {
	t.Helper()
	path, ok := provisionLogValue(log, "ssh-keygen path=")
	if !ok {
		t.Fatalf("generated private-key path was not recorded:\n%s", log)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("temporary credential directory was not removed: %v", err)
	}
}

func requireProvisionExitCode(t *testing.T, err error, code int) {
	t.Helper()
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != code {
		t.Fatalf("process error = %v, want exit code %d", err, code)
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

	_, stderr, log, secret, _, err := invokeProvisionScript(t, "host-key-mismatch")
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
	stdout, stderr, log, secret, _, err := invokeProvisionScript(t, scenario, args...)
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

func invokeProvisionScript(t *testing.T, scenario string, args ...string) (string, string, string, string, string, error) {
	t.Helper()
	temporaryDirectory := t.TempDir()
	binDirectory := filepath.Join(temporaryDirectory, "bin")
	if err := os.Mkdir(binDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(temporaryDirectory, "calls.log")
	secretPath := filepath.Join(temporaryDirectory, "secret-input")
	bindingPath := filepath.Join(temporaryDirectory, "remote-secret-binding")
	readyPath := filepath.Join(temporaryDirectory, "ready")
	switch {
	case scenario == "existing", scenario == "secret-failure", scenario == "delete-failure", strings.HasPrefix(scenario, "interrupt-after-upload"),
		scenario == "interrupt-rm-after-upload", scenario == "rm-stalls-after-upload",
		strings.HasPrefix(scenario, "interrupt-upload-"), strings.HasPrefix(scenario, "interrupt-register-"), strings.HasPrefix(scenario, "register-"):
		if err := os.WriteFile(bindingPath, []byte("41\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutable(t, filepath.Join(binDirectory, "gh"), fakeGH)
	writeExecutable(t, filepath.Join(binDirectory, "git"), fakeGit)
	writeExecutable(t, filepath.Join(binDirectory, "ssh-keygen"), fakeSSHKeygen)
	writeExecutable(t, filepath.Join(binDirectory, "ssh"), "#!/usr/bin/env bash\nset -euo pipefail\nexit 0\n")
	if scenario == "interrupt-mkdir" || scenario == "mkdir-collision" {
		writeExecutable(t, filepath.Join(binDirectory, "mkdir"), fakeMkdir)
	}
	if strings.HasPrefix(scenario, "interrupt-rm-") || strings.HasPrefix(scenario, "rm-") || scenario == "interrupt-rollback-delete" {
		writeExecutable(t, filepath.Join(binDirectory, "rm"), fakeRm)
	}
	expectCleanupTimeout := scenario == "interrupt-delete-stalls" || scenario == "rm-stalls-after-upload"
	acknowledgeTerm := scenario == "interrupt-delete-stalls" || strings.HasPrefix(scenario, "interrupt-after-upload")
	controlCleanupTimeout := expectCleanupTimeout || acknowledgeTerm
	if controlCleanupTimeout {
		events := []string{"cleanup-stalled"}
		if acknowledgeTerm {
			events = append(events, "term-ack")
		}
		for _, event := range events {
			path := filepath.Join(temporaryDirectory, event)
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			// Hold both ends open so an event can be sent or awaited before
			// the other side starts, without blocking in open.
			fifo, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer fifo.Close()
		}
		if err := os.WriteFile(filepath.Join(temporaryDirectory, "cleanup-clock.bash"), []byte(fakeCleanupSleep), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	scriptPath := filepath.Join("..", "..", "scripts", "provision-tap-deploy-key.sh")
	shell := os.Getenv("PROVISION_TEST_BASH")
	if shell == "" {
		shell = "bash"
	}
	// The fake clock drives stalled cleanup. Wall time only guards deadlocks.
	const deadlockGuard = 30 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), deadlockGuard)
	defer cancel()
	command := exec.CommandContext(ctx, shell, append([]string{scriptPath}, args...)...)
	command.WaitDelay = deadlockGuard
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		return syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	}
	// The fake GitHub and SSH clients never receive the caller's credentials.
	command.Env = []string{
		"PATH=" + binDirectory + string(os.PathListSeparator) + os.Getenv("PATH"),
		"TMPDIR=" + temporaryDirectory,
		"FAKE_GH_SCENARIO=" + scenario,
		"PROVISION_TEST_LOG=" + logPath,
		"PROVISION_TEST_SECRET=" + secretPath,
		"PROVISION_TEST_BINDING=" + bindingPath,
		"PROVISION_TEST_READY=" + readyPath,
	}
	if controlCleanupTimeout {
		// Run the fake clock inside the timer shell so canceling and reaping
		// that shell cannot leave a separate FIFO reader behind.
		command.Env = append(command.Env, "BASH_ENV="+filepath.Join(temporaryDirectory, "cleanup-clock.bash"))
	}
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
	bindingContents, readErr := os.ReadFile(bindingPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	secretContents, readErr := os.ReadFile(secretPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	pids := map[int]bool{childPID: true}
	for _, line := range strings.Split(string(logContents), "\n") {
		for _, prefix := range []string{"delete stalled pid=", "rm stalled pid="} {
			if value, ok := strings.CutPrefix(line, prefix); ok {
				pid, err := strconv.Atoi(value)
				if err != nil {
					t.Fatalf("invalid stalled fake pid %q: %v", value, err)
				}
				pids[pid] = true
			}
		}
	}
	for pid := range pids {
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
	log := string(logContents)
	if expectCleanupTimeout {
		if timeout, _ := provisionLogValue(log, "cleanup sleep seconds="); timeout != "5" {
			t.Fatalf("stalled cleanup requested sleep %q, want 5 seconds:\n%s", timeout, log)
		}
	}
	return stdout.String(), stderr.String(), log, string(secretContents), strings.TrimSpace(string(bindingContents)), err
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

const fakeCleanupSleep = `sleep() {
  if [[ "$*" == 1 ]]; then
    # The interrupted command acknowledges TERM once. Its timer never does.
    if [[ -z "${term_acknowledged:-}" ]]; then
      IFS= read -r term_acknowledged < "${TMPDIR}/term-ack"
    fi
    return
  fi
  # A timer for ordinary cleanup is canceled when its child exits.
  IFS= read -r _ < "${TMPDIR}/cleanup-stalled"
  printf 'cleanup sleep seconds=%s\n' "$*" >> "${PROVISION_TEST_LOG}"
}
`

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

stall_for_term() {
  local operation="$1"
  trap 'printf "%s received TERM\n" "${operation}" >> "${PROVISION_TEST_LOG}"
        if [[ -p "${TMPDIR}/term-ack" ]]; then
          printf "TERM\n" > "${TMPDIR}/term-ack"
        fi
        exit 143' TERM
  # Publish readiness from inside the foreground child so TERM cannot arrive
  # just before it joins the fake CLI's process group.
  bash -c 'printf "%s\n" "$1" > "${PROVISION_TEST_READY}"; exec sleep 60' bash "$$"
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
      case "${FAKE_GH_SCENARIO}" in
        interrupt-register-complete) printf '42\n'; stall_for_term registration ;;
        interrupt-register-partial) printf '4'; stall_for_term registration ;;
        interrupt-register-empty) stall_for_term registration ;;
        register-failure-with-id) printf '42\n'; exit 1 ;;
        register-response-partial) printf '42' ;;
        register-response-path) printf '../raw-response-marker\n' ;;
        register-response-multiple) printf '42\n44\n' ;;
        register-response-extra-line) printf '42\n\n' ;;
        register-response-prior) printf '41\n' ;;
        register-response-zero) printf '0\n' ;;
        register-response-nul) printf '4\0002\n' ;;
        *) project_json "$@" <<< '{"id":42,"title":"acr-release-formula","read_only":false}' ;;
      esac
    elif [[ "$*" == *"--method DELETE"* ]]; then
      printf 'gh api delete %s\n' "${4##*/}" >> "${PROVISION_TEST_LOG}"
      case "${FAKE_GH_SCENARIO}:${4##*/}" in
        delete-failure:41|verify-failure-delete-failure:42|interrupt-after-upload-after-failure:41) exit 1 ;;
        interrupt-after-upload:41|interrupt-after-upload-second-delete:43|interrupt-after-upload-after-failure:43)
          stall_for_term 'old key cleanup' ;;
        interrupt-rollback-delete:42) stall_for_term 'rollback delete' ;;
        interrupt-delete-stalls:42)
          trap '' TERM
          printf 'delete stalled pid=%s\n' "$$" >> "${PROVISION_TEST_LOG}"
          printf 'ready\n' > "${TMPDIR}/cleanup-stalled"
          exec /bin/sleep 60
          ;;
      esac
    elif [[ "$*" == *"https://api.github.com/meta"* ]]; then
      project_json "$@" <<< '{"verifiable_password_authentication":true,"ssh_keys":["ssh-ed25519 sample-ed25519-material","ecdsa-sha2-nistp256 sample-ecdsa-material"],"git":["192.0.2.0/24"]}'
    elif [[ "${FAKE_GH_SCENARIO}" == "interrupt-list" ]]; then
      stall_for_term 'key listing'
    else
      if [[ -s "${PROVISION_TEST_BINDING}" || "${FAKE_GH_SCENARIO}" == "key-without-secret" ||
            "${FAKE_GH_SCENARIO}" == "interrupt-after-registration" || "${FAKE_GH_SCENARIO}" == "interrupt-delete-stalls" ]]; then
        # Paginated responses arrive as separate arrays, with lookalike titles.
        project_json "$@" <<'JSON'
[{"id":17,"title":"unrelated","read_only":true},{"id":41,"title":"acr-release-formula","read_only":false}]
[{"id":91,"title":"acr-release-formula-old","read_only":false},{"id":43,"title":"acr-release-formula","read_only":false}]
JSON
      fi
      project_json "$@" <<< '[{"id":17,"title":"unrelated","read_only":true}]'
    fi
    ;;
  secret)
    if [[ "$2" == "list" ]]; then
      if [[ -s "${PROVISION_TEST_BINDING}" ]]; then
        project_json "$@" <<< '[{"name":"UNRELATED_SETTING"},{"name":"HOMEBREW_TAP_DEPLOY_KEY"}]'
      fi
      project_json "$@" <<< '[{"name":"UNRELATED_SETTING"}]'
    else
      printf 'gh secret set\n' >> "${PROVISION_TEST_LOG}"
      command cat > "${PROVISION_TEST_SECRET}"
      if [[ "${FAKE_GH_SCENARIO}" == "interrupt-upload-before-write" ]]; then
        stall_for_term 'secret upload'
      fi
      # Receiving stdin does not prove the remote secret was updated.
      printf '42\n' > "${PROVISION_TEST_BINDING}"
      case "${FAKE_GH_SCENARIO}" in
        interrupt-upload-after-write) stall_for_term 'secret upload' ;;
        secret-failure*|interrupt-rm-after-upload|rm-stalls-after-upload) printf 'simulated CLI output\n'; exit 1 ;;
      esac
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
  trap 'printf "git received TERM\n" >> "${PROVISION_TEST_LOG}"
        if [[ "${FAKE_GH_SCENARIO}" == "interrupt-delete-stalls" ]]; then
          printf "TERM\n" > "${TMPDIR}/term-ack"
        fi
        exit 143' TERM
  # Write readiness from a descendant. The parent Git fake is blocked in a
  # foreground wait, like Git waiting on SSH.
  bash -c 'printf "%s\n" "$1" > "${PROVISION_TEST_READY}"; exec /bin/sleep 60' bash "$$"
fi
if [[ "${FAKE_GH_SCENARIO}" == "host-key-mismatch" || "${FAKE_GH_SCENARIO}" == verify-failure* ||
      "${FAKE_GH_SCENARIO}" == "interrupt-rm-after-rollback" || "${FAKE_GH_SCENARIO}" == "interrupt-rollback-delete" ]]; then
  exit 1
fi
printf 'deadbeef\tHEAD\n'
`

const fakeMkdir = `#!/usr/bin/env bash
set -euo pipefail
candidate="${!#}"
if [[ "${FAKE_GH_SCENARIO}" == "interrupt-mkdir" ]]; then
  command -p mkdir "$@"
  printf 'mkdir unconfirmed path=%s\n' "${candidate}" >> "${PROVISION_TEST_LOG}"
  trap 'printf "mkdir received TERM\n" >> "${PROVISION_TEST_LOG}"; exit 143' TERM
  bash -c 'printf "%s\n" "$1" > "${PROVISION_TEST_READY}"; exec sleep 60' bash "$$"
else
  command -p mkdir -- "${candidate}"
  printf 'occupied\n' > "${candidate}/owner-marker"
  printf 'mkdir collided path=%s\n' "${candidate}" >> "${PROVISION_TEST_LOG}"
  command -p mkdir "$@"
fi
`

const fakeRm = `#!/usr/bin/env bash
set -euo pipefail
if [[ "$#" != 3 || "$1" != '-rf' || "$2" != '--' || "$3" != "${TMPDIR}"/acr-tap-deploy-key.* ]]; then
  printf 'fake rm expected the provisioner directory\n' >&2
  exit 64
fi
printf 'rm path=%s\n' "$3" >> "${PROVISION_TEST_LOG}"
case "${FAKE_GH_SCENARIO}" in
  interrupt-rm-*)
    trap 'printf "rm received TERM\n" >> "${PROVISION_TEST_LOG}"; exit 0' TERM
    printf 'rm stalled pid=%s\n' "$$" >> "${PROVISION_TEST_LOG}"
    bash -c 'printf "%s\n" "$1" > "${PROVISION_TEST_READY}"; exec sleep 60' bash "$$"
    ;;
  rm-stalls-after-upload)
    printf 'rm stalled pid=%s\n' "$$" >> "${PROVISION_TEST_LOG}"
    printf 'ready\n' > "${TMPDIR}/cleanup-stalled"
    exec /bin/sleep 60
    ;;
  rm-fails) exit 1 ;;
  interrupt-rollback-delete) exec /bin/rm "$@" ;;
esac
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
