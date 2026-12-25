// Package setuptest isolates a test process from the agents installed on the
// machine that runs it.
package setuptest

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// agentCommands are the CLI names setup.Installed resolves on PATH.
// IsolateMachine checks the result with setup.Installed itself, so a command
// added there without being added here fails loudly instead of leaking.
var agentCommands = map[string]bool{
	"agy": true, "antigravity": true, "claude": true, "codex": true,
	"copilot": true, "cursor": true, "cursor-agent": true, "grok": true,
}

// isAgentCommand ignores case: on a case-insensitive volume, the macOS
// default, exec.LookPath("claude") resolves a file listed as Claude.
func isAgentCommand(name string) bool {
	return agentCommands[strings.ToLower(name)]
}

// isolatedMarker names the environment variable an isolated process sets for
// its children. Its value is the directory that process owns.
const isolatedMarker = "ACR_TEST_ISOLATED_MACHINE"

// goEnvironment are the go command settings that default below HOME. They are
// pinned to the developer's values before HOME moves, so a child go build
// keeps the shared build and module caches and the user's go env file.
var goEnvironment = []string{"GOCACHE", "GOENV", "GOMODCACHE", "GOPATH"}

// IsolateMachine points this process, and every child that inherits its
// environment, at a machine with no agent installed: HOME becomes an empty
// directory, and each PATH directory holding an
// agent CLI is replaced, in place, by a directory of links to everything else
// it holds. The shipped binary reads only HOME and PATH, so its detection,
// notices and default selection stop depending on the developer's machine
// without a test switch in production code.
//
// It is meant for TestMain. The returned cleanup removes what it created; the
// environment is left changed because the process exits next.
//
// A test binary re-executed by an isolated test inherits that environment and
// its marker, and reuses it: only the process that allocated the directory
// removes it, so a child that leaves through os.Exit strands nothing.
//
// On Windows it changes nothing. The native binary composes no setup
// application, so nothing there detects installed agents, and the links the
// PATH mirror needs fail without the symlink privilege.
func IsolateMachine() (cleanup func() error, err error) {
	if runtime.GOOS == "windows" {
		return func() error { return nil }, nil
	}
	if os.Getenv(isolatedMarker) != "" {
		return func() error { return nil }, nil
	}
	root, err := os.MkdirTemp("", "acr-isolated-machine-*")
	if err != nil {
		return nil, err
	}
	cleanup = func() error { return os.RemoveAll(root) }
	if err := isolate(root); err != nil {
		return nil, errors.Join(err, cleanup())
	}
	return cleanup, nil
}

func isolate(root string) error {
	if err := pinGoEnvironment(); err != nil {
		return err
	}
	home := filepath.Join(root, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		return err
	}
	path, err := pathWithoutAgents(filepath.Join(root, "path"), os.Getenv("PATH"))
	if err != nil {
		return err
	}
	for name, value := range map[string]string{"HOME": home, "PATH": path, isolatedMarker: root} {
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "CURSOR_USER_DATA_DIR", "GROK_HOME", "GROK_CURSOR_SKILLS_ENABLED", "GROK_CLAUDE_SKILLS_ENABLED"} {
		if err := os.Unsetenv(name); err != nil {
			return err
		}
	}
	if leaked := setup.Installed(setup.LocalHost()); len(leaked) != 0 {
		return diagnostic.WithAdvice(fmt.Errorf("isolated machine still shows installed agents %v", leaked), "add their commands to setuptest.agentCommands")
	}
	return nil
}

// pinGoEnvironment does nothing when go does not resolve: a process started
// with a PATH that lacks go, like a test re-executing its binary in a bare
// environment, has no go build whose caches HOME could move.
func pinGoEnvironment() error {
	goCommand, err := exec.LookPath("go")
	if err != nil {
		return nil
	}
	output, err := exec.Command(goCommand, append([]string{"env", "-json"}, goEnvironment...)...).Output()
	if err != nil {
		return fmt.Errorf("read the go environment before isolating HOME: %w", err)
	}
	values := map[string]string{}
	if err := json.Unmarshal(output, &values); err != nil {
		return fmt.Errorf("parse go env -json: %w", err)
	}
	for _, name := range goEnvironment {
		if values[name] == "" {
			continue
		}
		if err := os.Setenv(name, values[name]); err != nil {
			return err
		}
	}
	return nil
}

// pathWithoutAgents keeps PATH order. A directory with no agent CLI is kept
// as is; one with an agent CLI becomes a directory under mirrors linking every
// other entry, so git or go installed beside claude still resolve. A relative
// entry is kept as is: links made from it would resolve from the mirror, and
// an absolute copy would let go run tools it refuses from a relative entry.
// Go resolves no agent from one either, so isolate's check still holds.
func pathWithoutAgents(mirrors, path string) (string, error) {
	directories := filepath.SplitList(path)
	for index, directory := range directories {
		// A missing or unlistable PATH entry is common and left in place; the
		// setup.Installed check in isolate catches a CLI it still resolves.
		if !filepath.IsAbs(directory) {
			continue
		}
		entries, err := os.ReadDir(directory)
		if err != nil || !holdsAgent(entries) {
			continue
		}
		mirror := filepath.Join(mirrors, fmt.Sprint(index))
		if err := os.MkdirAll(mirror, 0o755); err != nil {
			return "", err
		}
		for _, entry := range entries {
			if isAgentCommand(entry.Name()) {
				continue
			}
			if err := os.Symlink(filepath.Join(directory, entry.Name()), filepath.Join(mirror, entry.Name())); err != nil {
				return "", err
			}
		}
		directories[index] = mirror
	}
	return strings.Join(directories, string(os.PathListSeparator)), nil
}

func holdsAgent(entries []os.DirEntry) bool {
	for _, entry := range entries {
		if isAgentCommand(entry.Name()) {
			return true
		}
	}
	return false
}
