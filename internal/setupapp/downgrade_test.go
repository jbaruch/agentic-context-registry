package setupapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

const heldSource = "github:owner/plugin"

// scriptedApplication answers each call with the next scripted outcome and
// records the invocation it received, so a test asserts what the decorator
// re-invoked rather than what a domain service happened to write.
type scriptedApplication struct {
	chosen   *cli.InstallSetup
	calls    []cli.Invocation
	outcomes []scriptedOutcome
	// during runs inside each call, before its outcome is returned.
	during func()
}

type scriptedOutcome struct {
	result cli.Result
	err    error
}

func (application *scriptedApplication) Execute(_ context.Context, invocation cli.Invocation) (cli.Result, error) {
	application.calls = append(application.calls, invocation)
	if application.during != nil {
		application.during()
	}
	if invocation.ChooseInstallSetup != nil {
		chosen, err := invocation.ChooseInstallSetup(cli.PackageContents{Rules: true, Skills: true})
		if err != nil {
			return cli.Result{}, err
		}
		application.chosen = chosen
	}
	if len(application.calls) > len(application.outcomes) {
		return cli.Result{}, fmt.Errorf("unexpected call %d to the inner application", len(application.calls))
	}
	outcome := application.outcomes[len(application.calls)-1]
	return outcome.result, outcome.err
}

func downgradeRequired() error {
	return &cli.Error{
		ExitCode: cli.ExitUsage,
		Code:     cli.CodeDowngradeChoiceRequired,
		Message:  heldSource + "@v1.0.0 is a rollback from the locked v2.0.0; pass --hold or --pin",
	}
}

func installInvocation(root string) cli.Invocation {
	return cli.Invocation{
		Command:          cli.CommandInstall,
		Source:           heldSource,
		RequestedVersion: "v1.0.0",
		ProjectDirectory: root,
		Output:           cli.OutputText,
	}
}

func runDowngrade(t *testing.T, input string, invocation cli.Invocation, outcomes ...scriptedOutcome) (*scriptedApplication, *bytes.Buffer, cli.Result, error) {
	t.Helper()
	inner := &scriptedApplication{outcomes: outcomes}
	var questions bytes.Buffer
	prompter := NewTerminalPrompter(strings.NewReader(input), &questions, true)
	result, err := NewApplication(inner, prompter, setup.Host{}).Execute(context.Background(), invocation)
	return inner, &questions, result, err
}

func TestDowngradePromptChoosesHold(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		input   string
		message string
		want    cli.DowngradeChoice
	}{
		{name: "hold by name", input: "hold\n", message: "held", want: cli.DowngradeHold},
		{name: "pin by number", input: "2\n", message: "pinned", want: cli.DowngradePin},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			inner, questions, result, err := runDowngrade(t, test.input, installInvocation(heldProject(t)),
				scriptedOutcome{err: downgradeRequired()},
				scriptedOutcome{result: cli.Result{Message: test.message}})

			if err != nil || result.Message != test.message {
				t.Fatalf("Execute() = %#v, %v", result, err)
			}
			if len(inner.calls) != 2 {
				t.Fatalf("inner application called %d time(s), want 2", len(inner.calls))
			}
			if inner.calls[0].Downgrade != cli.DowngradeUnset || inner.calls[1].Downgrade != test.want {
				t.Fatalf("downgrade choices = %q, %q", inner.calls[0].Downgrade, inner.calls[1].Downgrade)
			}
			if !strings.Contains(questions.String(), heldSource+"@v1.0.0") {
				t.Fatalf("question = %q, want the rolled-back reference", questions.String())
			}
		})
	}
}

func TestDowngradePromptRetriesOnceOnly(t *testing.T) {
	t.Parallel()

	inner, _, _, err := runDowngrade(t, "hold\nhold\nhold\n", installInvocation(heldProject(t)),
		scriptedOutcome{err: downgradeRequired()},
		scriptedOutcome{err: downgradeRequired()})

	var commandErr *cli.Error
	if !errors.As(err, &commandErr) || commandErr.Code != cli.CodeDowngradeChoiceRequired {
		t.Fatalf("Execute() error = %v, want the second refusal to propagate", err)
	}
	if len(inner.calls) != 2 {
		t.Fatalf("inner application called %d time(s), want exactly 2", len(inner.calls))
	}
}

func TestDowngradePromptSkippedUnderJSONAndNonInteractive(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		flag string
	}{
		{name: "json", flag: "--json"},
		{name: "non-interactive", flag: "--non-interactive"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := heldProject(t)
			before := hashTree(t, root)
			inner := &scriptedApplication{outcomes: []scriptedOutcome{{err: downgradeRequired()}}}
			reader := &countingReader{}
			var stdout, stderr bytes.Buffer
			application := NewApplication(inner, NewTerminalPrompter(reader, &stderr, true), setup.Host{})

			exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).
				Run(context.Background(), []string{"install", heldSource + "@v1.0.0", "--project", root, test.flag})

			if exitCode != cli.ExitUsage || stdout.Len() != 0 || reader.reads != 0 {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q, reads = %d", exitCode, stdout.String(), stderr.String(), reader.reads)
			}
			if strings.Contains(stderr.String(), "Record it as:") || !strings.Contains(stderr.String(), "--hold") || !strings.Contains(stderr.String(), "--pin") {
				t.Fatalf("suppressed prompt stderr = %q", stderr.String())
			}
			if len(inner.calls) != 1 {
				t.Fatalf("inner calls = %d, want 1", len(inner.calls))
			}
			if test.flag == "--json" {
				if strings.Count(stderr.String(), "\n") != 1 || !strings.HasPrefix(stderr.String(), "{") || !strings.Contains(stderr.String(), "downgrade_choice_required") {
					t.Fatalf("JSON stderr is not exactly one envelope: %q", stderr.String())
				}
			}
			if after := hashTree(t, root); !reflect.DeepEqual(after, before) {
				t.Fatalf("suppressed prompt changed the tree:\n before %#v\n after  %#v", before, after)
			}
		})
	}
}

func TestPromptRefusesInsteadOfBlockingOnEOF(t *testing.T) {
	t.Parallel()

	inner, _, _, err := runDowngrade(t, "", installInvocation(heldProject(t)), scriptedOutcome{err: downgradeRequired()})

	var commandErr *cli.Error
	if !errors.As(err, &commandErr) || commandErr.Code != "downgrade_cancelled" || commandErr.ExitCode != cli.ExitUsage {
		t.Fatalf("Execute() error = %v, want a cancelled rollback", err)
	}
	if len(inner.calls) != 1 {
		t.Fatalf("cancelled rollback re-invoked the inner application: %#v", inner.calls)
	}
}

func TestDowngradePromptCancelWritesNothing(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"explicit cancel":              "cancel\n",
		"partial line without newline": "hold",
	}
	for name, input := range tests {
		name, input := name, input
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := heldProject(t)
			before := hashTree(t, root)
			var stdout bytes.Buffer
			var stderr bytes.Buffer
			application := NewApplication(dependency.NewApplication(unreachableGitHub{}), NewTerminalPrompter(strings.NewReader(input), &stderr, true), setup.Host{})

			exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).
				Run(context.Background(), []string{"install", heldSource + "@v1.0.0", "--project", root})

			if exitCode != cli.ExitUsage || stdout.Len() != 0 {
				t.Fatalf("cancelled install exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), "rollback cancelled") || !strings.Contains(stderr.String(), "--pin") {
				t.Fatalf("cancel diagnostic = %q, want the recovery flags", stderr.String())
			}
			if after := hashTree(t, root); !reflect.DeepEqual(before, after) {
				t.Fatalf("cancelled install wrote files:\n before %#v\n after  %#v", before, after)
			}
		})
	}
}

// heldProject writes a project whose only dependency tracks latest at v2.0.0,
// so installing v1.0.0 is a rollback.
func heldProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.Declaration{
			{Source: heldSource, Requested: "latest"},
		}},
		Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.LockedDependency{{
			Source: heldSource, Requested: "latest", Kind: dependency.ResolutionRelease, ReleaseID: 2, Tag: "v2.0.0",
			Commit: strings.Repeat("a", 40), PackageVersion: "2.0.0", ContentHash: "sha256:" + strings.Repeat("0", 64),
		}}},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	return root
}

// hashTree digests every regular file under root, dotfiles included, keyed by
// path and carrying the file mode alongside the SHA-256 of its contents. A
// zero-write claim that ignored the mode would miss a rewrite that changed a
// file's permissions and nothing else.
func hashTree(t *testing.T, root string) map[string]string {
	t.Helper()
	digests := make(map[string]string)
	if err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		content, readErr := os.ReadFile(name)
		if readErr != nil {
			return readErr
		}
		relative, relErr := filepath.Rel(root, name)
		if relErr != nil {
			return relErr
		}
		digest := sha256.Sum256(content)
		digests[filepath.ToSlash(relative)] = fmt.Sprintf("%04o:%s", info.Mode().Perm(), hex.EncodeToString(digest[:]))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return digests
}

// unreachableGitHub proves a refusal happened before any network call.
type unreachableGitHub struct{}

func (unreachableGitHub) LatestRelease(context.Context, dependency.Repository) (dependency.Release, error) {
	return dependency.Release{}, errors.New("remote must not be reached")
}

func (unreachableGitHub) ReleaseByTag(context.Context, dependency.Repository, string) (dependency.Release, error) {
	return dependency.Release{}, errors.New("remote must not be reached")
}

func (unreachableGitHub) ResolveCommit(context.Context, dependency.Repository, string) (string, error) {
	return "", errors.New("remote must not be reached")
}

func (unreachableGitHub) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	return nil, errors.New("remote must not be reached")
}

func (unreachableGitHub) DownloadReleaseAsset(context.Context, dependency.Repository, dependency.ReleaseAsset) ([]byte, error) {
	return nil, errors.New("remote must not be reached")
}
