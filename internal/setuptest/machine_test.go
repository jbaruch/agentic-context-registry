package setuptest

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

func writeExecutable(t *testing.T, directory, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(directory, name), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// A machine with an agent CLI beside an ordinary tool and an agent home
// directory is isolated to one with no installed agent and the tool intact.
func TestIsolateHidesInstalledAgentsAndKeepsOtherTools(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture tools are POSIX shell scripts")
	}
	bin := t.TempDir()
	writeExecutable(t, bin, "claude")
	writeExecutable(t, bin, "acr-isolation-tool")
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range goEnvironment {
		t.Setenv(name, os.Getenv(name))
	}
	if got := setup.Installed(setup.LocalHost()); len(got) == 0 {
		t.Fatal("fixture machine shows no installed agent, so isolation would prove nothing")
	}

	if err := isolate(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	if got := setup.Installed(setup.LocalHost()); len(got) != 0 {
		t.Fatalf("installed agents after isolation = %v, want none", got)
	}
	if os.Getenv("HOME") == home {
		t.Fatal("HOME still names the fixture home holding .codex")
	}
	if _, err := exec.LookPath("acr-isolation-tool"); err != nil {
		t.Fatalf("a tool beside the agent CLI no longer resolves: %v", err)
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatalf("go no longer resolves: %v", err)
	}
}

// The native Windows binary detects no installed agent, and mirroring a PATH
// directory needs a symlink privilege a contributor may lack, so an agent CLI
// beside another tool must leave the environment alone there.
func TestIsolateMachineLeavesWindowsAlone(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("isolation only stands down on Windows")
	}
	bin := t.TempDir()
	for _, name := range []string{"claude.cmd", "acr-isolation-tool.cmd"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("@exit /b 0\r\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
	t.Setenv("PATH", path)

	cleanup, err := IsolateMachine()
	if err != nil {
		t.Fatalf("IsolateMachine failed beside an agent CLI: %v", err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("PATH"); got != path {
		t.Fatalf("PATH = %q, want it unchanged", got)
	}
}
