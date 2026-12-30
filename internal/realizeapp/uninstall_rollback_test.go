package realizeapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const interruptedNote = "operator-notes.txt"

func TestUninstallRollbackBeforePlanning(t *testing.T) {
	// The subprocess exits after a production transaction has synced its
	// before-images and written the requested file.
	if project := os.Getenv("ACR_TEST_UNINSTALL_PROJECT"); project != "" {
		stop := os.Getenv("ACR_TEST_UNINSTALL_STOP")
		var edits []realize.FileTransactionEdit
		if stop == interruptedNote {
			edits = []realize.FileTransactionEdit{{Path: stop, Operation: "splice", Before: []byte("Original operator notes.\n"),
				BeforeMode: 0o644, After: []byte("Updated operator notes.\n"), AfterMode: 0o644}}
		} else {
			root, err := realize.OpenProjectRoot(project)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			state, before, err := dependency.LoadRootStateFiles(root)
			if err != nil {
				t.Fatal(err)
			}
			pruned, _, err := dependency.PruneDependency(state, firstSource)
			if err != nil {
				t.Fatal(err)
			}
			projectData, lockData, err := dependency.MarshalState(pruned)
			if err != nil {
				t.Fatal(err)
			}
			after := map[string][]byte{dependency.ProjectFilename: projectData, dependency.LockFilename: lockData}
			for _, file := range before {
				if os.Getenv("ACR_TEST_UNINSTALL_SINGLE") == "true" && file.Path != stop {
					continue
				}
				edits = append(edits, realize.FileTransactionEdit{Path: file.Path, Operation: "splice",
					Before: file.BeforeContent, BeforeMode: file.BeforeMode, After: after[file.Path], AfterMode: 0o644})
			}
		}
		err := realize.ApplyFileTransactionWithHooks(project, edits, nil, realize.FileTransactionHooks{
			TransactionID: func() (string, error) { return "uninstall-interrupted-prune", nil },
			AfterEdit: func(_ int, edit realize.FileTransactionEdit) error {
				if edit.Path == stop {
					os.Exit(77)
				}
				return nil
			},
		})
		t.Fatalf("transaction did not interrupt after %s: %v", stop, err)
		return
	}

	for _, tc := range []struct {
		name, agent, stop                string
		single, cleanupFailure, lockOnly bool
	}{
		{name: "agent", agent: "cursor", stop: dependency.ProjectFilename},
		{name: "no-agent-project-only", stop: dependency.ProjectFilename, single: true},
		{name: "no-agent-lock-only", stop: dependency.LockFilename, single: true},
		{name: "no-agent-disjoint", stop: interruptedNote},
		{name: "lock-only-disjoint", agent: "cursor", stop: interruptedNote, lockOnly: true},
		{name: "confirmed-despite-cleanup-failure", agent: "cursor", stop: dependency.LockFilename, cleanupFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cleanupFailure && os.Geteuid() == 0 {
				t.Skip("directory permissions do not deny staging cleanup as root")
			}
			project, authHome := t.TempDir(), t.TempDir()
			t.Setenv("ACR_STATE_HOME", authHome)
			deps := dependency.NewService(dependency.NewResolver(noRemote{}))
			application := NewApplication(noRemote{})
			for _, name := range []string{"example/first", "example/second"} {
				source := t.TempDir()
				plugin := fmt.Sprintf("schemaVersion: 1\nname: %s\nversion: 1.0.0\nsource:\n  repository: https://github.com/%s\nartifacts:\n  rules:\n    - id: guidance\n      path: guidance.md\n      activation:\n        mode: always\n  scripts:\n    - id: helper\n      path: helper.sh\n", name, name)
				writeFixture(t, filepath.Join(source, "agent-plugin.yaml"), []byte(plugin), 0o644)
				writeFixture(t, filepath.Join(source, "helper.sh"), []byte("#!/bin/sh\n"), 0755)
				writeFixture(t, filepath.Join(source, "guidance.md"), []byte("# Guidance from "+name+"\n"), 0o644)
				if _, err := deps.InstallLocal(context.Background(), project, source, false, "none"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.agent != "" {
				state, err := dependency.LoadState(project)
				if err != nil {
					t.Fatal(err)
				}
				state.Project.Agents = []string{tc.agent}
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				var realized Result
				checkRollbackFixtureSuccess(t, application, &realized, state.Project.Dependencies, "realize", "--project", project, "--json")
				if !slices.Equal(realized.Agents, []string{tc.agent}) || realized.RolledBack || !realized.Plan.HasChanges() {
					t.Fatalf("unexpected fixture realize result: %+v", realized)
				}
			}
			for _, name := range []string{dependency.ProjectFilename, dependency.LockFilename} {
				if err := os.Chmod(filepath.Join(project, name), 0o640); err != nil {
					t.Fatal(err)
				}
			}
			if tc.stop == interruptedNote {
				writeFixture(t, filepath.Join(project, interruptedNote), []byte("Original operator notes.\n"), 0o644)
			}
			before := uninstallProjectFiles(t, project)
			authorization := hashProjectTree(t, authHome)
			siblingDeclaration, siblingLock := siblingRows(t, project)
			siblingTargets := siblingLedgerPaths(t, project)
			ledger := projectLedger(t, project)
			if tc.agent != "" && len(siblingTargets) == 0 {
				t.Fatal("fixture realized no sibling outputs")
			}
			interruptUninstallFixture(t, project, tc.stop, tc.single)
			root, err := realize.OpenProjectRoot(project)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			_, err = realize.InspectRootTransactions(root)
			var pending *realize.PendingTransactionError
			if !errors.As(err, &pending) || pending.Phase != realize.PendingRollback {
				t.Fatalf("interruption did not leave an ordinary rollback: %v", err)
			}

			args := []string{"uninstall", firstSource, "--project", project, "--json"}
			if tc.lockOnly {
				args = append(args, "--lock-only")
			}
			crashed := hashProjectTree(t, project)
			assertRecoveryRefusal(t, application, append(slices.Clone(args), "--dry-run"), cli.CodePendingTransaction, false, "requires a mutating command")
			if !reflect.DeepEqual(crashed, hashProjectTree(t, project)) || !reflect.DeepEqual(authorization, hashProjectTree(t, authHome)) {
				t.Fatal("dry-run changed project files, the pending journal, or the authorization store")
			}
			if tc.stop != interruptedNote {
				messages := []string{"Uninstall was not applied", "with the same arguments"}
				if tc.cleanupFailure {
					staging := filepath.Join(project, ".agents", ".acr-transactions", ".staging-old")
					writeFixture(t, filepath.Join(staging, "notes.txt"), []byte("Unpublished notes.\n"), 0o644)
					if err := os.Chmod(staging, 0o555); err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := os.Chmod(staging, 0o755); err != nil && !errors.Is(err, os.ErrNotExist) {
							t.Error(err)
						}
					}()
					messages = append(messages, "remove stale transaction staging")
					assertRecoveryRefusal(t, application, args, "realization_failed", true, messages...)
					if err := os.Chmod(staging, 0o755); err != nil {
						t.Fatal(err)
					}
				} else {
					assertRecoveryRefusal(t, application, args, "realization_failed", true, messages...)
				}
				if _, err := realize.InspectRootTransactions(root); err != nil {
					t.Fatalf("journal not retired: %v", err)
				}
				if got := uninstallProjectFiles(t, project); !reflect.DeepEqual(got, before) {
					t.Errorf("recovery did not restore project file bytes and modes: got %v, want %v", got, before)
				}
				if !reflect.DeepEqual(hashProjectTree(t, authHome), authorization) {
					t.Fatal("recovery-only command changed the authorization store")
				}
			}
			var retryNotices []dependency.Declaration
			var retryAgents []string
			if tc.agent != "" && !tc.lockOnly {
				retryNotices = []dependency.Declaration{siblingDeclaration}
				retryAgents = []string{tc.agent}
			}
			var retried UninstallResult
			checkRollbackFixtureSuccess(t, application, &retried, retryNotices, args...)
			if tc.stop == interruptedNote {
				_, err := realize.InspectRootTransactions(root)
				var remaining *realize.PendingTransactionError
				if !errors.As(err, &remaining) || remaining.ID != pending.ID || remaining.Phase != pending.Phase {
					t.Fatalf("state-only uninstall changed the disjoint journal: %v", err)
				}
				after := hashProjectTree(t, project)
				for name, digest := range crashed {
					if (name == interruptedNote || strings.HasPrefix(name, ".agents/.acr-transactions/"+pending.ID+"/")) && after[name] != digest {
						t.Errorf("state-only uninstall changed interrupted transaction file %q", name)
					}
				}
			}
			if !retried.Changed || retried.Source != firstSource || retried.Removed == nil ||
				retried.Removed.Source != firstSource || !slices.Equal(retried.Agents, retryAgents) {
				t.Fatalf("unexpected original command retry result: %+v", retried)
			}
			live, err := dependency.LoadState(project)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(live.Project.Dependencies, []dependency.Declaration{siblingDeclaration}) ||
				!reflect.DeepEqual(live.Lock.Dependencies, []dependency.LockedDependency{siblingLock}) {
				t.Fatalf("retry did not remove only the requested dependency: %+v", live)
			}
			after := uninstallProjectFiles(t, project)
			for _, target := range siblingTargets {
				if after[target] != before[target] {
					t.Errorf("retry changed sibling output %q", target)
				}
			}
			if tc.lockOnly {
				if !reflect.DeepEqual(projectLedger(t, project), ledger) {
					t.Fatal("lock-only uninstall changed ownership")
				}
				return
			}
			for _, target := range projectLedger(t, project).Targets {
				for _, entry := range target.Entries {
					if entry.Source == firstSource {
						t.Errorf("retry kept removed package ownership: %s", target.Path)
					}
				}
			}
		})
	}
}

func assertRecoveryRefusal(t *testing.T, application *Application, args []string, wantCode string, rolledBack bool, messages ...string) {
	t.Helper()
	stdout, stderr, code := runCLI(t, application, args...)
	var envelope struct {
		OK     bool `json:"ok"`
		Result *struct {
			RolledBack bool `json:"rolledBack"`
		} `json:"result"`
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
		t.Fatalf("decode recovery diagnostic: %v (%s)", err, stderr)
	}
	if code != cli.ExitOperational || stdout != "" || envelope.OK || envelope.Error.Code != wantCode ||
		(rolledBack && (envelope.Result == nil || !envelope.Result.RolledBack)) || (!rolledBack && envelope.Result != nil) {
		t.Fatalf("recovery error: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	for _, message := range messages {
		if !strings.Contains(envelope.Error.Message, message) {
			t.Errorf("error message %q does not contain %q", envelope.Error.Message, message)
		}
	}
}

func interruptUninstallFixture(t *testing.T, project, stop string, single bool) {
	t.Helper()
	child := exec.Command(os.Args[0], "-test.run=^TestUninstallRollbackBeforePlanning$")
	child.Env = append(os.Environ(), "ACR_TEST_UNINSTALL_PROJECT="+project, "ACR_TEST_UNINSTALL_STOP="+stop,
		fmt.Sprintf("ACR_TEST_UNINSTALL_SINGLE=%t", single))
	out, err := child.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 77 {
		t.Fatalf("crash child did not interrupt: %s (%v)", out, err)
	}
}

func checkRollbackFixtureSuccess(t *testing.T, application *Application, result any, locals []dependency.Declaration, args ...string) {
	t.Helper()
	stdout, stderr, code := runCLI(t, application, args...)
	var envelope struct {
		OK      bool            `json:"ok"`
		Command string          `json:"command"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("%s: decode success envelope: %v (exit %d, stdout %q, stderr %q)", args[0], err, code, stdout, stderr)
	}
	if code != cli.ExitSuccess || !envelope.OK || envelope.Command != args[0] {
		t.Fatalf("%s: exit %d, stdout %q, stderr %q", args[0], code, stdout, stderr)
	}
	if err := json.Unmarshal(envelope.Result, result); err != nil {
		t.Fatalf("%s: decode result: %v (%s)", args[0], err, envelope.Result)
	}
	var advisory struct {
		Notices []cli.Notice `json:"notices"`
	}
	if err := json.Unmarshal(envelope.Result, &advisory); err != nil {
		t.Fatalf("%s: decode notices: %v (%s)", args[0], err, envelope.Result)
	}
	var wantNotices []cli.Notice
	var wantStderr strings.Builder
	for _, local := range locals {
		message := fmt.Sprintf("%s is installed from local path %q (authorized on this machine). Local dependency state is user/machine-specific; do not commit this local row.", local.Source, local.Path)
		wantNotices = append(wantNotices, cli.Notice{Code: cli.CodeLocalDependency, Message: message})
		fmt.Fprintf(&wantStderr, "%s: %s\n", cli.CodeLocalDependency, message)
	}
	if !slices.Equal(advisory.Notices, wantNotices) || stderr != wantStderr.String() {
		t.Fatalf("%s: notices = %+v, stderr = %q, want notices %+v and stderr %q", args[0], advisory.Notices, stderr, wantNotices, wantStderr.String())
	}
}

func uninstallProjectFiles(t *testing.T, project string) map[string]string {
	t.Helper()
	files := hashProjectTree(t, project)
	for name := range files {
		// A crash can leave an unlocked claim file that later claimants borrow.
		if strings.HasPrefix(name, ".agents/.acr-transactions/") {
			delete(files, name)
		}
	}
	return files
}

func TestUpdateRecoversBeforeComparingResolvedState(t *testing.T) {
	for _, tc := range []struct {
		name          string
		agents, flags []string
		recover       bool
	}{
		{name: "lock-only refuses before regular update recovers", agents: []string{"codex"}, flags: []string{"--lock-only"}, recover: true},
		{name: "Antigravity update recovers before checking capabilities", agents: []string{"antigravity", "codex"}, flags: []string{"--lock-only"}, recover: true},
		{name: "unselected update refuses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := interruptedUpdate(t, tc.agents)
			before := hashProjectTree(t, root)
			app := NewApplication(noRemote{})
			args := append([]string{"update", "--project", root, "--json"}, tc.flags...)
			assertRecoveryRefusal(t, app, args, cli.CodePendingTransaction, false, "acr realize")
			if !reflect.DeepEqual(before, hashProjectTree(t, root)) {
				t.Fatal("update changed pending state")
			}
			if tc.recover {
				stdout, stderr, exit := runCLI(t, app, "update", "--project", root)
				if exit == 0 || stdout != "" || !strings.Contains(stderr, "retry the command against current project state") {
					t.Fatalf("update after interrupted prune: exit %d, stdout %q, stderr %q", exit, stdout, stderr)
				}
				state, err := dependency.LoadState(root)
				if err != nil || len(state.Lock.Dependencies) != 2 || state.Lock.Dependencies[0].Source != firstSource {
					t.Fatalf("expected recovered lock, got %+v, %v", state.Lock, err)
				}
			}
		})
	}
}

func interruptedUpdate(t *testing.T, agents []string) string {
	t.Helper()
	root, _, _ := sharedSkillFixture(t, agents, true, firstSource, secondSource)
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.SharedSkills = false
	state.Project.Dependencies[1].Requested = "v1.1.0"
	state.Lock.Dependencies[1].Requested = "v1.1.0"
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	interruptUninstallFixture(t, root, dependency.LockFilename, false)
	return root
}
