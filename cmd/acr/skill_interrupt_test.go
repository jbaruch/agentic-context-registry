//go:build darwin || linux

package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// Instrument filesystem changes in a test build so SIGKILL skips all defers.
// Count successful operations at runtime, including every iteration of a loop.
func skillInterruptBinary(t *testing.T) string {
	t.Helper()
	source, err := filepath.Abs("../../internal/setupapp/skill_files.go")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, source, data, 0)
	if err != nil {
		t.Fatal(err)
	}
	var code strings.Builder
	start := 0
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		var name string
		switch method := call.Fun.(type) {
		case *ast.SelectorExpr:
			name = method.Sel.Name
		case *ast.Ident:
			name = method.Name
		}
		switch name {
		case "Mkdir", "MkdirAll", "WriteFile", "publishSkillFile", "Link", "Rename", "Remove", "RemoveAll":
			from, to := set.Position(call.Pos()).Offset, set.Position(call.End()).Offset
			code.Write(data[start:from])
			fmt.Fprintf(&code, "afterSkillChange(%s)", data[from:to])
			start = to
			return false
		}
		return true
	})
	code.Write(data[start:])
	code.WriteString(`
var changes int
func afterSkillChange(err error) error {
	if err == nil {
		changes++
		if fmt.Sprint(changes) == os.Getenv("ACR_TEST_KILL_STEP") {
			self, e := os.FindProcess(os.Getpid())
			if e != nil { panic(e) }
			if e := self.Kill(); e != nil { panic(e) }
		}
	}
	return err
}
`)
	dir := t.TempDir()
	replacement := filepath.Join(dir, "skill_files.go")
	writeProjectText(t, dir, "skill_files.go", code.String())
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {source: replacement}})
	if err != nil {
		t.Fatal(err)
	}
	writeProjectText(t, dir, "overlay.json", string(overlay))
	binary := filepath.Join(dir, "acr")
	build := exec.Command("go", "build", "-overlay", filepath.Join(dir, "overlay.json"), "-ldflags", "-X main.version="+fixtureBuildVersion, "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build interruptible CLI: %v\n%s", err, output)
	}
	return binary
}

func TestSkillInterruptedWrites(t *testing.T) {
	t.Setenv("CI", "")
	if err := os.Unsetenv("CI"); err != nil {
		t.Fatal(err)
	}
	binary := skillInterruptBinary(t)
	for _, operation := range []string{"install", "setup", "upgrade", "reinstall", "unrecorded", "remove", "remove-owned"} {
		for _, input := range []string{"tty", "pipe"} {
			t.Run(operation+"/"+input, func(t *testing.T) {
				var master, slave *os.File
				if input == "tty" {
					master, slave = openTerminalPair(t)
				}
				for step := 1; ; step++ {
					if master != nil {
						if _, err := master.WriteString("\n"); err != nil {
							t.Fatal(err)
						}
					}
					if !interruptSkill(t, binary, operation, slave, step) {
						if step == 1 {
							t.Fatal("no filesystem change was interrupted")
						}
						t.Logf("survived %d kill points", step-1)
						break
					}
				}
			})
		}
	}
}

func interruptSkill(t *testing.T, binary, operation string, terminal *os.File, step int) bool {
	t.Helper()
	project := t.TempDir()
	dir := filepath.Join(project, ".codex/skills/acr")
	const receipt = ".acr-skill-hashes"
	const ref = "references/cli.md"
	const oldRef = "old bundled reference\n"
	original := cli.BundledSkill("1.0")
	edited := cli.BundledSkill("team-local-copy")
	keepEdit := operation == "setup" || operation == "reinstall" || operation == "remove"
	run := func(command string) string {
		t.Helper()
		out, stderr, exit := runSkillIn(t, project, "skill", command, "--project", "--agent", "codex")
		if exit != 0 {
			t.Fatalf("%s at step %d: %s %s", command, step, out, stderr)
		}
		return out
	}
	if operation == "setup" || operation == "upgrade" {
		// An earlier installation with a different reference and a v1 receipt.
		header := fmt.Sprintf("ACR skill hashes schema_version=1\n%x\n%x\n", sha256.Sum256([]byte(original)), sha256.Sum256([]byte(oldRef)))
		writeProjectText(t, dir, receipt, fmt.Sprintf("%s%x\n", header, sha256.Sum256([]byte(header))))
		writeProjectText(t, dir, "SKILL.md", original)
		writeProjectText(t, dir, ref, oldRef)
	} else if operation != "install" && operation != "unrecorded" {
		run("setup")
	}
	if operation != "install" {
		writeProjectText(t, dir, "notes.md", "my notes")
	}
	var recorded string
	if keepEdit {
		recorded = strings.Split(readProjectText(t, dir, receipt), "\n")[1]
		// Change only acr-version, the case mistaken for an older bundle.
		writeProjectText(t, dir, "SKILL.md", edited)
	}
	if operation == "reinstall" {
		run("remove")
		if _, err := os.Stat(filepath.Join(dir, ref)); !os.IsNotExist(err) {
			t.Fatalf("reference before reinstall: %v", err)
		}
	}
	args := []string{"skill", "setup", "--project", "--agent", "codex", "--force"}
	removing := operation == "remove" || operation == "remove-owned"
	if removing {
		args = []string{"skill", "remove", "--project", "--agent", "codex"}
	}
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Dir = project
	cmd.Env = append(os.Environ(), fmt.Sprintf("ACR_TEST_KILL_STEP=%d", step))
	cmd.Stdin = strings.NewReader("y\n")
	var out []byte
	var err error
	if terminal != nil {
		master, slave := openTerminalPair(t)
		capture := captureTerminal(t, master)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = terminal, slave, slave
		err = cmd.Run()
		if _, writeErr := slave.WriteString("<<end>>"); writeErr != nil {
			t.Fatal(writeErr)
		}
		out = []byte(capture.text(t, "<<end>>"))
	} else {
		out, err = cmd.CombinedOutput()
	}
	var exit *exec.ExitError
	if err != nil && (!errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL) {
		t.Fatalf("step %d: %v, %s", step, err, out)
	}
	killed := err != nil
	if !killed && strings.Contains(string(out), "[y/N]") != (terminal != nil && keepEdit && !removing) {
		t.Fatalf("step %d: unexpected prompt behavior: %s", step, out)
	}
	if !killed {
		if removing {
			if _, err := os.Stat(filepath.Join(dir, ref)); !os.IsNotExist(err) {
				t.Fatalf("reference survived removal: %v", err)
			}
		} else if readProjectText(t, dir, ref) != cli.SkillCLIReference() {
			t.Fatal("setup did not publish the bundled reference")
		}
	}
	if killed {
		stages, err := filepath.Glob(filepath.Join(filepath.Dir(dir), ".acr-*"))
		if err != nil {
			t.Fatal(err)
		}
		for _, stage := range stages {
			err := filepath.Walk(stage, func(path string, info os.FileInfo, err error) error {
				if err != nil || !info.Mode().IsRegular() {
					return err
				}
				for _, name := range []string{"SKILL.md", ref, receipt} {
					live, err := os.Stat(filepath.Join(dir, name))
					if err != nil && !os.IsNotExist(err) {
						return err
					}
					if err == nil && os.SameFile(live, info) {
						return fmt.Errorf("personal edits to %s would also change %s", name, path)
					}
				}
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		}
		if len(stages) > 0 {
			command := "status"
			if operation == "reinstall" {
				command = "setup"
			}
			if operation == "unrecorded" && terminal == nil {
				command = "remove"
			}
			_, receiptErr := os.Stat(filepath.Join(dir, receipt))
			_, refErr := os.Stat(filepath.Join(dir, ref))
			beforeReceipt := operation == "unrecorded" && os.IsNotExist(receiptErr) && refErr == nil
			if beforeReceipt && command == "remove" {
				writeProjectText(t, dir, "SKILL.md", edited)
			}
			report := run(command)
			if beforeReceipt {
				if command == "status" && (!strings.Contains(report, "codex: incomplete") || !strings.Contains(report, "acr skill setup --project --agent codex")) {
					t.Errorf("before receipt: %s", report)
				}
				if command == "remove" && (!strings.Contains(report, "partially removed") || !strings.Contains(report, "removed references/cli.md") || !strings.Contains(report, "kept (user files) SKILL.md") || readProjectText(t, dir, "SKILL.md") != edited) {
					t.Errorf("before receipt: %s", report)
				}
			}
			for _, stage := range stages {
				if _, err := os.Lstat(stage); !os.IsNotExist(err) {
					t.Errorf("%s left %s: %v", command, stage, err)
				}
			}
		}
	}
	if operation == "install" {
		if _, err := os.Stat(dir); killed && os.IsNotExist(err) {
			return true
		}
		if status := run("status"); !strings.Contains(status, "codex: current") {
			t.Fatalf("step %d exposed a partial installation: %s", step, status)
		}
	}
	check := func() {
		t.Helper()
		if operation != "install" && readProjectText(t, dir, "notes.md") != "my notes" {
			t.Fatalf("step %d lost personal notes", step)
		}
		if keepEdit {
			if readProjectText(t, dir, "SKILL.md") != edited {
				t.Fatalf("step %d lost the version edit", step)
			}
			lines := strings.Split(readProjectText(t, dir, receipt), "\n")
			if len(lines) < 5 || lines[1] != recorded {
				t.Fatalf("step %d lost the recorded entry hash", step)
			}
		}
	}
	check()
	if keepEdit {
		if status := run("status"); !strings.Contains(status, "outdated") {
			t.Fatalf("step %d hid the edit: %s", step, status)
		}
	}
	if operation == "upgrade" {
		entry := readProjectText(t, dir, "SKILL.md")
		if entry != cli.BundledSkill(fixtureBuildVersion) && (!killed || entry != original) {
			t.Fatalf("step %d exposed a partial entry point", step)
		}
	}
	if !removing {
		run("setup")
		check()
	}
	run("remove")
	run("remove")
	check()
	if _, err := os.Stat(filepath.Join(dir, ref)); !os.IsNotExist(err) {
		t.Fatalf("step %d left the reference after retry and removal: %v", step, err)
	}
	return killed
}
