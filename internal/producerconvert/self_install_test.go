package producerconvert

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const (
	legacySelfInstall = "tessl install legacy/orbit"
	acrSelfInstall    = "acr install github:new-owner/new-repo"
	installHeading    = "## Installation\n\n"
	installFence      = "```\n" + legacySelfInstall + "\n```\n"
)

func selfInstallFixture(t *testing.T, selected string) (string, Options) {
	t.Helper()
	root := t.TempDir()
	producerGit(t, root, "init", "-q")
	producerGit(t, root, "remote", "add", "origin", "https://github.com/remote/decoy.git")
	packageRoot := filepath.Join(root, selected)
	put(t, packageRoot, ".tessl-plugin/plugin.json", `{"name":"legacy/orbit","version":"1.2.3","repository":"https://github.com/legacy/orbit","skills":["skills/check"]}`, 0o644)
	put(t, packageRoot, "skills/check/SKILL.md", "# Check\n", 0o644)
	return root, Options{PackageRoot: packageRoot, Repository: "https://github.com/new-owner/new-repo.git"}
}

func TestSelfInstallRequiresExactMappedDestination(t *testing.T) {
	const repo = "https://github.com/new-owner/new-repo"
	for _, tc := range []struct{ repository, mappedName, mappedRepo string }{
		{"", "new-owner/new-repo", repo},
		{repo, "other-owner/new-repo", repo},
		{repo, "new-owner/new-repo", "https://github.com/other-owner/new-repo"},
		{repo + "#skill", "new-owner/new-repo#skill", repo + "#skill"},
	} {
		mapped := manifest.Manifest{Name: tc.mappedName, Source: manifest.Source{Repository: tc.mappedRepo, TesslIdentity: "legacy/orbit"}}
		if got := bindSelfInstall(tc.repository, mapped); got != (instructionReplacement{}) {
			t.Errorf("repository %q with mapped identity %+v authorized %+v", tc.repository, mapped, got)
		}
	}
}

func TestReadmeSelfInstallPreservesBytesAndRequestsLatest(t *testing.T) {
	for _, tc := range []struct{ name, eol, fence, version string }{
		{"unlabelled LF", "\n", "```", "1.2.4"},
		{"sh CRLF", "\r\n", "~~~sh", "5.6.7"},
		{"shell LF", "\n", "~~~shell", ""},
		{"bash CRLF", "\r\n", "```bash", "8.9.10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := selfInstallFixture(t, ".")
			opts.PackageVersion = tc.version
			const badge = "[![release](badge.svg)](https://github.com/badge/decoy)\n"
			body := "# Orbit\n\n" + badge + "\n" + installHeading + "   " + tc.fence + "  \n  " + legacySelfInstall + " \t\n   " + tc.fence[:3] + " \n\n## Usage\n\nCafé — retained."
			body = strings.ReplaceAll(body, "\n", tc.eol)
			want := strings.Replace(body, legacySelfInstall, acrSelfInstall, 1)
			put(t, root, "README.md", body, 0o640)
			before := treeAt(t, root)
			opts.DryRun = true
			preview, err := Convert(opts)
			if err != nil || preview.Wrote || !reflect.DeepEqual(before, treeAt(t, root)) {
				t.Fatalf("preview changed the checkout or failed: %+v, %v", preview, err)
			}
			opts.DryRun = false
			applied, err := Convert(opts)
			if err != nil || !applied.Wrote || applied.Package != "new-owner/new-repo" || !reflect.DeepEqual(preview.Changes, applied.Changes) {
				t.Fatalf("apply disagreed with preview: %+v, %v", applied, err)
			}
			index := slices.IndexFunc(applied.Changes, func(change Change) bool { return change.Path == "README.md" })
			if index < 0 {
				t.Fatal("missing README change")
			}
			change := applied.Changes[index]
			if change.Operation != "modify" || change.Before != body || change.After != want || change.BeforeMode != 0o640 || change.AfterMode != 0o640 {
				t.Fatalf("unexpected README change: %+v", change)
			}
			after := treeAt(t, root)["README.md"]
			if string(after.Content) != want || after.Mode != 0o640 {
				t.Fatalf("applied README = %q (mode %#o), want %q (mode 0640)", after.Content, after.Mode, want)
			}
			var args []string
			for line := range strings.SplitSeq(string(after.Content), tc.eol) {
				if strings.HasPrefix(strings.TrimSpace(line), "acr install ") {
					args = strings.Fields(line)
					break
				}
			}
			if len(args) != 3 || args[0] != "acr" {
				t.Fatalf("unexpected install command: %v", args)
			}
			var parsed cli.Invocation
			runner := cli.New(io.Discard, io.Discard, cli.ApplicationFunc(func(_ context.Context, invocation cli.Invocation) (cli.Result, error) {
				parsed = invocation
				return cli.Result{}, nil
			}), cli.Build{})
			if code := runner.Run(t.Context(), append(args[1:], "--project", root)); code != cli.ExitSuccess || parsed.Source != "github:new-owner/new-repo" || parsed.RequestedVersion != "latest" {
				t.Fatalf("install parsed as %q @ %q (exit %d)", parsed.Source, parsed.RequestedVersion, code)
			}
		})
	}
}

func TestReadmeSelfInstallRefusalBoundaries(t *testing.T) {
	fenced := func(command string) string { return installHeading + "```sh\n" + command + "\n```\n" }
	for _, tc := range []struct {
		name, body string
		line       int
	}{
		{"foreign", fenced("tessl install other/orbit"), 4},
		{"destination only", fenced("tessl install new-owner/new-repo"), 4},
		{"version", fenced(legacySelfInstall + "@1.2.3"), 4},
		{"explicit latest", fenced(legacySelfInstall + "@latest"), 4},
		{"flag", fenced(legacySelfInstall + " --flag"), 4},
		{"another operand", fenced(legacySelfInstall + " other/orbit"), 4},
		{"wrapper", fenced("env " + legacySelfInstall), 4},
		{"redirect", fenced(legacySelfInstall + " >log"), 4},
		{"two commands", fenced(legacySelfInstall + "\ntrue"), 4},
		{"unclosed", installHeading + "```sh\n" + legacySelfInstall + "\n", 4},
		{"quoted fence", installHeading + "> ```\n> " + legacySelfInstall + "\n> ```\n", 4},
		{"list fence", installHeading + "- ```\n  " + legacySelfInstall + "\n  ```\n", 4},
		{"text fence", installHeading + "```text\n" + legacySelfInstall + "\n```\n", 4},
		{"shell info suffix", installHeading + "```sh extra\n" + legacySelfInstall + "\n```\n", 4},
		{"outside installation", "## Usage\n\n" + installFence, 4},
		{"subheading", installHeading + "### Advanced\n\n" + installFence, 6},
		{"empty heading ends section", installHeading + "##\n\n" + installFence, 6},
		{"root HTML container", installHeading + "<div>Example only</div>\n\n" + installFence, 6},
		{"root HTML comment with heading", installHeading + "<!--\n## Installation\n-->\n\n" + installFence, 8},
		{"root paragraph", installHeading + "Example only.\n\n" + installFence, 6},
		{"quoted heading", "> ## Installation\n\n" + installFence, 4},
		{"overwrite prose", installHeading + "Edits are overwritten by `" + legacySelfInstall + "`.\n", 3},
		{"foreign beside eligible", installHeading + installFence + "\n```\ntessl install other/orbit\n```\n", 8},
		{"same command in second fence", installHeading + installFence + "\n" + installFence, 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := selfInstallFixture(t, ".")
			put(t, root, "README.md", tc.body, 0o644)
			assertSelfInstallRefused(t, root, opts, "README.md", tc.line)
		})
	}
}

func TestReadmeSelfInstallDoesNotExtendToOtherFiles(t *testing.T) {
	for _, tc := range []struct {
		name, selected, path, body string
		mode                       os.FileMode
		lines                      []int
	}{
		{"non-root", ".", "docs/README.md", installHeading + installFence, 0o644, []int{4}},
		{"nested producer", "nested", "nested/README.md", installHeading + installFence, 0o644, []int{4}},
		{"executable", ".", "README.md", installHeading + installFence, 0o755, []int{4}},
		{"recovery", ".", "scripts/check.py", "raise FileNotFoundError('Try " + legacySelfInstall + " to recover')\n", 0o644, []int{1}},
		{"changelog", ".", "CHANGELOG.md", "## Unreleased\n\n" + installFence + "\n## 1.2.3 — 2026-01-02\n\nUsed `tessl plugin lint` in that release.\n\n" + installFence, 0o644, []int{4, 9, 12}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := selfInstallFixture(t, tc.selected)
			put(t, root, tc.path, tc.body, tc.mode)
			assertSelfInstallRefused(t, root, opts, tc.path, tc.lines...)
		})
	}
}

func assertSelfInstallRefused(t *testing.T, root string, opts Options, name string, lines ...int) {
	t.Helper()
	before := treeAt(t, root)
	var preview []Blocker
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || report.Wrote || !reflect.DeepEqual(before, treeAt(t, root)) {
			t.Fatalf("dry=%v failed to refuse atomically: %+v, %v", dry, report, err)
		}
		if len(report.Blockers) != 1 || report.Blockers[0].Path != name || !slices.Equal(report.Blockers[0].Lines, lines) ||
			!strings.Contains(report.Blockers[0].Reason, "Tessl install leaves source identity, version selection and materialization unresolved") {
			t.Fatalf("dry=%v blockers = %+v, want unresolved install at %s lines %v", dry, report.Blockers, name, lines)
		}
		if dry {
			preview = report.Blockers
		} else if !reflect.DeepEqual(preview, report.Blockers) {
			t.Fatalf("apply blockers %+v differ from preview %+v", report.Blockers, preview)
		}
	}
}

func TestReadmeSelfInstallRefusesSymlink(t *testing.T) {
	root, opts := selfInstallFixture(t, ".")
	put(t, root, "install.md", installHeading+installFence, 0o644)
	if err := os.Symlink("install.md", filepath.Join(root, "README.md")); err != nil {
		t.Fatal(err)
	}
	before := treeAt(t, root)
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "unsafe_path" || refusal.Path != "README.md" || report.Wrote || !reflect.DeepEqual(before, treeAt(t, root)) {
			t.Fatalf("dry=%v failed to refuse symlink atomically: %+v, %v", dry, report, err)
		}
	}
}
