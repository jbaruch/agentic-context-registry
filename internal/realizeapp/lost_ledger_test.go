package realizeapp

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// TestRealizeRecoversCheckoutThatLostItsLedger covers a realized checkout whose
// tracked .agents/registry.lock a pull removed. `acr install` then writes a
// lock with no ledger while the generated files are still on disk.
func TestRealizeRecoversCheckoutThatLostItsLedger(t *testing.T) {
	t.Parallel()
	const hook = ".claude/hooks/acr__example__all-agents__start/start.sh"
	realized := func(t *testing.T) (string, dependency.State, *Application, []byte) {
		t.Helper()
		project, state, application := hookCheckout(t)
		if stdout, stderr, code := runCLI(t, application, "realize", "--project", project); code != cli.ExitSuccess {
			t.Fatalf("first realize exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
		}
		return project, state, application, readFile(t, filepath.Join(project, ".agents", "registry.lock"))
	}

	t.Run("tracked shared config deleted by the pull", func(t *testing.T) {
		t.Parallel()
		project, state, application, lock := realized(t)
		for name := range projectConfig {
			if err := os.Remove(filepath.Join(project, filepath.FromSlash(name))); err != nil {
				t.Fatal(err)
			}
		}
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		requireRealizedAndCurrent(t, application, project)
		if got := readFile(t, filepath.Join(project, ".agents", "registry.lock")); !bytes.Equal(got, lock) {
			t.Fatalf("recovered lock = %s, want the lock before the ledger was lost: %s", got, lock)
		}
	})

	t.Run("every generated file left on disk", func(t *testing.T) {
		t.Parallel()
		project, state, application, _ := realized(t)
		// Cursor leaves a version field it finds without a ledger to the
		// project, so .cursor/hooks.json comes back shared and is not listed.
		generated := []string{hook, ".claude/settings.json", ".codex/config.toml", "AGENTS.md"}
		before := make(map[string][]byte, len(generated))
		for _, name := range generated {
			before[name] = readFile(t, filepath.Join(project, filepath.FromSlash(name)))
		}
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		requireRealizedAndCurrent(t, application, project)
		for _, name := range generated {
			if got := readFile(t, filepath.Join(project, filepath.FromSlash(name))); !bytes.Equal(got, before[name]) {
				t.Fatalf("recovery rewrote %s: %q", name, got)
			}
			requireLedgerOwnership(t, project, name, realize.OwnershipGenerated)
		}
	})

	t.Run("leftover config gained a project setting", func(t *testing.T) {
		t.Parallel()
		const config = ".codex/config.toml"
		project, state, application, _ := realized(t)
		edited := append([]byte("notify = []\n"), readFile(t, filepath.Join(project, filepath.FromSlash(config)))...)
		writeFixture(t, filepath.Join(project, filepath.FromSlash(config)), edited, 0o644)
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		// An empty array yields no preservation fragment, so the file can be
		// neither adopted as generated-only nor merged as shared.
		stdout, stderr, code := runCLI(t, application, "realize", "--project", project)
		if code != cli.ExitConflict || !strings.Contains(stderr, config) {
			t.Fatalf("realize exit = %d, stdout = %q, stderr = %q; want a refusal naming %s", code, stdout, stderr, config)
		}
		if got := readFile(t, filepath.Join(project, filepath.FromSlash(config))); !bytes.Equal(got, edited) {
			t.Fatalf("refused realize changed %s: %q", config, got)
		}
	})

	t.Run("unsigned translator differs from the output", func(t *testing.T) {
		const hook = ".codex/hooks/acr-hook.py"
		t.Parallel()
		project, state, application, _ := realized(t)
		edited := []byte("#!/bin/sh\necho edited\n")
		writeFixture(t, filepath.Join(project, filepath.FromSlash(hook)), edited, 0o755)
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, code := runCLI(t, application, "realize", "--project", project)
		if code != cli.ExitConflict || !strings.Contains(stderr, hook) {
			t.Fatalf("realize exit = %d, stdout = %q, stderr = %q; want a refusal naming %s", code, stdout, stderr, hook)
		}
		if got := readFile(t, filepath.Join(project, filepath.FromSlash(hook))); !bytes.Equal(got, edited) {
			t.Fatalf("refused realize changed %s: %q", hook, got)
		}
	})
}

// The second package sorts before the first by Claude block ID but after
// it by Codex block ID. Incremental realization appends it to both hosts.
func TestLostLedgerIncrementalRuleHosts(t *testing.T) {
	project, _, app := uninstallFixtureWithHooks(t, []string{"claude-code", "codex"}, firstSource, secondSource)
	state := loadStateForRecovery(t, project)
	state.Project.Freshness = "none"
	first := state
	first.Project.Dependencies = first.Project.Dependencies[:1]
	first.Lock.Dependencies = first.Lock.Dependencies[:1]
	if err := dependency.WriteState(project, first); err != nil {
		t.Fatal(err)
	}
	requireRealizedAndCurrent(t, app, project)
	state.Lock.Realization = loadStateForRecovery(t, project).Lock.Realization
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	requireRealizedAndCurrent(t, app, project)
	before := readProjectFile(t, project, "CLAUDE.md")
	state.Lock.Realization = nil
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	requireRealizedAndCurrent(t, app, project)
	if !bytes.Equal(before, readProjectFile(t, project, "CLAUDE.md")) {
		t.Fatal("reordered existing blocks")
	}
	for _, host := range []string{"CLAUDE.md", "AGENTS.md"} {
		requireLedgerOwnership(t, project, host, realize.OwnershipGenerated)
	}
}

func loadStateForRecovery(t *testing.T, project string) dependency.State {
	t.Helper()
	state, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestLostLedgerReleaseBump(t *testing.T) {
	for _, tc := range []struct{ agent, root, config string }{
		{"claude-code", ".claude", ".claude/settings.json"},
		{"codex", ".codex", ".codex/config.toml"},
		{"cursor", ".cursor", ".cursor/hooks.json"},
		{"grok", ".grok", ".grok/hooks/acr.json"},
		{"antigravity", ".agent", ".agent/hooks.json"},
		{"copilot", ".github", ".github/hooks/acr.json"},
	} {
		for _, leaf := range []string{"session.sh", "renamed.sh"} {
			t.Run(tc.agent+"/"+leaf, func(t *testing.T) {
				project, loader, app := uninstallFixtureWithHooks(t, []string{tc.agent}, firstSource)
				initRepository(t, project)
				state := loadStateForRecovery(t, project)
				state.Project.Freshness = "none"
				pkg := loader.packages[firstSource]
				pkg.manifest.Artifacts.Rules = nil
				if tc.agent == "grok" && runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
					t.Skip("Grok native hooks require Linux or macOS")
				}
				if leaf == "renamed.sh" {
					pkg.manifest.Artifacts.Hooks[0].Path = "hooks/session start.sh"
					writeFixture(t, filepath.Join(pkg.root, "hooks/session start.sh"), []byte("#!/bin/sh\n"), 0755)
				}
				pkg.manifest.Artifacts.Hooks[0].Args = []string{"old-argument", "a ' quote", "", "cursor", "session-start", "foo"}
				loader.packages[firstSource] = pkg
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				requireRealizedAndCurrent(t, app, project)
				locked := &state.Lock.Dependencies[0]
				locked.ReleaseID, locked.Tag, locked.PackageVersion = 2, "v2.0.0", "2.0.0"
				locked.Commit, locked.ContentHash = strings.Repeat("b", 40), "sha256:"+strings.Repeat("1", 64)
				pkg.manifest.Artifacts.Hooks[0].Args = []string{"new-argument"}
				pkg.manifest.Artifacts.Hooks[0].Path = "hooks/" + leaf
				const updated = "#!/bin/sh\necho new\n"
				writeFixture(t, filepath.Join(pkg.root, "hooks/"+leaf), []byte(updated), 0755)
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				requireRealizedAndCurrent(t, app, project)
				if got := string(readProjectFile(t, project, tc.root+"/hooks/acr__example__first__session/"+leaf)); got != updated {
					t.Fatal(got)
				}
				config := string(readProjectFile(t, project, tc.config))
				if strings.Contains(config, "old-argument") || !strings.Contains(config, "/"+leaf) || !strings.Contains(config, "new-argument") {
					t.Fatalf("stale command in %s", tc.config)
				}
				if leaf == "renamed.sh" {
					requireExists(t, project, false, tc.root+"/hooks/acr__example__first__session/session start.sh")
				}
				if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestLostLedgerHookIDChange(t *testing.T) {
	for agent, surface := range nativeSurfaces {
		for _, edit := range []string{"none", "executable", "config"} {
			t.Run(agent+"/"+edit, func(t *testing.T) {
				project, loader, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource)
				initRepository(t, project)
				state := loadStateForRecovery(t, project)
				state.Project.Freshness = "none"
				pkg := loader.packages[firstSource]
				pkg.manifest.Artifacts.Rules = nil
				loader.packages[firstSource] = pkg
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				requireRealizedAndCurrent(t, app, project)
				oldConfig := readProjectFile(t, project, surface.config)
				// A lock-only rebuild restores package versions without the ledger.
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				pkg.manifest.Artifacts.Hooks[0].ID = "renamed"
				loader.packages[firstSource] = pkg
				const oldName = "acr__example__first__session"
				oldFile := surface.root + "/hooks/" + oldName + "/session.sh"
				switch edit {
				case "executable":
					writeFixture(t, filepath.Join(project, oldFile), []byte("#!/bin/sh\n# owner edit\n"), 0755)
				case "config":
					// The edited registration still mentions the old executable.
					writeFixture(t, filepath.Join(project, surface.config), bytes.ReplaceAll(oldConfig, []byte("session.sh"), []byte("session.sh --custom")), 0644)
				}
				if edit != "none" {
					before := hashProjectTree(t, project)
					_, diag, code := runCLI(t, app, "realize", "--project", project)
					if code != cli.ExitConflict || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
						t.Fatalf("upgrade with unverified %s: %d %s", edit, code, diag)
					}
					return
				}
				realizeProject(t, app, project)
				if got := readProjectFile(t, project, surface.config); bytes.Contains(got, []byte(oldName+"/")) || !bytes.Contains(got, []byte("acr__example__first__renamed/")) {
					t.Errorf("hook ID change left inconsistent registrations in %s", surface.config)
				}
				requireExists(t, project, false, oldFile)
				currentFile := filepath.Join(project, surface.root, "hooks/acr__example__first__renamed/session.sh")
				if err := os.Remove(currentFile); err != nil {
					t.Fatal(err)
				}
				if _, diag, code := runCLI(t, app, "check", "--project", project); code != cli.ExitChanges || !strings.Contains(diag, surface.config) {
					t.Errorf("check with recorded registration and missing executable: %d %s", code, diag)
				}
				realizeProject(t, app, project)
				if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
					t.Errorf("uninstall after hook ID change: %v", err)
				}

				// A restored registration can refer to an absent executable even
				// while its package is declared and the rest of the tree is current.
				pkg.manifest.Artifacts.Hooks = nil
				loader.packages[firstSource] = pkg
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				realizeProject(t, app, project)
				writeFixture(t, filepath.Join(project, surface.config), oldConfig, 0644)
				_, diag, code := runCLI(t, app, "check", "--project", project)
				if code != cli.ExitChanges || !strings.Contains(diag, surface.config) {
					t.Errorf("check with missing executable: %d %s", code, diag)
				}
			})
		}
	}
}

func TestLostLedgerPreservesProjectContent(t *testing.T) {
	project, loader, app := uninstallFixtureWithHooks(t, []string{"claude-code", "codex", "cursor"}, firstSource)
	state := loadStateForRecovery(t, project)
	state.Project.SchemaVersion = dependency.CurrentSchemaVersion
	state.Project.SharedSkills = true
	state.Project.Freshness = "none"
	pkg := loader.packages[firstSource]
	pkg.manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "demo", Path: "skills/demo"}}
	pkg.manifest.Artifacts.Scripts = []manifest.ScriptArtifact{{ID: "run", Path: "run.sh"}}
	loader.packages[firstSource] = pkg
	const local = "Local instructions\n"
	writeFixture(t, filepath.Join(project, "AGENTS.md"), []byte(local), 0644)
	for name, content := range projectConfig {
		writeFixture(t, filepath.Join(project, name), []byte(content), 0644)
	}
	for _, version := range []string{"older", "newer"} {
		writeFixture(t, filepath.Join(pkg.root, "skills/demo/SKILL.md"), []byte("# "+version+"\n"), 0644)
		writeFixture(t, filepath.Join(pkg.root, "run.sh"), []byte("#!/bin/sh\necho "+version+"\n"), 0755)
		writeFixture(t, filepath.Join(pkg.root, "rules/guidance.md"), []byte("# "+version+"\n"), 0644)
		pkg.manifest.Artifacts.Hooks[0].Args = []string{version}
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		if version == "newer" {
			const shared = ".agents/skills/acr__example__first__demo/SKILL.md"
			before := hashProjectTree(t, project)
			if _, stderr, exit := runCLI(t, app, "realize", "--project", project); exit != cli.ExitConflict || !strings.Contains(stderr, shared) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatalf("lost shared skill ownership: exit %d, %s", exit, stderr)
			}
			if err := os.Rename(filepath.Join(project, shared), filepath.Join(project, "saved-skill.md")); err != nil {
				t.Fatal(err)
			}
		}
		requireRealizedAndCurrent(t, app, project)
	}
	for _, name := range []string{
		".agents/skills/acr__example__first__demo/SKILL.md",
		".claude/skills/acr__example__first__demo/SKILL.md",
		".codex/scripts/acr__example__first__run/run.sh",
		".cursor/rules/acr__example__first__guidance.mdc",
		"CLAUDE.md", "AGENTS.md", ".claude/settings.json", ".codex/config.toml", ".cursor/hooks.json",
	} {
		got := string(readProjectFile(t, project, name))
		if strings.Contains(got, "older") || !strings.Contains(got, "newer") {
			t.Fatalf("wrong release in %s", name)
		}
	}
	if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"AGENTS.md": local, ".claude/settings.json": `"permissions": {"allow": []}`, ".codex/config.toml": projectConfig[".codex/config.toml"], ".cursor/hooks.json": `"stop": []`} {
		got := string(readProjectFile(t, project, name))
		if !strings.Contains(got, want) || strings.Contains(got, "acr__") || strings.Contains(got, "acr:begin") {
			t.Fatalf("after uninstall %s = %q", name, got)
		}
	}
}

func TestLostLedgerRefusesAmbiguousHook(t *testing.T) {
	project, _, app := hookCheckout(t)
	const name = ".claude/settings.json"
	const handler = `{"hooks":[{"type":"command","command":"${CLAUDE_PROJECT_DIR}/.claude/hooks/acr__example__all-agents__start/start.sh","args":["old"]}]}`
	content := []byte(`{"hooks":{"SessionStart":[` + handler + "," + handler + `]}}`)
	writeFixture(t, filepath.Join(project, name), content, 0644)
	if _, stderr, code := runCLI(t, app, "realize", "--project", project); code != cli.ExitConflict || !strings.Contains(stderr, "duplicate_config_entry") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !bytes.Equal(readProjectFile(t, project, name), content) {
		t.Fatal("changed ambiguous config")
	}
}

func TestLostLedgerWindowsHook(t *testing.T) {
	project, loader, app := uninstallFixtureWithHooks(t, []string{"codex"}, firstSource)
	state := loadStateForRecovery(t, project)
	state.Project.Freshness = "none"
	pkg := loader.packages[firstSource]
	pkg.manifest.SchemaVersion = 2
	pkg.manifest.OS = []string{"linux", "darwin", "windows"}
	for _, version := range []string{"old", "new"} {
		hook := &pkg.manifest.Artifacts.Hooks[0]
		hook.Event = manifest.HookPreToolUse
		hook.Path = "hooks/" + version + ".ps1"
		hook.Args = []string{version, "two words"}
		writeFixture(t, filepath.Join(pkg.root, hook.Path), []byte("exit 0\n"), 0755)
		loader.packages[firstSource] = pkg
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		requireRealizedAndCurrent(t, app, project)
	}
	const config = ".codex/config.toml"
	got := string(readProjectFile(t, project, config))
	if strings.Count(got, "command_windows = ") != 1 || strings.Contains(got, "old.ps1") || !strings.Contains(got, "new.ps1") {
		t.Fatal("expected one current pair of commands")
	}
	requireLedgerOwnership(t, project, config, realize.OwnershipGenerated)
	requireExists(t, project, false, ".codex/hooks/acr__example__first__session/old.ps1")
	if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(project, config)); !os.IsNotExist(err) {
		t.Fatalf("config after uninstall: %v", err)
	}
}

func TestLostLedgerAddedHook(t *testing.T) {
	project, loader, app := uninstallFixtureWithHooks(t, []string{"claude-code", "codex"}, firstSource)
	state := loadStateForRecovery(t, project)
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	requireRealizedAndCurrent(t, app, project)
	pkg := loader.packages[firstSource]
	pkg.manifest.Artifacts.Hooks = append(pkg.manifest.Artifacts.Hooks, manifest.HookArtifact{ID: "finish", Path: "hooks/finish.sh", Event: manifest.HookStop})
	writeFixture(t, filepath.Join(pkg.root, "hooks/finish.sh"), []byte("#!/bin/sh\n"), 0755)
	loader.packages[firstSource] = pkg
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	requireRealizedAndCurrent(t, app, project)
	for _, config := range []string{".claude/settings.json", ".codex/config.toml"} {
		requireLedgerOwnership(t, project, config, realize.OwnershipGenerated)
	}
}

func TestLostLedgerRefusesTrackedAlias(t *testing.T) {
	const hook = ".claude/hooks/acr__example__all-agents__start/start.sh"
	const config = ".claude/settings.json"
	const skill = ".agents/skills/acr__example__first__demo/SKILL.md"
	for _, tc := range []struct {
		name, target, indexed string
		indexOnly             bool
	}{
		{name: "generated hook", target: hook, indexed: strings.Replace(hook, "acr__", "ACR__", 1)},
		{name: "shared skill", target: skill, indexed: strings.Replace(skill, "acr__", "ACR__", 1)},
		{name: "index-only hook", target: hook, indexed: strings.Replace(hook, "acr__", "ACR__", 1), indexOnly: true},
		{name: "Unicode hook alias", target: hook, indexed: strings.Replace(hook, "hooks", "hooKs", 1), indexOnly: true},
		{name: "shared config", target: config, indexed: ".claude/SETTINGS.json"},
		{name: "Unicode config alias", target: config, indexed: ".claude/ſettings.json", indexOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var project string
			var app *Application
			if tc.target == skill {
				var loader *multiPackageLoader
				project, loader, app = uninstallFixtureWithHooks(t, []string{"claude-code", "codex"}, firstSource)
				state := loadStateForRecovery(t, project)
				state.Project.SchemaVersion = dependency.CurrentSchemaVersion
				state.Project.SharedSkills = true
				state.Project.Freshness = "none"
				pkg := loader.packages[firstSource]
				pkg.manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "demo", Path: "skills/demo"}}
				loader.packages[firstSource] = pkg
				writeFixture(t, filepath.Join(pkg.root, "skills/demo/SKILL.md"), []byte("# Demo\n"), 0o644)
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
			} else {
				project, _, app = hookCheckout(t)
			}
			initRepository(t, project)
			content := []byte("project file\n")
			if tc.target == config {
				content = []byte(sharedAliasConfig)
			}
			working, alias := tc.indexed, tc.target
			if tc.indexOnly {
				working, alias = tc.target, tc.indexed
			}
			writeFixture(t, filepath.Join(project, working), content, 0o644)
			if _, err := os.Stat(filepath.Join(project, alias)); os.IsNotExist(err) {
				t.Skipf("filesystem does not fold %q to %q", tc.indexed, tc.target)
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.indexOnly {
				blob := strings.TrimSpace(gitFixtureCommand(t, project, "hash-object", "-w", tc.target))
				gitFixtureCommand(t, project, "update-index", "--add", "--cacheinfo", "100644", blob, tc.indexed)
			} else {
				gitFixtureCommand(t, project, "add", "-f", "--", tc.indexed)
			}
			before := hashProjectTree(t, project)
			if _, stderr, code := runCLI(t, app, "realize", "--project", project); code != cli.ExitConflict || !strings.Contains(stderr, tc.target) {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			if !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatal("alias refusal changed project files")
			}
		})
	}
}

const sharedAliasConfig = `{"permissions":{"allow":[]},"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"${CLAUDE_PROJECT_DIR}/.claude/hooks/acr__example__all-agents__start/old.sh","args":["custom"]}]}]}}`

func TestLostLedgerRefusesUnmatchedHandler(t *testing.T) {
	for _, tc := range []struct {
		agent, config, old, next string
		event                    manifest.HookEvent
	}{
		{"cursor", ".cursor/hooks.json", "before cursor session-start test.sh", "new.sh", manifest.HookSessionStart},
		{"codex", ".codex/config.toml", "a&b.sh", "renamed.sh", manifest.HookSessionStart},
		{"codex", ".codex/config.toml", "old.ps1", "new.ps1", manifest.HookPreToolUse},
	} {
		t.Run(tc.old, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{tc.agent}, firstSource)
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			pkg := loader.packages[firstSource]
			pkg.manifest.SchemaVersion = 2
			pkg.manifest.OS = []string{"linux", "darwin"}
			hook := &pkg.manifest.Artifacts.Hooks[0]
			hook.Event = tc.event
			for _, leaf := range []string{tc.old, tc.next} {
				if leaf == "new.ps1" {
					pkg.manifest.OS = append(pkg.manifest.OS, "windows")
				}
				hook.Path = "hooks/" + leaf
				writeFixture(t, filepath.Join(pkg.root, hook.Path), []byte("exit 0\n"), 0755)
				loader.packages[firstSource] = pkg
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				if leaf == tc.old {
					requireRealizedAndCurrent(t, app, project)
				}
			}
			want := tc.old
			if tc.agent == "cursor" {
				want = "ambiguous hook invocation"
			}
			// Without ownership evidence the command text alone is ambiguous.
			receipt := readProjectFile(t, project, appliedPath)
			if err := os.Remove(filepath.Join(project, appliedPath)); err != nil {
				t.Fatal(err)
			}
			before := readProjectFile(t, project, tc.config)
			_, stderr, code := runCLI(t, app, "realize", "--project", project)
			if code != cli.ExitConflict || !strings.Contains(stderr, want) || !strings.Contains(stderr, "remove the stale entry") || !strings.Contains(stderr, "acr realize") {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			if !bytes.Equal(before, readProjectFile(t, project, tc.config)) {
				t.Fatal("changed config despite unmatched handler")
			}
			// Restoring the exact receipt identifies both the old handler and file.
			writeFixture(t, filepath.Join(project, appliedPath), receipt, 0644)
			requireRealizedAndCurrent(t, app, project)
			requireExists(t, project, false, nativeSurfaces[tc.agent].root+"/hooks/acr__example__first__session/"+tc.old)
		})
	}
}
