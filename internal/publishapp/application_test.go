package publishapp

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/eval"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
	"github.com/jbaruch/agentic-context-registry/internal/skillquality"
)

func TestPublishExistingReleaseUsesOperationalExit(t *testing.T) {
	t.Parallel()

	prepared := fixturePrepared(t)
	remote := &fakeReleases{existing: dependency.Release{ID: 1, Tag: prepared.Identity.Tag}, exists: true, tagCommit: prepared.Identity.Commit, tagExists: true}
	application := newApplication(NewService(fakePreparer{prepared: prepared}, remote), cli.UnavailableApplication{})
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	exitCode := cli.New(&stdout, &stderr, application, cli.Build{Version: "test"}).Run(context.Background(), []string{"publish", "--json"})
	if exitCode != cli.ExitOperational || stdout.Len() != 0 || !bytes.Contains(stderr.Bytes(), []byte(`"code":"release_already_exists"`)) || !strings.Contains(stderr.String(), "Nothing was uploaded") || !strings.Contains(stderr.String(), "/releases/tag/"+prepared.Identity.Tag) || strings.Contains(stderr.String(), "persistent failures") {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
	}
}

func TestMissingManifestCommand(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "new package")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	code, _, diag := authorCLI(t, root, nil, "validate", "new package")
	_, command, found := strings.Cut(diag, "Run acr ")
	if code != 1 || !found || !strings.Contains(diag, "new package/agent-plugin.yaml") || strings.Contains(diag, "retry") || strings.Contains(diag, "github.com") {
		t.Fatalf("exit %d: %s", code, diag)
	}
	if err := os.CopyFS(dir, os.DirFS("../../examples/minimal")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "exec \"$1\" author-cli "+command, "sh", os.Args[0])
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "is valid") {
		t.Fatalf("%s: %v %s", command, err, out)
	}
}

func TestMissingManifestBehindSymlinkParent(t *testing.T) {
	root := t.TempDir()
	leaf := filepath.Join(root, "target\tpackage", "leaf")
	if err := os.MkdirAll(leaf, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "via")
	if err := os.Symlink(leaf, link); err != nil {
		t.Fatal(err)
	}
	code, _, diag := authorCLI(t, root, nil, "validate", link+"/..")
	_, rest, ok := strings.Cut(diag, "Create ")
	manifestPath, _, found := strings.Cut(rest, " at the package root.")
	if code != 1 || !ok || !found {
		t.Fatal(diag)
	}
	path, err := exec.CommandContext(t.Context(), "sh", "-c", "printf %s "+manifestPath).Output()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Dir(string(path)), os.DirFS("../../examples/minimal")); err != nil {
		t.Fatal(err)
	}
	_, command, found := strings.Cut(diag, "Run acr ")
	if !found {
		t.Fatal(diag)
	}
	cmd := exec.CommandContext(t.Context(), "sh", "-c", "exec \"$1\" author-cli "+command, "sh", os.Args[0])
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "is valid") {
		t.Fatalf("%s: %v %s", command, err, out)
	}
	if code, out, diag := authorCLI(t, root, nil, "validate", "via/.."); code != 0 || !strings.Contains(out, "is valid") {
		t.Fatalf("relative symlink operand: %d %s %s", code, out, diag)
	}
}

func TestValidationProjectPathPrecedence(t *testing.T) {
	root := t.TempDir()
	for _, sub := range []string{"cwd", "project", "project/nested", "absolute"} {
		dir := filepath.Join(root, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		name := strings.ReplaceAll(sub, "/", "-")
		manifest := "schemaVersion: 1\nname: example/" + name + "\nversion: 1.2.3\nsource:\n  repository: https://github.com/example/" + name + "\nartifacts:\n  skills:\n    - id: check\n      path: check\n"
		if err := os.WriteFile(filepath.Join(dir, "agent-plugin.yaml"), []byte(manifest), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "check"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "check/SKILL.md"), []byte("# Check\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cwd := filepath.Join(root, "cwd")
	before := validationInventory(t, root)
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"default", nil, "cwd"},
		{"relative-path", []string{"../project"}, "project"},
		{"absolute-path", []string{filepath.Join(root, "absolute")}, "absolute"},
		{"relative-project", []string{"--project", "../project"}, "project"},
		{"absolute-project", []string{"--project", filepath.Join(root, "project")}, "project"},
		{"project-relative-path", []string{"nested", "--project", "../project"}, "project-nested"},
		{"project-absolute-path", []string{filepath.Join(root, "absolute"), "--project", "../project"}, "absolute"},
		{"invalid", []string{"missing", "--project", "../project"}, ""},
	} {
		for _, jsonOutput := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/json=%t", c.name, jsonOutput), func(t *testing.T) {
				args := append([]string{"validate"}, c.args...)
				if jsonOutput {
					args = append(args, "--json")
				}
				exit, stdout, stderr := authorCLI(t, cwd, nil, args...)
				if c.want == "" {
					if exit != cli.ExitOperational {
						t.Fatalf("invalid target exit=%d", exit)
					}
				} else {
					if exit != 0 || stderr != "" || !strings.Contains(stdout, "example/"+c.want) {
						t.Fatalf("selected package: exit=%d out=%s err=%s", exit, stdout, stderr)
					}
					if jsonOutput {
						var doc map[string]any
						if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
							t.Fatal(err)
						}
					}
				}
			})
		}
	}
	if !reflect.DeepEqual(before, validationInventory(t, root)) {
		t.Fatal("validation changed files or modes")
	}
}

func TestValidateAndPublishReportDeclaredAliases(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, version string
	}{
		{"full folding", "ss.md", "ß.md", "1.2.3"},
		{"canonical normalization", "cafe\u0301.md", "café.md", "1.2.3"},
		{"alias with invalid version", "ss.md", "ß.md", "bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			// Write just one spelling so the fixture works on both aliasing and
			// spelling-sensitive filesystems.
			writeHostileAppFile(t, root, tc.first, "# First rule\n")
			writeHostileAppFile(t, root, manifest.Filename, fmt.Sprintf(`schemaVersion: 1
name: owner/plugin
version: %s
source:
  repository: https://github.com/owner/plugin
artifacts:
  rules:
    - id: first
      path: '%s'
      activation: {mode: always}
    - id: second
      path: '%s'
      activation: {mode: always}
`, tc.version, tc.first, tc.second))
			app := newApplication(NewService(publish.NewBuilder("test"), nil), nil)
			var message string
			for _, command := range []cli.Command{cli.CommandValidate, cli.CommandPublish} {
				result, err := app.Execute(context.Background(), cli.Invocation{Command: command, ProjectDirectory: root, DryRun: true})
				var failure *cli.Error
				if !errors.As(err, &failure) || failure.Code != string(manifest.CodeInvalidPath) || failure.Field != tc.second || result.Value != nil {
					t.Fatalf("%s yielded %v, %v; want invalid_path at %q", command, result, err, tc.second)
				}
				var invalid *manifest.ValidationErrors
				if !errors.As(err, &invalid) || len(invalid.Issues) == 0 {
					t.Fatalf("%s yielded %v; want manifest validation issues", command, err)
				}
				issue := invalid.Issues[0].Message
				if !strings.Contains(issue, tc.first) || !strings.Contains(issue, "rename") {
					t.Fatalf("%s yielded %q; want conflicting path and rename advice", command, issue)
				}
				if tc.version == "bad" && (len(invalid.Issues) < 2 || invalid.Issues[1].Code != manifest.CodeInvalidVersion || invalid.Issues[1].Field != "version") {
					t.Fatalf("%s yielded %v; want the independent version error after the alias", command, invalid)
				}
				if message != "" && message != invalid.Error() {
					t.Fatalf("publish diagnostics = %q; validate diagnostics = %q", invalid.Error(), message)
				}
				message = invalid.Error()
			}
		})
	}
}

func validationInventory(t *testing.T, root string) map[string]string {
	t.Helper()
	result := map[string]string{}
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		body := []byte(nil)
		if !entry.IsDir() {
			body, err = os.ReadFile(name)
			if err != nil {
				return err
			}
		}
		result[name] = fmt.Sprintf("%o:%s", info.Mode(), body)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// Exercise argv, application selection, the service and the real tagged-tree
// builder together. Every valid root can publish, so selecting the caller cannot
// hide behind a missing manifest or an argument-ignoring fake preparer.
func TestPublishProjectPathSelection(t *testing.T) {
	// Start the path-selection matrix in its private caller directory so that
	// default and relative operands exercise the same entry point as the CLI.
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "publish-path-fixture" {
		root := t.TempDir()
		for _, dir := range []string{"caller", "tmp"} {
			if err := os.Mkdir(filepath.Join(root, dir), 0755); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPublishProjectPathSelection$", "--", "publish-path-fixture", root)
		cmd.Dir = filepath.Join(root, "caller")
		cmd.Env = append(cmd.Environ(), "TMPDIR="+filepath.Join(root, "tmp"))
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("publish path fixtures: %v\n%s", err, output)
		}
		return
	}
	root := os.Args[len(os.Args)-1]
	isolateAuthorGit(t, root)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_AUTHOR_NAME", "Publication Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "fixture@example.test")
	t.Setenv("GIT_COMMITTER_NAME", "Publication Fixture")
	t.Setenv("GIT_COMMITTER_EMAIL", "fixture@example.test")
	t.Setenv("GIT_AUTHOR_DATE", "2000-01-01T00:00:00Z")
	t.Setenv("GIT_COMMITTER_DATE", "2000-01-01T00:00:00Z")
	// Read-only Git inspection must not opportunistically refresh the index.
	t.Setenv("GIT_OPTIONAL_LOCKS", "0")
	for _, dir := range []string{"state", "invalid"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	packages := map[string]publicationPackage{}
	for index, name := range []string{"caller", "caller/nested", "project", "project/nested", "absolute"} {
		packages[name] = newPublicationPackage(t, filepath.Join(root, name), strings.ReplaceAll(name, "/", "-"), fmt.Sprintf("1.0.%d", index))
	}
	if err := os.WriteFile(filepath.Join(root, "invalid", "agent-plugin.yaml"), []byte("schemaVersion: 999\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	caller, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
		want string
		code string
	}{
		{"default", nil, "caller", ""},
		{"dot", []string{"."}, "caller", ""},
		{"relative-path", []string{"nested"}, "caller/nested", ""},
		{"relative-project", []string{"--project", "../project"}, "project", ""},
		{"absolute-project", []string{"--project", filepath.Join(root, "project")}, "project", ""},
		{"dot-relative-project", []string{".", "--project", "../project"}, "project", ""},
		{"dot-absolute-project", []string{".", "--project", filepath.Join(root, "project")}, "project", ""},
		{"nested-relative-project", []string{"nested", "--project", "../project"}, "project/nested", ""},
		{"nested-absolute-project", []string{"nested", "--project", filepath.Join(root, "project")}, "project/nested", ""},
		{"absolute-path", []string{filepath.Join(root, "absolute")}, "absolute", ""},
		{"absolute-over-project", []string{filepath.Join(root, "absolute"), "--project", "../project"}, "absolute", ""},
		{"absolute-over-missing-project", []string{filepath.Join(root, "absolute"), "--project", "../missing"}, "", "project_access_failed"},
		{"missing-project", []string{"--project", "../missing"}, "", "project_access_failed"},
		{"missing-path", []string{"missing", "--project", "../project"}, "", "publish_failed"},
		{"invalid-project", []string{"--project", "../invalid"}, "", "unsupported_schema_version"},
		{"visible-release", []string{"--project", "../project"}, "project", publish.CodeReleaseExists},
	}
	for _, c := range cases {
		for _, dryRun := range []bool{true, false} {
			for _, jsonOutput := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/dry=%t/json=%t", c.name, dryRun, jsonOutput), func(t *testing.T) {
					remote := &publicationRemote{packages: packages, uploads: map[string][]byte{}}
					if c.code == publish.CodeReleaseExists {
						remote.exists = true
					}
					builder := &recordPublication{builder: publish.NewBuilder("test")}
					app := newApplication(NewService(builder, remote), cli.UnavailableApplication{})
					args := append([]string{"publish"}, c.args...)
					if dryRun {
						args = append(args, "--dry-run")
					}
					if jsonOutput {
						args = append(args, "--json")
					}
					before := publicationInventory(t, root)
					var stdout, stderr bytes.Buffer
					exit := cli.New(&stdout, &stderr, app, cli.Build{Version: "test"}).Run(context.Background(), args)
					assertPublicationInventory(t, before, publicationInventory(t, root))
					if cwd, err := os.Getwd(); err != nil || cwd != caller {
						t.Fatalf("publication changed cwd: %q, %v", cwd, err)
					}
					if c.code != "" {
						if exit != cli.ExitOperational || stdout.Len() != 0 || stderr.Len() == 0 || remote.writeCalls() != 0 {
							t.Fatalf("refusal: exit=%d out=%s err=%s writes=%d", exit, &stdout, &stderr, remote.writeCalls())
						}
						if jsonOutput {
							var envelope struct {
								OK      bool
								Command string
								Error   struct{ Code string }
							}
							if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil || envelope.OK || envelope.Command != "publish" || envelope.Error.Code != c.code {
								t.Fatalf("refusal JSON: %s (%v)", &stderr, err)
							}
						}
						if c.want == "" {
							if builder.prepared.Manifest.Name != "" || remote.lookupCalls != 0 || remote.tagCalls != 0 {
								t.Fatalf("invalid selected target fell back to another package: %#v", builder.prepared)
							}
							return
						}
					} else if exit != cli.ExitSuccess || stderr.Len() != 0 {
						t.Fatalf("publish: exit=%d out=%s err=%s prepared=%s", exit, &stdout, &stderr, builder.prepared.Manifest.Name)
					}
					want := packages[c.want]
					assertPublicationPackage(t, builder.prepared, want)
					if remote.repository.FullName() != want.name || remote.tag != want.tag {
						t.Fatalf("remote selected %s@%s, want %s@%s", remote.repository.FullName(), remote.tag, want.name, want.tag)
					}
					if c.code != "" {
						return
					}
					if jsonOutput {
						var envelope struct {
							OK      bool
							Command string
							Result  Result
						}
						if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
							t.Fatalf("success JSON: %s (%v)", &stdout, err)
						}
						got := envelope.Result
						if !envelope.OK || envelope.Command != "publish" || got.DryRun != dryRun || got.Tag != want.tag || got.Commit != want.commit || got.ContentHash != builder.prepared.Assets.Evidence.ContentHash || len(got.Assets) != 3 {
							t.Fatalf("publication result: %#v", envelope)
						}
						if !dryRun && got.ReleaseURL != "https://github.com/"+want.name+"/releases/tag/"+want.tag {
							t.Fatalf("publication URL: %q", got.ReleaseURL)
						}
						if dryRun && got.ReleaseID != 0 || !dryRun && got.ReleaseID != 2 {
							t.Fatalf("publication release ID: %#v", got)
						}
					} else {
						message := fmt.Sprintf("Published immutable release %s with 3 assets.\nhttps://github.com/%s/releases/tag/%s\n", want.tag, want.name, want.tag)
						if dryRun {
							message = fmt.Sprintf("Release %s is publishable with 3 assets. Nothing was uploaded.\nRerun without --dry-run to upload it.\n", want.tag)
						}
						if stdout.String() != message {
							t.Fatalf("publication text = %q, want %q", stdout.String(), message)
						}
					}
					if dryRun {
						if remote.writeCalls() != 0 || len(remote.uploads) != 0 {
							t.Fatal("preview wrote to fake remote")
						}
					} else {
						if remote.createCalls != 1 || remote.uploadCalls != 3 || remote.publishCalls != 1 || remote.deleteCalls != 0 || remote.draft || remote.commit != want.commit {
							t.Fatalf("publication did not finish only the intended fake release: %#v", remote)
						}
						for _, asset := range []publish.Asset{builder.prepared.Assets.Archive, builder.prepared.Assets.Metadata, builder.prepared.Assets.Checksums} {
							if !bytes.Equal(remote.uploads[asset.Name], asset.Bytes) {
								t.Fatalf("uploaded %s differs from selected package", asset.Name)
							}
						}
					}
				})
			}
		}
	}
}

func TestPublishDryRunValidatesConsumerOSIndependentlyOfHost(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_AUTHOR_NAME", "Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "fixture@example.test")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture")
	t.Setenv("GIT_COMMITTER_EMAIL", "fixture@example.test")
	marker := filepath.Join(t.TempDir(), "hook-ran")
	t.Setenv("ACR_TEST_PUBLISH_HOOK_MARKER", marker)
	for _, target := range []string{"linux", "darwin", "windows, linux"} {
		t.Run(target, func(t *testing.T) {
			root := t.TempDir()
			const body = `schemaVersion: 2
name: example/unix-contract
version: 1.0.0
source:
  repository: https://github.com/example/unix-contract
os: [%s]
artifacts:
  hooks:
    - id: check
      event: session-start
      path: check.sh
`
			if err := os.WriteFile(filepath.Join(root, manifest.Filename), fmt.Appendf(nil, body, target), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "check.sh"), []byte("#!/bin/sh\nset -eu\nprintf ran > \"$ACR_TEST_PUBLISH_HOOK_MARKER\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			publicationGit(t, root, "init", "--template=", "-q")
			publicationGit(t, root, "add", ".")
			publicationGit(t, root, "-c", "commit.gpgsign=false", "commit", "-qm", "Create publication fixture")
			publicationGit(t, root, "-c", "tag.gpgsign=false", "tag", "v1.0.0")
			commit := publicationGit(t, root, "rev-parse", "HEAD")
			remote := &fakeReleases{tagCommit: commit, tagExists: true}
			result, err := NewService(publish.NewBuilder("test"), remote).Publish(context.Background(), root, true)
			if err != nil {
				t.Fatal(err)
			}
			if !result.DryRun || result.Commit != commit || len(result.Assets) != 3 || remote.writeCalls() != 0 {
				t.Fatalf("dry-run result = %#v, remote writes = %d", result, remote.writeCalls())
			}
			if _, err := os.Stat(marker); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("publish must not run hooks, stat execution marker: %v", err)
			}
		})
	}
}

type publicationPackage struct {
	name, version, tag, commit string
	files                      map[string]string
}

func newPublicationPackage(t *testing.T, root, name, version string) publicationPackage {
	t.Helper()
	p := publicationPackage{name: "example/" + name, version: version, tag: "v" + version}
	p.files = map[string]string{
		"agent-plugin.yaml": fmt.Sprintf("schemaVersion: 1\nname: %s\nversion: %s\nsource:\n  repository: https://github.com/%s\nartifacts:\n  rules:\n    - id: guidance\n      path: guidance.md\n      activation:\n        mode: always\n", p.name, version, p.name),
		"guidance.md":       "# Guidance for " + name + "\nPreserve this package's unique content.\n",
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range p.files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	publicationGit(t, root, "init", "--template=", "-q")
	// Each nested package is a separate valid tagged repository.
	if err := os.MkdirAll(filepath.Join(root, ".git/info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git/info/exclude"), []byte("nested/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	publicationGit(t, root, "add", "agent-plugin.yaml", "guidance.md")
	publicationGit(t, root, "-c", "commit.gpgsign=false", "commit", "-qm", "Create publication fixture")
	publicationGit(t, root, "-c", "tag.gpgsign=false", "tag", p.tag)
	p.commit = publicationGit(t, root, "rev-parse", "HEAD")
	return p
}

func publicationGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", root}, args...)...)
	body, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s (%v)", args, body, err)
	}
	return strings.TrimSpace(string(body))
}

type recordPublication struct {
	builder  *publish.Builder
	prepared publish.Prepared
}

func (record *recordPublication) Prepare(ctx context.Context, root string) (publish.Prepared, error) {
	prepared, err := record.builder.Prepare(ctx, root)
	record.prepared = prepared
	return prepared, err
}

// All valid fixture repositories have pushed tags in this fake remote. A wrong
// selection therefore reaches successful preparation/publication, exposing the
// wrong identity rather than failing for unrelated missing remote state.
type publicationRemote struct {
	fakeReleases
	packages    map[string]publicationPackage
	repository  dependency.Repository
	tag, commit string
	uploads     map[string][]byte
}

func (remote *publicationRemote) LookupRelease(ctx context.Context, repository dependency.Repository, tag string) (dependency.Release, bool, error) {
	remote.repository, remote.tag = repository, tag
	return remote.fakeReleases.LookupRelease(ctx, repository, tag)
}

func (remote *publicationRemote) TagCommit(_ context.Context, repository dependency.Repository, tag string) (string, bool, error) {
	remote.tagCalls++
	for _, p := range remote.packages {
		if repository.FullName() == p.name && tag == p.tag {
			return p.commit, true, nil
		}
	}
	return "", false, nil
}

func (remote *publicationRemote) CreateRelease(ctx context.Context, repository dependency.Repository, tag, commit string) (dependency.Release, error) {
	remote.repository, remote.tag, remote.commit = repository, tag, commit
	return remote.fakeReleases.CreateRelease(ctx, repository, tag, commit)
}

func (remote *publicationRemote) UploadAsset(ctx context.Context, repository dependency.Repository, id int64, name, contentType string, body []byte) (dependency.ReleaseAsset, []byte, error) {
	remote.uploads[name] = append([]byte(nil), body...)
	return remote.fakeReleases.UploadAsset(ctx, repository, id, name, contentType, body)
}

func (remote *publicationRemote) PublishRelease(ctx context.Context, repository dependency.Repository, id int64) (dependency.Release, error) {
	result, err := remote.fakeReleases.PublishRelease(ctx, repository, id)
	result.Tag, result.Target = remote.tag, remote.commit
	result.HTMLURL = "https://github.com/" + repository.FullName() + "/releases/tag/" + remote.tag
	return result, err
}

func assertPublicationPackage(t *testing.T, prepared publish.Prepared, want publicationPackage) {
	t.Helper()
	metadata := prepared.Assets.Evidence
	if prepared.Manifest.Name != want.name || metadata.Name != want.name || metadata.Version != want.version || metadata.Tag != want.tag || metadata.Commit != want.commit || metadata.Repository != "https://github.com/"+want.name || metadata.ContentHash == "" {
		t.Fatalf("prepared package %s@%s (%s), want %s@%s (%s)", metadata.Name, metadata.Tag, metadata.Commit, want.name, want.tag, want.commit)
	}
	var decoded publish.Metadata
	if err := json.Unmarshal(prepared.Assets.Metadata.Bytes, &decoded); err != nil || !reflect.DeepEqual(decoded, metadata) {
		t.Fatalf("prepared metadata differs: %v", err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(prepared.Assets.Archive.Bytes))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	archive := tar.NewReader(reader)
	got := map[string]string{}
	prefix := strings.TrimPrefix(want.name, "example/") + "-" + want.version + "/"
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(header.Name, prefix) || header.Mode != 0o644 {
			t.Fatalf("unexpected archive entry: %#v", header)
		}
		body, err := io.ReadAll(archive)
		if err != nil {
			t.Fatal(err)
		}
		got[strings.TrimPrefix(header.Name, prefix)] = string(body)
	}
	if !reflect.DeepEqual(got, want.files) {
		t.Fatalf("archive content = %#v, want %#v", got, want.files)
	}
}

type publicationFile struct {
	info fs.FileInfo
	body string
}

func publicationInventory(t *testing.T, root string) map[string]publicationFile {
	t.Helper()
	files := map[string]publicationFile{}
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		var body string
		if info.Mode()&os.ModeSymlink != 0 {
			body, err = os.Readlink(name)
		} else if !entry.IsDir() {
			var content []byte
			content, err = os.ReadFile(name)
			body = string(content)
		}
		if err != nil {
			return err
		}
		files[name] = publicationFile{info: info, body: body}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func assertPublicationInventory(t *testing.T, before, after map[string]publicationFile) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("publication changed path count: %d -> %d", len(before), len(after))
	}
	for name, a := range before {
		b, exists := after[name]
		if !exists || a.info.Mode() != b.info.Mode() || a.body != b.body || !os.SameFile(a.info, b.info) {
			t.Errorf("publication changed path, bytes, mode, link or inode: %s", name)
		}
	}
}

func isolateAuthorGit(t *testing.T, dir string) {
	t.Helper()
	// Git's repository-local overrides can redirect discovery, index or object
	// writes out of this fixture. Setenv restores each inherited value at cleanup.
	for _, key := range strings.Fields(publicationGit(t, dir, "rev-parse", "--local-env-vars")) {
		if _, set := os.LookupEnv(key); set {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Run author commands with a private working directory and executable search path.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "author-cli" {
		app := newApplication(NewService(publish.NewBuilder("test"), nil), skillquality.NewApplication(nil))
		os.Exit(cli.New(os.Stdout, os.Stderr, app, cli.Build{Version: "test"}).Run(context.Background(), os.Args[2:]))
	}
	os.Exit(m.Run())
}

func authorCLI(t *testing.T, dir string, env []string, args ...string) (int, string, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"author-cli"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), env...)
	var out, diag bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := cmd.Run(); err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); !ok {
			t.Fatal(err)
		}
	}
	return cmd.ProcessState.ExitCode(), out.String(), diag.String()
}

func TestAuthorRefusals(t *testing.T) {
	dir := t.TempDir()
	isolateAuthorGit(t, dir)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	run := func(args ...string) string {
		t.Helper()
		code, out, diag := authorCLI(t, dir, nil, args...)
		if code != 1 || out != "" {
			t.Fatalf("%v: %d %s %s", args, code, out, diag)
		}
		return diag
	}
	write := func(data string) {
		if err := os.WriteFile(filepath.Join(dir, "agent-plugin.yaml"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("name: [\nfoo: [\n")
	for _, tc := range []struct {
		args  []string
		parts []string
	}{
		{[]string{"validate", "agent-plugin.yaml", "--json"}, []string{`"code":"git_access_failed"`}},
		{[]string{"validate", "agent-plugin.yaml"}, []string{"package directory", "Nothing was written", "acr validate ."}},
		{[]string{"validate"}, []string{"line", "Fix", "acr validate ."}},
	} {
		got := run(tc.args...)
		for _, part := range tc.parts {
			if !strings.Contains(got, part) || strings.Contains(got, "persistent failures") {
				t.Errorf("%v: %s", tc.args, got)
			}
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "project/pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "project/pkg/agent-plugin.yaml"), []byte("name: [\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := run("validate", "project/pkg/agent-plugin.yaml"); !strings.Contains(got, "acr validate project/pkg --project "+dir+"\n") {
		t.Errorf("missing directory retry: %s", got)
	}
	if got := run("validate", "pkg", "--project", "project"); !strings.Contains(got, "project/pkg/agent-plugin.yaml") || !strings.Contains(got, "acr validate pkg --project "+filepath.Join(dir, "project")) {
		t.Errorf("wrong manifest or retry: %s", got)
	}
	const skills = "schemaVersion: 1\nname: example/alpha\nversion: 1.0.0\nsource: {repository: https://github.com/example/alpha}\nartifacts:\n  skills:\n"
	longPath := "skills/" + strings.Repeat("nested/", 18) + "deploy"
	write(skills + "    - {id: deploy, path: " + longPath + "}\n")
	gotSkill := run("validate")
	if strings.Contains(gotSkill, "remove") || strings.Contains(gotSkill, "[truncated]") {
		t.Errorf("unusable repair: %s", gotSkill)
	}
	for _, detail := range []string{"artifacts.skills[0].path", longPath + "/SKILL.md", "Nothing was written."} {
		if !strings.Contains(gotSkill, detail) {
			t.Errorf("missing %q in %s", detail, gotSkill)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "check"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "check/SKILL.md"), []byte("# Check\n"), 0600); err != nil {
		t.Fatal(err)
	}
	write(skills + "    - {id: check, path: check}\n    - {id: deploy, path: skills/deploy}\n")
	if got := run("validate"); !strings.Contains(got, "remove") || !strings.Contains(got, "skills/deploy/SKILL.md") {
		t.Errorf("missing alternative repair: %s", got)
	}
	content := "schemaVersion: 1\nname: example/alpha\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/alpha\nartifacts:\n  rules:\n"
	for i := 1; i <= 30; i++ {
		content += fmt.Sprintf("    - id: guide-%d\n      path: rules/guide-%d.md\n      activation:\n        mode: always\n", i, i)
	}
	write(content)
	if got := run("validate"); !strings.Contains(got, "30") || !strings.Contains(got, "guide-2.md") || strings.Contains(got, "guide-30.md") || !strings.Contains(got, "acr validate .") {
		t.Errorf("missing files: %s", got)
	}
	var response struct {
		Result struct {
			Issues []struct{ Field, Path string }
		}
	}
	if got := run("validate", "--json"); json.Unmarshal([]byte(got), &response) != nil || len(response.Result.Issues) != 30 || response.Result.Issues[29].Path != "rules/guide-30.md" || response.Result.Issues[29].Field != "artifacts.rules[29].path" {
		t.Errorf("issues: %.300s", got)
	}

	// An earlier, different failure still owns the top-level error.
	write(strings.Replace(content, "id: guide-1\n", "id: INVALID\n", 1))
	if got := run("validate"); !strings.Contains(got, "invalid_artifact_id") || !strings.Contains(got, "30") || !strings.Contains(got, "acr validate .") {
		t.Errorf("mixed text: %.400s", got)
	}

	// A refused text invocation must not expose a package value to application callers.
	result, err := newApplication(nil, nil).Execute(t.Context(), cli.Invocation{Command: cli.CommandValidate, ProjectDirectory: dir, Output: cli.OutputText})
	if err == nil || result.Value != nil {
		t.Errorf("text refusal returned %T, %v", result.Value, err)
	}
	var mixed struct {
		Error  struct{ Code, Field string }
		Result struct {
			Issues []struct{ Code, Field, Path, Message string }
		}
	}
	got := run("validate", "--json")
	if err := json.Unmarshal([]byte(got), &mixed); err != nil {
		t.Fatal(err)
	}
	if mixed.Error.Code != "invalid_artifact_id" || mixed.Error.Field != "artifacts.rules[0].id" || len(mixed.Result.Issues) != 31 {
		t.Fatalf("mixed declarations: %.400s", got)
	}
	if first, last := mixed.Result.Issues[0], mixed.Result.Issues[30]; first.Field != mixed.Error.Field || first.Code != mixed.Error.Code || first.Message == "" || last.Path != "rules/guide-30.md" || last.Code != "path_not_found" {
		t.Errorf("issues: first=%+v last=%+v", first, last)
	}
	write(content)
	if err := os.Mkdir(filepath.Join(dir, "rules"), 0755); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 30; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("rules/guide-%d.md", i)), []byte("Guide\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if got := run("publish", ".", "--project", ".", "--dry-run"); !strings.Contains(got, "acr validate . --project "+dir) || !strings.Contains(got, "acr publish . --project "+dir+" --dry-run") || !strings.Contains(got, "Nothing was uploaded") || strings.Contains(got, "fatal:") {
		t.Errorf("outside Git: %s", got)
	}
	write(skills + "    - {id: check, path: check}\n")
	publicationGit(t, dir, "init", "--quiet")
	publicationGit(t, dir, "add", "-f", "--", "check/SKILL.md")
	if err := os.Remove(filepath.Join(dir, "check/SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if got := run("validate"); strings.Count(got, "check/SKILL.md") != 1 || strings.Contains(got, "2 declared paths") {
		t.Errorf("duplicate missing entry point: %s", got)
	}
	if got := run("validate", "--json"); json.Unmarshal([]byte(got), &response) != nil || len(response.Result.Issues) != 2 || response.Result.Issues[0].Path != "check/SKILL.md" || response.Result.Issues[1].Path != "check/SKILL.md" {
		t.Errorf("lost validation issues: %s", got)
	}
	publicationGit(t, dir, "checkout", "--", "check/SKILL.md")
	write(skills + "    - {id: check, path: check}\n  rules:\n    - {id: guide, path: rules/guide-1.md, activation: {mode: always}}\n")
	if err := os.WriteFile(filepath.Join(dir, "check/helper.md"), []byte("helper"), 0600); err != nil {
		t.Fatal(err)
	}
	publicationGit(t, dir, "add", "-f", "--", "check/helper.md")
	if err := os.Remove(filepath.Join(dir, "check/helper.md")); err != nil {
		t.Fatal(err)
	}
	if got := run("validate"); !strings.Contains(got, "check/helper.md") || !strings.Contains(got, "stage") || strings.Contains(got, "remove the entry") {
		t.Errorf("misleading support file repair: %s", got)
	}
}

func TestValidateManifestThroughSymlinkParent(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "selected", "nested")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nested, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "selected", manifest.Filename), []byte("name: ["), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "selected", manifest.Filename), filepath.Join(dir, manifest.Filename)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "link") + "/../" + manifest.Filename
	var out, diag bytes.Buffer
	code := cli.New(&out, &diag, newApplication(nil, nil), cli.Build{Version: "test"}).Run(t.Context(), []string{"validate", path})
	if code != cli.ExitOperational || !strings.Contains(diag.String(), "package directory") || strings.Contains(diag.String(), "Run acr validate") {
		t.Fatalf("unsafe file-argument recovery: exit %d, %s", code, &diag)
	}
	diag.Reset()
	root := filepath.Join(dir, "link") + "/.."
	code = cli.New(&out, &diag, newApplication(nil, nil), cli.Build{Version: "test"}).Run(t.Context(), []string{"validate", root})
	if code != cli.ExitOperational || !strings.Contains(diag.String(), root+"/"+manifest.Filename) || strings.Contains(diag.String(), filepath.Join(dir, manifest.Filename)) {
		t.Fatalf("wrong YAML repair path: exit %d, %s", code, &diag)
	}
}

func TestAuthorRecoveryCommands(t *testing.T) {
	example, err := filepath.Abs("../../examples/minimal")
	if err != nil {
		t.Fatal(err)
	}
	shell, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "work")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	isolateAuthorGit(t, root)
	t.Setenv("GIT_CEILING_DIRECTORIES", root)
	project := alias + "/./author's project\t"
	target := "../package's files\nnext\x1b"
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(project, target), 0700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{project, filepath.Join(project, target)} {
		if err := os.WriteFile(filepath.Join(dir, "agent-plugin.yaml"), []byte("name: [\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	valid := target + "/valid"
	if err := os.CopyFS(filepath.Join(project, valid), os.DirFS(example)); err != nil {
		t.Fatal(err)
	}
	missing := target + "/missing"
	if err := os.CopyFS(filepath.Join(project, missing), os.DirFS(example)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(project, missing, "rules/project-guidance.md")); err != nil {
		t.Fatal(err)
	}
	complete := target + "/complete"
	if err := os.CopyFS(filepath.Join(project, complete), os.DirFS(filepath.Join(filepath.Dir(example), "complete"))); err != nil {
		t.Fatal(err)
	}
	general := target + "/general"
	if err := os.CopyFS(filepath.Join(project, general), os.DirFS(filepath.Join(project, complete))); err != nil {
		t.Fatal(err)
	}
	suite := filepath.Join(project, general, "checks/scenarios")
	if err := os.Rename(filepath.Join(suite, "skills/review-change/empty-slice"), filepath.Join(suite, "general")); err != nil {
		t.Fatal(err)
	}
	skills := project + "/lint fixtures"
	skill := "broken's skill"
	if err := os.MkdirAll(filepath.Join(skills, skill), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skills, skill, "SKILL.md"), []byte("# Missing frontmatter"), 0600); err != nil {
		t.Fatal(err)
	}
	empty := project + "/empty skill"
	if err := os.MkdirAll(empty, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(empty, "SKILL.md"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	prepared := fixturePrepared(t)
	client := dependency.NewGitHubClient(
		dependency.WithHTTPClient(&http.Client{Transport: rejectedDraftTransport{}}),
		dependency.WithTokenProvider(func(context.Context) string { return "fixture" }),
	)
	_, rejection := client.CreateRelease(t.Context(), dependency.Repository{Owner: "example", Name: "all-agents"}, prepared.Identity.Tag, prepared.Identity.Commit)
	remote := &fakeReleases{tagCommit: prepared.Identity.Commit, tagExists: true, createErr: rejection}
	preview := cli.ApplicationFunc(func(_ context.Context, in cli.Invocation) (cli.Result, error) { return eval.Execute(in) })
	app := newApplication(NewService(fakePreparer{prepared: prepared}, remote), skillquality.NewApplication(preview))
	// Each row names the diagnostic at the suggestion site, so reaching an earlier
	// refusal for the same command cannot accidentally satisfy the test.
	for _, tc := range []struct {
		diagnosis  string
		args, want []string
	}{
		{"YAML error in", []string{"validate", target, "--project", project}, nil},
		{"declares a missing path", []string{"validate", missing, "--project", project, "--json"}, nil},
		{"fix the suite", []string{"eval", valid, "--project", project, "--repeats", "4"}, nil},
		{"GitHub rejected draft", []string{"publish", target, "--project", project}, nil},
		{"GitHub rejected draft", []string{"publish", target, "--project", project, "--json"}, nil},
		{"Cannot read skills", []string{"lint", "--project", project, "--root", target, "--max-lines", "11"}, nil},
		{"correct the reported skill lint errors", []string{"lint", skill, "--project", skills, "--root", ".", "--max-lines", "11"}, nil},
		{"correct the reported skill lint errors", []string{"lint", "--project", skills}, nil},
		{"0 of 1 skills reviewed", []string{"review", "--runner", "claude", "--project", skills}, nil},
		{"address the reported skill review errors", []string{"review", "--runner", "claude", "--project", empty}, nil},
		{"This package has scenarios for", []string{"eval", complete, "--skill", "typo", "--project", project}, []string{"eval", complete, "--skill", "review-change", "--project", project}},
		{"has no scenarios", []string{"eval", general, "--skill", "review-change", "--project", project}, []string{"eval", general, "--project", project}},
		{"Preview all scenarios", []string{"eval", general, "--skill", "typo", "--project", project}, []string{"eval", general, "--project", project}},
		{"Cannot read skills", []string{"review", "--runner", "claude", "--project", project}, nil},
		{"For eval, use", []string{"eval", target, "--skill", "demo", "--runner", "claude", "--project", project, "--repeats", "3", "--json"}, []string{"eval", target, "--skill", "demo", "--runner", "claude-code", "--project", project, "--repeats", "3", "--json"}},
		{"To check this directory", []string{"publish", valid, "--project", project}, []string{"validate", valid, "--project", project}},
		{"preview publication with", []string{"publish", valid, "--project", project}, []string{"publish", valid, "--project", project, "--dry-run"}},
	} {
		t.Run(tc.args[0]+"/"+tc.diagnosis, func(t *testing.T) {
			runnerApp := app
			if tc.args[0] == "publish" && tc.args[1] == valid {
				runnerApp = newApplication(NewService(publish.NewBuilder("test"), nil), nil)
			}
			var stdout, stderr bytes.Buffer
			var code int
			if tc.args[0] == "review" {
				var out, diag string
				code, out, diag = authorCLI(t, alias, []string{"PATH=" + t.TempDir()}, tc.args...)
				stdout.WriteString(out)
				stderr.WriteString(diag)
			} else {
				code = cli.New(&stdout, &stderr, runnerApp, cli.Build{Version: "1.0.0"}).Run(t.Context(), tc.args)
			}
			if code == 0 {
				t.Fatalf("expected failure, got %s", stdout.String())
			}
			message := stderr.String()
			if slices.Contains(tc.args, "--json") {
				var env struct{ Error struct{ Message string } }
				if err := json.Unmarshal(stderr.Bytes(), &env); err != nil {
					t.Fatal(err)
				}
				message = env.Error.Message
			}
			_, after, found := strings.Cut(message, tc.diagnosis)
			if !found {
				t.Fatalf("missing diagnosis %q in %q", tc.diagnosis, message)
			}
			want := tc.want
			if want == nil {
				want = slices.Clone(tc.args)
				if want[0] == "review" {
					want[len(want)-1] = filepath.Clean(want[len(want)-1])
				}
			}
			_, cmd, found := strings.Cut(after, "acr "+want[0]+" ")
			if !found {
				t.Fatalf("missing retry in %q", message)
			}
			args, err := exec.Command(shell, "-c", `capture() { printf '%s\0' "$@"; exit; }; capture `+cmd).Output()
			if err != nil {
				t.Fatalf("parse %q: %v", cmd, err)
			}
			got := strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00")
			if !slices.Equal(got, want[1:]) {
				t.Errorf("shell parsed %q, want %q", got, want[1:])
			}
		})
	}
}
