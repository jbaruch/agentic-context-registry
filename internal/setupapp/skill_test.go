package setupapp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
)

const (
	testSkill     = "---\nname: acr\ndescription: Test.\nmetadata:\n  generated-by: acr\n---\n\n# ACR\n"
	testReference = "# Reference\n"
)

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
					host.Home = t.TempDir()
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

// A copy replaced after inspection is restored, not deleted or overwritten.
func TestSkillRestoresConcurrentReplacement(t *testing.T) {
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
				t.Fatalf("foreign copy not restored: %q, %v", body, err)
			}
			assertNoStaging(t, root.Name())
		})
	}
}

func TestSkillRemoveNeverLeavesPartialCopy(t *testing.T) {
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
		matches, _ := filepath.Glob(filepath.Join(project, ".cursor", "skills", ".acr-*", "removed", "references"))
		for _, match := range matches {
			os.Chmod(match, 0o755)
		}
	})

	_, err := runSkill(t, "remove", "cursor")
	if err == nil || !strings.Contains(err.Error(), filepath.Join(filepath.Dir(path), ".acr-")) {
		t.Fatalf("remove: err=%v, want a failure naming the retained copy", err)
	}
	result, err := runSkill(t, "status", "cursor")
	if err != nil {
		t.Fatal(err)
	}
	if got := skillItems(t, result); len(got) != 1 || got[0].Status != "missing" {
		t.Fatalf("status after failed remove = %+v, want missing", got)
	}
}

func TestSkillReplaceRestoresOriginalOnWriteFailure(t *testing.T) {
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
	for name, markdown := range map[string]string{"released": string(release), "go install": strings.Replace(string(release), `"0.23.0"`, `"v0.23.0"`, 1), "same template": cli.BundledSkill("0.9.0")} {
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
			project := t.TempDir()
			skillProject(t, project)
			file := filepath.Join(project, ".cursor/skills/acr/SKILL.md")
			markdown := cli.BundledSkill("1")
			edited := markdown + "personal note\n"
			writeTestFile(t, file, edited)
			var prompt strings.Builder
			tty := NewTerminalPrompter(strings.NewReader(tc.answer), &prompt, true)
			inv := cli.Invocation{Subcommand: "setup", SkillProject: true, SkillForce: true, Agents: []string{"cursor"}}
			if _, err := RunSkill(t.Context(), inv, machineWith(), "1", tty); err != nil {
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
	project := t.TempDir()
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
		interrupt()
		synctest.Wait()
		select {
		case code := <-done:
			if code != cli.ExitUsage || !strings.Contains(output.String(), "Nothing was written") {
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

// Simulate SIGKILL after the directory rename, before setup writes the new files.
func interruptSkillSetup(t *testing.T) (string, string) {
	t.Helper()
	skillProject(t, t.TempDir())
	if _, err := runSkill(t, "setup", "codex"); err != nil {
		t.Fatal(err)
	}
	dest := ".codex/skills/acr"
	previous := ".codex/skills/.acr-ABCDEFGHIJKLMNOPQRSTUVWXYZ/previous"
	writeTestFile(t, dest+"/SKILL.md", testSkill+"my edit")
	writeTestFile(t, dest+"/notes.md", "my notes")
	if err := os.Mkdir(filepath.Dir(previous), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dest, previous); err != nil {
		t.Fatal(err)
	}
	return dest, previous
}

func TestSkillRecoversInterruptedSetup(t *testing.T) {
	for _, command := range []string{"setup", "status", "remove"} {
		t.Run(command, func(t *testing.T) {
			dest, previous := interruptSkillSetup(t)
			if command == "status" {
				stage := ".codex/skills/.acr-skill-schema_version=1-ABCDEFGHIJKLMNOPQRSTUVWXYZ"
				if err := os.Rename(filepath.Dir(previous), stage); err != nil {
					t.Fatal(err)
				}
				previous = filepath.Join(stage, "previous")
			}
			result, err := runSkill(t, command, "codex")
			if err != nil || len(result.Notices) != 1 || !strings.Contains(result.Notices[0].Message, previous) || !strings.Contains(result.Notices[0].Message, "Restored") {
				t.Errorf("recovery: %+v, %v", result, err)
			}
			for name, want := range map[string]string{"SKILL.md": testSkill + "my edit", "notes.md": "my notes"} {
				if data, err := os.ReadFile(filepath.Join(dest, name)); err != nil || string(data) != want {
					t.Errorf("%s: %q, %v", name, data, err)
				}
			}
			if _, err := os.Stat(dest + "/references/cli.md"); (command == "remove" && !errors.Is(err, os.ErrNotExist)) || (command != "remove" && err != nil) {
				t.Errorf("reference after %s: %v", command, err)
			}
			assertNoStaging(t, filepath.Dir(dest))
		})
	}
}

func TestSkillRecoveryOverFreshInstall(t *testing.T) {
	for _, extra := range []bool{false, true} {
		dest, previous := interruptSkillSetup(t)
		// A previous ACR version installed a new copy without noticing the stage.
		if err := os.Rename(filepath.Dir(previous), "aside"); err != nil {
			t.Fatal(err)
		}
		if _, err := runSkill(t, "setup", "codex"); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename("aside", filepath.Dir(previous)); err != nil {
			t.Fatal(err)
		}
		if extra {
			writeTestFile(t, dest+"/new.md", "new notes")
		}
		inv := cli.Invocation{Subcommand: "setup", Agents: []string{"codex"}, SkillProject: true, SkillForce: true, DryRun: true}
		preview, err := RunSkill(t.Context(), inv, machineWith(), "1.0.0", nil)
		if !extra && (err != nil || len(preview.Notices) != 1 || !strings.Contains(preview.Notices[0].Message, "Would restore") || !strings.Contains(preview.Message, "notes.md")) {
			t.Errorf("preview: %+v, %v", preview, err)
		}
		if _, err := os.Stat(previous + "/notes.md"); err != nil {
			t.Fatal(err)
		}
		if body, err := os.ReadFile(dest + "/SKILL.md"); err != nil || string(body) != cli.BundledSkill("1.0.0") {
			t.Fatal("preview changed fresh install")
		}
		result, err := runSkill(t, "status", "codex")
		if extra {
			item := skillItems(t, result)[0]
			if result.ExitCode != cli.ExitConflict || err == nil || !strings.Contains(item.Remedy, previous) || !strings.Contains(item.Remedy, "mv ") || !strings.Contains(item.Remedy, "acr skill status --project --agent codex") {
				t.Errorf("divergent copies: %+v, %v", result, err)
			}
			if data, err := os.ReadFile(dest + "/new.md"); err != nil || string(data) != "new notes" {
				t.Errorf("live notes: %q, %v", data, err)
			}
			dest = previous
		} else if err != nil || skillItems(t, result)[0].Status != "outdated" || len(result.Notices) != 1 {
			t.Errorf("fresh install: %+v, %v", result, err)
		}
		if data, err := os.ReadFile(dest + "/notes.md"); err != nil || string(data) != "my notes" {
			t.Errorf("previous notes: %q, %v", data, err)
		}
	}
}

func TestSkillRecoveryKeepsAmbiguousCopies(t *testing.T) {
	dest, previous := interruptSkillSetup(t)
	second := ".codex/skills/.acr-skill-schema_version=1-ABCDEFGHIJKLMNOPQRSTUVWXYZ/previous/notes.md"
	writeTestFile(t, second, "second")
	result, err := runSkill(t, "setup", "codex", "cursor")
	if err == nil || result.ExitCode != cli.ExitConflict || !strings.Contains(skillItems(t, result)[0].Remedy, previous) {
		t.Fatalf("ambiguous recovery: %+v, %v", result, err)
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("setup chose a copy: %v", err)
	}
	for name, want := range map[string]string{previous + "/notes.md": "my notes", second: "second", ".cursor/skills/acr/SKILL.md": cli.BundledSkill("1.0.0")} {
		if data, err := os.ReadFile(name); err != nil || string(data) != want {
			t.Errorf("wrong contents at %s: %v", name, err)
		}
	}
}

func TestSkillRecoveryReportsRestoredConflict(t *testing.T) {
	dest, previous := interruptSkillSetup(t)
	writeTestFile(t, ".cursor/skills/acr/SKILL.md", "# Personal")
	saved := filepath.Join(filepath.Dir(previous), skillReceipt)
	if err := os.Rename(filepath.Join(previous, skillReceipt), saved); err != nil {
		t.Fatal(err)
	}
	result, err := runSkill(t, "setup", "codex", "cursor")
	if err == nil || result.ExitCode != cli.ExitConflict || len(result.Notices) != 1 || strings.Contains(result.Message, "Nothing was written") {
		t.Fatalf("restored conflict: %+v, %v", result, err)
	}
	if data, err := os.ReadFile(dest + "/SKILL.md"); err != nil || string(data) != testSkill+"my edit" {
		t.Fatalf("personal skill: %q, %v", data, err)
	}
	if _, err := os.Stat(saved); err != nil {
		t.Errorf("lost staged file: %v", err)
	}
}

func TestSkillRecoveryValidatesBeforeDisplacingInstall(t *testing.T) {
	for _, scenario := range []string{"lookalike", "mid-move", "missing reference"} {
		t.Run(scenario, func(t *testing.T) {
			dest, previous := interruptSkillSetup(t)
			if err := os.Rename(filepath.Dir(previous), "aside"); err != nil {
				t.Fatal(err)
			}
			if _, err := runSkill(t, "setup", "codex"); err != nil {
				t.Fatal(err)
			}
			stage := ".codex/skills/.acr-skill-schema_version=1-ABCDEFGHIJKLMNOPQRSTUVWXYZ"
			if scenario == "lookalike" {
				stage = ".codex/skills/.acr-backup"
			}
			if err := os.Rename("aside", stage); err != nil {
				t.Fatal(err)
			}
			previous = filepath.Join(stage, "previous")
			edit := filepath.Join(previous, "SKILL.md")
			switch scenario {
			case "mid-move":
				saved := filepath.Join(stage, "SKILL.md")
				if err := os.Rename(edit, saved); err != nil {
					t.Fatal(err)
				}
				edit = saved
			case "missing reference":
				if err := os.Remove(filepath.Join(previous, "references", "cli.md")); err != nil {
					t.Fatal(err)
				}
			}
			result, err := runSkill(t, "status", "codex")
			if err == nil || result.ExitCode != cli.ExitConflict || !strings.Contains(skillItems(t, result)[0].Remedy, previous) {
				t.Errorf("unsafe candidate: %+v, %v", result, err)
			}
			for path, want := range map[string]string{dest + "/SKILL.md": cli.BundledSkill("1.0.0"), edit: testSkill + "my edit", previous + "/notes.md": "my notes"} {
				if data, err := os.ReadFile(path); err != nil || string(data) != want {
					t.Errorf("lost or changed %s: %v", path, err)
				}
			}
		})
	}
}

func TestSkillRecoveryRefusesSplitStageWithoutInstall(t *testing.T) {
	dest, previous := interruptSkillSetup(t)
	saved := filepath.Join(filepath.Dir(previous), "SKILL.md")
	if err := os.Rename(filepath.Join(previous, "SKILL.md"), saved); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"status", "setup", "remove"} {
		result, err := runSkill(t, command, "codex")
		if err == nil || result.ExitCode != cli.ExitConflict || !strings.Contains(skillItems(t, result)[0].Remedy, previous) {
			t.Fatalf("%s accepted split skill: %+v, %v", command, result, err)
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s published a partial copy: %v", command, err)
		}
		for name, want := range map[string]string{saved: testSkill + "my edit", previous + "/notes.md": "my notes"} {
			if data, err := os.ReadFile(name); err != nil || string(data) != want {
				t.Errorf("%s lost or changed %s: %v", command, name, err)
			}
		}
	}
}
