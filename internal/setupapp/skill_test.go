package setupapp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

const (
	testSkill     = "---\nname: acr\ndescription: Test.\nmetadata:\n  generated-by: acr\n---\n\n# ACR\n"
	testReference = "# Reference\n"
)

// Skill diagnostics report the physical configuration directory.
func skillTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// skillProject makes dir the working directory, with an isolated HOME.
func skillProject(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Chdir(dir)
}

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runSkill(t *testing.T, subcommand string, agents ...string) (cli.Result, error) {
	t.Helper()
	invocation := cli.Invocation{Command: cli.CommandSkill, Subcommand: subcommand, SkillProject: true, Agents: agents}
	return RunSkill(context.Background(), invocation, machineWith("codex"), "1.0.0", nil)
}

func skillItems(t *testing.T, result cli.Result) []skillItem {
	t.Helper()
	value, ok := result.Value.(map[string]any)
	if !ok {
		t.Fatalf("result has no value: %+v", result)
	}
	items, _ := value["agents"].([]skillItem)
	return items
}

// openSkillRoot installs the test skill at acr under a fresh directory.
func openSkillRoot(t *testing.T) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	plan := plannedSkill(t, root, "setup", testSkill)
	if err := plan.apply(t.Context(), testSkill, testReference); err != nil {
		t.Fatal(err)
	}
	return root
}

func plannedSkill(t *testing.T, root *os.Root, cmd, markdown string) *skillPlan {
	t.Helper()
	p := &skillPlan{base: root.Name(), path: "acr"}
	if err := p.inspect(t.Context(), cli.Invocation{Subcommand: cmd, SkillForce: true}, markdown, testReference); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertNoStaging(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".acr-") {
			t.Fatalf("staging directory %s left behind", entry.Name())
		}
	}
}

func TestSkillProjectUsesNestedProject(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repository := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", repository).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	nested := filepath.Join(repository, "packages", "demo")
	writeTestFile(t, filepath.Join(repository, "agents.yaml"), "schemaVersion: 2\nagents: [codex]\n")
	writeTestFile(t, filepath.Join(nested, "agents.yaml"), "schemaVersion: 2\nagents: [cursor]\n")
	skillProject(t, nested)

	result, err := runSkill(t, "setup")
	if err != nil {
		t.Fatal(err)
	}
	physical, err := filepath.EvalSymlinks(nested)
	if err != nil {
		t.Fatal(err)
	}
	got := skillItems(t, result)
	if len(got) != 1 || got[0].Agent != "cursor" || got[0].Status != "installed" {
		t.Fatalf("setup selected %+v, want the nested project's cursor", got)
	}
	if want, _ := filepath.EvalSymlinks(filepath.Dir(got[0].Path)); want != filepath.Join(physical, ".cursor", "skills") {
		t.Fatalf("setup wrote %s, want under %s", got[0].Path, physical)
	}
	if _, err := os.Lstat(filepath.Join(repository, ".cursor")); !os.IsNotExist(err) {
		t.Fatalf("setup wrote to the enclosing project: %v", err)
	}
}

func TestSkillProjectRefusesSymlinkedAgentsFile(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	if _, err := runSkill(t, "setup", "codex"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(project, "real.yaml"), "schemaVersion: 2\nagents: [cursor]\n")
	if err := os.Symlink("real.yaml", filepath.Join(project, "agents.yaml")); err != nil {
		t.Fatal(err)
	}

	if _, err := runSkill(t, "remove"); err == nil || !strings.Contains(err.Error(), "agents.yaml") {
		t.Fatalf("remove with a symlinked agents.yaml: err=%v, want a refusal", err)
	}
	if _, err := os.Stat(filepath.Join(project, ".codex", "skills", "acr", "SKILL.md")); err != nil {
		t.Fatalf("remove deleted the codex copy: %v", err)
	}
}

func TestSkillProjectReportsPermissionDeniedThroughAgentLink(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix directory permissions enforced for the test user")
	}
	project := t.TempDir()
	skillProject(t, project)
	target := filepath.Join(project, "private")
	if err := os.Mkdir(target, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(target, 0o700); err != nil {
			t.Error(err)
		}
	})
	if err := os.Symlink("private", filepath.Join(project, ".codex")); err != nil {
		t.Fatal(err)
	}

	_, err := runSkill(t, "status", "codex")
	if !errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "replace the symlink") {
		t.Fatalf("status through an inaccessible directory: %v, want the permission error", err)
	}
}

func TestSkillLifecycleWithNonUTF8Directory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires byte-oriented filenames")
	}
	project := t.TempDir()
	skillProject(t, project)
	if _, err := runSkill(t, "setup", "codex"); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(project, ".codex", "skills", "acr")
	if err := os.Mkdir(filepath.Join(skill, "extra-\xff"), 0o755); errors.Is(err, syscall.EILSEQ) {
		t.Skipf("filesystem rejects non-UTF-8 filenames: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}

	for _, step := range []struct{ command, status string }{
		{"status", "current"},
		{"remove", "removed"},
		{"status", "foreign"},
	} {
		result, err := runSkill(t, step.command, "codex")
		if err != nil {
			t.Errorf("%s: %v", step.command, err)
			continue
		}
		if items := skillItems(t, result); len(items) != 1 || items[0].Status != step.status {
			t.Errorf("%s: items=%+v, want %s", step.command, items, step.status)
		}
	}
}

func TestSkillReportsEarlierAgentsOnFailure(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	writeTestFile(t, filepath.Join(project, ".cursor"), "not a directory")

	result, err := runSkill(t, "setup", "claude-code", "cursor")
	if err == nil {
		t.Fatal("setup succeeded although cursor's directory is a file")
	}
	want := []skillItem{
		{Agent: "claude-code", Path: filepath.Join(project, ".claude", "skills", "acr"), Status: "installed"},
		{Agent: "cursor", Path: filepath.Join(project, ".cursor", "skills", "acr"), Status: "failed"},
	}
	if got := skillItems(t, result); !slices.EqualFunc(got, want, func(a, b skillItem) bool { return a.Agent == b.Agent && a.Path == b.Path && a.Status == b.Status }) {
		t.Fatalf("items = %+v, want %+v", got, want)
	}
	if !strings.Contains(result.Message, "claude-code: installed") {
		t.Fatalf("message omits the earlier install: %q", result.Message)
	}

	host := machineWith()
	host.Home = t.TempDir()
	writeTestFile(t, filepath.Join(host.Home, "blocked"), "file")
	t.Setenv("CODEX_HOME", filepath.Join(host.Home, "blocked"))
	in := cli.Invocation{Subcommand: "setup", Agents: []string{"claude-code", "codex"}}
	result, err = RunSkill(t.Context(), in, host, "1", nil)
	items := skillItems(t, result)
	if err == nil || len(items) != 2 || items[0].Status != "installed" || items[1].Status != "failed" {
		t.Fatalf("personal setup: %+v, %v", items, err)
	}
	if data, err := os.ReadFile(filepath.Join(items[0].Path, "SKILL.md")); err != nil || string(data) != cli.BundledSkill("1") {
		t.Fatalf("earlier skill: %q, %v", data, err)
	}
}

func TestSkillForceRefusesFile(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	path := filepath.Join(project, ".cursor", "skills", "acr")
	writeTestFile(t, path, "personal notes")

	invocation := cli.Invocation{Command: cli.CommandSkill, Subcommand: "setup", SkillProject: true, SkillForce: true, Agents: []string{"cursor"}}
	result, err := RunSkill(context.Background(), invocation, machineWith(), "1.0.0", nil)
	var conflict *cli.Error
	if !errors.As(err, &conflict) || conflict.Code != "skill_conflict" {
		t.Fatalf("expected skill conflict, got %v", err)
	}
	if got := skillItems(t, result); result.ExitCode != cli.ExitConflict || len(got) != 1 || got[0].Status != "foreign" {
		t.Fatalf("setup --force over a file: exit=%d items=%+v", result.ExitCode, got)
	}
	if body, err := os.ReadFile(path); err != nil || string(body) != "personal notes" {
		t.Fatalf("file replaced: %q, %v", body, err)
	}
}

func TestSkillLifecycleFollowsUserAgentRoot(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	host := machineWith("claude")
	host.Home = t.TempDir()
	target := t.TempDir()
	link := filepath.Join(host.Home, ".claude")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(target, "skills", "acr")
	for _, step := range []struct{ command, status string }{
		{"setup", "installed"},
		{"status", "current"},
		{"remove", "removed"},
		{"status", "missing"},
	} {
		invocation := cli.Invocation{Command: cli.CommandSkill, Subcommand: step.command, Agents: []string{"claude-code"}}
		result, err := RunSkill(context.Background(), invocation, host, "1.0.0", nil)
		if err != nil {
			t.Fatalf("%s: %v", step.command, err)
		}
		if got := skillItems(t, result); len(got) != 1 || got[0].Status != step.status {
			t.Fatalf("%s: items=%+v, want %s", step.command, got, step.status)
		}
		if step.command == "setup" {
			if body, err := os.ReadFile(filepath.Join(skill, "SKILL.md")); err != nil || string(body) != cli.BundledSkill("1.0.0") {
				t.Fatalf("read installed skill in link target: %v, bundled content matched=%t", err, string(body) == cli.BundledSkill("1.0.0"))
			}
		}
	}
	if _, err := os.Lstat(skill); !os.IsNotExist(err) {
		t.Fatalf("skill directory after remove: %v, want absent", err)
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Fatalf("agent root link after remove: %q, %v, want %q", got, err, target)
	}
}

func TestSkillLifecycleRefusesLinksBelowAgentRoot(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	for _, relative := range []string{"skills", "skills/acr", "skills/acr/SKILL.md"} {
		t.Run(relative, func(t *testing.T) {
			for _, command := range []string{"setup", "status", "remove"} {
				t.Run(command, func(t *testing.T) {
					host := machineWith("claude")
					host.Home = skillTempDir(t)
					link := filepath.Join(host.Home, ".claude", relative)
					if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
						t.Fatal(err)
					}
					target := t.TempDir()
					if err := os.Symlink(target, link); err != nil {
						t.Fatal(err)
					}
					args := []string{"skill", command, "--agent", "claude-code"}
					if command == "setup" {
						args = append(args, "--force", "--agent", "cursor")
					}
					var stderr strings.Builder
					app := cli.ApplicationFunc(func(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
						return RunSkill(ctx, invocation, host, "1.0.0", nil)
					})
					exit := cli.New(io.Discard, &stderr, app, cli.Build{Version: "1.0.0"}).Run(context.Background(), args)
					advice := stderr.String()
					wantExit := cli.ExitOperational
					clue := "select a skill location"
					if command == "setup" && relative == "skills/acr/SKILL.md" {
						wantExit = cli.ExitConflict
						clue = "Resolve the conflict"
						if _, err := os.Stat(filepath.Join(host.Home, ".cursor/skills/acr/SKILL.md")); err != nil {
							t.Fatal(err)
						}
					}
					if exit != wantExit || !strings.Contains(advice, link) ||
						!strings.Contains(advice, clue) || strings.Contains(advice, "retry the command") {
						t.Errorf("%s: exit=%d, stderr=%q, want a refusal naming %s and how to repair it", command, exit, advice, link)
					}
					if got, err := os.Readlink(link); err != nil || got != target {
						t.Errorf("%s changed the symlink: target=%q, err=%v", command, got, err)
					}
				})
			}
		})
	}
}

// A replacement that arrives after inspection must stay untouched.
func TestSkillKeepsConcurrentReplacement(t *testing.T) {
	for _, operation := range []string{"remove", "replace"} {
		t.Run(operation, func(t *testing.T) {
			root := openSkillRoot(t)
			cmd := "setup"
			if operation == "remove" {
				cmd = "remove"
			}
			plan := plannedSkill(t, root, cmd, testSkill+"new")
			// Another process swaps in a foreign copy after "current" was inspected.
			if err := root.RemoveAll("acr"); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(root.Name(), "acr", "SKILL.md"), "# Personal\n")

			err := plan.apply(t.Context(), testSkill+"new", testReference)
			if err == nil {
				t.Fatal("the replaced copy was accepted")
			}
			if body, err := root.ReadFile("acr/SKILL.md"); err != nil || string(body) != "# Personal\n" {
				t.Fatalf("foreign copy changed: %q, %v", body, err)
			}
			assertNoStaging(t, root.Name())
		})
	}
}

func TestSkillRemoveKeepsInstallOnReferenceFailure(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	if _, err := runSkill(t, "setup", "cursor"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(project, ".cursor", "skills", "acr")
	references := filepath.Join(path, "references")
	if err := os.Chmod(references, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(references, 0o755); err != nil {
			t.Error(err)
		}
	})

	_, err := runSkill(t, "remove", "cursor")
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "cli.md") {
		t.Fatalf("remove: err=%v, want a permission error naming the reference", err)
	}
	assertNoStaging(t, filepath.Dir(path))
	result, err := runSkill(t, "status", "cursor")
	if err != nil {
		t.Fatal(err)
	}
	if got := skillItems(t, result); len(got) != 1 || got[0].Status != "current" {
		t.Fatalf("status after failed remove = %+v, want current", got)
	}
}

func TestSkillReplaceKeepsOriginalOnReferenceFailure(t *testing.T) {
	root := openSkillRoot(t)
	references := filepath.Join(root.Name(), "acr", "references")
	if err := os.Chmod(references, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(references, 0o755); err != nil {
			t.Error(err)
		}
	})
	plan := skillPlan{base: root.Name(), path: "acr"}
	if err := plan.inspect(t.Context(), cli.Invocation{Subcommand: "setup"}, testSkill+"new", testReference+"new"); err != nil {
		t.Fatal(err)
	}
	err := plan.apply(t.Context(), testSkill+"new", testReference+"new")
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("replace: err=%v, want permission error", err)
	}
	assertNoStaging(t, root.Name())
	if status := plannedSkill(t, root, "status", testSkill).status; status != "current" {
		t.Fatalf("replacement status = %q", status)
	}
}

func TestSkillPreviewUsesRecordedHashes(t *testing.T) {
	root := openSkillRoot(t)
	writeTestFile(t, filepath.Join(root.Name(), "acr", "notes.md"), "my notes")
	plan := plannedSkill(t, root, "setup", testSkill+"updated")
	want := []skillFile{{Path: skillReceipt, Action: "replace", Owned: true}, {Path: "SKILL.md", Action: "replace", Owned: true}, {Path: "notes.md", Action: "keep"}}
	if !slices.Equal(plan.files, want) {
		t.Fatalf("upgrade preview = %+v", plan.files)
	}
	if err := plan.apply(t.Context(), testSkill+"updated", testReference); err != nil {
		t.Fatal(err)
	}
	remove := plannedSkill(t, root, "remove", testSkill+"updated")
	if err := remove.apply(t.Context(), testSkill+"updated", testReference); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Stat("acr/SKILL.md"); !os.IsNotExist(err) {
		t.Fatalf("updated hash did not authorize removal: %v", err)
	}
	if body, err := root.ReadFile("acr/notes.md"); err != nil || string(body) != "my notes" {
		t.Fatalf("notes after removal = %q, %v", body, err)
	}
}

func TestSkillRetryAfterPublishingBeforeReceipt(t *testing.T) {
	for _, interrupted := range []string{"after reference", "after both files"} {
		t.Run(interrupted, func(t *testing.T) {
			root := openSkillRoot(t)
			// Simulate a kill while the receipt still describes the old bundle.
			writeTestFile(t, filepath.Join(root.Name(), "acr/references/cli.md"), testReference+"v2")
			if interrupted == "after both files" {
				writeTestFile(t, filepath.Join(root.Name(), "acr/SKILL.md"), testSkill+"v2")
			}
			run := func(command, version string) {
				t.Helper()
				markdown, reference := testSkill+version, testReference+version
				plan := skillPlan{base: root.Name(), path: "acr"}
				if err := plan.inspect(t.Context(), cli.Invocation{Subcommand: command}, markdown, reference); err != nil {
					t.Fatal(err)
				}
				if plan.changes() {
					if err := plan.apply(t.Context(), markdown, reference); err != nil {
						t.Fatal(err)
					}
				}
			}
			run("setup", "v2")
			run("setup", "v3")
			for name, want := range map[string]string{"acr/SKILL.md": testSkill + "v3", "acr/references/cli.md": testReference + "v3"} {
				if got, err := root.ReadFile(name); err != nil || string(got) != want {
					t.Errorf("upgrade left %s at %q: %v", name, got, err)
				}
			}
			run("remove", "v3")
			for _, name := range []string{"acr/SKILL.md", "acr/references/cli.md"} {
				if _, err := root.Stat(name); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s after removal: %v", name, err)
				}
			}
		})
	}
}

func TestSkillConflictAllowsOtherAgent(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	dir := filepath.Join(project, ".claude", "skills", "acr")
	writeTestFile(t, filepath.Join(dir, skillReceipt), "my file")
	inv := cli.Invocation{Subcommand: "setup", Agents: []string{"claude-code", "cursor"}, SkillForce: true, SkillProject: true}
	result, err := RunSkill(t.Context(), inv, machineWith(), "1.0", nil)
	if result.ExitCode != cli.ExitConflict || err == nil || !strings.Contains(skillItems(t, result)[0].Remedy, "acr skill setup --project --agent claude-code") {
		t.Fatalf("conflict result %+v, %v", result, err)
	}
	if body, err := os.ReadFile(filepath.Join(project, ".cursor", "skills", "acr", "SKILL.md")); err != nil || string(body) != cli.BundledSkill("1.0") || strings.Contains(result.Message, "Nothing was written") {
		t.Fatalf("safe install: %v; %s", err, result.Message)
	}
	if body, err := os.ReadFile(filepath.Join(dir, skillReceipt)); err != nil || string(body) != "my file" {
		t.Fatalf("receipt collision: %q, %v", body, err)
	}
}

func TestSkillSetupAdoptsLegacyCopy(t *testing.T) {
	release, err := os.ReadFile("testdata/skill-v0.23.0.md")
	if err != nil {
		t.Fatal(err)
	}
	for name, markdown := range map[string]string{"released": string(release), "go install": strings.Replace(string(release), `"0.23.0"`, `"v0.23.0"`, 1)} {
		t.Run(name, func(t *testing.T) {
			project := t.TempDir()
			skillProject(t, project)
			dir := filepath.Join(project, ".cursor", "skills", "acr")
			writeTestFile(t, filepath.Join(dir, "SKILL.md"), markdown)
			writeTestFile(t, filepath.Join(dir, "references/cli.md"), "# My reference")
			result, err := runSkill(t, "setup", "cursor")
			if err != nil || !strings.Contains(result.Message, "replaced SKILL.md") {
				t.Fatalf("legacy setup: %s, %v", result.Message, err)
			}
			if body, err := os.ReadFile(filepath.Join(dir, "SKILL.md")); err != nil || string(body) != cli.BundledSkill("1.0.0") {
				t.Fatalf("legacy skill was not upgraded: %v", err)
			}
			if _, err := runSkill(t, "remove", "cursor"); err != nil {
				t.Fatal(err)
			}
			if body, err := os.ReadFile(filepath.Join(dir, "references/cli.md")); err != nil || string(body) != "# My reference" {
				t.Fatalf("edited reference: %q, %v", body, err)
			}
		})
	}
}

func TestSkillKeepsUnrecordedVersionEdit(t *testing.T) {
	skillProject(t, t.TempDir())
	entry := ".cursor/skills/acr/SKILL.md"
	edited := cli.BundledSkill("0.9.0")
	writeTestFile(t, entry, edited)
	for _, command := range []string{"remove", "setup", "remove"} {
		result, err := runSkill(t, command, "cursor")
		if err != nil || !strings.Contains(result.Message, "kept (user files) SKILL.md") {
			t.Fatalf("%s: %s, %v", command, result.Message, err)
		}
		if body, err := os.ReadFile(entry); err != nil || string(body) != edited {
			t.Fatalf("%s lost an unrecorded version edit: %v", command, err)
		}
	}
}

func TestSkillPreservesExistingDirectories(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	path := filepath.Join(project, ".claude", "skills", "acr", "references")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	inv := cli.Invocation{Subcommand: "setup", Agents: []string{"claude-code"}, SkillForce: true, SkillProject: true}
	if _, err := RunSkill(t.Context(), inv, machineWith(), "1", nil); err != nil {
		t.Fatal(err)
	}
	inv.Subcommand, inv.DryRun = "remove", true
	result, err := RunSkill(t.Context(), inv, machineWith(), "1", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"./", "references/"} {
		if !slices.Contains(skillItems(t, result)[0].Files, skillFile{Path: dir, Action: "keep"}) {
			t.Errorf("preview omits retained directory %s: %s", dir, result.Message)
		}
	}
	if _, err := runSkill(t, "remove", "claude-code"); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) || after.Mode() != before.Mode() {
		t.Fatalf("original directory lost: %v", err)
	}
}

func TestSkillPreviewWithOnlyPersonalNotes(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	dir := filepath.Join(project, ".cursor", "skills", "acr")
	writeTestFile(t, filepath.Join(dir, "notes.md"), "personal")
	inv := cli.Invocation{Subcommand: "setup", Agents: []string{"cursor"}, SkillProject: true, DryRun: true}
	result, err := RunSkill(t.Context(), inv, machineWith(), "1", nil)
	if err != nil || strings.Contains(result.Message, "replace") || !strings.Contains(result.Message, "Would write") || !strings.Contains(result.Message, "notes.md") {
		t.Fatalf("preview: %s, %v", result.Message, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("preview changed skill: %v", err)
	}
	inv.DryRun = false
	applied, err := RunSkill(t.Context(), inv, machineWith(), "1", nil)
	if err != nil || !slices.Equal(skillItems(t, result)[0].Files, skillItems(t, applied)[0].Files) {
		t.Fatalf("apply: %s, %v", applied.Message, err)
	}
}

func TestSkillRemovalChecksDirectoryIdentity(t *testing.T) {
	root := openSkillRoot(t)
	if err := root.Rename("acr/references", "old"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root.Name(), "acr", "references", "cli.md"), testReference)
	before, err := root.Stat("acr/references")
	if err != nil {
		t.Fatal(err)
	}
	remove := plannedSkill(t, root, "remove", testSkill)
	if err := remove.apply(t.Context(), testSkill, testReference); err != nil {
		t.Fatal(err)
	}
	if after, err := root.Stat("acr/references"); err != nil || !os.SameFile(before, after) {
		t.Fatalf("replacement directory lost: %v", err)
	}
	if _, err := root.Stat("acr/references/cli.md"); !os.IsNotExist(err) {
		t.Fatalf("receipted file still exists: %v", err)
	}
}

func TestSkillV1ReceiptOwnsOnlyFiles(t *testing.T) {
	root := openSkillRoot(t)
	header := "ACR skill hashes schema_version=1\n" + digest(testSkill) + "\n" + digest(testReference) + "\n"
	writeTestFile(t, filepath.Join(root.Name(), "acr", skillReceipt), header+digest(header)+"\n")
	remove := plannedSkill(t, root, "remove", testSkill)
	if err := remove.apply(t.Context(), testSkill, testReference); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"acr/SKILL.md", "acr/references/cli.md", "acr/" + skillReceipt} {
		if _, err := root.Stat(name); !os.IsNotExist(err) {
			t.Fatalf("v1 removal of %s: %v", name, err)
		}
	}
	if _, err := root.Stat("acr/references"); err != nil {
		t.Fatalf("v1 directory lost: %v", err)
	}
}

func TestSharedSkillReportsEveryAgent(t *testing.T) {
	t.Setenv("CODEX_HOME", "")
	host := machineWith()
	host.Home = t.TempDir()
	inv := cli.Invocation{Subcommand: "setup", Agents: []string{"codex", "copilot"}}
	result, err := RunSkill(t.Context(), inv, host, "1.0.0", nil)
	if err != nil || !strings.Contains(result.Message, "codex, copilot: installed") || strings.Count(result.Message, "SKILL.md") != 1 {
		t.Fatalf("shared destination: %s, %v", result.Message, err)
	}
}

func TestSkillKeepsEditedLegacyEntry(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	dir := filepath.Join(project, ".cursor", "skills", "acr")
	body := cli.BundledSkill("0.9.0") + "\nOwner edits\n"
	writeTestFile(t, filepath.Join(dir, "SKILL.md"), body)
	result, err := runSkill(t, "setup", "cursor")
	if err != nil || !strings.Contains(result.Message, "acr skill setup --project --agent cursor --replace-edited") {
		t.Fatalf("edited skill: %s, %v", result.Message, err)
	}
	if ref, err := os.ReadFile(filepath.Join(dir, "references/cli.md")); err != nil || string(ref) != cli.SkillCLIReference() {
		t.Fatalf("missing bundled reference: %v", err)
	}
	if actual, err := os.ReadFile(filepath.Join(dir, "SKILL.md")); err != nil || string(actual) != body {
		t.Fatalf("lost legacy edits: %q, %v", actual, err)
	}
	app := cli.ApplicationFunc(func(ctx context.Context, inv cli.Invocation) (cli.Result, error) {
		return RunSkill(ctx, inv, machineWith(), "1.0.0", nil)
	})
	args := strings.Fields(skillItems(t, result)[0].NextCommand)
	var stderr strings.Builder
	if exit := cli.New(io.Discard, &stderr, app, cli.Build{Version: "1.0.0"}).Run(t.Context(), args[1:]); exit != 0 {
		t.Fatalf("reported command: exit %d, %s", exit, stderr.String())
	}
	if actual, err := os.ReadFile(filepath.Join(dir, "SKILL.md")); err != nil || string(actual) != cli.BundledSkill("1.0.0") {
		t.Fatalf("explicit replacement failed: %v", err)
	}

}

func TestSkillSetupMigratesCurrentV1Receipt(t *testing.T) {
	root := openSkillRoot(t)
	files := digest(testSkill) + "\n" + digest(testReference) + "\n"
	v1 := "ACR skill hashes schema_version=1\n" + files
	writeTestFile(t, filepath.Join(root.Name(), "acr", skillReceipt), v1+digest(v1)+"\n")
	status := plannedSkill(t, root, "status", testSkill)
	if status.status != "current" || status.setupRecommended {
		t.Fatalf("matching v1 install: %+v", status)
	}
	setup := plannedSkill(t, root, "setup", testSkill)
	if !slices.Contains(setup.files, skillFile{Path: skillReceipt, Action: "replace", Owned: true}) {
		t.Fatalf("migration omitted receipt: %+v", setup.files)
	}
	if err := setup.apply(t.Context(), testSkill, testReference); err != nil {
		t.Fatal(err)
	}
	v2 := "ACR skill hashes schema_version=2\n" + files + "-\n-\n"
	if data, err := root.ReadFile("acr/" + skillReceipt); err != nil || string(data) != v2+digest(v2)+"\n" {
		t.Fatalf("v2 receipt: %q, %v", data, err)
	}
}

func TestSkillExistingReferencesCase(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	dir := filepath.Join(project, ".claude/skills/acr")
	writeTestFile(t, filepath.Join(dir, "References/note"), "keep")
	_, err := os.Stat(filepath.Join(dir, "references"))
	alias := err == nil
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	inv := cli.Invocation{Subcommand: "setup", Agents: []string{"claude-code", "cursor"}, SkillProject: true, DryRun: true}
	preview, err := RunSkill(t.Context(), inv, machineWith(), "1", nil)
	if err != nil || strings.Contains(preview.Message, "Would create references/") == alias {
		t.Fatalf("case alias=%t: %s, %v", alias, preview.Message, err)
	}
	inv.DryRun = false
	if _, err := RunSkill(t.Context(), inv, machineWith(), "1", nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".claude/skills/acr/references/cli.md", ".cursor/skills/acr/SKILL.md"} {
		if _, err := os.Stat(filepath.Join(project, path)); err != nil {
			t.Fatal(err)
		}
	}
	if note, err := os.ReadFile(filepath.Join(dir, "References/note")); err != nil || string(note) != "keep" {
		t.Fatalf("personal note: %q, %v", note, err)
	}

}

func TestSkillLifecycleKeepsPersonalSymlink(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	dir := filepath.Join(project, ".claude/skills/acr")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "personal")
	if err := os.Symlink("my-notes", link); err != nil {
		t.Fatal(err)
	}
	for _, preview := range []bool{true, false} {
		inv := cli.Invocation{Subcommand: "setup", Agents: []string{"claude-code", "cursor"}, SkillProject: true, DryRun: preview}
		result, err := RunSkill(t.Context(), inv, machineWith(), "1", nil)
		if err != nil || !strings.Contains(result.Message, "personal") || !strings.Contains(result.Message, "cursor:") {
			t.Fatalf("%s, %v", result.Message, err)
		}
	}
	for _, command := range []string{"status", "remove"} {
		result, err := runSkill(t, command, "claude-code", "cursor")
		if err != nil || !strings.Contains(result.Message, "kept (user files) personal") || !strings.Contains(result.Message, "cursor:") {
			t.Errorf("%s: %s, %v", command, result.Message, err)
		}
	}
	if target, err := os.Readlink(link); err != nil || target != "my-notes" {
		t.Fatalf("link %q, %v", target, err)
	}
	for _, agent := range []string{".claude", ".cursor"} {
		if _, err := os.Lstat(filepath.Join(project, agent, "skills/acr/SKILL.md")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s skill after removal: %v", agent, err)
		}
	}
}

func TestSkillEditedEntryPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		replace      bool
	}{
		{"yes", "y\n", true}, {"default", "\n", false}, {"incomplete", "y", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			file := filepath.Join(home, ".cursor/skills/acr/SKILL.md")
			markdown := cli.BundledSkill("1")
			edited := markdown + "personal note\n"
			writeTestFile(t, file, edited)
			var prompt strings.Builder
			tty := NewTerminalPrompter(strings.NewReader(tc.answer), &prompt, true)
			inv := cli.Invocation{Subcommand: "setup", SkillForce: true, Agents: []string{"cursor"}}
			result, err := RunSkill(t.Context(), inv, setup.Host{Home: home}, "1", tty)
			if tc.name == "incomplete" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("incomplete confirmation: %+v, %v", result, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if strings.Count(prompt.String(), "SKILL.md has your edits. Replace it with the new version? [y/N]") != 1 || !strings.Contains(prompt.String(), "installed lines: 1, bundled lines: 0") {
				t.Fatalf("prompt %q", prompt.String())
			}
			want := edited
			if tc.replace {
				want = markdown
			}
			if got, err := os.ReadFile(file); err != nil || string(got) != want {
				t.Fatalf("replacement=%t, err=%v", string(got) == markdown, err)
			}
		})
	}
}

func TestSkillPromptReadFailure(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	file := filepath.Join(project, ".cursor/skills/acr/SKILL.md")
	edited := cli.BundledSkill("1") + "owner note\n"
	writeTestFile(t, file, edited)
	var stderr strings.Builder
	prompt := NewTerminalPrompter(iotest.ErrReader(io.ErrClosedPipe), &stderr, true)
	app := cli.ApplicationFunc(func(ctx context.Context, inv cli.Invocation) (cli.Result, error) {
		return RunSkill(ctx, inv, machineWith(), "1", prompt)
	})
	exit := cli.New(io.Discard, &stderr, app, cli.Build{Version: "1"}).Run(t.Context(), []string{"skill", "setup", "--project", "--agent", "cursor"})
	if exit != cli.ExitOperational || !strings.Contains(stderr.String(), "terminal input") || !strings.Contains(stderr.String(), "--replace-edited") {
		t.Fatalf("exit %d: %s", exit, stderr.String())
	}
	if actual, err := os.ReadFile(file); err != nil || string(actual) != edited {
		t.Fatalf("lost edits: %v", err)
	}
}

func TestSkillRemoveUntouchedRelease(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{"SKILL.md": "skill-v0.23.0.md", "references/cli.md": "cli-v0.23.0.md"}
	for name, fixture := range files {
		data, err := os.ReadFile(filepath.Join("testdata", fixture))
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(dir, ".cursor/skills/acr", name), string(data))
	}
	skillProject(t, dir)
	result, err := runSkill(t, "remove", "cursor")
	if err != nil {
		t.Fatal(err)
	}
	for name := range files {
		if _, err := os.Lstat(filepath.Join(dir, ".cursor/skills/acr", name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("release file %s after remove: %v; %s", name, err, result.Message)
		}
	}
	if !strings.Contains(result.Message, "kept directories ./, references/") {
		t.Fatal(result.Message)
	}
}

func TestSkillSetupBlocksEmptyEntry(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	if _, err := runSkill(t, "setup", "cursor"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(project, ".cursor/skills/acr")
	writeTestFile(t, filepath.Join(dir, "SKILL.md"), "")
	ref := filepath.Join(dir, "references/cli.md")
	if err := os.Remove(ref); err != nil {
		t.Fatal(err)
	}
	result, err := runSkill(t, "setup", "cursor")
	if result.ExitCode != cli.ExitConflict || err == nil || !strings.Contains(result.Message, "Nothing was written") {
		t.Errorf("empty entry: %s, %v", result.Message, err)
	}
	if _, err := os.Stat(ref); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reference after conflict: %v", err)
	}
}

func TestSkillConfirmsAllEditedDestinationsOnce(t *testing.T) {
	project := t.TempDir()
	skillProject(t, project)
	inv := cli.Invocation{Subcommand: "setup", SkillProject: true, Agents: []string{"claude-code", "cursor"}}
	markdown := cli.BundledSkill("1")
	paths := []string{filepath.Join(project, ".claude/skills/acr/SKILL.md"), filepath.Join(project, ".cursor/skills/acr/SKILL.md")}
	for _, path := range paths {
		writeTestFile(t, path, markdown+"local edit")
	}
	var output strings.Builder
	prompt := NewTerminalPrompter(strings.NewReader("yes\n"), &output, true)
	if _, err := RunSkill(t.Context(), inv, machineWith(), "1", prompt); err != nil {
		t.Fatal(err)
	}
	question := output.String()
	if strings.Count(question, "[y/N]") != 1 {
		t.Fatalf("expected one confirmation, got %q", question)
	}
	listed, _, _ := strings.Cut(question, "[y/N]")
	for _, path := range paths {
		if !strings.Contains(listed, path) {
			t.Errorf("missing %s from %q", path, question)
		}
		if body, err := os.ReadFile(path); err != nil || string(body) != markdown {
			t.Errorf("edit still present at %s: %v", path, err)
		}
	}
}

func TestSkillInterruptAtConfirmation(t *testing.T) {
	project := skillTempDir(t)
	skillProject(t, project)
	dir := filepath.Join(project, ".cursor/skills/acr")
	edited := cli.BundledSkill("1") + "personal"
	writeTestFile(t, filepath.Join(dir, "SKILL.md"), edited)
	synctest.Test(t, func(t *testing.T) {
		input, terminal := io.Pipe()
		defer terminal.Close()
		var output strings.Builder
		prompt := NewTerminalPrompter(input, &output, true)
		app := cli.ApplicationFunc(func(ctx context.Context, inv cli.Invocation) (cli.Result, error) {
			return RunSkill(ctx, inv, machineWith(), "1", prompt)
		})
		ctx, interrupt := context.WithCancel(t.Context())
		defer interrupt()
		done := make(chan int, 1)
		go func() {
			done <- cli.New(io.Discard, &output, app, cli.Build{Version: "1"}).Run(ctx, []string{"skill", "setup", "--project", "--agent", "claude-code", "--agent", "cursor"})
		}()
		synctest.Wait()
		if !strings.Contains(output.String(), "[y/N]") {
			t.Fatalf("no confirmation: %s", output.String())
		}
		stage := filepath.Join(filepath.Dir(dir), ".acr-ABCDEFGHIJKLMNOPQRSTUVWXYZ")
		writeTestFile(t, filepath.Join(stage, "notes"), "personal")
		interrupt()
		synctest.Wait()
		select {
		case code := <-done:
			if code != cli.ExitUsage || !strings.Contains(output.String(), "Nothing was written") || strings.Count(output.String(), stage) != 1 {
				t.Errorf("interrupt exit %d: %s", code, output.String())
			}
		default:
			t.Error("interrupt is still waiting for terminal input")
		}
		go func() { _, _ = io.WriteString(terminal, "\n") }()
		synctest.Wait()
		if err := input.Close(); err != nil {
			t.Fatal(err)
		}
	})
	if data, err := os.ReadFile(filepath.Join(dir, "SKILL.md")); err != nil || string(data) != edited {
		t.Fatalf("lost edit: %v", err)
	}
	for _, path := range []string{filepath.Join(project, ".claude"), filepath.Join(dir, "references"), filepath.Join(dir, skillReceipt)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("wrote %s after interrupt: %v", path, err)
		}
	}
}

func TestSkillRemoveKeepsVersionEditOnRetry(t *testing.T) {
	skillProject(t, t.TempDir())
	if _, err := runSkill(t, "setup", "cursor"); err != nil {
		t.Fatal(err)
	}
	entry := ".cursor/skills/acr/SKILL.md"
	edited := cli.BundledSkill("team-local-copy")
	writeTestFile(t, entry, edited)
	for range 2 {
		result, err := runSkill(t, "remove", "cursor")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(result.Message, "SKILL.md") != 1 || !strings.Contains(result.Message, "kept (user files) SKILL.md") || !strings.Contains(result.Message, "acr skill setup --project --agent cursor --replace-edited") {
			t.Errorf("removal report: %s", result.Message)
		}
		if got, err := os.ReadFile(entry); err != nil || string(got) != edited {
			t.Fatalf("edited entry after removal: %v, bytes match=%t", err, string(got) == edited)
		}
	}
}

func unreadableSkillNotes(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix directory permissions enforced for the test user")
	}
	writeTestFile(t, filepath.Join(dir, "notes.md"), "personal")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(dir, "notes.md")); err != nil || string(data) != "personal" {
			t.Errorf("personal notes: %q, %v", data, err)
		}
	})
}

func TestSkillKeepsUnreadablePersonalDirectory(t *testing.T) {
	skillProject(t, t.TempDir())
	unreadableSkillNotes(t, ".claude/skills/acr/private")
	for _, command := range []string{"setup", "status", "remove"} {
		result, err := runSkill(t, command, "claude-code", "cursor")
		if err != nil || strings.Count(result.Message, "private/") != 1 || !strings.Contains(result.Message, "kept (unreadable) private/") || !strings.Contains(result.Message, "cursor:") {
			t.Errorf("%s: %s, %v", command, result.Message, err)
		}
	}
}

func TestSkillLinkedReceiptSkipsOnlyAffectedDestination(t *testing.T) {
	skillProject(t, t.TempDir())
	if _, err := runSkill(t, "setup", "claude-code"); err != nil {
		t.Fatal(err)
	}
	link := ".claude/skills/acr/" + skillReceipt
	original, err := os.ReadFile(link)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "receipt")
	if err := os.Rename(link, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	unreadableSkillNotes(t, ".claude/skills/acr/references/private")
	for _, name := range []string{"link", "references/link"} {
		if err := os.Symlink("missing", filepath.Join(".claude/skills/acr", name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, interactive := range []bool{false, true} {
		for _, step := range []struct{ command, cursor string }{{"setup", "installed"}, {"status", "current"}, {"remove", "removed"}} {
			var stderr strings.Builder
			prompt := NewTerminalPrompter(strings.NewReader(""), &stderr, interactive)
			app := cli.ApplicationFunc(func(ctx context.Context, inv cli.Invocation) (cli.Result, error) {
				return RunSkill(ctx, inv, machineWith(), "1.0.0", prompt)
			})
			args := []string{"skill", step.command, "--project", "--agent", "claude-code", "--agent", "cursor"}
			if step.command == "setup" {
				args = append(args, "--force")
			}
			exit := cli.New(io.Discard, &stderr, app, cli.Build{Version: "1.0.0"}).Run(t.Context(), args)
			output := stderr.String()
			claude, _, _ := strings.Cut(output, "\n")
			if exit != cli.ExitConflict || strings.Count(claude, skillReceipt) != 1 || !strings.Contains(claude, "symlink") ||
				strings.Count(output, "private/") != 1 || !strings.Contains(claude, "kept (unreadable) references/private/") ||
				!strings.Contains(claude, "kept (user files) link, references/link") || !strings.Contains(output, "cursor: "+step.cursor) {
				t.Errorf("%s interactive=%t: exit %d, output %q", step.command, interactive, exit, output)
			}
		}
	}
	var stderr strings.Builder
	app := cli.ApplicationFunc(func(ctx context.Context, inv cli.Invocation) (cli.Result, error) {
		return RunSkill(ctx, inv, machineWith(), "1.0.0", nil)
	})
	exit := cli.New(io.Discard, &stderr, app, cli.Build{Version: "1.0.0"}).Run(t.Context(), []string{"skill", "status", "--project", "--agent", "claude-code", "--json"})
	var response struct{ Result struct{ Agents []skillItem } }
	want := []skillFile{{Path: "link", Action: "keep"}, {Path: "references/link", Action: "keep"}, {Path: "references/private/", Action: "keep", Unreadable: true}}
	if err := json.Unmarshal([]byte(stderr.String()), &response); err != nil || exit != cli.ExitConflict || len(response.Result.Agents) != 1 || !slices.Equal(response.Result.Agents[0].Files, want) {
		t.Fatalf("blocked inventory: exit=%d, stderr=%s, err=%v", exit, stderr.String(), err)
	}
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Fatalf("receipt link: %q, %v", got, err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != string(original) {
		t.Errorf("linked receipt changed: %v", err)
	}
	if _, err := os.Stat(".cursor/skills/acr/SKILL.md"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Cursor entry after remove: %v", err)
	}
}

func TestSkillPreviewNamesAdoptedEdit(t *testing.T) {
	skillProject(t, t.TempDir())
	if _, err := runSkill(t, "setup", "cursor"); err != nil {
		t.Fatal(err)
	}
	entry := ".cursor/skills/acr/SKILL.md"
	writeTestFile(t, entry, cli.BundledSkill("2"))
	inv := cli.Invocation{Subcommand: "setup", Agents: []string{"cursor"}, SkillProject: true, SkillForce: true, DryRun: true}
	for _, verb := range []string{"Would adopt", "adopted"} {
		result, err := RunSkill(t.Context(), inv, machineWith(), "2", nil)
		if err != nil || !strings.Contains(result.Message, verb+" SKILL.md") || !slices.Contains(skillItems(t, result)[0].Files, skillFile{Path: "SKILL.md", Action: "adopt"}) {
			t.Fatalf("%s: %s, %v", verb, result.Message, err)
		}
		inv.DryRun = false
	}
}

func TestSkillIncompleteReceiptAndRemoval(t *testing.T) {
	skillProject(t, t.TempDir())
	dir := ".cursor/skills/acr"
	entry := filepath.Join(dir, "SKILL.md")
	writeTestFile(t, entry, cli.BundledSkill("1.0.0"))
	writeTestFile(t, filepath.Join(dir, "references/cli.md"), cli.SkillCLIReference())
	status, err := runSkill(t, "status", "cursor")
	command := "acr skill setup --project --agent cursor"
	if err != nil || skillItems(t, status)[0].Status != "incomplete" || skillItems(t, status)[0].NextCommand != command || strings.Count(status.Message, command) != 1 {
		t.Errorf("status: %s, %v", status.Message, err)
	}
	writeTestFile(t, entry, cli.BundledSkill("personal"))
	remove, err := runSkill(t, "remove", "cursor")
	if err != nil || skillItems(t, remove)[0].Status != "partially removed" || !strings.Contains(remove.Message, "removed references/cli.md") || !strings.Contains(remove.Message, "kept (user files) SKILL.md") {
		t.Errorf("remove: %s, %v", remove.Message, err)
	}
}

func TestSkillStatusKeepsBothEditsWithoutReceipt(t *testing.T) {
	skillProject(t, t.TempDir())
	dir := ".cursor/skills/acr"
	writeTestFile(t, filepath.Join(dir, "SKILL.md"), cli.BundledSkill("1.0.0")+"\nMy edits\n")
	writeTestFile(t, filepath.Join(dir, "references/cli.md"), cli.SkillCLIReference()+"\nMy notes\n")

	result, err := runSkill(t, "status", "cursor")
	if err != nil {
		t.Fatal(err)
	}
	item := skillItems(t, result)[0]
	if item.Status != "unchanged" || item.NextCommand != "" || strings.Contains(result.Message, "acr skill setup") {
		t.Errorf("status recommends a no-op: %+v, %s", item, result.Message)
	}
	for _, name := range []string{"SKILL.md", "references/cli.md"} {
		if !slices.Contains(item.Files, skillFile{Path: name, Action: "keep"}) || strings.Count(result.Message, name) != 1 {
			t.Errorf("missing kept edit %s: %+v, %s", name, item.Files, result.Message)
		}
	}
}

func TestSkillReportsKeptStagesOnce(t *testing.T) {
	host := machineWith()
	host.Home = skillTempDir(t)
	t.Setenv("CODEX_HOME", "")
	parent := filepath.Join(host.Home, ".agents", "skills")
	stages := []string{".acr-ABCDEFGHIJKLMNOPQRSTUVWXYZ", ".acr-skill-schema_version=1-ABCDEFGHIJKLMNOPQRSTUVWXYZ", ".acr-skill-stage-v1-ABCDEFGHIJKLMNOPQRSTUVWXYZ"}
	for _, stage := range stages {
		writeTestFile(t, filepath.Join(parent, stage, "previous", "notes.md"), "personal")
	}
	writeTestFile(t, filepath.Join(parent, ".acr-backup", "notes.md"), "unrelated")
	alias := filepath.Join(host.Home, "config-alias")
	if err := os.Symlink(filepath.Dir(parent), alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", alias)
	for _, command := range []string{"setup", "status", "remove"} {
		inv := cli.Invocation{Subcommand: command, Agents: []string{"codex", "copilot"}}
		result, err := RunSkill(t.Context(), inv, host, "1.0.0", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Notices) != len(stages) {
			t.Errorf("%s notices: %+v", command, result.Notices)
		}
		for _, stage := range stages {
			path := filepath.Join(parent, stage)
			count := 0
			for _, notice := range result.Notices {
				if notice.Code == "skill_stage_kept" {
					count += strings.Count(notice.Message, path)
				}
			}
			if count != 1 {
				t.Errorf("%s reported %s %d times", command, path, count)
			}
			if data, err := os.ReadFile(filepath.Join(path, "previous", "notes.md")); err != nil || string(data) != "personal" {
				t.Fatalf("%s lost staged edit: %q, %v", command, data, err)
			}
		}
	}
}

func TestSkillSetupSharesMissingConfigThroughHomeAlias(t *testing.T) {
	host := machineWith()
	host.Home = t.TempDir()
	alias := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(host.Home, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", filepath.Join(alias, ".agents"))
	for _, cmd := range []string{"setup", "status", "remove"} {
		inv := cli.Invocation{Subcommand: cmd, Agents: []string{"codex", "copilot"}}
		result, err := RunSkill(t.Context(), inv, host, "1", nil)
		if err != nil {
			t.Fatal(err)
		}
		items := skillItems(t, result)
		if len(items) != 2 || items[0].Path != filepath.Join(alias, ".agents/skills/acr") || items[1].Path != filepath.Join(host.Home, ".agents/skills/acr") {
			t.Fatalf("%s lost configured paths: %+v", cmd, items)
		}
		if !strings.Contains(result.Message, "codex, copilot:") {
			t.Fatalf("%s did not group the shared destination: %s", cmd, result.Message)
		}
	}
}

func TestSkillStatusCommandChangesState(t *testing.T) {
	bundle := cli.BundledSkill("1.0.0")
	ref := cli.SkillCLIReference()
	for _, tc := range []struct {
		name, entry, reference string
		receipt                string
		command                bool
	}{
		{"missing receipt", bundle, ref, "", true},
		{"missing entry", "", ref, "", true},
		{"edited entry missing reference", bundle + "personal", "absent", "", true},
		{"outdated owned reference", bundle, "older reference", skillHashes{digest(bundle), digest("older reference"), "-", "-"}.encode(), true},
		{"edited reference with receipt", bundle, ref + "personal", skillHashes{digest(bundle), digest(ref), "-", "-"}.encode(), false},
		{"deleted reference with receipt", bundle, "absent", skillHashes{digest(bundle), digest(ref), "-", "-"}.encode(), true},
		{"edited entry empty reference", bundle + "personal", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			skillProject(t, t.TempDir())
			dir := ".cursor/skills/acr"
			if tc.entry != "" {
				writeTestFile(t, filepath.Join(dir, "SKILL.md"), tc.entry)
			}
			if tc.reference != "absent" {
				writeTestFile(t, filepath.Join(dir, "references/cli.md"), tc.reference)
			}
			receipt := filepath.Join(dir, skillReceipt)
			if tc.receipt != "" {
				writeTestFile(t, receipt, tc.receipt)
			}
			status, err := runSkill(t, "status", "cursor")
			if err != nil {
				t.Fatal(err)
			}
			command := skillItems(t, status)[0].NextCommand
			if command == "" && strings.Contains(status.Message, "acr skill setup") {
				t.Fatalf("unexpected printed command: %s", status.Message)
			}
			if command != "" {
				fileState := func() map[string]string {
					files := map[string]string{}
					for _, name := range []string{"SKILL.md", "references/cli.md", skillReceipt} {
						data, err := os.ReadFile(filepath.Join(dir, name))
						if errors.Is(err, os.ErrNotExist) {
							continue
						}
						if err != nil {
							t.Fatal(err)
						}
						files[name] = string(data)
					}
					return files
				}
				before := fileState()
				if !strings.Contains(status.Message, command) {
					t.Fatalf("command missing from status: %s", status.Message)
				}
				var stderr strings.Builder
				app := cli.ApplicationFunc(func(ctx context.Context, inv cli.Invocation) (cli.Result, error) {
					return RunSkill(ctx, inv, machineWith(), "1.0.0", nil)
				})
				if exit := cli.New(io.Discard, &stderr, app, cli.Build{Version: "1.0.0"}).Run(t.Context(), strings.Fields(command)[1:]); exit != 0 {
					t.Fatalf("%s exited %d: %s", command, exit, stderr.String())
				}
				files := fileState()
				if tc.reference == "absent" && files["references/cli.md"] != ref {
					t.Fatalf("%s did not restore the bundled reference", command)
				}
				after, err := runSkill(t, "status", "cursor")
				if err != nil || after.Message == status.Message && maps.Equal(before, files) {
					t.Fatalf("repeated %s: %s, %v", command, after.Message, err)
				}
			}
			if tc.command != (command != "") {
				t.Fatalf("unexpected recommendation: %s", status.Message)
			}
			if tc.name == "edited entry empty reference" && !strings.Contains(status.Message, "kept (user files) SKILL.md, references/cli.md") {
				t.Fatalf("missing kept files: %s", status.Message)
			}
		})
	}
}

func TestSkillReportsStageCreatedDuringConfirmation(t *testing.T) {
	for _, tc := range []struct {
		name, answer, stage string
		fail                bool
	}{
		{"approved", "y", ".acr-ABCDEFGHIJKLMNOPQRSTUVWXYZ", false},
		{"declined after interrupted publish", "n", ".acr-skill-stage-v1-ABCDEFGHIJKLMNOPQRSTUVWXYZ", false},
		{"reinspection fails", "y", ".acr-ABCDEFGHIJKLMNOPQRSTUVWXYZ", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			skillProject(t, t.TempDir())
			parent := ".cursor/skills"
			writeTestFile(t, filepath.Join(parent, "acr/SKILL.md"), cli.BundledSkill("1")+"personal")
			stage := filepath.Join(parent, tc.stage)
			stagedFile := filepath.Join(stage, "previous/notes.md")
			if tc.answer == "n" {
				// An interrupted publish leaves only the generated payload. Declining the
				// edit needs no apply step that would otherwise clean up this stage.
				writeTestFile(t, filepath.Join(parent, "acr/references/cli.md"), cli.SkillCLIReference())
				hashes := skillHashes{digest(cli.BundledSkill("1")), digest(cli.SkillCLIReference()), "-", "-"}
				writeTestFile(t, filepath.Join(parent, "acr", skillReceipt), hashes.encode())
				stagedFile = filepath.Join(stage, "new-ABCDEFGHIJKLMNOPQRSTUVWXYZ/SKILL.md")
			}
			synctest.Test(t, func(t *testing.T) {
				input, answer := io.Pipe()
				defer input.Close()
				defer answer.Close()
				var output strings.Builder
				prompt := NewTerminalPrompter(input, &output, true)
				done := make(chan error, 1)
				go func() {
					result, err := RunSkill(t.Context(), cli.Invocation{Subcommand: "setup", SkillProject: true, Agents: []string{"cursor"}}, machineWith(), "1", prompt)
					for _, notice := range result.Notices {
						output.WriteString(notice.Message)
					}
					done <- err
				}()
				synctest.Wait()
				if !strings.Contains(output.String(), "[y/N]") {
					t.Fatalf("missing confirmation: %s", output.String())
				}
				writeTestFile(t, stagedFile, "owner")
				if tc.fail {
					if err := os.Rename(filepath.Join(parent, "acr"), filepath.Join(parent, "old")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("old", filepath.Join(parent, "acr")); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := io.WriteString(answer, tc.answer+"\n"); err != nil {
					t.Fatal(err)
				}
				if err := <-done; (err != nil) != tc.fail {
					t.Fatal(err)
				}
				if strings.Count(output.String(), stage) != 1 {
					t.Fatalf("missing or repeated stage: %s", output.String())
				}
				if data, err := os.ReadFile(stagedFile); err != nil || string(data) != "owner" {
					t.Fatalf("lost stage: %v", err)
				}
			})
		})
	}
}

func TestSkillReportsFailedStageScan(t *testing.T) {
	skillProject(t, t.TempDir())
	writeTestFile(t, ".cursor/skills", "not a directory")
	for _, cmd := range []string{"status", "setup", "remove"} {
		result, err := runSkill(t, cmd, "cursor")
		if err == nil || !slices.ContainsFunc(result.Notices, func(n cli.Notice) bool {
			return n.Code == "skill_stage_scan_failed" && strings.Contains(n.Message, ".cursor/skills")
		}) {
			t.Fatalf("%s missing scan failure: %+v, %v", cmd, result.Notices, err)
		}
	}
}

func TestSkillPreviewPreservesStagedPayload(t *testing.T) {
	skillProject(t, t.TempDir())
	stage := ".cursor/skills/.acr-skill-stage-v1-ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	file := filepath.Join(stage, "new-ABCDEFGHIJKLMNOPQRSTUVWXYZ/SKILL.md")
	writeTestFile(t, file, "staged")
	for _, cmd := range []string{"setup", "remove"} {
		inv := cli.Invocation{Subcommand: cmd, SkillProject: true, DryRun: true, Agents: []string{"cursor"}}
		result, err := RunSkill(t.Context(), inv, machineWith(), "1", nil)
		if err != nil || len(result.Notices) != 1 || result.Notices[0].Code != "skill_stage_kept" || !strings.Contains(result.Notices[0].Message, stage) {
			t.Fatalf("%s preview: %+v, %v", cmd, result.Notices, err)
		}
		if data, err := os.ReadFile(file); err != nil || string(data) != "staged" {
			t.Fatalf("%s preview changed payload: %q, %v", cmd, data, err)
		}
	}
}

func TestPersonalSkillSecondMoveFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix directory permissions enforced for the test user")
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	host := machineWith()
	host.Home = filepath.Join(skillTempDir(t), `owner's "home"`)
	first := filepath.Join(host.Home, ".claude/skills/acr/SKILL.md")
	second := filepath.Join(host.Home, ".cursor/skills/acr/SKILL.md")
	writeTestFile(t, first, "first")
	writeTestFile(t, second, "second")
	if err := os.Chmod(filepath.Dir(second), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(filepath.Dir(second), 0o755); err != nil {
			t.Error(err)
		}
	})
	tty := NewTerminalPrompter(strings.NewReader("y\ny\n"), io.Discard, true)
	app := cli.ApplicationFunc(func(ctx context.Context, in cli.Invocation) (cli.Result, error) {
		return RunSkill(ctx, in, host, "1", tty)
	})
	_, diag, exit := runSetupCLI(t, app, "skill", "setup", "--agent", "claude-code", "--agent", "cursor")
	if exit == 0 || !strings.Contains(diag, second) {
		t.Fatalf("second move exit %d: %s", exit, diag)
	}
	if _, err := os.Stat(first); os.IsNotExist(err) {
		_, undo, ok := strings.Cut(diag, "To restore it, run ")
		undo, _, _ = strings.Cut(undo, "\n")
		if !ok || undo != string(diagnostic.ShellCommand("mv", "-n", first+".personal", first)) {
			t.Fatal(diag)
		}
		if err := exec.CommandContext(t.Context(), "sh", "-c", undo).Run(); err != nil {
			t.Fatal(err)
		}
	}
	for file, want := range map[string]string{first: "first", second: "second"} {
		if data, err := os.ReadFile(file); err != nil || string(data) != want {
			t.Fatalf("%s: %q, %v", file, data, err)
		}
	}
}

func TestPersonalSkillSharedConfig(t *testing.T) {
	host := machineWith()
	host.Home = t.TempDir()
	file := filepath.Join(host.Home, ".agents/skills/acr/SKILL.md")
	writeTestFile(t, file, "personal")
	alias := filepath.Join(host.Home, ".AGENTS")
	if _, err := os.Stat(alias); os.IsNotExist(err) {
		t.Skip("case-sensitive filesystem")
	} else if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", alias)
	var prompt strings.Builder
	tty := NewTerminalPrompter(strings.NewReader("yes\nyes\n"), &prompt, true)
	in := cli.Invocation{Subcommand: "setup", Agents: []string{"codex", "copilot"}}
	result, err := RunSkill(t.Context(), in, host, "1", tty)
	if err != nil || strings.Count(prompt.String(), "[y/N]") != 1 || !strings.Contains(result.Message, "codex, copilot:") {
		t.Fatalf("setup: %v, %s, %s", err, prompt.String(), result.Message)
	}
	for path, want := range map[string]string{file: cli.BundledSkill("1"), file + ".personal": "personal"} {
		if data, err := os.ReadFile(path); err != nil || string(data) != want {
			t.Fatalf("%s: %q, %v", path, data, err)
		}
	}
	host.Home = t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(host.Home, ".AGENTS"))
	result, err = RunSkill(t.Context(), in, host, "1", tty)
	if err != nil || !strings.Contains(result.Message, "codex, copilot:") {
		t.Fatalf("first install: %v, %s", err, result.Message)
	}
}

func TestPersonalSkillSetup(t *testing.T) {
	for _, answer := range []string{"\n", "yes\n", "json", "occupied", "piped", "cancel"} {
		t.Run(answer, func(t *testing.T) {
			host := machineWith("cursor")
			host.Home = skillTempDir(t)
			if answer == "piped" {
				host.Home = filepath.Join(host.Home, "tab\tand'quote")
			}
			file := filepath.Join(host.Home, ".cursor/skills/acr/SKILL.md")
			writeTestFile(t, file, "my own skill")
			backup := file + ".personal"
			if answer == "occupied" {
				alias := file + ".PERSONAL"
				writeTestFile(t, alias, "existing")
				if _, err := os.Lstat(backup); os.IsNotExist(err) {
					writeTestFile(t, backup, "existing")
				}
			}
			var prompt strings.Builder
			input := answer
			if answer == "occupied" {
				input = "yes\n"
			}
			tty := NewTerminalPrompter(strings.NewReader(input), &prompt, answer != "piped")
			run := cli.ApplicationFunc(func(ctx context.Context, in cli.Invocation) (cli.Result, error) {
				return RunSkill(ctx, in, host, "1", tty)
			})
			args := []string{"skill", "setup", "--agent", "cursor"}
			if answer == "json" {
				args = append(args, "--json")
			}
			if answer == "cancel" {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				_, diag, exit := runSetupCLIContext(t, ctx, run, append(args, "--agent", "claude-code")...)
				if _, err := os.Stat(filepath.Join(host.Home, ".claude")); exit != cli.ExitUsage || !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("cancelled setup: exit %d, .claude: %v, %s", exit, err, diag)
				}
				return
			}
			out, diag, exit := runSetupCLI(t, run, args...)
			read := func(path string) string {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			if answer == "yes\n" || answer == "occupied" {
				if answer == "occupied" {
					if read(backup) != "existing" {
						t.Fatal("overwrote existing backup")
					}
					backup += ".2"
				}
				if exit != 0 || read(backup) != "my own skill" || read(file) != cli.BundledSkill("1") || !strings.Contains(prompt.String(), "[y/N]") || !strings.Contains(out, "saved your skill as "+filepath.Base(backup)+". ") {
					t.Fatalf("exit %d %q %s %s", exit, prompt.String(), out, diag)
				}
				// The printed restore command removes ACR's skill, then moves the backup back.
				_, printed, _ := strings.Cut(out, "To restore it, run:\n")
				printed, _, _ = strings.Cut(printed, "\n")
				remove, restore, ok := strings.Cut(printed, " && mv ")
				if !ok || remove != "acr skill remove --agent cursor" {
					t.Fatalf("restore command: %s", out)
				}
				for range 2 {
					// Running it again after ACR's skill is gone must not fail or overwrite anything.
					if _, diag, exit := runSetupCLI(t, run, strings.Fields(remove)[1:]...); exit != 0 {
						t.Fatalf("remove: %s", diag)
					}
					if err := exec.CommandContext(t.Context(), "sh", "-c", "mv "+restore).Run(); err != nil && read(file) != "my own skill" {
						t.Fatal(err)
					}
				}
				if read(file) != "my own skill" {
					t.Fatalf("restored %q", read(file))
				}
				return
			}
			if answer == "\n" {
				if exit != 0 || read(file) != "my own skill" || !strings.Contains(prompt.String(), "[y/N]") || diag != "" ||
					!strings.Contains(out, "kept your personal SKILL.md") || !strings.Contains(out, "skipped ACR setup") || strings.Count(out, "\n") != 1 {
					t.Fatalf("exit %d %q %s %s", exit, prompt.String(), out, diag)
				}
				return
			}
			if exit != cli.ExitConflict || read(file) != "my own skill" || !strings.Contains(diag, "your own skill, so setup skipped it") || answer != "json" && !strings.Contains(diag, "Nothing was written") || !strings.Contains(diag, "acr skill setup --agent cursor") {
				t.Fatalf("exit %d %s %s", exit, out, diag)
			}
			if answer == "json" {
				if prompt.Len() != 0 || !strings.Contains(diag, `"code":"skill_conflict"`) || strings.Count(diag, "your own skill") < 2 {
					t.Fatalf("JSON: %s %s", prompt.String(), diag)
				}
				return
			}
			if prompt.Len() != 0 {
				t.Fatal(prompt.String())
			}
			_, command, ok := strings.Cut(diag, "run:\n")
			command, _, _ = strings.Cut(command, "\n")
			if !ok {
				t.Fatal(diag)
			}
			move, setup, ok := strings.Cut(command, " && acr ")
			if !ok {
				t.Fatal(command)
			}
			if err := exec.CommandContext(t.Context(), "sh", "-c", move).Run(); err != nil {
				t.Fatal(err)
			}
			if _, diag, exit := runSetupCLI(t, run, strings.Fields(setup)...); exit != 0 || read(backup) != "my own skill" || read(file) != cli.BundledSkill("1") {
				t.Fatalf("manual recovery: %s", diag)
			}
		})
	}
}

// An empty entry point without a receipt is no personal skill to back up:
// interactive setup must not offer the move, and the destination exits 4.
func TestEmptySkillEntryBlocksInteractiveSetup(t *testing.T) {
	for _, body := range []string{"", " \n\t\n"} {
		host := machineWith("cursor")
		host.Home = skillTempDir(t)
		file := filepath.Join(host.Home, ".cursor/skills/acr/SKILL.md")
		writeTestFile(t, file, body)
		var prompt strings.Builder
		tty := NewTerminalPrompter(strings.NewReader("\n"), &prompt, true)
		run := cli.ApplicationFunc(func(ctx context.Context, in cli.Invocation) (cli.Result, error) {
			return RunSkill(ctx, in, host, "1", tty)
		})
		out, diag, exit := runSetupCLI(t, run, "skill", "setup", "--agent", "cursor")
		data, err := os.ReadFile(file)
		if exit != cli.ExitConflict || err != nil || string(data) != body || strings.Contains(prompt.String(), "[y/N]") {
			t.Fatalf("body %q: exit %d, prompt %q, %s %s", body, exit, prompt.String(), out, diag)
		}
	}
}
