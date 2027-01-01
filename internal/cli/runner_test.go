package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
		{
			name: "migrate tessl-plugin default path",
			args: []string{"migrate", "tessl-plugin", "--repository=https://github.com/example/alpha", "--dry-run"},
			want: Invocation{Command: CommandMigrate, Subcommand: "tessl-plugin", ProjectDirectory: ".", Output: OutputText, PublicationPath: ".", Repository: "https://github.com/example/alpha", DryRun: true},
		},
		{
			name: "install hold forwards SHA for application validation",
			args: []string{"install", "github:acme/widget@" + strings.Repeat("ab", 20), "--hold"},
			want: Invocation{Command: CommandInstall, ProjectDirectory: ".", Output: OutputText, Source: "github:acme/widget", RequestedVersion: strings.Repeat("ab", 20), Downgrade: DowngradeHold},
		},
		{
			name: "resume dry run",
			args: []string{"resume", "github:acme/widget", "--dry-run", "--json"},
			want: Invocation{Command: CommandResume, ProjectDirectory: ".", Output: OutputJSON, Source: "github:acme/widget", DryRun: true},
		},
		{
			name: "install if missing",
			args: []string{"install", "owner/package@v1.0.0", "--if-missing", "--non-interactive"},
			want: Invocation{Command: CommandInstall, ProjectDirectory: ".", Output: OutputText, Source: "github:owner/package", RequestedVersion: "v1.0.0", IfMissing: true, NonInteractive: true},
		},
		{
			name: "select all agents",
			args: []string{"init", "--agent", AllAgents},
			want: Invocation{Command: CommandInit, ProjectDirectory: ".", Output: OutputText, Agents: []string{AllAgents}},
		},
		{
			name: "validate default path",
			args: []string{"validate"},
			want: Invocation{Command: CommandValidate, ProjectDirectory: ".", Output: OutputText, ValidationPath: "."},
		},
		{
			name: "validate explicit path",
			args: []string{"validate", "package", "--json"},
			want: Invocation{Command: CommandValidate, ProjectDirectory: ".", Output: OutputJSON, ValidationPath: "package"},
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

func TestRunnerRecoveryAndGettingStartedHelp(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		args []string
		want []string
	}{
		{[]string{"help"}, []string{"Start a project", "init", "Preview", "offline", "Write agent files", "Recovery:", "prepare-exclusion", "reconcile-exclusion"}},
		{[]string{"help", "freshness", "run"}, []string{"acr freshness run", "install ", "outdated ", "none "}},
	} {
		var stdout, stderr bytes.Buffer
		exit := New(&stdout, &stderr, rejectingApplication(t), Build{}).Run(t.Context(), test.args)
		if exit != ExitSuccess || stderr.Len() != 0 {
			t.Errorf("%v: exit %d, stderr %s", test.args, exit, stderr.String())
		}
		for _, want := range test.want {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("%v omitted %q", test.args, want)
			}
		}
		if strings.Contains(stdout.String(), "fence") {
			t.Errorf("unexplained recovery jargon in %v", test.args)
		}
	}
}

func TestInstallHelpShowsNamedPreview(t *testing.T) {
	t.Parallel()
	for _, help := range []string{rootHelp(), helpFor(CommandInstall)} {
		_, tail, found := strings.Cut(help, "Example:\n  acr install ")
		line, _, _ := strings.Cut(tail, "\n")
		inv, _, err := parseInvocation(CommandInstall, strings.Fields(line))
		if !found || err != nil || !inv.DryRun || inv.Source != "github:jbaruch/coding-policy" {
			t.Fatalf("install preview %q: %+v %v", line, inv, err)
		}
	}
}

func TestRunnerCommandHelpDoesNotDispatch(t *testing.T) {
	t.Parallel()

	type helpCase struct {
		name      string
		args      []string
		wantUsage string
	}
	tests := []helpCase{
		{name: "version", args: []string{"help", "version"}, wantUsage: "acr version [--json]"},
		{name: "help", args: []string{"help", "help"}, wantUsage: "acr help [COMMAND] [SUBCOMMAND]"},
		{name: "help flag", args: []string{"help", "--help"}, wantUsage: "acr help [COMMAND] [SUBCOMMAND]"},
	}

	for _, command := range commandOrder {
		tests = append(tests, helpCase{"flag/" + string(command), []string{string(command), "--help"}, commandSpecs[command].usage})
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
			if len(test.args) == 2 && test.args[1] == "--help" {
				command := Command(test.args[0])
				if command == CommandReview {
					for _, field := range []string{"reason", "ambiguities", "highest_value_change"} {
						if !strings.Contains(stdout.String(), field) {
							t.Errorf("review help omits %s", field)
						}
					}
				}
				if commandSpecs[command].allowFreshness && !strings.Contains(stdout.String(), "Use install, outdated, or none (default install)") {
					t.Fatalf("Run(%v) stdout = %q, want install as the default", test.args, stdout.String())
				}
				if command == CommandFreshness && !strings.Contains(stdout.String(), "Override agents.yaml with outdated, install, or none\n") {
					t.Fatalf("Run(%v) stdout = %q, want stored-policy override guidance", test.args, stdout.String())
				}
				if command == CommandMigrate && (strings.Contains(stdout.String(), "--agent") || strings.Contains(stdout.String(), "--accept-agent-widening")) {
					t.Fatalf("migration help advertises removed options: %q", stdout.String())
				}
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
		{name: "too many install sources", args: []string{"install", "one", "two"}},
		{name: "empty install source", args: []string{"install", ""}, wantDiagnostic: "omit SOURCE to reconcile"},
		{name: "empty install version", args: []string{"install", "github:owner/plugin@"}},
		{name: "install version with separator", args: []string{"install", "github:owner/plugin@release@candidate"}, wantDiagnostic: "must not contain @"},
		{name: "unsupported migration", args: []string{"migrate", "legacy"}, wantDiagnostic: `unsupported migration target "legacy"`},
		{name: "repository on consumer migrate", args: []string{"migrate", "tessl", "--repository", "https://github.com/example/alpha"}},
		{name: "non-interactive on producer migrate", args: []string{"migrate", "tessl-plugin", "--non-interactive"}},
		{name: "too many tessl-plugin paths", args: []string{"migrate", "tessl-plugin", "one", "two"}},
		{name: "invalid freshness", args: []string{"init", "--freshness", "always"}},
		{name: "unsupported freshness subcommand", args: []string{"freshness", "check"}, wantDiagnostic: `unsupported freshness subcommand "check"`},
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
		{name: "missing resume source", args: []string{"resume"}, wantDiagnostic: "acr resume SOURCE"},
		{name: "missing migration target", args: []string{"migrate"}, wantDiagnostic: "acr migrate tessl"},
		{name: "missing freshness subcommand", args: []string{"freshness"}, wantDiagnostic: "acr freshness run"},
		{name: "unsupported consumer migration freshness", args: []string{"migrate", "tessl", "--freshness", "none"}, wantDiagnostic: "--freshness install"},
		{name: "if-missing without source", args: []string{"install", "--if-missing"}, wantDiagnostic: "requires one SOURCE"},
		{name: "if-missing with hold", args: []string{"install", "github:owner/package", "--if-missing", "--hold"}, wantDiagnostic: "cannot combine with --hold or --pin"},
		{name: "valued if-missing", args: []string{"install", "github:owner/package", "--if-missing=false"}, wantDiagnostic: "single boolean flag"},
		{name: "duplicate if-missing", args: []string{"install", "github:owner/package", "--if-missing", "--if-missing"}, wantDiagnostic: "single boolean flag"},
		{name: "agent on consumer migration", args: []string{"migrate", "tessl", "--agent", "claude"}, wantDiagnostic: "consumer migration selects agents"},
		{name: "retired producer agent", args: []string{"migrate", "tessl-plugin", "--agent", "codex"}, wantDiagnostic: "ACR no longer runs agents"},
		{name: "unsupported producer agent", args: []string{"migrate", "tessl-plugin", "--acr-only", "--repository", "https://github.com/owner/package", "--agent", "unknown"}, wantDiagnostic: "--agent is not supported by migrate"},
		{name: "removed widening flag", args: []string{"migrate", "tessl-plugin", "--accept-agent-widening"}, wantDiagnostic: `unknown flag "--accept-agent-widening"`},
		{name: "too many validation paths", args: []string{"validate", "one", "two"}, wantDiagnostic: "acr validate"},
		{name: "unsupported validation flag", args: []string{"validate", "--dry-run"}, wantDiagnostic: "--dry-run is not supported by validate"},
		{name: "non-interactive on validation", args: []string{"validate", "--non-interactive"}, wantDiagnostic: "--non-interactive is not supported by validate"},
		{name: "agent on validation", args: []string{"validate", "--agent", "codex"}, wantDiagnostic: "--agent is not supported by validate"},
		{name: "acr-only without repository", args: []string{"migrate", "tessl-plugin", "--acr-only"}, wantDiagnostic: "--acr-only requires explicit --repository"},
		{name: "package version without acr-only", args: []string{"migrate", "tessl-plugin", "--package-version", "1.2.3"}, wantDiagnostic: "--package-version requires --acr-only"},
		{name: "conversion input without acr-only", args: []string{"migrate", "tessl-plugin", "--conversion-input", "input.json"}, wantDiagnostic: "--conversion-input requires --acr-only"},
		{name: "acr-only on consumer migration", args: []string{"migrate", "tessl", "--acr-only"}, wantDiagnostic: "only supported by acr migrate tessl-plugin"},
		{name: "package version on consumer migration", args: []string{"migrate", "tessl", "--package-version", "1.2.3"}, wantDiagnostic: "--package-version are only supported by acr migrate tessl-plugin"},
		{name: "conversion input on consumer migration", args: []string{"migrate", "tessl", "--conversion-input", "input.json"}, wantDiagnostic: "only supported by acr migrate tessl-plugin --acr-only"},
		{name: "valued acr-only switch", args: []string{"migrate", "tessl-plugin", "--acr-only=false"}, wantDiagnostic: "--acr-only does not accept a value"},
		{name: "acr-only on publish", args: []string{"publish", "--acr-only"}, wantDiagnostic: "--acr-only is not supported by publish"},
		{name: "package version on install", args: []string{"install", "--package-version", "1.2.3"}, wantDiagnostic: "--package-version is not supported by install"},
		{name: "conversion input on install", args: []string{"install", "--conversion-input", "input.json"}, wantDiagnostic: "--conversion-input is not supported by install"},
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

func TestRunnerRendersApplicationNotices(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		wantStdout string
		appExit    int
		failStderr bool
	}{
		{name: "text", args: []string{"freshness", "run"}, appExit: ExitOperational},
		{name: "json", args: []string{"freshness", "run", "--json"}, wantStdout: `"notices":[{"code":"freshness_offline","message":"network unavailable"}]`, appExit: ExitOperational},
		{name: "json with unwritable notice sink", args: []string{"freshness", "run", "--json"}, wantStdout: `"notices":[{"code":"freshness_offline","message":"network unavailable"}]`, appExit: ExitChanges, failStderr: true},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
				return Result{
					Value:    map[string]any{"policy": "outdated", "outdated": []any{}},
					Notices:  []Notice{{Code: "freshness_offline", Message: "network unavailable"}},
					ExitCode: test.appExit,
				}, nil
			})
			var stdout bytes.Buffer
			var stderr bytes.Buffer

			var diagnostics io.Writer = &stderr
			if test.failStderr {
				diagnostics = failingWriter{}
			}
			exitCode := New(&stdout, diagnostics, app, Build{Version: "test"}).Run(context.Background(), test.args)

			if exitCode != ExitOperational {
				t.Fatalf("Run(%v) exit code = %d, want %d", test.args, exitCode, ExitOperational)
			}
			if !test.failStderr && stderr.String() != "freshness_offline: network unavailable\n" {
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
				if envelope.OK != (test.appExit == ExitSuccess) {
					t.Fatalf("Run(%v) ok = %t, want %t", test.args, envelope.OK, (test.appExit == ExitSuccess))
				}
				if !strings.Contains(stdout.String(), test.wantStdout) {
					t.Fatalf("Run(%v) stdout = %q, want %q", test.args, stdout.String(), test.wantStdout)
				}
			}
		})
	}
}

func TestRunnerVersionTextAndJSON(t *testing.T) {
	t.Parallel()

	t.Run("text", func(t *testing.T) {
		t.Parallel()

		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "1.2.3", Commit: "abc123"}).Run(context.Background(), []string{"version"})
		if exitCode != ExitSuccess || strings.TrimSpace(stdout.String()) != "1.2.3" || stderr.Len() != 0 {
			t.Fatalf("Run(version) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
	})

	t.Run("module release", func(t *testing.T) {
		t.Parallel()

		var stdout, stderr bytes.Buffer
		exitCode := New(&stdout, &stderr, rejectingApplication(t), Build{Version: "v1.2.3"}).Run(t.Context(), []string{"version"})
		if exitCode != ExitSuccess || stdout.String() != "v1.2.3\n" || stderr.Len() != 0 {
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
		if exitCode != ExitSuccess || stdout.String() != "1.2.3\n" || stderr.Len() != 0 {
			t.Fatalf("Run(version --) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
	})
}

func TestRunnerReturnsOperationalExitWhenTextOutputFails(t *testing.T) {
	t.Run("setup terminal lost", func(t *testing.T) {
		app := ApplicationFunc(func(context.Context, Invocation) (Result, error) {
			return Result{}, &Error{ExitCode: ExitUsage, Code: "setup_cancelled", Message: "setup cancelled"}
		})
		if got := New(io.Discard, failingWriter{}, app, Build{Version: "test"}).Run(t.Context(), []string{"init"}); got != ExitUsage {
			t.Fatalf("lost cancellation status on disconnect: %d", got)
		}
	})

	t.Parallel()

	tests := []struct {
		name       string
		args       []string
		app        Application
		failStderr bool
	}{
		{name: "usage diagnostic", args: []string{"missing"}, app: rejectingApplication(t), failStderr: true},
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

			var stdout, stderr bytes.Buffer
			var output, diagnostics io.Writer = failingWriter{}, &stderr
			if test.failStderr {
				output, diagnostics = &stdout, failingWriter{}
			}
			exitCode := New(output, diagnostics, test.app, Build{Version: "test"}).Run(context.Background(), test.args)

			if exitCode != ExitOperational {
				t.Fatalf("Run(%v) exit code = %d, want %d", test.args, exitCode, ExitOperational)
			}
			if stdout.Len() != 0 {
				t.Fatalf("Run(%v) stdout = %q, want empty", test.args, stdout.String())
			}
			if !test.failStderr && !strings.Contains(stderr.String(), "verify stdout is writable and retry") {
				t.Fatalf("Run(%v) stderr = %q, want actionable output diagnostic", test.args, stderr.String())
			}
		})
	}
}

func TestRunnerReturnsOperationalExitWhenJSONOutputFails(t *testing.T) {
	t.Parallel()

	app := ApplicationFunc(func(_ context.Context, _ Invocation) (Result, error) {
		return Result{Value: map[string]bool{"ok": true}}, nil
	})
	for _, version := range []string{"test", "dev"} {
		t.Run(version, func(t *testing.T) {
			var stderr bytes.Buffer
			exitCode := New(failingWriter{}, &stderr, app, Build{Version: version}).Run(t.Context(), []string{"list", "--json"})
			if exitCode != ExitOperational {
				t.Fatalf("Run(list --json) exit = %d, want %d", exitCode, ExitOperational)
			}
			assertDevelopmentNotice(t, stderr.Bytes(), false, "output_failed", version, false)
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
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
	missing := filepath.Join(t.TempDir(), "missing; project")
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
		if want == ExitOperational && !strings.Contains(stderr.String(), missing) {
			t.Fatalf("path changed: %q", stderr.String())
		}
		if exit != want {
			t.Fatalf("args=%v exit=%d want=%d stderr=%q", args, exit, want, stderr.String())
		}
	}
	t.Run("regular file with JSON diagnostics", func(t *testing.T) {
		project := filepath.Join(t.TempDir(), "project with spaces")
		const original = "not a directory\n"
		if err := os.WriteFile(project, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		exit := New(&stdout, &stderr, rejectingApplication(t), Build{}).Run(t.Context(), []string{"list", "--project", project, "--json"})
		var envelope struct {
			OK    bool `json:"ok"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil || envelope.OK || envelope.Error.Code != "project_access_failed" {
			t.Fatalf("project access diagnostic = %q (decode: %v)", stderr.String(), err)
		}
		data, err := os.ReadFile(project)
		if exit != ExitOperational || stdout.Len() != 0 || err != nil || string(data) != original {
			t.Fatalf("exit=%d stdout=%q project=%q (%v)", exit, stdout.String(), data, err)
		}
	})
}

func TestRunnerWithoutApplicationRefusesEveryProjectCommandBeforeAccess(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	missing := filepath.Join(directory, "missing project")
	type invocationCase struct {
		name, command, want string
		args                []string
		exit                int
	}
	tests := []invocationCase{
		{name: "root help", exit: ExitSuccess, want: "Usage:"},
		{name: "help alias", args: []string{"-h", "realize"}, exit: ExitSuccess, want: "acr realize"},
		{name: "command help", args: []string{"install", "--help"}, exit: ExitSuccess, want: "acr install"},
		{name: "version", args: []string{"--version", "--json"}, exit: ExitSuccess, want: "v1.2.3"},
		{name: "usage", args: []string{"realize", "--unknown"}, exit: ExitUsage, want: "unknown"},
		{name: "text refusal", args: []string{"realize"}, exit: ExitOperational, want: "project commands are not available"},
	}
	for _, leaf := range Leaves() {
		if metaCommandFor(leaf.Command) != metaNone || leaf.String() == "skill show" {
			continue
		}
		args := leaf.Args()
		switch Command(leaf.Command) {
		case CommandResume, CommandUninstall:
			args = append(args, "github:example/plugin")
		case CommandReconcileExclusion:
			args = append(args, "fixture-fence")
		}
		if Command(leaf.Command) != CommandSkill {
			args = append(args, "--project", missing)
		}
		args = append(args, "--json")
		tests = append(tests, invocationCase{name: leaf.String(), command: leaf.Command, args: args, exit: ExitOperational})
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			exit := New(&stdout, &stderr, nil, Build{Version: "v1.2.3"}).Run(t.Context(), test.args)
			if test.want != "" {
				output, other := stdout.String(), stderr.String()
				if test.exit != ExitSuccess {
					output, other = other, output
				}
				if exit != test.exit || other != "" || !strings.Contains(output, test.want) {
					t.Fatalf("args=%v exit=%d stdout=%q stderr=%q", test.args, exit, stdout.String(), stderr.String())
				}
				return
			}
			var envelope struct {
				OK      bool   `json:"ok"`
				Command string `json:"command"`
				Error   struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			err := json.Unmarshal(stderr.Bytes(), &envelope)
			if exit != ExitOperational || stdout.Len() != 0 || err != nil ||
				envelope.OK || envelope.Command != test.command || envelope.Error.Code != "not_implemented" {
				t.Fatalf("exit=%d, stdout=%q, stderr=%q (decode: %v)", exit, stdout.String(), stderr.String(), err)
			}
		})
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 0 {
		t.Fatalf("refusals changed directory inventory: %v, %v", entries, err)
	}
}

func TestProjectAccessDiagnostic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing\nuntrusted")
	_, cause := os.OpenRoot(path + string(os.PathSeparator) + ".")
	const fix = "restore directory access or verify --project"
	legacy := fmt.Sprintf("validate project directory in project %q; %s, then retry: %v", path, fix, cause)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"check", "--project", path}, fmt.Sprintf("acr check: validate project directory: %v\n%s\nretry the command.\nReport persistent failures at %s\n", strings.ReplaceAll(cause.Error(), "\n", `\u000a`), fix, issueURL)},
		{[]string{"check", "--project", path, "--json"}, fmt.Sprintf("{\"ok\":false,\"command\":\"check\",\"error\":{\"code\":\"project_access_failed\",\"message\":%q}}\n", legacy)},
	} {
		var stdout, stderr bytes.Buffer
		exit := New(&stdout, &stderr, rejectingApplication(t), Build{}).Run(t.Context(), tc.args)
		if len(tc.args) == 3 && strings.Count(stderr.String(), "\n") != 4 {
			t.Fatalf("unexpected lines: %q", stderr.String())
		}
		if exit != ExitOperational || stdout.Len() != 0 || stderr.String() != tc.want {
			t.Fatalf("exit=%d stdout=%q stderr=%q want=%q", exit, stdout.String(), stderr.String(), tc.want)
		}
	}
}

func TestReviewProgressOnlyOnInteractiveText(t *testing.T) {
	for _, tc := range []struct{ terminal, json bool }{{false, false}, {true, true}} {
		var stdout, stderr bytes.Buffer
		args := []string{"review", "--runner", "claude"}
		if tc.json {
			args = append(args, "--json")
		}
		app := ApplicationFunc(func(_ context.Context, input Invocation) (Result, error) {
			if input.Progress != nil {
				t.Errorf("progress enabled for %+v", tc)
			}
			return Result{Value: struct{}{}}, nil
		})
		if code := New(&stdout, &stderr, app, Build{Version: "test"}).WithTerminalProgress(tc.terminal).Run(t.Context(), args); code != 0 {
			t.Fatalf("exit %d: %s", code, &stderr)
		}
	}
}

func TestAuthorHelpExplainsLocalAndRemoteChecks(t *testing.T) {
	for _, tc := range []struct {
		command string
		details []string
	}{
		{"validate", []string{"[PACKAGE_DIR]"}},
		{"publish", []string{"Git checkout", "--dry-run", "GitHub", "Nothing is uploaded"}},
	} {
		var out, diag bytes.Buffer
		if code := New(&out, &diag, nil, Build{}).Run(t.Context(), []string{tc.command, "--help"}); code != 0 {
			t.Fatalf("%d: %s", code, &diag)
		}
		for _, detail := range tc.details {
			if !strings.Contains(out.String(), detail) {
				t.Errorf("missing %q in %s", detail, &out)
			}
		}
	}
}

func TestSessionMaintenanceOmitsDevelopmentBuild(t *testing.T) {
	t.Setenv("SESSION_START_MODE", "native")
	first := Notice{Code: "shared_file_requires_commit", Message: "commit AGENTS.md"}
	second := Notice{Code: first.Code, Message: "commit .codex/config.toml"}
	app := ApplicationFunc(func(ctx context.Context, _ Invocation) (Result, error) {
		ReportNotice(ctx, second)
		return Result{Notices: []Notice{first}}, nil
	})
	var stdout, stderr bytes.Buffer
	runner := New(&stdout, &stderr, app, Build{Version: "dev"})
	if exit := runner.Run(t.Context(), []string{"update"}); exit != ExitSuccess {
		t.Fatalf("exit %d: %s", exit, stderr.String())
	}
	if got, want := stderr.String(), first.Code+": "+first.Message+"\n"+second.Code+": "+second.Message+"\n"; got != want {
		t.Fatalf("session notices = %q, want %q", got, want)
	}
}

func TestProducerMigrationHelpDescribesRemoval(t *testing.T) {
	var stdout, stderr bytes.Buffer
	exit := New(&stdout, &stderr, nil, Build{}).Run(context.Background(), []string{"migrate", "tessl-plugin", "--help"})
	if exit != 0 || !strings.Contains(stdout.String(), "remove supported Tessl metadata") || strings.Contains(stdout.String(), "--vendor-unmapped") {
		t.Fatalf("help: %d %s %s", exit, &stdout, &stderr)
	}
}
