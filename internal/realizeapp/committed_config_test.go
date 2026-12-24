package realizeapp

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/pelletier/go-toml/v2"
)

// projectConfig is the project-authored content each shared config file holds
// before ACR merges its hook entries into it.
var projectConfig = map[string]string{
	".claude/settings.json": "{\n  \"permissions\": {\"allow\": []}\n}\n",
	".codex/config.toml":    "# project settings\nmodel = \"gpt\"\n",
	".cursor/hooks.json":    "{\n  \"hooks\": {\"stop\": []}\n}\n",
}

// hookCheckout is a checkout of a project whose one package ships a
// session-start hook for Claude Code, Codex and Cursor. It has no realization
// ledger, as in a fresh clone or a linked worktree of a project that keeps
// .agents/registry.lock uncommitted.
func hookCheckout(t *testing.T) (string, dependency.State, *Application) {
	t.Helper()
	project, state, application, _, _ := hookCheckoutPackage(t)
	return project, state, application
}

// hookCheckoutPackage also returns the package root and manifest, so a test can
// publish a new version of the hook.
func hookCheckoutPackage(t *testing.T) (string, dependency.State, *Application, string, manifest.Manifest) {
	t.Helper()
	project, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "hooks", "start.sh"), []byte("#!/bin/sh\n"), 0o755)
	value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "start", Event: manifest.HookSessionStart, Path: "hooks/start.sh"}}
	state.Project.Agents = []string{"claude-code", "codex", "cursor"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	return project, state, &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}, packageRoot, value
}

// committedSharedConfig realizes into the project-authored config files and
// returns the bytes that checkout would commit, with the ledger left behind.
func committedSharedConfig(t *testing.T) map[string][]byte {
	t.Helper()
	project, _, application := hookCheckout(t)
	for name, content := range projectConfig {
		writeFixture(t, filepath.Join(project, name), []byte(content), 0o644)
	}
	if stdout, stderr, code := runCLI(t, application, "realize", "--project", project); code != cli.ExitSuccess {
		t.Fatalf("first checkout realize exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	committed := make(map[string][]byte, len(projectConfig))
	for name := range projectConfig {
		committed[name] = readFile(t, filepath.Join(project, name))
	}
	return committed
}

func requireRealizedAndCurrent(t *testing.T, application *Application, project string) {
	t.Helper()
	for _, command := range []string{"realize", "check"} {
		if stdout, stderr, code := runCLI(t, application, command, "--project", project); code != cli.ExitSuccess {
			t.Fatalf("%s exit = %d, stdout = %q, stderr = %q", command, code, stdout, stderr)
		}
	}
}

func requireLedgerOwnership(t *testing.T, project, name string, want realize.Ownership) {
	t.Helper()
	loaded, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(loaded.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range ledger.Targets {
		if target.Path == name {
			if target.Ownership != want {
				t.Fatalf("%s ownership = %s, want %s", name, target.Ownership, want)
			}
			return
		}
	}
	t.Fatalf("ownership ledger has no target %s", name)
}

func TestFreshCheckoutRealizesCommittedSharedConfig(t *testing.T) {
	t.Parallel()
	committed := committedSharedConfig(t)

	for name, content := range committed {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !bytes.Contains(content, []byte("acr__example__all-agents__start/start.sh")) {
				t.Fatalf("committed %s holds no ACR hook entry: %s", name, content)
			}
			project, _, application := hookCheckout(t)
			writeFixture(t, filepath.Join(project, name), content, 0o644)
			requireRealizedAndCurrent(t, application, project)
			if got := readFile(t, filepath.Join(project, name)); !bytes.Equal(got, content) {
				t.Fatalf("%s = %q, want the committed bytes %q", name, got, content)
			}
			requireLedgerOwnership(t, project, name, realize.OwnershipShared)
		})
	}

	t.Run("JSON another tool re-indented", func(t *testing.T) {
		t.Parallel()
		const name = ".claude/settings.json"
		var indented bytes.Buffer
		if err := json.Indent(&indented, committed[name], "", "    "); err != nil {
			t.Fatal(err)
		}
		project, _, application := hookCheckout(t)
		writeFixture(t, filepath.Join(project, name), indented.Bytes(), 0o644)
		requireRealizedAndCurrent(t, application, project)
		if got := readFile(t, filepath.Join(project, name)); !bytes.Equal(got, indented.Bytes()) {
			t.Fatalf("%s = %q, want the committed layout %q", name, got, indented.Bytes())
		}
		requireLedgerOwnership(t, project, name, realize.OwnershipShared)
	})

	refusals := []struct {
		name, file, old, new, want string
	}{
		{
			name: "field holding another value", file: ".cursor/hooks.json",
			old: `"version":1`, new: `"version":2`, want: "requires root version 1",
		},
		{
			name: "same shell command with args", file: ".claude/settings.json",
			old: `/start.sh'"`, new: `/start.sh'","args":["--edited"]`, want: "invalid Claude command handler shape",
		},
	}
	for _, refusal := range refusals {
		t.Run(refusal.name, func(t *testing.T) {
			t.Parallel()
			content := bytes.Replace(committed[refusal.file], []byte(refusal.old), []byte(refusal.new), 1)
			if bytes.Equal(content, committed[refusal.file]) {
				t.Fatalf("committed %s has no %s: %s", refusal.file, refusal.old, committed[refusal.file])
			}
			project, _, application := hookCheckout(t)
			writeFixture(t, filepath.Join(project, refusal.file), content, 0o644)
			stdout, stderr, code := runCLI(t, application, "realize", "--project", project)
			if code != cli.ExitConflict || !strings.Contains(stderr, refusal.want) {
				t.Fatalf("realize exit = %d, stdout = %q, stderr = %q; want %s", code, stdout, stderr, refusal.want)
			}
			if got := readFile(t, filepath.Join(project, refusal.file)); !bytes.Equal(got, content) {
				t.Fatalf("refused realize changed %s: %q", refusal.file, got)
			}
		})
	}
}

func TestSharedConfigAfterUnmanagedRemoval(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"realize", "uninstall", "tracked uninstall", "partial removal", "empty TOML table", "managed edit", "managed removal"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			project, state, application := hookCheckout(t)
			requireRealizedAndCurrent(t, application, project)
			configs := []struct {
				name             string
				managed, partial []byte
			}{
				{name: ".claude/settings.json"},
				{name: ".codex/config.toml"},
			}
			for i := range configs {
				config := &configs[i]
				path := filepath.Join(project, config.name)
				config.managed = readFile(t, path)
				switch config.name {
				case ".claude/settings.json":
					config.partial = append([]byte(`{"keep":true,`), config.managed[1:]...)
					writeFixture(t, path, append([]byte(`{"drop":true,`), config.partial[1:]...), 0o644)
				case ".codex/config.toml":
					config.partial = append([]byte("keep = []\n"), config.managed...)
					if action == "empty TOML table" {
						config.partial = append(bytes.Clone(config.managed), []byte("\n[user_table]\n")...)
					}
					writeFixture(t, path, append([]byte("drop = true\n"), config.partial...), 0o644)
				}
			}
			requireRealizedAndCurrent(t, application, project)
			if action == "tracked uninstall" {
				initRepository(t, project)
				gitFixtureCommand(t, project, "add", ".claude/settings.json", ".codex/config.toml")
			}
			for _, config := range configs {
				requireLedgerOwnership(t, project, config.name, realize.OwnershipShared)
				observed := config.managed
				switch action {
				case "partial removal", "empty TOML table":
					observed = config.partial
				case "managed edit":
					observed = bytes.Replace(observed, []byte("/start.sh"), []byte("/edited.sh"), 1)
				case "managed removal":
					observed = []byte("{}\n")
					if config.name == ".codex/config.toml" {
						observed = []byte("# no managed hooks\n")
					}
				}
				writeFixture(t, filepath.Join(project, config.name), observed, 0o644)
			}

			switch action {
			case "realize", "partial removal", "empty TOML table":
				if action == "realize" {
					if _, stderr, code := runCLI(t, application, "check", "--project", project); code != cli.ExitChanges {
						t.Fatalf("check before merge exit = %d, stderr = %q; want pending changes", code, stderr)
					}
					stdout, stderr, code := runCLI(t, application, "realize", "--dry-run", "--json", "--project", project)
					if code != cli.ExitSuccess {
						t.Fatalf("dry-run exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
					}
					var payload struct {
						Result Result `json:"result"`
					}
					if err := json.Unmarshal([]byte(stdout), &payload); err != nil {
						t.Fatal(err)
					}
					merged := make(map[string]bool)
					for _, operation := range payload.Result.Plan.Operations {
						if operation.Kind == realize.OperationMerge {
							merged[operation.Path] = true
						}
					}
					for _, config := range configs {
						if !merged[config.name] {
							t.Fatalf("dry-run omitted merge of %s: %s", config.name, stdout)
						}
					}
				}
				requireRealizedAndCurrent(t, application, project)
				for _, config := range configs {
					requireLedgerOwnership(t, project, config.name, realize.OwnershipShared)
					want := config.managed
					if action != "realize" {
						want = config.partial
					}
					if got := readFile(t, filepath.Join(project, config.name)); !bytes.Equal(got, want) {
						t.Fatalf("%s = %q, want %q", config.name, got, want)
					}
				}
			case "uninstall", "tracked uninstall":
				if action == "tracked uninstall" {
					requireRealizedAndCurrent(t, application, project)
				}
				stdout, stderr, code := runCLI(t, application, "uninstall", state.Project.Dependencies[0].Source, "--project", project)
				if code != cli.ExitSuccess {
					t.Fatalf("uninstall exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
				}
				remaining := ledgerPaths(projectLedger(t, project))
				for _, config := range configs {
					if _, owned := remaining[config.name]; owned {
						t.Fatalf("uninstall retained ledger ownership of %s", config.name)
					}
					if action == "uninstall" && config.name == ".codex/config.toml" {
						if _, err := os.Stat(filepath.Join(project, config.name)); !os.IsNotExist(err) {
							t.Errorf("untracked Codex config still present after uninstall: %v", err)
						}
						continue
					}
					got := readFile(t, filepath.Join(project, config.name))
					if bytes.Contains(got, []byte("/start.sh")) ||
						(config.name == ".claude/settings.json" && !json.Valid(got)) {
						t.Errorf("uninstall left %s = %q", config.name, got)
					}
				}
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				requireRealizedAndCurrent(t, application, project)
				for _, config := range configs {
					if !bytes.Contains(readFile(t, filepath.Join(project, config.name)), []byte("/start.sh")) {
						t.Errorf("reinstall did not restore hook in %s", config.name)
					}
				}
			case "managed edit", "managed removal":
				for _, command := range []string{"realize", "check", "uninstall"} {
					args := []string{command, "--project", project}
					if command == "uninstall" {
						args = append(args, state.Project.Dependencies[0].Source)
					}
					_, stderr, code := runCLI(t, application, args...)
					if code != cli.ExitConflict || !strings.Contains(stderr, "ledger-owned structured entry start was edited or removed: restore the managed entry") {
						t.Fatalf("%s exit = %d, stderr = %q; want managed-entry conflict", command, code, stderr)
					}
				}
			}
		})
	}
}

func TestPartialUninstallAfterUnmanagedRemoval(t *testing.T) {
	t.Parallel()
	project, _, application := uninstallFixtureWithHooks(t, []string{"claude-code", "codex"}, firstSource, secondSource)
	realizeProject(t, application, project)
	managed := make(map[string][]byte)
	for _, name := range []string{".claude/settings.json", ".codex/config.toml"} {
		path := filepath.Join(project, name)
		managed[name] = readFile(t, path)
		foreign := append([]byte("drop = true\n"), managed[name]...)
		if name == ".claude/settings.json" {
			foreign = append([]byte(`{"drop":true,`), managed[name][1:]...)
		}
		writeFixture(t, path, foreign, 0o644)
	}
	requireRealizedAndCurrent(t, application, project)
	for name, content := range managed {
		requireLedgerOwnership(t, project, name, realize.OwnershipShared)
		writeFixture(t, filepath.Join(project, name), content, 0o644)
	}
	if _, err := application.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	for name := range managed {
		requireLedgerOwnership(t, project, name, realize.OwnershipShared)
		got := readFile(t, filepath.Join(project, name))
		if bytes.Contains(got, []byte("acr__example__first__session")) || !bytes.Contains(got, []byte("acr__example__second__session")) {
			t.Fatalf("%s did not retain just the second hook: %s", name, got)
		}
	}
	if _, stderr, code := runCLI(t, application, "check", "--project", project); code != cli.ExitSuccess {
		t.Fatalf("check after partial uninstall exit = %d, stderr = %q", code, stderr)
	}
}

func TestRealizePreservesRewrittenHookNeighbors(t *testing.T) {
	t.Parallel()
	project, _, app := hookCheckout(t)
	configs := []struct{ path, event, foreign string }{
		{".claude/settings.json", "SessionStart", `{"hooks":[{"type":"command","command":"tessl-dispatcher"}]}`},
		{".cursor/hooks.json", "sessionStart", `{"command":"tessl-dispatcher"}`},
	}
	for _, config := range configs {
		writeFixture(t, filepath.Join(project, config.path), []byte(`{"hooks":{"`+config.event+`":[`+config.foreign+`]}}`), 0o644)
	}
	codex := filepath.Join(project, ".codex/config.toml")
	writeFixture(t, codex, []byte("[[hooks.SessionStart]]\nhooks = [{type='command', command='tessl-dispatcher'}]\n"), 0o644)
	requireRealizedAndCurrent(t, app, project)

	var config map[string]map[string][]map[string]any
	if err := toml.Unmarshal(readFile(t, codex), &config); err != nil {
		t.Fatal(err)
	}
	groups := config["hooks"]["SessionStart"]
	if len(groups) != 2 {
		t.Fatalf("expected both SessionStart groups, got %d", len(groups))
	}
	groups[0], groups[1] = groups[1], groups[0]
	serialized, err := toml.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	rewrites := map[string][]byte{codex: serialized}
	writeFixture(t, codex, serialized, 0o644)
	for _, config := range configs {
		path := filepath.Join(project, config.path)
		var doc struct {
			Hooks   map[string][]json.RawMessage `json:"hooks"`
			Version int                          `json:"version,omitempty"`
		}
		if err := json.Unmarshal(readFile(t, path), &doc); err != nil {
			t.Fatal(err)
		}
		handlers := doc.Hooks[config.event]
		if len(handlers) != 2 || string(handlers[0]) != config.foreign {
			t.Fatalf("unexpected initial %s handlers: %s", config.path, handlers)
		}
		handlers[0], handlers[1] = handlers[1], bytes.Replace(handlers[0], []byte("dispatcher"), []byte("plugin-path-hook"), 1)
		content, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		rewrites[path] = content
		writeFixture(t, path, content, 0o644)
	}
	requireRealizedAndCurrent(t, app, project)
	for path, want := range rewrites {
		if got := readFile(t, path); !bytes.Equal(got, want) {
			t.Errorf("realize changed the rewritten %s", path)
		}
	}
}

// A foreign tool that re-serializes a JSON config sorts object keys and
// re-indents it, changing no value. Every JSON adapter's managed hook, which
// shares its file with project content, must survive. Grok refuses to share a
// checkout with Claude Code or Cursor.
func TestRealizePreservesKeyReorderedHooks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		agents []string
		path   string
		seed   string
	}{
		{[]string{"claude-code"}, ".claude/settings.json", `{"permissions": {"deny": [], "allow": []}}`},
		{[]string{"cursor"}, ".cursor/hooks.json", `{"version": 1, "hooks": {"stop": []}}`},
		{[]string{"grok"}, ".grok/hooks/acr.json", `{"hooks": {"stop": []}, "note": {"b": 1, "a": 2}}`},
		{[]string{"copilot"}, ".github/hooks/acr.json", `{"version": 1, "hooks": {"stop": []}}`},
		{[]string{"codex", "antigravity"}, ".agent/hooks.json", `{"note": {"b": 1, "a": 2}}`},
	} {
		t.Run(tc.agents[len(tc.agents)-1], func(t *testing.T) {
			t.Parallel()
			project, state, app, packageRoot, pkg := hookCheckoutPackage(t)
			state.Project.Agents = tc.agents
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("git", "-C", project, "init", "-q").CombinedOutput(); err != nil {
				t.Fatalf("git init: %v: %s", err, out)
			}
			path := filepath.Join(project, tc.path)
			writeFixture(t, path, []byte(tc.seed), 0o644)
			if stdout, stderr, code := runCLI(t, app, "realize", "--project", project); code != cli.ExitSuccess {
				t.Fatalf("realize exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
			realized := readFile(t, path)
			if !bytes.Contains(realized, []byte("start")) {
				t.Fatalf("realize did not write the hook into %s: %s", tc.path, realized)
			}
			var value any
			if err := json.Unmarshal(realized, &value); err != nil {
				t.Fatal(err)
			}
			rewritten, err := json.MarshalIndent(value, "", "\t")
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(rewritten, realized) {
				t.Fatal("the rewrite changed no file layout")
			}
			writeFixture(t, path, rewritten, 0o644)
			requireRealizedAndCurrent(t, app, project)
			if got := readFile(t, path); !bytes.Equal(got, rewritten) {
				t.Errorf("realize changed the rewritten %s:\n%s", tc.path, got)
			}
			edited := bytes.Replace(rewritten, []byte("start.sh"), []byte("other.sh"), 1)
			writeFixture(t, path, edited, 0o644)
			if _, _, code := runCLI(t, app, "realize", "--project", project); code == cli.ExitSuccess {
				t.Errorf("realize accepted a changed handler in %s", tc.path)
			}
			// An upgrade that changes the hook's value after the foreign rewrite
			// is still the unedited entry.
			writeFixture(t, path, rewritten, 0o644)
			writeFixture(t, filepath.Join(packageRoot, "hooks", "next.sh"), []byte("#!/bin/sh\n"), 0o755)
			pkg.Artifacts.Hooks = []manifest.HookArtifact{{ID: "start", Event: manifest.HookSessionStart, Path: "hooks/next.sh"}}
			upgraded := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: pkg}), fallback: cli.UnavailableApplication{}}
			requireRealizedAndCurrent(t, upgraded, project)
			if got := readFile(t, path); !bytes.Contains(got, []byte("next.sh")) || bytes.Contains(got, []byte("start.sh")) {
				t.Errorf("upgrade did not replace the hook in %s:\n%s", tc.path, got)
			}
		})
	}
}
