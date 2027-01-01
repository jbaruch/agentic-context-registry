package grok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/cursor"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestGrokHookConfinesPathsBeforeInterpreter(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Grok native hook projection is scoped to Linux and macOS")
	}
	for _, test := range []struct{ name, link, target, diagnostic string }{
		{name: "physical project"},
		{name: "project redirect", link: ".", target: ".", diagnostic: "GROK_WORKSPACE_ROOT"},
		{name: "Grok directory redirect", link: ".grok", target: ".grok", diagnostic: "translator failed path confinement"},
		{name: "hooks directory redirect", link: hooksRoot, target: hooksRoot, diagnostic: "translator failed path confinement"},
		{name: "translator redirect", link: runtimePath, target: runtimePath, diagnostic: "translator failed path confinement"},
		{name: "missing translator", diagnostic: "translator failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := t.TempDir()
			workspace := filepath.Join(base, "checkout '$\n")
			// Give the sibling a shared prefix to test component boundaries.
			outside := workspace + "-sibling"
			const subdir = "nested '$ notes"
			project := filepath.Join(workspace, subdir)
			writeFile(t, filepath.Join(workspace, ".git", "HEAD"), "ref: refs/heads/main\n")
			if test.link != "" {
				link := filepath.Join(project, test.link)
				if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(outside, "agents.yaml"), "fixture")
				writeFile(t, filepath.Join(outside, runtimePath), "inert translator fixture")
				if err := os.Symlink(filepath.Join(outside, test.target), link); err != nil {
					t.Fatal(err)
				}
			}
			if test.link != "." {
				writeFile(t, filepath.Join(project, "agents.yaml"), "fixture")
			}
			if test.diagnostic == "" {
				writeFile(t, filepath.Join(project, runtimePath), "inert translator fixture")
			}
			stubDir := filepath.Join(base, "bin")
			if err := os.Mkdir(stubDir, 0o755); err != nil {
				t.Fatal(err)
			}
			const called = `{"fixture":"interpreter called"}`
			// No Python or package hook runs. The stub only reports invocation.
			stub := "#!/bin/bash\nset -euo pipefail\nprintf '%s\\n' '" + called + "'\n"
			if err := os.WriteFile(filepath.Join(stubDir, "python3"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, event := range []manifest.HookEvent{manifest.HookPreToolUse, manifest.HookSessionStart} {
				hook := hookProjection{owner: adapter.OwnerRef{Event: event}, target: ".grok/hooks/fixture/run.sh"}
				cmd := exec.Command("/bin/bash", "-c", hook.command(subdir+"/").Command)
				cmd.Dir = base
				cmd.Env = []string{"GROK_WORKSPACE_ROOT=" + workspace, "PATH=" + stubDir}
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				output, err := cmd.Output()
				if err != nil {
					t.Fatalf("%s wrapper exit = %v, stderr = %q", event, err, stderr.String())
				}
				reply := strings.TrimSpace(string(output))
				if test.diagnostic == "" {
					if reply != called || stderr.Len() != 0 {
						t.Fatalf("%s reply = %q, stderr = %q, want inert interpreter reply", event, reply, stderr.String())
					}
					continue
				}
				if !strings.Contains(stderr.String(), test.diagnostic) {
					t.Fatalf("%s stderr = %q, want %q", event, stderr.String(), test.diagnostic)
				}
				if event == manifest.HookSessionStart {
					if reply != "{}" {
						t.Fatalf("startup reply = %q, want advisory only", reply)
					}
					continue
				}
				var denial struct{ Decision, Reason string }
				if err := json.Unmarshal(output, &denial); err != nil || denial.Decision != "deny" || !strings.Contains(denial.Reason, test.diagnostic) {
					t.Fatalf("gate reply = %q (%v), want denial mentioning %q", reply, err, test.diagnostic)
				}
			}
		})
	}
}

// Probe of grok 1.0.92 (b06756fd6256). One `grok -p --max-turns 1 --no-memory`
// ran from the nested directory of a disposable git repository whose root was
// neither /tmp nor the home directory. SessionStart command
// ${CLAUDE_PROJECT_DIR}/nested/.grok/hooks/dup.sh was written in both
// nested .claude/settings.json and nested .grok/hooks/session.json, plus the
// bare command relhook beside that JSON file. The fixture log was not created.
// grok inspect recorded projectTrusted false, and the vendor guide says a
// headless run skips project hooks in an untrusted folder, so the probe shows
// the trust gate: no project hook ran and none was verified.
func TestGrokHookProbePinsUnrunProjectHook(t *testing.T) {
	project := t.TempDir()
	intents, notices := runRealize(t, project, []adapter.Adapter{New()}, []adapter.Package{hookPackage(t)})
	if len(notices) != 1 {
		t.Fatalf("notices = %#v, want one hook skip", notices)
	}
	if notices[0].Code != adapter.CodeHookSkipped || !strings.Contains(notices[0].Message, "POSIX Git checkout") {
		t.Fatalf("notice = %#v", notices[0])
	}
	for _, intent := range intents {
		if strings.Contains(intent.Path, "hook") {
			t.Fatalf("hook realization wrote %s", intent.Path)
		}
	}
}

func TestGrokDuplicateHooksAreNotWritten(t *testing.T) {
	project := t.TempDir()
	intents, notices := runRealize(t, project, []adapter.Adapter{New()}, []adapter.Package{hookPackage(t), hookPackageNamed(t, "github:example/other", "other-hook")})
	if len(notices) != 2 {
		t.Fatalf("notices = %d, want 2 skips for the duplicate hook case", len(notices))
	}
	for _, notice := range notices {
		if notice.Code != adapter.CodeHookSkipped {
			t.Fatalf("notice = %#v", notice)
		}
	}
	if len(intents) != 0 {
		t.Fatalf("intents = %v, want none", intentPaths(intents))
	}
}

func TestGrokDetectsConfigTomlOnly(t *testing.T) {
	project := t.TempDir()
	if detection := detect(t, project); detection.Detected {
		t.Fatalf("empty project detected %#v", detection)
	}
	if err := os.MkdirAll(filepath.Join(project, ".grok"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".grok", "config.toml"), []byte("model = \"grok\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	detection := detect(t, project)
	if !detection.Detected || len(detection.Evidence) != 1 || detection.Evidence[0] != ".grok/config.toml" {
		t.Fatalf("detection = %#v", detection)
	}
}

func TestGrokRealizeRulesAndSkills(t *testing.T) {
	project := t.TempDir()
	native := New()
	if got := native.Descriptor(); got.ID != "grok" || got.Version != "1.2.0" || got.Boundary != adapter.CurrentBoundaryVersion {
		t.Fatalf("Descriptor() = %#v", got)
	}
	intents, notices := runRealize(t, project, []adapter.Adapter{native}, []adapter.Package{ruleSkillPackage(t)})
	if len(notices) != 0 {
		t.Fatalf("notices = %#v", notices)
	}
	agents := mustIntent(t, intents, "AGENTS.md")
	if strings.Contains(string(agents.Content), "globs:") || strings.Contains(string(agents.Content), "alwaysApply") {
		t.Fatalf("instruction host kept unmeasured frontmatter:\n%s", agents.Content)
	}
	if !strings.Contains(string(agents.Content), "# Always") {
		t.Fatalf("instruction host missing rule body:\n%s", agents.Content)
	}
	if !strings.Contains(string(agents.Content), "See .grok/skills/acr__example__pkg__guide/SKILL.md") {
		t.Fatalf("instruction host skill link:\n%s", agents.Content)
	}
	skill := mustIntent(t, intents, ".grok/skills/acr__example__pkg__guide/SKILL.md")
	if !strings.Contains(string(skill.Content), ".grok/skills/acr__example__pkg__guide/SKILL.md") {
		t.Fatalf("skill reference = %q", skill.Content)
	}
	for _, intent := range intents {
		if intent.Path == "CLAUDE.md" || strings.HasPrefix(intent.Path, ".claude/") || strings.HasPrefix(intent.Path, ".grok/rules/") {
			t.Fatalf("unexpected target %s", intent.Path)
		}
	}
}

func TestGrokUsesOneExistingInstructionHost(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "AGENTS.md"), []byte("user agents\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "CLAUDE.md"), []byte("user claude\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	intents, _ := runRealize(t, project, []adapter.Adapter{New()}, []adapter.Package{ruleSkillPackage(t)})
	agents := mustIntent(t, intents, "AGENTS.md")
	if !strings.Contains(string(agents.Content), "user agents") || !strings.Contains(string(agents.Content), "# Always") {
		t.Fatalf("AGENTS.md = %q", agents.Content)
	}
	for _, intent := range intents {
		if intent.Path == "CLAUDE.md" {
			t.Fatal("rules were copied into CLAUDE.md as well as AGENTS.md")
		}
	}
}

func TestGrokWithClaudeKeepsClaudeHostBytes(t *testing.T) {
	pkg := ruleSkillPackage(t)
	alone := t.TempDir()
	both := t.TempDir()
	claudeIntents, _ := runRealize(t, alone, []adapter.Adapter{claudecode.New()}, []adapter.Package{pkg})
	// realizeapp points Skills at .claude/skills beside claude-code: grok
	// 1.0.92 inspect listed an ACR skill twice when it existed in .grok and
	// .claude.
	combined, notices := runRealize(t, both, []adapter.Adapter{claudecode.New(), Adapter{Skills: ".claude/skills"}}, []adapter.Package{pkg})
	if len(notices) != 0 {
		t.Fatalf("notices = %#v", notices)
	}
	claudeHost := mustIntent(t, claudeIntents, "CLAUDE.md")
	combinedHost := mustIntent(t, combined, "CLAUDE.md")
	if string(claudeHost.Content) != string(combinedHost.Content) {
		t.Fatalf("claude host changed when grok was selected\nalone:\n%s\ncombined:\n%s", claudeHost.Content, combinedHost.Content)
	}
	if _, ok := intentByPath(combined, "AGENTS.md"); ok {
		t.Fatal("grok added a second instruction host beside Claude")
	}
	mustIntent(t, combined, ".claude/skills/acr__example__pkg__guide/SKILL.md")
	if len(combined) != len(claudeIntents) {
		t.Fatalf("combined targets = %v, claude-only targets = %v", intentPaths(combined), intentPaths(claudeIntents))
	}
	for _, intent := range combined {
		if strings.HasPrefix(intent.Path, ".grok/") {
			t.Fatalf("grok beside claude-code wrote %s", intent.Path)
		}
	}
}

// Grok also loads .cursor/skills and .agents/skills. When it keeps one of
// those trees it writes no .grok copy, and the AGENTS.md block it owns links
// to the kept tree.
func TestGrokKeptSkillTreeOwnsInstructionLinks(t *testing.T) {
	for _, test := range []struct {
		name    string
		natives []adapter.Adapter
		tree    string
		skill   string
	}{
		{name: "cursor", natives: []adapter.Adapter{cursor.New(), Adapter{Skills: ".cursor/skills"}}, tree: ".cursor/skills", skill: ".cursor/skills/acr__example__pkg__guide/SKILL.md"},
		{name: "shared", natives: []adapter.Adapter{Adapter{Skills: ".agents/skills"}}, tree: ".agents/skills"},
	} {
		t.Run(test.name, func(t *testing.T) {
			intents, notices := runRealize(t, t.TempDir(), test.natives, []adapter.Package{ruleSkillPackage(t)})
			if len(notices) != 0 {
				t.Fatalf("notices = %#v", notices)
			}
			agents := mustIntent(t, intents, "AGENTS.md")
			if !strings.Contains(string(agents.Content), "See "+test.tree+"/acr__example__pkg__guide/SKILL.md") {
				t.Fatalf("AGENTS.md does not link to %s:\n%s", test.tree, agents.Content)
			}
			if test.skill != "" {
				mustIntent(t, intents, test.skill)
			}
			for _, intent := range intents {
				if strings.HasPrefix(intent.Path, ".grok/") {
					t.Fatalf("grok keeping %s wrote %s", test.tree, intent.Path)
				}
			}
		})
	}
}

func TestGrokRefusesScripts(t *testing.T) {
	project := t.TempDir()
	snapshot := openSnapshot(t, project)
	coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), New())
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = coordinator.RealizeWithNotices(context.Background(), snapshot, []adapter.Package{scriptPackage(t)}, realize.Ledger{})
	var unsupported *adapter.UnsupportedError
	if !errors.As(err, &unsupported) || !strings.Contains(err.Error(), adapter.CodeUnsupportedAdapterCapability) || !strings.Contains(err.Error(), "script") {
		t.Fatalf("err = %v", err)
	}
}

func runRealize(t *testing.T, project string, natives []adapter.Adapter, packages []adapter.Package) ([]realize.Intent, []adapter.Notice) {
	t.Helper()
	snapshot := openSnapshot(t, project)
	coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), natives...)
	if err != nil {
		t.Fatal(err)
	}
	intents, notices, err := coordinator.RealizeWithNotices(context.Background(), snapshot, packages, realize.Ledger{})
	if err != nil {
		t.Fatal(err)
	}
	return intents, notices
}

func openSnapshot(t *testing.T, project string) *adapter.RootSnapshot {
	t.Helper()
	snapshot, err := adapter.NewRootSnapshot(project)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := snapshot.Close(); err != nil {
			t.Error(err)
		}
	})
	return snapshot
}

func detect(t *testing.T, project string) adapter.Detection {
	t.Helper()
	detection, err := New().Detect(context.Background(), adapter.DetectRequest{Project: openSnapshot(t, project)})
	if err != nil {
		t.Fatal(err)
	}
	return detection
}

func mustIntent(t *testing.T, intents []realize.Intent, path string) realize.Intent {
	t.Helper()
	intent, ok := intentByPath(intents, path)
	if !ok {
		t.Fatalf("missing %s in %v", path, intentPaths(intents))
	}
	return intent
}

func intentByPath(intents []realize.Intent, path string) (realize.Intent, bool) {
	for _, intent := range intents {
		if intent.Path == path {
			return intent, true
		}
	}
	return realize.Intent{}, false
}

func intentPaths(intents []realize.Intent) []string {
	paths := make([]string, len(intents))
	for i, intent := range intents {
		paths[i] = intent.Path
	}
	return paths
}

func ruleSkillPackage(t *testing.T) adapter.Package {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "rules", "always.md"), "---\nglobs: \"*.go\"\nalwaysApply: false\n---\n# Always\n\nSee skills/guide/SKILL.md\n")
	writeFile(t, filepath.Join(root, "skills", "guide", "SKILL.md"), "# Guide\n\nSee skills/guide/SKILL.md\n")
	return adapter.Package{
		Source: "github:example/pkg",
		Root:   os.DirFS(root),
		Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{
			Rules:  []manifest.RuleArtifact{{ID: "always-rule", Path: "rules/always.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}}},
			Skills: []manifest.SkillArtifact{{ID: "guide", Path: "skills/guide"}},
		}},
	}
}

func hookPackage(t *testing.T) adapter.Package {
	t.Helper()
	return hookPackageNamed(t, "github:example/pkg", "session")
}

func hookPackageNamed(t *testing.T, source, id string) adapter.Package {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "hooks", "session.sh"), "#!/bin/sh\nexit 0\n")
	return adapter.Package{
		Source: source,
		Root:   os.DirFS(root),
		Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{
			Hooks: []manifest.HookArtifact{{ID: id, Event: manifest.HookSessionStart, Path: "hooks/session.sh"}},
		}},
	}
}

func scriptPackage(t *testing.T) adapter.Package {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "scripts", "run.sh"), "#!/bin/sh\nexit 0\n")
	return adapter.Package{
		Source: "github:example/pkg",
		Root:   os.DirFS(root),
		Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{
			Scripts: []manifest.ScriptArtifact{{ID: "run", Path: "scripts/run.sh"}},
		}},
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Grok runs Claude Code's or Cursor's copy of the built-in update check, so
// only a selection without either, or a project where Grok runs no hooks,
// reports that Grok goes without it. JSON keeps the original message.
func TestFreshnessSkipNoticeOnlyWhenGrokMissesTheCheck(t *testing.T) {
	root := ""
	checkout := Adapter{GitPrefix: &root}
	freshness := adapter.Package{Source: "github:jbaruch/agentic-context-registry", Manifest: manifest.Manifest{Artifacts: manifest.Artifacts{Hooks: []manifest.HookArtifact{{
		ID: "freshness-session-start", Event: manifest.HookSessionStart, Path: "internal/freshness/session-start.sh",
	}}}}}
	for _, test := range []struct {
		name     string
		adapters []adapter.Adapter
		text     string
	}{
		{"with Claude Code", []adapter.Adapter{checkout, claudecode.Adapter{}}, ""},
		{"with Cursor", []adapter.Adapter{checkout, cursor.Adapter{}}, ""},
		{"alone", []adapter.Adapter{checkout}, "Grok checks for package updates at session start only when Claude Code or Cursor is also selected."},
		{"outside a checkout", []adapter.Adapter{Adapter{}, claudecode.Adapter{}}, "Grok runs no project hooks here, so it will not check for package updates at session start."},
	} {
		t.Run(test.name, func(t *testing.T) {
			notices, err := adapter.CheckCapabilities(test.adapters, []adapter.Package{freshness})
			if err != nil {
				t.Fatal(err)
			}
			if test.text == "" {
				if len(notices) != 0 {
					t.Fatalf("notices = %+v, want none", notices)
				}
				return
			}
			if len(notices) != 1 || notices[0].Code != adapter.CodeHookSkipped || notices[0].TextMessage != test.text ||
				!strings.HasPrefix(notices[0].Message, `Grok skipped github:jbaruch/agentic-context-registry hook "freshness-session-start"`) {
				t.Fatalf("notices = %+v", notices)
			}
		})
	}
}
