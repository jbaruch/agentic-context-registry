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
	for _, name := range append([]string{isolatedMarker, "XDG_CONFIG_HOME", "CURSOR_USER_DATA_DIR", "GROK_HOME", "GROK_CURSOR_SKILLS_ENABLED", "GROK_CLAUDE_SKILLS_ENABLED"}, goEnvironment...) {
		t.Setenv(name, os.Getenv(name))
	}
	if got := setup.Installed(setup.LocalHost()); len(got) == 0 {
		t.Fatal("fixture machine shows no installed agent, so isolation would prove nothing")
	}

	if err := isolate(t.TempDir()); err != nil {
		t.Fatal(err)
	}

	if os.Getenv("HOME") == home {
		t.Fatal("HOME still names the fixture home holding .codex")
	}
	if got := setup.Installed(setup.LocalHost()); len(got) != 0 {
		t.Fatalf("installed agents after isolation = %v, want none", got)
	}
	if _, err := exec.LookPath("acr-isolation-tool"); err != nil {
		t.Fatalf("a tool beside the agent CLI no longer resolves: %v", err)
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatalf("go no longer resolves: %v", err)
	}
}

// A re-executed test binary inherits its parent's isolated environment and
// may leave through os.Exit, so it must allocate nothing of its own.
func TestIsolateMachineReusesTheParentsIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("isolation changes nothing on Windows")
	}
	temporary := t.TempDir()
	home := t.TempDir()
	t.Setenv("TMPDIR", temporary)
	t.Setenv("HOME", home)
	t.Setenv(isolatedMarker, filepath.Join(temporary, "owned-by-the-parent"))

	cleanup, err := IsolateMachine()
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(temporary)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 || os.Getenv("HOME") != home {
		t.Fatalf("temporary entries = %v, HOME = %q; want nothing allocated and the inherited HOME %q", entries, os.Getenv("HOME"), home)
	}
}

// On a case-insensitive volume exec.LookPath("claude") resolves a file listed
// as Claude, so the mirror must leave that spelling out too.
func TestPathWithoutAgentsIgnoresCommandCase(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the PATH mirror needs symlinks, which isolation never creates on Windows")
	}
	bin := t.TempDir()
	writeExecutable(t, bin, "Claude")
	writeExecutable(t, bin, "acr-isolation-tool")

	path, err := pathWithoutAgents(t.TempDir(), bin)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	if path == bin || len(entries) != 1 || entries[0].Name() != "acr-isolation-tool" {
		t.Fatalf("mirrored PATH = %q holding %v, want a mirror with only the other tool", path, entries)
	}
}

// Links mirrored from a relative PATH entry would resolve from the mirror
// directory and break, and Go resolves no command from such an entry anyway.
func TestPathWithoutAgentsLeavesRelativeEntriesUnchanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the PATH mirror needs symlinks, which isolation never creates on Windows")
	}
	t.Chdir(t.TempDir())
	relative := filepath.Join("tools", "bin")
	if err := os.MkdirAll(relative, 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, relative, "claude")
	writeExecutable(t, relative, "acr-isolation-tool")
	mirrors := t.TempDir()

	path, err := pathWithoutAgents(mirrors, relative)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(mirrors)
	if err != nil {
		t.Fatal(err)
	}
	if path != relative || len(entries) != 0 {
		t.Fatalf("PATH = %q with mirrors %v, want %q unchanged and no mirror", path, entries, relative)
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
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", path)
	t.Setenv(isolatedMarker, "")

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
	if got := os.Getenv("HOME"); got != home {
		t.Fatalf("HOME = %q, want %q unchanged", got, home)
	}
}
