package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRunnerParsesCommandContracts(t *testing.T) {
	t.Parallel()
	project := t.TempDir()

	tests := []struct {
		name string
		args []string
		want Invocation
	}{
		{
			name: "init",
			args: []string{"init", "--project", project, "--agent", "codex", "--agent=claude-code", "--freshness", "install", "--non-interactive", "--dry-run", "--json"},
			want: Invocation{
				Command:           CommandInit,
				ProjectDirectory:  project,
				Output:            OutputJSON,
				DryRun:            true,
				NonInteractive:    true,
				Agents:            []string{"codex", "claude-code"},
				Freshness:         FreshnessInstall,
				FreshnessExplicit: true,
			},
		},
		{
			name: "install latest",
			args: []string{"install", "github:owner/plugin"},
			want: Invocation{
				Command:          CommandInstall,
				ProjectDirectory: ".",
				Output:           OutputText,
				Source:           "github:owner/plugin",
				RequestedVersion: "latest",
			},
		},
		{
			name: "install pinned",
			args: []string{"install", "github:owner/plugin@v1.2.3", "--freshness=none"},
			want: Invocation{
				Command:           CommandInstall,
				ProjectDirectory:  ".",
				Output:            OutputText,
				Freshness:         FreshnessNone,
				FreshnessExplicit: true,
				Source:            "github:owner/plugin",
				RequestedVersion:  "v1.2.3",
			},
		},
		{
			name: "install rollback hold",
			args: []string{"install", "github:owner/plugin@v1.3.2", "--hold"},
			want: Invocation{
				Command:          CommandInstall,
				ProjectDirectory: ".",
				Output:           OutputText,
				Source:           "github:owner/plugin",
				RequestedVersion: "v1.3.2",
				Downgrade:        DowngradeHold,
			},
		},
		{
			name: "install permanent pin",
			args: []string{"install", "github:owner/plugin@v1.3.2", "--pin"},
			want: Invocation{
				Command:          CommandInstall,
				ProjectDirectory: ".",
				Output:           OutputText,
				Source:           "github:owner/plugin",
				RequestedVersion: "v1.3.2",
				Downgrade:        DowngradePin,
			},
		},
		{
			name: "install reconcile",
			args: []string{"install", "--non-interactive"},
			want: Invocation{
				Command:          CommandInstall,
				ProjectDirectory: ".",
				Output:           OutputText,
				NonInteractive:   true,
				Reconcile:        true,
			},
		},
		{
			name: "realize",
			args: []string{"realize", "--agent", "cursor", "--agent=codex", "--dry-run"},
			want: Invocation{Command: CommandRealize, ProjectDirectory: ".", Output: OutputText, DryRun: true, Agents: []string{"cursor", "codex"}},
		},
		{
			name: "reconcile-exclusion",
			args: []string{"reconcile-exclusion", "sha256:fixture", "--project", project, "--json"},
			want: Invocation{Command: CommandReconcileExclusion, ProjectDirectory: project, Output: OutputJSON, ExclusionFenceHash: "sha256:fixture"},
		},
		{
			name: "list",
			args: []string{"list", "--json"},
			want: Invocation{Command: CommandList, ProjectDirectory: ".", Output: OutputJSON},
		},
		{
			name: "outdated",
			args: []string{"outdated"},
			want: Invocation{Command: CommandOutdated, ProjectDirectory: ".", Output: OutputText},
		},
		{
			name: "freshness",
			args: []string{"freshness", "run", "--project", project, "--policy", "install", "--json"},
			want: Invocation{
				Command: CommandFreshness, Subcommand: "run", ProjectDirectory: project, Output: OutputJSON,
				Freshness: FreshnessInstall, FreshnessExplicit: true,
			},
		},
		{
			name: "update one",
			args: []string{"update", "github:owner/plugin", "--dry-run"},
			want: Invocation{Command: CommandUpdate, ProjectDirectory: ".", Output: OutputText, DryRun: true, Source: "github:owner/plugin"},
		},
		{
			name: "uninstall",
			args: []string{"uninstall", "github:owner/plugin"},
			want: Invocation{Command: CommandUninstall, ProjectDirectory: ".", Output: OutputText, Source: "github:owner/plugin"},
		},
		{
			name: "install lock only",
			args: []string{"install", "--lock-only"},
			want: Invocation{Command: CommandInstall, ProjectDirectory: ".", Output: OutputText, LockOnly: true, Reconcile: true},
		},
		{
			name: "update lock only",
			args: []string{"update", "--lock-only", "--dry-run"},
			want: Invocation{Command: CommandUpdate, ProjectDirectory: ".", Output: OutputText, DryRun: true, LockOnly: true},
		},
		{
			name: "uninstall lock only",
			args: []string{"uninstall", "github:owner/plugin", "--lock-only"},
			want: Invocation{Command: CommandUninstall, ProjectDirectory: ".", Output: OutputText, LockOnly: true, Source: "github:owner/plugin"},
		},
		{
			name: "check",
			args: []string{"check", "--project=" + project, "--agent", "claude-code"},
			want: Invocation{Command: CommandCheck, ProjectDirectory: project, Output: OutputText, Agents: []string{"claude-code"}},
		},
		{
			name: "publish current directory",
			args: []string{"publish"},
			want: Invocation{Command: CommandPublish, ProjectDirectory: ".", Output: OutputText, PublicationPath: "."},
		},
		{
			name: "migrate tessl",
			args: []string{"migrate", "tessl", "--dry-run", "--non-interactive", "--mapping-file", "map.yaml", "--map", "one/pkg=github:owner/pkg@v1", "--vendor-unmapped", "--finalize"},
			want: Invocation{Command: CommandMigrate, Subcommand: "tessl", ProjectDirectory: ".", Output: OutputText, DryRun: true, NonInteractive: true, MappingFile: "map.yaml", Mappings: []string{"one/pkg=github:owner/pkg@v1"}, Finalize: true, VendorUnmapped: true},
		},
		{
			name: "migrate tessl-plugin",
			args: []string{"migrate", "tessl-plugin", "./pkg", "--repository", "https://github.com/example/alpha", "--dry-run", "--json"},
			want: Invocation{
				Command:          CommandMigrate,
				Subcommand:       "tessl-plugin",
				ProjectDirectory: ".",
				Output:           OutputJSON,
				DryRun:           true,
				PublicationPath:  "./pkg",
				Repository:       "https://github.com/example/alpha",
			},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var got Invocation
			app := ApplicationFunc(func(_ context.Context, invocation Invocation) (Result, error) {
				got = invocation
				return Result{Message: "ok", Value: map[string]bool{"accepted": true}}, nil
			})
			var stdout bytes.Buffer
			var stderr bytes.Buffer

			exitCode := New(&stdout, &stderr, app, Build{Version: "test"}).Run(context.Background(), test.args)

			if exitCode != ExitSuccess {
				t.Fatalf("Run(%v) exit code = %d, want %d; stderr = %q", test.args, exitCode, ExitSuccess, stderr.String())
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("Run(%v) invocation = %#v, want %#v", test.args, got, test.want)
			}
			if stderr.Len() != 0 {
				t.Fatalf("Run(%v) stderr = %q, want empty", test.args, stderr.String())
			}
		})
	}
}

func TestMigrateTesslPluginParsesFlags(t *testing.T) {
	t.Parallel()

	var got Invocation
	app := ApplicationFunc(func(_ context.Context, invocation Invocation) (Result, error) {
		got = invocation
		return Result{Message: "ok"}, nil
	})
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	args := []string{"migrate", "tessl-plugin", "--repository=https://github.com/example/alpha", "--dry-run"}
	exitCode := New(&stdout, &stderr, app, Build{Version: "test"}).Run(context.Background(), args)
	if exitCode != ExitSuccess {
		t.Fatalf("exit = %d stderr = %q", exitCode, stderr.String())
	}
	if got.Subcommand != "tessl-plugin" || got.PublicationPath != "." || got.Repository != "https://github.com/example/alpha" || !got.DryRun {
		t.Fatalf("invocation = %#v", got)
	}
}

func TestMigrateParsesVendorUnmapped(t *testing.T) {
	t.Parallel()
	invocation, help, err := parseInvocation(CommandMigrate, []string{"tessl", "--vendor-unmapped", "--dry-run"})
	if err != nil || help || !invocation.VendorUnmapped || !invocation.DryRun {
		t.Fatalf("parseInvocation() = %#v, help=%t, err=%v", invocation, help, err)
	}
}

func TestRunnerHelpListsEveryCommand(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	runner := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "test"})

	if exitCode := runner.Run(context.Background(), nil); exitCode != ExitSuccess {
		t.Fatalf("Run() exit code = %d, want %d", exitCode, ExitSuccess)
	}
	for _, command := range commandOrder {
		if !strings.Contains(stdout.String(), string(command)) {
			t.Errorf("root help does not contain %q", command)
		}
	}
	if stderr.Len() != 0 {
		t.Fatalf("Run() stderr = %q, want empty", stderr.String())
	}
}

func TestRunnerCommandHelpDoesNotDispatch(t *testing.T) {
	t.Parallel()

	for _, command := range commandOrder {
		command := command
		t.Run(string(command), func(t *testing.T) {
			t.Parallel()

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			runner := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "test"})

			exitCode := runner.Run(context.Background(), []string{string(command), "--help"})

			if exitCode != ExitSuccess {
				t.Fatalf("Run(%s --help) exit code = %d, want %d", command, exitCode, ExitSuccess)
			}
			if !strings.Contains(stdout.String(), commandSpecs[command].usage) {
				t.Fatalf("Run(%s --help) stdout = %q, want usage %q", command, stdout.String(), commandSpecs[command].usage)
			}
			if commandSpecs[command].allowFreshness && !strings.Contains(stdout.String(), "Use install, outdated, or none (default install)") {
				t.Fatalf("Run(%s --help) stdout = %q, want install as the default", command, stdout.String())
			}
			if command == CommandFreshness && !strings.Contains(stdout.String(), "Override agents.yaml with outdated, install, or none\n") {
				t.Fatalf("Run(freshness --help) stdout = %q, want stored-policy override guidance", stdout.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("Run(%s --help) stderr = %q, want empty", command, stderr.String())
			}
		})
	}
}

func TestRunnerMetaCommandHelpDoesNotDispatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		args      []string
		wantUsage string
	}{
		{name: "version", args: []string{"help", "version"}, wantUsage: "acr version [--json]"},
		{name: "help", args: []string{"help", "help"}, wantUsage: "acr help [COMMAND]"},
		{name: "help flag", args: []string{"help", "--help"}, wantUsage: "acr help [COMMAND]"},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "test"}).Run(context.Background(), test.args)

			if exitCode != ExitSuccess || !strings.Contains(stdout.String(), test.wantUsage) || stderr.Len() != 0 {
				t.Fatalf("Run(%v) exit = %d, stdout = %q, stderr = %q; want usage %q", test.args, exitCode, stdout.String(), stderr.String(), test.wantUsage)
			}
		})
	}
}

func TestRunnerJSONOutputContract(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
			return Result{Value: map[string]int{"dependencies": 2}}, nil
		})
		var stdout bytes.Buffer
		var stderr bytes.Buffer

		exitCode := New(&stdout, &stderr, app, Build{Version: "test"}).Run(context.Background(), []string{"list", "--json"})

		if exitCode != ExitSuccess {
			t.Fatalf("Run(list --json) exit code = %d, want %d", exitCode, ExitSuccess)
		}
		var envelope struct {
			OK      bool           `json:"ok"`
			Command string         `json:"command"`
			Result  map[string]int `json:"result"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
			t.Fatalf("decode JSON stdout %q: %v", stdout.String(), err)
		}
		if !envelope.OK || envelope.Command != "list" || envelope.Result["dependencies"] != 2 {
			t.Fatalf("JSON envelope = %#v, want successful list result", envelope)
		}
		if stderr.Len() != 0 {
			t.Fatalf("Run(list --json) stderr = %q, want empty", stderr.String())
		}
	})

	t.Run("usage error", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "test"}).Run(context.Background(), []string{"missing", "--json"})

		if exitCode != ExitUsage {
			t.Fatalf("Run(missing --json) exit code = %d, want %d", exitCode, ExitUsage)
		}
		if stdout.Len() != 0 {
			t.Fatalf("Run(missing --json) stdout = %q, want empty", stdout.String())
		}
		var envelope struct {
			OK    bool `json:"ok"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil {
			t.Fatalf("decode JSON stderr %q: %v", stderr.String(), err)
		}
		if envelope.OK || envelope.Error.Code != "usage" {
			t.Fatalf("JSON error envelope = %#v, want usage failure", envelope)
		}
		if strings.Contains(stderr.String(), `"command"`) {
			t.Fatalf("Run(missing --json) stderr = %q, want no empty command field", stderr.String())
		}
	})

	t.Run("flag terminator", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "test"}).Run(context.Background(), []string{"list", "--", "--json"})

		if exitCode != ExitUsage {
			t.Fatalf("Run(list -- --json) exit code = %d, want %d", exitCode, ExitUsage)
		}
		if strings.HasPrefix(stderr.String(), "{") {
			t.Fatalf("Run(list -- --json) stderr = %q, want text diagnostic", stderr.String())
		}
	})

	t.Run("help usage error", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "test"}).Run(context.Background(), []string{"help", "--json"})

		if exitCode != ExitUsage || stdout.Len() != 0 {
			t.Fatalf("Run(help --json) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
		var envelope struct {
			OK    bool `json:"ok"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil {
			t.Fatalf("decode JSON stderr %q: %v", stderr.String(), err)
		}
		if envelope.OK || envelope.Error.Code != "usage" {
			t.Fatalf("JSON error envelope = %#v, want help usage failure", envelope)
		}
	})

	t.Run("unsupported result", func(t *testing.T) {
		t.Parallel()

		app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
			return Result{Value: func() {}}, nil
		})
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, app, Build{Version: "test"}).Run(context.Background(), []string{"list", "--json"})

		if exitCode != ExitOperational || stdout.Len() != 0 {
			t.Fatalf("Run(list --json) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
		var envelope struct {
			OK    bool `json:"ok"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil {
			t.Fatalf("decode JSON stderr %q: %v", stderr.String(), err)
		}
		if envelope.OK || envelope.Error.Code != "json_encoding_failed" {
			t.Fatalf("JSON error envelope = %#v, want encoding failure", envelope)
		}
	})

	t.Run("application error with notices", func(t *testing.T) {
		t.Parallel()

		app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
			return Result{Notices: []Notice{{Code: "test_notice", Message: "separate diagnostic"}}}, &Error{
				ExitCode: ExitOperational, Code: "test_failure", Message: "application failed", Actionable: true,
			}
		})
		var stdout bytes.Buffer
		var stderr bytes.Buffer

		exitCode := New(&stdout, &stderr, app, Build{Version: "test"}).Run(context.Background(), []string{"check", "--json"})

		if exitCode != ExitOperational || stdout.Len() != 0 {
			t.Fatalf("Run(check --json) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
		var envelope struct {
			OK     bool `json:"ok"`
			Result struct {
				Notices []Notice `json:"notices"`
			} `json:"result"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil {
			t.Fatalf("decode one JSON error object from stderr %q: %v", stderr.String(), err)
		}
		if envelope.OK || envelope.Error.Code != "test_failure" || !reflect.DeepEqual(envelope.Result.Notices, []Notice{{Code: "test_notice", Message: "separate diagnostic"}}) {
			t.Fatalf("JSON error envelope = %#v, stderr = %q", envelope, stderr.String())
		}
	})
}

func TestRunnerPreservesApplicationExitCodes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		err            error
		want           int
		wantDiagnostic string
	}{
		{name: "operational fallback", err: errors.New("network unavailable"), want: ExitOperational, wantDiagnostic: "retry the command"},
		{name: "zero exit normalized", err: &Error{Message: "invalid success error"}, want: ExitOperational, wantDiagnostic: "retry the command"},
		{name: "changes required", err: &Error{ExitCode: ExitChanges, Code: "changes_required", Message: "project differs"}, want: ExitChanges, wantDiagnostic: "apply the reported changes"},
		{name: "conflict", err: &Error{ExitCode: ExitConflict, Code: "conflict", Message: "managed content changed"}, want: ExitConflict, wantDiagnostic: "resolve the conflicting managed content"},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
				return Result{}, test.err
			})
			var stdout bytes.Buffer
			var stderr bytes.Buffer

			exitCode := New(&stdout, &stderr, app, Build{Version: "test"}).Run(context.Background(), []string{"check"})

			if exitCode != test.want {
				t.Fatalf("Run(check) exit code = %d, want %d", exitCode, test.want)
			}
			if stdout.Len() != 0 || stderr.Len() == 0 {
				t.Fatalf("Run(check) stdout = %q, stderr = %q; want diagnostic only on stderr", stdout.String(), stderr.String())
			}
			if test.wantDiagnostic != "" && !strings.Contains(stderr.String(), test.wantDiagnostic) {
				t.Fatalf("Run(check) stderr = %q, want %q", stderr.String(), test.wantDiagnostic)
			}
			if test.name == "operational fallback" && !strings.Contains(stderr.String(), "network unavailable") {
				t.Fatalf("Run(check) stderr = %q, want underlying error message", stderr.String())
			}
		})
	}
}

func TestRunnerRejectsInvalidArguments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		args           []string
		wantDiagnostic string
	}{
		{name: "unknown command", args: []string{"missing"}, wantDiagnostic: "acr help"},
		{name: "unknown help command", args: []string{"help", "missing"}, wantDiagnostic: "acr help"},
		{name: "unsupported flag", args: []string{"list", "--dry-run"}, wantDiagnostic: "acr list --help"},
		{name: "unsupported version flag", args: []string{"version", "--verbose"}, wantDiagnostic: "acr version --help"},
		{name: "lock-only on realize", args: []string{"realize", "--lock-only"}, wantDiagnostic: "acr realize --help"},
		{name: "lock-only on resume", args: []string{"resume", "github:owner/plugin", "--lock-only"}, wantDiagnostic: "acr resume --help"},
		{name: "lock-only with a value", args: []string{"install", "--lock-only=true"}, wantDiagnostic: "--lock-only does not accept a value"},
		{name: "missing uninstall source", args: []string{"uninstall"}},
		{name: "too many install sources", args: []string{"install", "one", "two"}},
		{name: "empty install source", args: []string{"install", ""}, wantDiagnostic: "omit SOURCE to reconcile"},
		{name: "empty install version", args: []string{"install", "github:owner/plugin@"}},
		{name: "install version with separator", args: []string{"install", "github:owner/plugin@release@candidate"}, wantDiagnostic: "must not contain @"},
		{name: "unsupported migration", args: []string{"migrate", "legacy"}},
		{name: "repository on consumer migrate", args: []string{"migrate", "tessl", "--repository", "https://github.com/example/alpha"}},
		{name: "non-interactive on producer migrate", args: []string{"migrate", "tessl-plugin", "--non-interactive"}},
		{name: "too many tessl-plugin paths", args: []string{"migrate", "tessl-plugin", "one", "two"}},
		{name: "invalid freshness", args: []string{"init", "--freshness", "always"}},
		{name: "unsupported freshness subcommand", args: []string{"freshness", "check"}},
		{name: "invalid freshness policy", args: []string{"freshness", "run", "--policy", "always"}},
		{name: "empty project", args: []string{"check", "--project="}},
		{name: "empty separated project", args: []string{"check", "--project", ""}},
		{name: "empty separated agent", args: []string{"init", "--agent", ""}},
		{name: "all agents beside a name", args: []string{"init", "--agent", "all", "--agent", "codex"}, wantDiagnostic: "cannot be combined with another --agent"},
		{name: "a name beside all agents", args: []string{"realize", "--agent", "cursor", "--agent=all"}, wantDiagnostic: "cannot be combined with another --agent"},
		{name: "all agents twice", args: []string{"check", "--agent", "all", "--agent", "all"}, wantDiagnostic: "cannot be combined with another --agent"},
		{name: "hold and pin together", args: []string{"install", "github:owner/plugin@v1.3.2", "--hold", "--pin"}, wantDiagnostic: "mutually exclusive"},
		{name: "hold without a version", args: []string{"install", "github:owner/plugin", "--hold"}, wantDiagnostic: "requires an explicit version"},
		{name: "pin while reconciling", args: []string{"install", "--pin"}, wantDiagnostic: "requires an explicit SOURCE@VERSION"},
		{name: "hold with a value", args: []string{"install", "github:owner/plugin@v1.3.2", "--hold=yes"}, wantDiagnostic: "does not accept a value"},
		{name: "hold outside install", args: []string{"update", "github:owner/plugin", "--hold"}, wantDiagnostic: "acr update --help"},
		{name: "duplicate map conflict", args: []string{"migrate", "tessl", "--map", "one/pkg=github:one/pkg", "--map", "one/pkg=github:two/pkg"}, wantDiagnostic: "specified more than once"},
		{name: "migration flag elsewhere", args: []string{"list", "--finalize"}, wantDiagnostic: "acr list --help"},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var stdout bytes.Buffer
			var stderr bytes.Buffer
			exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "test"}).Run(context.Background(), test.args)

			if exitCode != ExitUsage {
				t.Fatalf("Run(%v) exit code = %d, want %d", test.args, exitCode, ExitUsage)
			}
			if stdout.Len() != 0 || stderr.Len() == 0 {
				t.Fatalf("Run(%v) stdout = %q, stderr = %q; want usage diagnostic only on stderr", test.args, stdout.String(), stderr.String())
			}
			if test.wantDiagnostic != "" && !strings.Contains(stderr.String(), test.wantDiagnostic) {
				t.Fatalf("Run(%v) stderr = %q, want %q", test.args, stderr.String(), test.wantDiagnostic)
			}
		})
	}
}

func TestDuplicateMapFlagIsUsageError(t *testing.T) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "test"}).Run(context.Background(), []string{
		"migrate", "tessl", "--map", "one/pkg=github:one/pkg", "--map", "one/pkg=github:two/pkg",
	})
	if exitCode != ExitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), "specified more than once") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
	}
}

func TestRunnerRendersApplicationNotices(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		wantStdout string
		wantOK     bool
	}{
		{name: "text", args: []string{"freshness", "run"}},
		{name: "json", args: []string{"freshness", "run", "--json"}, wantStdout: `"notices":[{"code":"freshness_offline","message":"network unavailable"}]`},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
				return Result{
					Value:    map[string]any{"policy": "outdated", "outdated": []any{}},
					Notices:  []Notice{{Code: "freshness_offline", Message: "network unavailable"}},
					ExitCode: ExitOperational,
				}, nil
			})
			var stdout bytes.Buffer
			var stderr bytes.Buffer

			exitCode := New(&stdout, &stderr, app, Build{Version: "test"}).Run(context.Background(), test.args)

			if exitCode != ExitOperational {
				t.Fatalf("Run(%v) exit code = %d, want %d", test.args, exitCode, ExitOperational)
			}
			if stderr.String() != "freshness_offline: network unavailable\n" {
				t.Fatalf("Run(%v) stderr = %q", test.args, stderr.String())
			}
			if test.wantStdout == "" && stdout.Len() != 0 {
				t.Fatalf("Run(%v) stdout = %q, want empty", test.args, stdout.String())
			}
			if test.wantStdout != "" {
				var envelope struct {
					OK bool `json:"ok"`
				}
				if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
					t.Fatalf("decode JSON stdout %q: %v", stdout.String(), err)
				}
				if envelope.OK != test.wantOK {
					t.Fatalf("Run(%v) ok = %t, want %t", test.args, envelope.OK, test.wantOK)
				}
				if !strings.Contains(stdout.String(), test.wantStdout) {
					t.Fatalf("Run(%v) stdout = %q, want %q", test.args, stdout.String(), test.wantStdout)
				}
			}
		})
	}
}

func TestRunnerJSONNoticeWriteFailureReturnsOperationalExit(t *testing.T) {
	t.Parallel()

	for _, resultExit := range []int{ExitSuccess, ExitChanges} {
		notice := Notice{Code: "test_notice", Message: "separate diagnostic"}
		app := ApplicationFunc(func(context.Context, Invocation) (Result, error) {
			return Result{Notices: []Notice{notice}, ExitCode: resultExit}, nil
		})
		var stdout bytes.Buffer
		exitCode := New(&stdout, failingWriter{}, app, Build{Version: "test"}).Run(context.Background(), []string{"freshness", "run", "--json"})

		var envelope struct {
			OK     *bool `json:"ok"`
			Result struct {
				Notices []Notice `json:"notices"`
			} `json:"result"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
			t.Fatalf("decode JSON stdout %q: %v", stdout.String(), err)
		}
		if exitCode != ExitOperational {
			t.Errorf("exit = %d, want %d", exitCode, ExitOperational)
		}
		if envelope.OK == nil || *envelope.OK != (resultExit == ExitSuccess) {
			t.Errorf("stdout ok must reflect application exit %d in %s", resultExit, stdout.String())
		}
		if !reflect.DeepEqual(envelope.Result.Notices, []Notice{notice}) {
			t.Errorf("stdout notices = %+v, want %+v", envelope.Result.Notices, notice)
		}
	}
}

func TestRunnerNoticesPreserveJSONValueTypes(t *testing.T) {
	t.Parallel()

	const sequence = uint64(18446744073709551615)
	app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
		return Result{
			Value: struct {
				Sequence uint64 `json:"sequence"`
			}{Sequence: sequence},
			Notices: []Notice{{Code: "test_notice", Message: "preserve the result"}},
		}, nil
	})
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	exitCode := New(&stdout, &stderr, app, Build{Version: "test"}).Run(context.Background(), []string{"list", "--json"})

	if exitCode != ExitSuccess {
		t.Fatalf("Run(list --json) exit code = %d, want %d", exitCode, ExitSuccess)
	}
	if !strings.Contains(stdout.String(), `"sequence":18446744073709551615`) {
		t.Fatalf("Run(list --json) stdout = %q, want exact uint64 value", stdout.String())
	}
}

func TestRunnerVersionTextAndJSON(t *testing.T) {
	t.Parallel()

	t.Run("text", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "1.2.3", Commit: "abc123"}).Run(context.Background(), []string{"version"})
		if exitCode != ExitSuccess || strings.TrimSpace(stdout.String()) != "1.2.3 (abc123)" || stderr.Len() != 0 {
			t.Fatalf("Run(version) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
	})

	t.Run("json", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "1.2.3", Commit: "abc123"}).Run(context.Background(), []string{"version", "--json"})
		if exitCode != ExitSuccess || !strings.Contains(stdout.String(), `"version":"1.2.3"`) || !strings.Contains(stdout.String(), `"commit":"abc123"`) || stderr.Len() != 0 {
			t.Fatalf("Run(version --json) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
	})

	t.Run("flag terminator", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "1.2.3"}).Run(context.Background(), []string{"version", "--", "--json"})
		if exitCode != ExitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage: acr version") {
			t.Fatalf("Run(version -- --json) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
	})

	t.Run("trailing flag terminator", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "1.2.3"}).Run(context.Background(), []string{"version", "--"})
		if exitCode != ExitSuccess || strings.TrimSpace(stdout.String()) != "1.2.3" || stderr.Len() != 0 {
			t.Fatalf("Run(version --) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
	})
}

func TestRunnerReturnsOperationalExitWhenTextOutputFails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		args []string
		app  Application
	}{
		{name: "root help", app: rejectingApplication(t)},
		{name: "help command", args: []string{"help"}, app: rejectingApplication(t)},
		{name: "command help", args: []string{"list", "--help"}, app: rejectingApplication(t)},
		{name: "version help", args: []string{"version", "--help"}, app: rejectingApplication(t)},
		{name: "version", args: []string{"version"}, app: rejectingApplication(t)},
		{
			name: "application result",
			args: []string{"list"},
			app: ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
				return Result{Message: "ok"}, nil
			}),
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var stderr bytes.Buffer
			exitCode := New(failingWriter{}, &stderr, test.app, Build{Version: "test"}).Run(context.Background(), test.args)

			if exitCode != ExitOperational {
				t.Fatalf("Run(%v) exit code = %d, want %d", test.args, exitCode, ExitOperational)
			}
			if !strings.Contains(stderr.String(), "verify stdout is writable and retry") {
				t.Fatalf("Run(%v) stderr = %q, want actionable output diagnostic", test.args, stderr.String())
			}
		})
	}
}

func TestRunnerReturnsOperationalExitWhenTextDiagnosticFails(t *testing.T) {
	t.Parallel()

	var stdout bytes.Buffer
	exitCode := New(&stdout, failingWriter{}, rejectingApplication(t), Build{Version: "test"}).Run(context.Background(), []string{"missing"})

	if exitCode != ExitOperational {
		t.Fatalf("Run(missing) exit code = %d, want %d", exitCode, ExitOperational)
	}
	if stdout.Len() != 0 {
		t.Fatalf("Run(missing) stdout = %q, want empty", stdout.String())
	}
}

func TestRunnerReturnsOperationalExitWhenJSONOutputFails(t *testing.T) {
	t.Parallel()

	app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
		return Result{Value: map[string]bool{"ok": true}}, nil
	})
	var stderr bytes.Buffer
	exitCode := New(failingWriter{}, &stderr, app, Build{Version: "test"}).Run(context.Background(), []string{"list", "--json"})

	if exitCode != ExitOperational {
		t.Fatalf("Run(list --json) exit code = %d, want %d", exitCode, ExitOperational)
	}
	var envelope struct {
		OK    bool `json:"ok"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil {
		t.Fatalf("decode JSON stderr %q: %v", stderr.String(), err)
	}
	if envelope.OK || envelope.Error.Code != "output_failed" {
		t.Fatalf("JSON error envelope = %#v, want output failure", envelope)
	}
}

func TestRunnerCompletesShortJSONWrites(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
			return Result{Value: map[string]bool{"accepted": true}}, nil
		})
		stdout := &shortWriter{}
		var stderr bytes.Buffer
		exitCode := New(stdout, &stderr, app, Build{Version: "test"}).Run(context.Background(), []string{"list", "--json"})

		if exitCode != ExitSuccess || stderr.Len() != 0 {
			t.Fatalf("Run(list --json) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
		var envelope struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil || !envelope.OK {
			t.Fatalf("decode JSON stdout %q: envelope = %#v, err = %v", stdout.String(), envelope, err)
		}
	})

	t.Run("diagnostic", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		stderr := &shortWriter{}
		exitCode := New(&stdout, stderr, rejectingApplication(t), Build{Version: "test"}).Run(context.Background(), []string{"missing", "--json"})

		if exitCode != ExitUsage || stdout.Len() != 0 {
			t.Fatalf("Run(missing --json) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
		var envelope struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil || envelope.OK {
			t.Fatalf("decode JSON stderr %q: envelope = %#v, err = %v", stderr.String(), envelope, err)
		}
	})
}

func TestRunnerCompletesShortTextWrites(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		stdout := &shortWriter{}
		var stderr bytes.Buffer
		exitCode := New(stdout, &stderr, rejectingApplication(t), Build{Version: "1.2.3"}).Run(context.Background(), []string{"version"})

		if exitCode != ExitSuccess || stdout.String() != "1.2.3\n" || stderr.Len() != 0 {
			t.Fatalf("Run(version) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
	})

	t.Run("diagnostic", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		stderr := &shortWriter{}
		exitCode := New(&stdout, stderr, rejectingApplication(t), Build{Version: "test"}).Run(context.Background(), []string{"missing"})

		if exitCode != ExitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), "acr help") {
			t.Fatalf("Run(missing) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
	})
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

type shortWriter struct {
	bytes.Buffer
}

func (writer *shortWriter) Write(data []byte) (int, error) {
	length := len(data) / 2
	if length == 0 {
		length = 1
	}
	return writer.Buffer.Write(data[:length])
}

func rejectingApplication(t *testing.T) Application {
	t.Helper()
	return ApplicationFunc(func(_ context.Context, invocation Invocation) (Result, error) {
		t.Fatalf("application unexpectedly received invocation %#v", invocation)
		return Result{}, nil
	})
}

func TestRunnerProjectAccessBeforeDispatch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Fatal("project access tests require a non-root process")
	}
	for _, mode := range []os.FileMode{0, 0o400, 0o100, 0o500, 0o700} {
		t.Run(fmt.Sprintf("mode-%03o", mode), func(t *testing.T) {
			project := t.TempDir()
			t.Cleanup(func() {
				if err := os.Chmod(project, 0o700); err != nil {
					t.Error(err)
				}
			})
			if err := os.Chmod(project, mode); err != nil {
				t.Fatal(err)
			}
			called := false
			app := ApplicationFunc(func(_ context.Context, invocation Invocation) (Result, error) {
				called = true
				if invocation.ProjectDirectory != project {
					t.Errorf("project changed: %q", invocation.ProjectDirectory)
				}
				return Result{}, nil
			})
			var stdout, stderr bytes.Buffer
			exit := New(&stdout, &stderr, app, Build{}).Run(context.Background(), []string{"list", "--project", project})
			wantCall := mode == 0o500 || mode == 0o700
			if called != wantCall || wantCall && exit != ExitSuccess || !wantCall && exit != ExitOperational {
				t.Fatalf("mode=%03o dispatched=%t exit=%d stderr=%q", mode, called, exit, stderr.String())
			}
		})
	}
	missing := filepath.Join(t.TempDir(), "missing")
	for _, args := range [][]string{
		{"list", "--project", missing},
		{"list", "--project", missing, "--help"},
		{"list", "--project", missing, "--unknown"},
	} {
		var stdout, stderr bytes.Buffer
		exit := New(&stdout, &stderr, rejectingApplication(t), Build{}).Run(context.Background(), args)
		want := ExitOperational
		if args[len(args)-1] == "--help" {
			want = ExitSuccess
		} else if args[len(args)-1] == "--unknown" {
			want = ExitUsage
		}
		if exit != want {
			t.Fatalf("args=%v exit=%d want=%d stderr=%q", args, exit, want, stderr.String())
		}
	}
}

func TestRunnerWithoutApplicationRefusesEveryProjectCommandBeforeAccess(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	missing := filepath.Join(directory, "missing project")
	for _, leaf := range Leaves() {
		if metaCommandFor(leaf.Command) != metaNone {
			continue
		}
		t.Run(leaf.String(), func(t *testing.T) {
			args := leaf.Args()
			switch Command(leaf.Command) {
			case CommandResume, CommandUninstall:
				args = append(args, "github:example/plugin")
			case CommandReconcileExclusion:
				args = append(args, "fixture-fence")
			}
			args = append(args, "--project", missing, "--json")
			var stdout, stderr bytes.Buffer
			exit := New(&stdout, &stderr, nil, Build{}).Run(context.Background(), args)
			var envelope struct {
				OK      bool   `json:"ok"`
				Command string `json:"command"`
				Error   struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			err := json.Unmarshal(stderr.Bytes(), &envelope)
			if exit != ExitOperational || stdout.Len() != 0 || err != nil ||
				envelope.OK || envelope.Command != leaf.Command || envelope.Error.Code != "not_implemented" {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q (decode: %v)", exit, stdout.String(), stderr.String(), err)
			}
		})
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 0 {
		t.Fatalf("refusals changed directory inventory: %v, %v", entries, err)
	}
}

func TestRunnerWithoutApplicationKeepsMetaAndUsageBehavior(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		args []string
		exit int
		want string
	}{
		{nil, ExitSuccess, "Usage:"},
		{[]string{"-h", "realize"}, ExitSuccess, "acr realize"},
		{[]string{"install", "--help"}, ExitSuccess, "acr install"},
		{[]string{"--version", "--json"}, ExitSuccess, "v1.2.3"},
		{[]string{"realize", "--unknown"}, ExitUsage, "unknown"},
		{[]string{"realize"}, ExitOperational, "project commands are not available"},
	} {
		var stdout, stderr bytes.Buffer
		exit := New(&stdout, &stderr, nil, Build{Version: "v1.2.3"}).Run(context.Background(), test.args)
		output, other := stdout.String(), stderr.String()
		if test.exit != ExitSuccess {
			output, other = other, output
		}
		if exit != test.exit || other != "" || !strings.Contains(output, test.want) {
			t.Errorf("args=%v exit=%d stdout=%q stderr=%q", test.args, exit, stdout.String(), stderr.String())
		}
	}
}

func TestParseAcceptsAgentAllAloneWhereverAgentsAreSelected(t *testing.T) {
	for _, command := range []Command{CommandInit, CommandInstall, CommandRealize, CommandCheck} {
		value, _, err := parseInvocation(command, []string{"--agent", AllAgents})
		if err != nil || len(value.Agents) != 1 || value.Agents[0] != AllAgents {
			t.Fatalf("%s --agent all parsed to %+v, %v; want the value handed to setup unchanged", command, value.Agents, err)
		}
	}
}

func TestParseIfMissing(t *testing.T) {
	value, _, err := parseInvocation(CommandInstall, []string{"github:owner/package@v1.0.0", "--if-missing", "--non-interactive"})
	if err != nil || !value.IfMissing || value.RequestedVersion != "v1.0.0" {
		t.Fatalf("install parse: %+v %v", value, err)
	}
	for _, args := range [][]string{{"--if-missing"}, {"github:owner/package", "--if-missing", "--hold"}, {"github:owner/package", "--if-missing=false"}, {"github:owner/package", "--if-missing", "--if-missing"}} {
		if _, _, err := parseInvocation(CommandInstall, args); err == nil {
			t.Fatalf("accepted install %v", args)
		}
	}
	for _, args := range [][]string{{"tessl", "--agent", "claude"}, {"tessl-plugin", "--agent", "claude"}, {"tessl-plugin", "--acr-only", "--repository", "https://github.com/owner/package", "--agent", "claude", "--agent", "codex"}, {"tessl-plugin", "--acr-only", "--repository", "https://github.com/owner/package", "--agent", "unknown"}} {
		if _, _, err := parseInvocation(CommandMigrate, args); err == nil {
			t.Fatalf("accepted migrate %v", args)
		}
	}
}

func TestParseAuthoredValidation(t *testing.T) {
	for _, args := range [][]string{nil, {"package", "--json"}} {
		got, help, err := parseInvocation(CommandValidate, args)
		want := "."
		if len(args) > 0 {
			want = "package"
		}
		if err != nil || help || got.ValidationPath != want {
			t.Fatalf("validation parse: %+v %v", got, err)
		}
	}
	for _, args := range [][]string{{"one", "two"}, {"--dry-run"}, {"--agent", "codex"}, {"--non-interactive"}} {
		if _, _, err := parseInvocation(CommandValidate, args); err == nil {
			t.Fatalf("accepted validate %v", args)
		}
	}
}
