package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestDevelopmentBuildNotice(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		args    []string
		version string
		want    bool
	}{
		{[]string{"init", "--dry-run"}, "dev", true},
		{[]string{"install"}, "(devel)", true},
		{[]string{"install"}, "devel", true},
		{[]string{"update"}, "0.14.1-0.20201212040310-496e62281bd4", true},
		{[]string{"resume", "github:owner/plugin"}, "dev", true},
		{[]string{"freshness", "run", "--policy", "install"}, "dev", true},
		{[]string{"uninstall", "github:owner/plugin"}, "v0.0.0-20201212040310-496e62281bd4", true},
		{[]string{"realize"}, "v1.2.3-rc.1", true},
		{[]string{"migrate", "tessl"}, "1.2.3-beta.2", true},
		{[]string{"install"}, "1.2.3", false},
		{[]string{"install"}, "test", false},
		{[]string{"realize"}, "v1.2.3+build.5", false},
		{[]string{"version"}, "dev", false},
		{[]string{"list"}, "dev", false},
		{[]string{"outdated"}, "dev", false},
		{[]string{"check"}, "dev", false},
		{[]string{"verify"}, "dev", false},
		{[]string{"validate"}, "dev", false},
		{[]string{"help", "install"}, "dev", false},
		{[]string{"install", "--help"}, "dev", false},
	} {
		t.Run(strings.Join(test.args, " ")+"/"+test.version, func(t *testing.T) {
			app := ApplicationFunc(func(context.Context, Invocation) (Result, error) {
				return Result{Message: "completed", Value: map[string]bool{"completed": true}}, nil
			})
			var stdout, stderr bytes.Buffer
			runner := New(&stdout, &stderr, app, Build{Version: test.version})
			if exit := runner.Run(t.Context(), test.args); exit != ExitSuccess {
				t.Fatalf("text exit = %d, stderr = %q", exit, stderr.String())
			}
			if test.want {
				line := strings.TrimSuffix(stderr.String(), "\n")
				if !strings.HasPrefix(line, "development_build: ") || !strings.Contains(line, test.version) || strings.Count(stderr.String(), "\n") != 1 || stdout.String() != "completed\n" {
					t.Fatalf("text stdout = %q, stderr = %q", stdout.String(), stderr.String())
				}
			} else if stderr.Len() != 0 {
				t.Fatalf("unexpected text notice %q", stderr.String())
			}

			wantStderr := stderr.String()

			// Help itself always renders text.
			if test.args[0] == "help" || (len(test.args) > 1 && test.args[1] == "--help") {
				return
			}
			stdout.Reset()
			stderr.Reset()
			args := append(append([]string{}, test.args...), "--json")
			if exit := runner.Run(t.Context(), args); exit != ExitSuccess || stderr.String() != wantStderr {
				t.Fatalf("JSON exit = %d, stderr = %q, want stderr %q", exit, stderr.String(), wantStderr)
			}
			assertDevelopmentNotice(t, stdout.Bytes(), true, "", test.version, test.want)
		})
	}
}

func TestApplicationDevelopmentBuildNotice(t *testing.T) {
	t.Parallel()

	app := ApplicationFunc(func(context.Context, Invocation) (Result, error) {
		return Result{Notices: []Notice{{Code: "development_build", Message: "plugin preview"}}}, nil
	})
	var stdout, stderr bytes.Buffer
	runner := New(&stdout, &stderr, app, Build{Version: "dev"})
	if exit := runner.Run(t.Context(), []string{"install", "--json"}); exit != ExitSuccess || stderr.String() != "development_build: plugin preview\ndevelopment_build: Running development build dev.\n" {
		t.Fatalf("JSON exit = %d, stderr = %q", exit, stderr.String())
	}
}

func TestDevelopmentBuildNoticeOnApplicationError(t *testing.T) {
	t.Parallel()

	app := ApplicationFunc(func(context.Context, Invocation) (Result, error) {
		return Result{}, &Error{ExitCode: ExitOperational, Code: "dependency_operation_failed", Message: "install failed, verify the source and retry", Actionable: true}
	})
	var stdout, stderr bytes.Buffer
	runner := New(&stdout, &stderr, app, Build{Version: "dev"})
	if exit := runner.Run(t.Context(), []string{"install"}); exit != ExitOperational || stdout.Len() != 0 ||
		strings.Count(stderr.String(), "development_build:") != 1 || !strings.Contains(stderr.String(), "acr install: install failed, verify the source and retry\n") {
		t.Fatalf("text exit = %d, stdout = %q, stderr = %q", exit, stdout.String(), stderr.String())
	}
	stderr.Reset()
	if exit := runner.Run(t.Context(), []string{"install", "--json"}); exit != ExitOperational || stdout.Len() != 0 {
		t.Fatalf("JSON exit = %d, stdout = %q, stderr = %q", exit, stdout.String(), stderr.String())
	}
	assertDevelopmentNotice(t, stderr.Bytes(), false, "dependency_operation_failed", "dev", true)
}

func TestDevelopmentBuildNoticeOnJSONOutputFailure(t *testing.T) {
	t.Parallel()

	app := ApplicationFunc(func(context.Context, Invocation) (Result, error) {
		return Result{Value: map[string]bool{"completed": true}}, nil
	})
	var stderr bytes.Buffer
	runner := New(failingWriter{}, &stderr, app, Build{Version: "dev"})
	if exit := runner.Run(t.Context(), []string{"install", "--json"}); exit != ExitOperational {
		t.Fatalf("JSON exit = %d, stderr = %q", exit, stderr.String())
	}
	assertDevelopmentNotice(t, stderr.Bytes(), false, "output_failed", "dev", false)
}

func assertDevelopmentNotice(t *testing.T, output []byte, ok bool, errorCode, version string, wantNotice bool) {
	t.Helper()
	var envelope struct {
		OK     bool `json:"ok"`
		Result struct {
			Notices []Notice `json:"notices"`
		} `json:"result"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(output, &envelope); err != nil || envelope.OK != ok || envelope.Error.Code != errorCode {
		t.Fatalf("unexpected JSON envelope %q, decode error = %v", output, err)
	}
	notices := envelope.Result.Notices
	if wantNotice {
		if len(notices) != 1 || notices[0].Code != "development_build" || !strings.Contains(notices[0].Message, version) {
			t.Fatalf("notices = %#v, want one development build notice naming %q", notices, version)
		}
	} else if len(notices) != 0 {
		t.Fatalf("unexpected JSON notices %#v", notices)
	}
}
