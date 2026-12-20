package setupapp

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"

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
	return RunSkill(context.Background(), invocation, machineWith("codex"), "1.0.0")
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
	if err := writeSkill(root, "acr", "missing", testSkill, testReference); err != nil {
		t.Fatal(err)
	}
	return root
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
		{"status", "missing"},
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
	if got := skillItems(t, result); !reflect.DeepEqual(got, want) {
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
	result, err := RunSkill(context.Background(), invocation, machineWith(), "1.0.0")
	if err != nil {
		t.Fatal(err)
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
		result, err := RunSkill(context.Background(), invocation, host, "1.0.0")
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
						args = append(args, "--force")
					}
					var stderr strings.Builder
					app := cli.ApplicationFunc(func(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
						return RunSkill(ctx, invocation, host, "1.0.0")
					})
					exit := cli.New(io.Discard, &stderr, app, cli.Build{Version: "1.0.0"}).Run(context.Background(), args)
					advice := stderr.String()
					if exit != cli.ExitOperational || !strings.Contains(advice, link) ||
						!strings.Contains(advice, "move the symlink aside") || strings.Contains(advice, "retry the command") {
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
			// Another process swaps in a foreign copy after "current" was inspected.
			if err := root.RemoveAll("acr"); err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(root.Name(), "acr", "SKILL.md"), "# Personal\n")

			var err error
			if operation == "remove" {
				_, err = retireSkill(root, "acr", "current", testSkill, testReference)
			} else {
				err = writeSkill(root, "acr", "current", testSkill, testReference)
			}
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
		matches, _ := filepath.Glob(filepath.Join(project, ".cursor", "skills", "*", "references"))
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

func TestSkillReplaceReportsRetainedBackup(t *testing.T) {
	root := openSkillRoot(t)
	references := filepath.Join(root.Name(), "acr", "references")
	if err := os.Chmod(references, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		matches, _ := filepath.Glob(filepath.Join(root.Name(), ".acr-*", "references"))
		for _, match := range matches {
			os.Chmod(match, 0o755)
		}
	})

	err := writeSkill(root, "acr", "current", testSkill, testReference)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(root.Name(), ".acr-")) {
		t.Fatalf("replace: err=%v, want the retained backup named", err)
	}
	if status, err := inspectSkill(root, "acr", testSkill, testReference); err != nil || status != "current" {
		t.Fatalf("replacement status = %q, %v", status, err)
	}
}
