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
		appErr  *Error
	}{
		{[]string{"list"}, "dev", true, nil},
		{[]string{"freshness", "run"}, "dev", false, nil},
		{[]string{"prepare-exclusion"}, "dev", true, nil},
		{[]string{"list"}, "1.2.3", false, nil},
		{[]string{"version"}, "dev", false, nil},
		{[]string{"help", "install"}, "dev", false, nil},
		{[]string{"install", "--help"}, "dev", false, nil},
		{[]string{"install"}, "dev", true, &Error{ExitCode: ExitOperational, Code: "dependency_operation_failed", Message: "install failed, verify the source and retry", Actionable: true}},
	} {
		t.Run(strings.Join(test.args, " ")+"/"+test.version, func(t *testing.T) {
			wantExit, errorCode, wantStdout := ExitSuccess, "", "completed\n"
			if test.appErr != nil {
				wantExit, errorCode, wantStdout = test.appErr.ExitCode, test.appErr.Code, ""
			}
			app := ApplicationFunc(func(context.Context, Invocation) (Result, error) {
				if test.appErr != nil {
					return Result{}, test.appErr
				}
				return Result{Message: "completed", Value: map[string]bool{"completed": true}}, nil
			})
			var stdout, stderr bytes.Buffer
			runner := New(&stdout, &stderr, app, Build{Version: test.version})
			if exit := runner.Run(t.Context(), test.args); exit != wantExit {
				t.Fatalf("text exit = %d, stderr = %q", exit, stderr.String())
			}
			if test.want {
				line := strings.TrimSuffix(stderr.String(), "\n")
				if !strings.HasPrefix(line, "development_build: ") || !strings.Contains(line, test.version) || strings.Count(stderr.String(), "development_build:") != 1 || stdout.String() != wantStdout {
					t.Fatalf("text stdout = %q, stderr = %q", stdout.String(), stderr.String())
				}
			} else if stderr.Len() != 0 {
				t.Fatalf("unexpected text notice %q", stderr.String())
			}

			if test.appErr != nil && !strings.Contains(stderr.String(), test.appErr.Message) {
				t.Fatalf("text diagnostic lost the application error: %q", stderr.String())
			}
			wantStderr := stderr.String()

			// Help itself always renders text.
			if test.args[0] == "help" || (len(test.args) > 1 && test.args[1] == "--help") {
				return
			}
			stdout.Reset()
			stderr.Reset()
			args := append(append([]string{}, test.args...), "--json")
			if exit := runner.Run(t.Context(), args); exit != wantExit {
				t.Fatalf("JSON exit = %d, stderr = %q, want stderr %q", exit, stderr.String(), wantStderr)
			}
			if test.appErr != nil {
				if stdout.Len() != 0 {
					t.Fatalf("JSON failure wrote to stdout: %q", stdout.String())
				}
				assertDevelopmentNotice(t, stderr.Bytes(), false, errorCode, test.version, true)
			} else {
				if stderr.String() != wantStderr {
					t.Fatalf("JSON stderr = %q, want %q", stderr.String(), wantStderr)
				}
				assertDevelopmentNotice(t, stdout.Bytes(), true, "", test.version, test.want)
			}
		})
	}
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
