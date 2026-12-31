//go:build !windows

package realizeapp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// sixAgentLayoutFixture realizes the six agents with readable default settings.
// The always-on rule links a skill refs times, so its root size depends on the
// skill tree its links name.
func sixAgentLayoutFixture(t *testing.T, refs int) (root, rule string, application *Application) {
	t.Helper()
	t.Setenv("CURSOR_USER_DATA_DIR", t.TempDir())
	t.Setenv("GROK_HOME", t.TempDir())
	root, packageRoot, state, value := realizationFixture(t)
	initRepository(t, root)
	policyPackage(t, packageRoot, &value)
	value.Artifacts.Hooks = nil
	state.Project.Agents, state.Project.Freshness = sixAgents, "none"
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	rule = filepath.Join(packageRoot, "rules", "always.md")
	writeFixture(t, rule, []byte(strings.Repeat("see skills/release/SKILL.md\n", refs)), 0o644)
	application = &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	if _, stderr, status := runCLI(t, application, "realize", "--project", root); status != cli.ExitSuccess {
		t.Fatalf("realize exit = %d, stderr = %q", status, stderr)
	}
	return root, rule, application
}

// A Grok setting that would allow the shared tree must not move a project
// whose native tree fits, and check must agree with realize.
func TestSharedSkillPathsKeepFittingAntigravityRoot(t *testing.T) {
	const refs = 40
	root, rule, application := sixAgentLayoutFixture(t, refs)
	base := len(readProjectFile(t, root, "AGENTS.md"))
	// The shared tree's name is one byte longer than .codex/skills.
	padding := adapter.AntigravityRuleFileLimit - base - refs/2
	writeFixture(t, rule, []byte(strings.Repeat("x", padding)+"\n"+strings.Repeat("see skills/release/SKILL.md\n", refs)), 0o644)
	if _, stderr, status := runCLI(t, application, "realize", "--project", root); status != cli.ExitSuccess {
		t.Fatalf("padded realize exit = %d, stderr = %q", status, stderr)
	}
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "0")
	if _, stderr, status := runCLI(t, application, "check", "--project", root); status != cli.ExitChanges || !strings.Contains(stderr, "Run acr realize --project ") {
		t.Fatalf("check after the switch exit = %d, stderr = %q", status, stderr)
	}
	if _, stderr, status := runCLI(t, application, "realize", "--project", root); status != cli.ExitSuccess {
		t.Fatalf("realize after the switch exit = %d, stderr = %q", status, stderr)
	}
	content := readProjectFile(t, root, "AGENTS.md")
	if len(content) > adapter.AntigravityRuleFileLimit || !strings.Contains(string(content), "see .codex/skills/acr__example__all-agents__release/SKILL.md") {
		t.Fatalf("AGENTS.md is %d bytes: %.200s", len(content), content)
	}
	requireExists(t, root, true, ".grok/skills/acr__example__all-agents__release/SKILL.md")
	if _, stderr, status := runCLI(t, application, "check", "--project", root); status != cli.ExitSuccess {
		t.Fatalf("repeat check exit = %d, stderr = %q", status, stderr)
	}

	// A selection that shares by default falls back once shared links overflow.
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"antigravity", "codex", "cursor"}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, rule, []byte(strings.Repeat("see skills/release/SKILL.md\n", refs)), 0o644)
	if _, stderr, status := runCLI(t, application, "realize", "--project", root); status != cli.ExitSuccess || !strings.Contains(string(readProjectFile(t, root, "agents.yaml")), "sharedSkills: true") {
		t.Fatalf("shared realize exit = %d, stderr = %q", status, stderr)
	}
	padding = adapter.AntigravityRuleFileLimit - len(readProjectFile(t, root, "AGENTS.md")) + refs/2
	writeFixture(t, rule, []byte(strings.Repeat("x", padding)+"\n"+strings.Repeat("see skills/release/SKILL.md\n", refs)), 0o644)
	if _, stderr, status := runCLI(t, application, "realize", "--project", root); status != cli.ExitSuccess {
		t.Fatalf("grown rule after sharing exit = %d, stderr = %q", status, stderr)
	}
	if content := readProjectFile(t, root, "AGENTS.md"); len(content) > adapter.AntigravityRuleFileLimit || !strings.Contains(string(content), "see .codex/skills/acr__example__all-agents__release/SKILL.md") {
		t.Fatalf("AGENTS.md after the fallback is %d bytes: %.200s", len(content), content)
	}
	if _, stderr, status := runCLI(t, application, "check", "--project", root); status != cli.ExitSuccess {
		t.Fatalf("check after the fallback exit = %d, stderr = %q", status, stderr)
	}

	// Once even native links overflow, check refuses exactly as realize does.
	writeFixture(t, rule, []byte(strings.Repeat("x", padding+refs)+"\n"+strings.Repeat("see skills/release/SKILL.md\n", refs)), 0o644)
	_, checked, checkStatus := runCLI(t, application, "check", "--project", root)
	_, realized, realizeStatus := runCLI(t, application, "realize", "--project", root)
	if checkStatus != cli.ExitConflict || realizeStatus != cli.ExitConflict ||
		strings.Replace(checked, "acr check:", "acr realize:", 1) != realized {
		t.Fatalf("check exit %d:\n%s\nrealize exit %d:\n%s", checkStatus, checked, realizeStatus, realized)
	}
	for _, want := range []string{"Antigravity reads 24,000 bytes; AGENTS.md would be 24,0", "\nRemove antigravity: acr init --agent codex --agent cursor "} {
		if !strings.Contains(realized, want) {
			t.Errorf("refusal lacks %q:\n%s", want, realized)
		}
	}
	if strings.Contains(realized, "pending for Antigravity") {
		t.Errorf("rule refusal reports pending skills:\n%s", realized)
	}
}

func TestCheckRefusesCursorImportOffLikeRealize(t *testing.T) {
	root, _, application := sixAgentLayoutFixture(t, 1)
	db := filepath.Join(os.Getenv("CURSOR_USER_DATA_DIR"), "User/globalStorage/state.vscdb")
	if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", "-batch", "-init", os.DevNull, db, "PRAGMA user_version = 1; CREATE TABLE ItemTable(key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB); INSERT INTO ItemTable VALUES ('cursor/thirdPartyExtensibilityEnabled','false')").CombinedOutput(); err != nil {
		t.Fatalf("fixture database: %v: %s", err, out)
	}
	_, checked, checkStatus := runCLI(t, application, "check", "--project", root)
	_, realized, realizeStatus := runCLI(t, application, "realize", "--project", root)
	if checkStatus != cli.ExitConflict || realizeStatus != cli.ExitConflict ||
		strings.Replace(checked, "acr check:", "acr realize:", 1) != realized {
		t.Fatalf("check exit %d:\n%s\nrealize exit %d:\n%s", checkStatus, checked, realizeStatus, realized)
	}
	const want = "Cursor's third-party import is off, so Cursor needs .cursor/skills, which Grok also loads. Set GROK_CURSOR_SKILLS_ENABLED=0 for Grok and ACR, or turn Cursor's import on."
	if !strings.Contains(realized, want) || strings.Contains(realized, "pending for Antigravity") {
		t.Fatalf("refusal:\n%s", realized)
	}
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "0")
	if _, stderr, status := runCLI(t, application, "realize", "--project", root); status != cli.ExitSuccess {
		t.Fatalf("realize with the named switch exit = %d, stderr = %q", status, stderr)
	}
	requireExists(t, root, true, ".cursor/skills/acr__example__all-agents__release/SKILL.md")
}
