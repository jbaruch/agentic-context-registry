package realizeapp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestGrokRealizeWritesRulesAndSkipsHooks(t *testing.T) {
	projectRoot, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "hooks", "session.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	value.Artifacts.Hooks = []manifest.HookArtifact{{
		ID: "session", Path: "hooks/session.sh", Event: manifest.HookSessionStart,
	}}
	state.Project.Agents = []string{"grok"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}

	stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--json")
	if exitCode != cli.ExitSuccess || !strings.Contains(stderr, "this CLI session did not run the project hook") {
		t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	notices := grokNotices(t, stdout)
	if len(notices) != 1 || notices[0].Code != "adapter_hook_skipped" || !strings.Contains(notices[0].Message, "this CLI session did not run the project hook") {
		t.Fatalf("notices = %#v", notices)
	}
	content, err := os.ReadFile(filepath.Join(projectRoot, "AGENTS.md"))
	if err != nil || !strings.Contains(string(content), "# Guidance") {
		t.Fatalf("AGENTS.md = %q, %v", content, err)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, ".grok", "hooks")); !os.IsNotExist(err) {
		t.Fatalf("hook directory exists: %v", err)
	}

	stdout, stderr, exitCode = runCLI(t, application, "check", "--project", projectRoot, "--agent", "grok", "--json")
	if exitCode != cli.ExitSuccess || !strings.Contains(stderr, "adapter_hook_skipped") {
		t.Fatalf("check exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if notices = grokNotices(t, stdout); len(notices) != 1 || !strings.Contains(notices[0].Message, "this CLI session did not run the project hook") {
		t.Fatalf("check notices = %#v", notices)
	}
}

func TestGrokRealizeRefusesScriptsBeforeWriting(t *testing.T) {
	projectRoot, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "scripts", "run.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	value.Artifacts.Scripts = []manifest.ScriptArtifact{{ID: "run", Path: "scripts/run.sh"}}
	state.Project.Agents = []string{"grok"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}

	stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot, "--agent", "grok", "--json")
	if exitCode == cli.ExitSuccess || !strings.Contains(stderr, "unsupported_adapter_capability") || !strings.Contains(stderr, "script") {
		t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, "AGENTS.md")); !os.IsNotExist(err) {
		t.Fatalf("refused realize wrote AGENTS.md: %v", err)
	}
}

func TestGrokBesideClaudeWritesOneSkillTreeAndRefusesGrokOnlySubset(t *testing.T) {
	projectRoot, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "skills", "guide", "SKILL.md"), []byte("---\nname: guide\ndescription: Guide\n---\n"), 0o644)
	value.Artifacts.Skills = []manifest.SkillArtifact{{ID: "guide", Path: "skills/guide"}}
	state.Project.Agents = []string{"claude-code", "grok"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(projectRoot, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}

	if stdout, stderr, exitCode := runCLI(t, application, "realize", "--project", projectRoot); exitCode != cli.ExitSuccess {
		t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, ".claude", "skills", "acr__example__all-agents__guide", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(projectRoot, ".grok")); !os.IsNotExist(err) {
		t.Fatalf(".grok exists beside claude-code: %v", err)
	}
	for _, command := range []string{"realize", "check"} {
		stdout, stderr, exitCode := runCLI(t, application, command, "--project", projectRoot, "--agent", "grok")
		if exitCode != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, "--agent grok also needs claude-code") || !strings.Contains(stderr, "add --agent claude-code") {
			t.Fatalf("%s --agent grok exit = %d, stdout = %q, stderr = %q", command, exitCode, stdout, stderr)
		}
	}
	if stdout, stderr, exitCode := runCLI(t, application, "check", "--project", projectRoot, "--agent", "grok", "--agent", "claude-code"); exitCode != cli.ExitSuccess {
		t.Fatalf("check with both agents exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
	}
}

func grokNotices(t *testing.T, stdout string) []adapterNotice {
	t.Helper()
	var reply struct {
		OK     bool
		Result Result
	}
	if err := json.Unmarshal([]byte(stdout), &reply); err != nil || !reply.OK {
		t.Fatalf("stdout = %s (%v)", stdout, err)
	}
	notices := make([]adapterNotice, len(reply.Result.Notices))
	for i, notice := range reply.Result.Notices {
		notices[i] = adapterNotice{Code: notice.Code, Message: notice.Message}
	}
	return notices
}

type adapterNotice struct {
	Code    string
	Message string
}
