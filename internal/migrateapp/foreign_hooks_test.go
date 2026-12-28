package migrateapp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/pelletier/go-toml/v2"
)

func TestFinalizeRewrittenInlineHooks(t *testing.T) {
	const path = ".codex/config.toml"
	const user = "{type='command',command='echo tessl hook run'}"
	const dispatcher = "{type='command',command='tessl hook run --event=Stop --agent=codex --schema-version=1'}"
	for _, tc := range []struct {
		name, groups string
		refuse       bool
	}{
		{"user group", "{hooks=[" + user + "]}", false},
		{"separate groups", "{hooks=[" + user + "]}, {hooks=[" + dispatcher + "]}", true},
		{"mixed group", "{hooks=[{type='command',command='echo keep'}, " + dispatcher + "]}", true},
		{"Windows override", "{hooks=[{type='command',command='tessl hook run',command_windows='echo keep'}]}", true},
		{"comment inside handlers", "{hooks=[\n # keep my note\n " + dispatcher + ",\n]}", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, path, "# Codex\n")
			coexist(t, root)

			// Re-serialize the actual managed hook alongside the foreign groups.
			var config map[string]any
			if err := toml.Unmarshal([]byte(readProjectFile(t, root, path)), &config); err != nil {
				t.Fatal(err)
			}
			var rewritten strings.Builder
			if err := toml.NewEncoder(&rewritten).SetTablesInline(true).Encode(config); err != nil {
				t.Fatal(err)
			}
			prefix, suffix, ok := strings.Cut(rewritten.String(), "hooks = {")
			if !ok {
				t.Fatalf("expected inline hooks: %s", rewritten.String())
			}
			before := prefix + "hooks = {Stop = [" + tc.groups + "], " + suffix
			writeProjectFile(t, root, path, before)
			coexist(t, root)
			report, err := finalize(t, root, false)
			got := readProjectFile(t, root, path)
			if tc.refuse {
				if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || report.Wrote || got != before {
					t.Fatalf("unproven handlers must block finalization without writes: wrote=%v, err=%v, config=%.180s", report.Wrote, err, got)
				}
				return
			}
			if err != nil || got != before {
				t.Fatalf("expected the inline config to survive: %v, config=%.180s", err, got)
			}
		})
	}
}

func TestFinalizeRefusesUnprovenHookGroups(t *testing.T) {
	const path = ".codex/config.toml"
	const group = "[[hooks.Stop]]\n"
	const handler = "[[hooks.Stop.hooks]]\ntype='command'\n"
	const dispatcher = handler + "command='tessl hook run'\n"
	for _, tc := range []struct{ name, config string }{
		{"table comment", "[[hooks.Stop]] # keep this note\n" + dispatcher},
		{"extra handler field", group + dispatcher + "user_note='keep me'\n"},
		{"extra group field", group + "user_note='keep me'\n" + dispatcher},
		{"second dispatcher", group + dispatcher + dispatcher},
		{"dispatcher after other table", group + handler + "command='echo keep'\n[other]\n" + dispatcher},
		{"escaped quote", group + handler + `command='''tessl hook run --event="Stop\" --agent='"; echo keep; # ' '''` + "\n"},
		{"unknown flag", group + handler + "command='tessl hook run --event=Stop --slot=one'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, path, tc.config)
			coexist(t, root)
			before := hashTreeWithModes(t, root)
			report, err := finalize(t, root, false)
			if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatalf("expected a hooks.Stop conflict without writes, wrote=%v, err=%v, config=%.180q", report.Wrote, err, readProjectFile(t, root, path))
			}
		})
	}
}

func TestFinalizeRefusesExtraDispatcherArguments(t *testing.T) {
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, ".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"tessl hook run","args":["keep"]}]}]}}`)
	plan, _, err := planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{})
	if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || len(plan.Edits) != 0 {
		t.Fatalf("expected a hooks.Stop conflict without edits, got %d edits, err=%v", len(plan.Edits), err)
	}
}

func TestFinalizeSelectsOnlyRenderedHookCommands(t *testing.T) {
	const path = ".claude/settings.json"
	const keep = `{"command":"tessl hook runner"},{"command":"echo tessl hook run"},` +
		`{"command":"bash '.tessl/plugins/example/alpha/hooks/session-start.sh'.bak"},` +
		`{"command":"other/.tessl/plugins/example/alpha/hooks/session-start.sh"}`
	const other = `"note":[{"command":"tessl hook run"}]`
	const dispatcher = `{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/alpha\" --event=\"SessionStart\" --agent=claude-code --schema-version=1"}]}`
	const script = `{"hooks":[{"type":"command","command":"bash","args":["${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/alpha/hooks/session-start.sh"]}]}`
	root := seedConsumer(t)
	writeProjectFile(t, root, path, `{`+other+`,"hooks":{"SessionStart":[`+keep+`,`+dispatcher+`,`+script+`]}}`)
	plan, _, err := planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{})
	if err != nil {
		t.Fatal(err)
	}
	after := string(planPaths(plan)[path].After)
	if after != `{`+other+`,"hooks":{"SessionStart":[`+keep+`]}}` {
		t.Fatalf("expected only the rendered dispatcher and installed plugin script to be removed: %s", after)
	}
	writeProjectFile(t, root, path, after)
	var owned ownershipBucket
	if err := addTesslHostOwnership(root, projectInventory(t, root), &owned); err != nil {
		t.Fatal(err)
	}
	if ownershipNames(owned.records, path) {
		t.Fatalf("user commands reported as Tessl-owned: %v", owned.records)
	}
}

func TestFinalizeSplicesNativeDispatchers(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const codex = ".codex/config.toml"
	const cursor = ".cursor/hooks.json"
	const prefix = "# keep\r\n"
	const group = "[[hooks.Stop]]\r\n[[hooks.Stop.hooks]]\r\ntype = \"command\"\r\n" +
		`command = "tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"Stop\" --agent=codex --schema-version=1"` + "\r\n"
	const flat = `{"command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"stop\" --agent=cursor --schema-version=1"}`
	writeProjectFile(t, root, codex, prefix+group)
	writeProjectFile(t, root, cursor, `{"version":1,"hooks":{"stop":[`+flat+`,{"command":"keep"}]}}`)
	plan, _, err := planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{})
	if err != nil {
		t.Fatal(err)
	}
	edits := planPaths(plan)
	if string(edits[codex].After) != prefix || string(edits[cursor].After) != `{"version":1,"hooks":{"stop":[{"command":"keep"}]}}` {
		t.Fatalf("unexpected retained bytes: Codex %q, Cursor %q", edits[codex].After, edits[cursor].After)
	}
}

func TestDuplicateDispatcherConflictOutput(t *testing.T) {
	const path = ".claude/settings.json"
	const group = `{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"Stop\" --agent=claude-code --schema-version=1"}]}`
	const preview = "acr migrate tessl --finalize --dry-run"
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, path, `{"hooks":{"Stop":[`+group+`,`+group+`]}}`)
	coexist(t, root)
	before := hashTreeWithModes(t, root)
	app := &Application{service: newService(vendorPanicRemote{}), fallback: cli.UnavailableApplication{}}
	args := []string{"migrate", "tessl", "--finalize", "--project", root}
	stdout, stderr, code := runCLI(t, app, args...)
	if code != cli.ExitConflict || stdout != "" || strings.Contains(stderr, "Tessl-owned (frozen)") {
		t.Errorf("expected a concise conflict, exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, want := range []string{"No files were written", path, "hooks.Stop", "duplicate", preview} {
		if strings.Count(stderr, want) != 1 {
			t.Errorf("expected %q once in %q", want, stderr)
		}
	}
	stdout, stderr, code = runCLI(t, app, append(args, "--json")...)
	envelope := decodeAcceptanceEnvelope(t, stderr)
	report := envelope.Result
	if code != cli.ExitConflict || stdout != "" || envelope.Error.Code != "finalization_blocked" ||
		report.Wrote || report.FinalizationReady || !ownershipNames(report.TesslOwned, path) || len(report.Blockers) != 1 ||
		report.Blockers[0].Path != path || !strings.Contains(report.Blockers[0].Remedy, preview) {
		t.Errorf("expected one actionable JSON blocker with inventory, exit=%d error=%v blockers=%+v", code, envelope.Error, report.Blockers)
	}
	if !mapsEqual(before, hashTreeWithModes(t, root)) {
		t.Fatal("duplicate dispatcher refusal changed the project")
	}
}

func TestFinalizeRequiresExactDispatcher(t *testing.T) {
	const codex = ".codex/config.toml"
	const claude = ".claude/settings.json"
	const start = "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = "
	const command = `tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"Stop\" --agent=codex --schema-version=1`
	const native = start + "\"" + command + "\"\n"
	const group = `{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"Stop\" --agent=claude-code --schema-version=1"}]}`
	const settings = `{"hooks":{"Stop":[` + group + `]}}`
	for _, tc := range []struct{ name, path, config string }{
		{"CRLF in LF host", codex, "# config\n" + strings.ReplaceAll(native, "\n", "\r\n")},
		{"unbound CRLF dispatcher", codex, strings.ReplaceAll(start+"\"tessl hook run\"\n", "\n", "\r\n")},
		{"triple quoted", codex, start + "\"\"\"" + command + "\"\"\"\n"},
		{"event array", codex, "[hooks]\nStop = [{hooks=[{type='command',command=\"" + command + "\"}]}]\n"},
		{"escaped command", claude, strings.Replace(settings, "run", `\u0072un`, 1)},
		{"indented handler", claude, strings.Replace(settings, "[{", "[{\n  ", 1)},
		{"wrong group shape", claude, strings.Replace(settings, group, `{"command":"`+strings.Replace(command, "codex", "claude-code", 1)+`"}`, 1)},
		{"uninstalled plugin", codex, strings.Replace(native, "example/orphan", "example/other", 1)},
		{"split argument list", claude, `{"hooks":{"Stop":[{"hooks":[{"command":"tessl","args":["hook","run"]}]}]}}`},
		{"unrelated path", claude, strings.Replace(settings, ".tessl/plugins/example/orphan", "./private-project", 1)},
		{"wrong event", codex, strings.Replace(native, `--event=\"Stop\"`, `--event=\"SessionStart\"`, 1)},
		{"wrong agent", claude, strings.Replace(settings, "--agent=claude-code", "--agent=cursor", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, tc.path, tc.config)
			coexist(t, root)
			before := hashTreeWithModes(t, root)
			report, err := finalize(t, root, false)
			if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatalf("expected hooks.Stop conflict without writes, wrote=%v, err=%v", report.Wrote, err)
			}
		})
	}
}

func TestFinalizeMatchesDeclaredScriptArguments(t *testing.T) {
	const manifest = ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json"
	const script = ".tessl/plugins/example/alpha/hooks/session-start.sh"
	const settings = ".claude/settings.json"
	for _, tc := range []struct{ name, declaration, handler string }{
		{"argv", `"command":"bash","args":["${TESSL_PLUGIN_DIR}/hooks/session-start.sh","session-end"]`,
			`"command":"bash","args":["${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/alpha/hooks/session-start.sh","session-end"]`},
		{"command", `"command":"bash \"${TESSL_PLUGIN_DIR}/hooks/session-start.sh\" session-end"`,
			`"command":"bash \"${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/alpha/hooks/session-start.sh\" session-end"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := seedConsumer(t)
			writeProjectFile(t, root, manifest, `{"name":"example/alpha","hooks":{"SessionStart":[{"hooks":[{"type":"command",`+tc.declaration+`}]}]}}`)
			content := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command",` + tc.handler + `}]}]}}`
			writeProjectFile(t, root, settings, content)
			plan, _, err := planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{})
			edits := planPaths(plan)
			if err != nil || string(edits[settings].After) != `{"hooks":{"SessionStart":[]}}` || edits[script].Operation != "" {
				t.Fatalf("remove only the exact invocation and retain the script: %v", err)
			}
			writeProjectFile(t, root, settings, strings.Replace(content, "session-end", "user-argument", 1))
			plan, _, err = planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{})
			edits = planPaths(plan)
			if err != nil || edits[settings].Operation != "" || edits[script].Operation != "" {
				t.Fatalf("changed argument must keep both invocation and script: %v", err)
			}
		})
	}
}

func TestFinalizeRetainsUnrelatedEscapedScript(t *testing.T) {
	const script = ".tessl/plugins/example/orphan/hooks/my hook.sh"
	const settings = ".claude/settings.json"
	const caller = `{"hooks":[{"type":"command","command":"bash other/.tessl/plugins/example/orphan/hooks/my\\ hook.sh --keep"}]}`
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, script, "#!/bin/sh\n")
	writeProjectFile(t, root, "other/"+script, "echo keep\n")
	writeProjectFile(t, root, settings, `{"hooks":{"Stop":[`+caller+`]}}`)
	coexist(t, root)
	before := readProjectFile(t, root, settings)
	report, err := finalize(t, root, false)
	if err != nil || !report.Wrote {
		t.Fatalf("unrelated escaped path blocked finalization: %v", err)
	}
	if got := readProjectFile(t, root, script); got != "#!/bin/sh\n" {
		t.Fatalf("unowned plugin script changed to %q", got)
	}
	if got := readProjectFile(t, root, settings); got != before || !strings.Contains(got, caller) {
		t.Fatalf("expected the unrelated caller and settings to survive intact, got %q", got)
	}
	if got := readProjectFile(t, root, "other/"+script); got != "echo keep\n" {
		t.Fatalf("unrelated script changed to %q", got)
	}
}

func TestFinalizeRejectsUnmatchedDispatchersBeforeWriting(t *testing.T) {
	const command = "tessl  hook run --plugin-path=.tessl/plugins/example/orphan"
	const group = `{"hooks":[{"type":"command","command":"` + command + `"}]}`
	for _, tc := range []struct{ path, config string }{
		{".claude/settings.json", `{"hooks":{"Stop":[` + group + `]}}`},
		{".cursor/hooks.json", `{"version":1,"hooks":{"stop":[{"command":"` + command + `"}]}}`},
		{".codex/config.toml", "[[hooks.Stop]]\nhooks = [{type='command', command='" + command + "'}]\n"},
		{".github/hooks/tessl.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"` + command + `"}]}}`},
		{".grok/hooks/local.json", `{"hooks":{"Stop":[` + group + `]}}`},
		{".agent/hooks.json", `{"local":{"Stop":[{"type":"command","Command":"` + command + `"}]}}`},
		{".gemini/settings.json", `{"hooks":{"Stop":[` + group + `]}}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, tc.path, tc.config)
			coexist(t, root)
			before := hashTreeWithModes(t, root)
			report, err := finalize(t, root, false)
			if err == nil || !strings.Contains(err.Error(), tc.path) || !strings.Contains(err.Error(), "dispatcher") || report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatalf("expected path-specific dispatcher refusal without writes, wrote=%v, err=%v", report.Wrote, err)
			}
		})
	}
}

func TestFinalizeKeepsHookDocumentsAcrossAdapters(t *testing.T) {
	const plugin = ".tessl/plugins/example/orphan"
	const metadata = ".tessl-plugin/plugin.json"
	const manifest = plugin + "/" + metadata
	const command = "jq .name " + manifest
	for _, tc := range []struct{ path, config string }{
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + command + `"}]}]}}`},
		{".cursor/hooks.json", `{"version":1,"hooks":{"stop":[{"command":"` + command + `"}]}}`},
		{".codex/config.toml", "[[hooks.Stop]]\nhooks = [{type='command', command='" + command + "'}]\n"},
		{".github/hooks/local.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","cwd":"` + plugin + `","bash":"jq .name ` + metadata + `"}]}}`},
		{".grok/hooks/local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + command + `"}]}]}}`},
		{".agent/hooks.json", `{"local":{"Stop":[{"type":"command","Command":"jq .name ../` + manifest + `"}]}}`},
		{".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"jq","args":[".name","` + manifest + `"]}]}]}}`},
		{".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"read-settings","args":["--input=.tessl/plugins\\example/orphan/.tessl-plugin/PLUGIN.JSON"]}]}]}}`},
		{".github/hooks/windows.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","powershell":"Get-Content -Path .tessl\\plugins\\example\\orphan\\.tessl-plugin\\plugin.json,other.json"}]}}`},
		{".codex/config.toml", "[[hooks.Stop]]\nhooks = [{type='command', command='echo keep', command_windows='Get-Content -Path other.json," + manifest + "'}]\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			if tc.path != ".claude/settings.local.json" {
				writeProjectFile(t, root, tc.path, tc.config)
			}
			coexist(t, root)
			gitCommitFixture(t, root)
			if tc.path == ".claude/settings.local.json" {
				writeProjectFile(t, root, tc.path, tc.config)
			}

			assertHookInputKept(t, root, tc.path, manifest)
			readProjectFile(t, root, "tessl.json")
		})
	}
}

func TestFinalizeDeletesManifestForUnrelatedHook(t *testing.T) {
	root := writeUnmappedConsumer(t)
	coexist(t, root)
	gitCommitFixture(t, root)
	writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"cat package.json"}]}]}}`)
	if _, err := finalize(t, root, false); err != nil {
		t.Fatal(err)
	}
	assertCleanFixtureAbsent(t, root, "tessl.json")
}

func TestFinalizeKeepsPossibleHookInputs(t *testing.T) {
	const config = ".claude/settings.local.json"
	const rule = ".tessl/plugins/example/orphan/rules/always.md"
	for _, tc := range []struct {
		name, command string
		expansion     bool
	}{
		{"glob", `cat tessl*.json`, true},
		{"braces", `cat {tessl,package}.json`, true},
		{"quoted extension", `cat tessl".json"`, false},
		{"split stem", `cat Te's'\sL`, false},
		{"substitution", `data="$(cat tessl.json)"`, true},
		{"quoted comma", `cat "copy,foo=tessl.json"`, false},
		{"computed path", `name=tessl; cat "$name.json"`, true},
		{"backticks", "cat `get-path`", true},
		{"Windows variable", "type %INPUT%", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, ".gitignore", "# === Tessl-generated artifacts (managed by tessl) ===\n.tessl/cache/\n# === end Tessl-generated artifacts ===\n")
			coexist(t, root)
			gitCommitFixture(t, root)
			command, err := json.Marshal(tc.command)
			if err != nil {
				t.Fatal(err)
			}
			handler := `{"type":"command","command":` + string(command) + `}`
			writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[`+handler+`,`+handler+`]}]}}`)
			assertHookInputKept(t, root, config, "tessl.json")
			if got := readProjectFile(t, root, ".gitignore"); got != "" {
				t.Fatalf("unrelated splice did not complete: %q", got)
			}
			if tc.expansion {
				if got := readProjectFile(t, root, rule); got != "Always.\n" {
					t.Fatalf("computed input changed: %q", got)
				}
			} else {
				assertCleanFixtureAbsent(t, root, rule)
			}
		})
	}
}

func assertHookInputKept(t *testing.T, root, config, input string) {
	t.Helper()
	before := readProjectFile(t, root, input)
	for _, dry := range []bool{true, false} {
		report, err := finalize(t, root, dry)
		if err != nil || report.Wrote == dry {
			t.Fatalf("finalize dry=%v wrote=%v: %v", dry, report.Wrote, err)
		}
		if readProjectFile(t, root, input) != before {
			t.Fatalf("%s changed", input)
		}
		if _, found := removedPaths(report)[input]; found {
			t.Fatalf("%s listed for deletion", input)
		}
		event := "hooks.Stop"
		switch {
		case config == ".agent/hooks.json":
			event = "local"
		case strings.HasPrefix(config, ".github/"):
			event = "hooks.agentStop"
		case config == ".cursor/hooks.json":
			event = "hooks.stop"
		}
		count := 0
		for _, item := range report.Retained {
			if item.Path == input {
				count++
				if !strings.Contains(item.Reason, config) || !strings.Contains(item.Reason, event) {
					t.Fatalf("missing hook location: %+v", item)
				}
			}
		}
		if count != 1 {
			t.Fatalf("expected one retention for %s, got %v", input, report.Retained)
		}
	}
}

func TestFinalizeKeepsUnownedScriptsAcrossAdapters(t *testing.T) {
	const script = ".tessl/plugins/example/orphan/hooks/run.sh"
	const body = "#!/bin/sh\necho keep\n"
	for _, tc := range []struct{ path, config string }{
		{".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"p=.tessl/plugins/example/orphan/hooks; bash $p/run.sh"}]}]}}`},
		{".cursor/hooks.json", `{"version":1,"hooks":{"stop":[{"command":"bash alias.sh"}]}}`},
		{".codex/config.toml", "[[hooks.Stop]]\nhooks = [{type='command', command=\"bash -c -o pipefail 'bash " + script + "'\"}]\n"},
		{".github/hooks/local.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","cwd":".tessl/plugins/example/orphan","bash":"bash hooks/run.sh"}]}}`},
		{".grok/hooks/local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"bash -lc 'exec ` + script + `'"}]}]}}`},
		{".agent/hooks.json", `{"local":{"Stop":[{"type":"command","Command":"bash ../` + script + `"}]}}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, script, body)
			if tc.path == ".cursor/hooks.json" {
				if err := os.Symlink(script, filepath.Join(root, "alias.sh")); err != nil {
					t.Fatal(err)
				}
			}
			writeProjectFile(t, root, tc.path, tc.config)
			coexist(t, root)
			before := readProjectFile(t, root, tc.path)
			for _, dry := range []bool{true, false} {
				report, err := finalize(t, root, dry)
				if err != nil || dry && report.Wrote || !dry && report.Mode != "finalized" {
					t.Fatalf("finalize dry=%v, wrote=%v: %v", dry, report.Wrote, err)
				}
				count := 0
				for _, item := range report.Retained {
					if item.Path == script && strings.Contains(item.Reason, "left for you to remove") {
						count++
					}
				}
				text := migrate.FormatCoexistenceText(report)
				if count != 1 || strings.Count(text, "left for you to remove") != 1 || strings.Count(text, script) != 1 {
					t.Fatalf("want one manual cleanup notice, got retained=%v", report.Retained)
				}
				if _, found := removedPaths(report)[script]; found {
					t.Fatal("script listed for deletion")
				}
				if readProjectFile(t, root, tc.path) != before || readProjectFile(t, root, script) != body {
					t.Fatal("retained hook or script changed")
				}
			}
			if tc.path != ".cursor/hooks.json" && tc.path != ".github/hooks/local.json" {
				readProjectFile(t, root, "tessl.json")
			} else {
				assertCleanFixtureAbsent(t, root, "tessl.json")
			}
		})
	}
}

func TestFinalizeScriptRequiresOwnedPluginCopy(t *testing.T) {
	const plugin = ".tessl/plugins/example/orphan/"
	const script = plugin + "hooks/script"
	const body = "echo keep\n"
	root := writeUnmappedConsumer(t)
	const unrelated = plugin + "personal.json"
	writeProjectFile(t, root, unrelated, `{"keep":true}`)
	ledger := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}
	cases := []struct {
		path      string
		ownership realize.Ownership
		hashOf    string
	}{
		{script, realize.OwnershipGenerated, body},
		{plugin + "bin/changed", realize.OwnershipGenerated, "echo old\n"},
		{plugin + "tasks/helper.py", realize.OwnershipShared, body},
		{".tessl/plugins/example/orphan-other/hooks/script", realize.OwnershipGenerated, body},
		{".tessl/local.sh", realize.OwnershipGenerated, body},
		{plugin + "hooks/unrecorded.sh", "", ""},
	}
	for _, tc := range cases {
		writeProjectFile(t, root, tc.path, body)
		if tc.ownership == "" {
			continue
		}
		hash := migrate.HashFinalizationContent([]byte(tc.hashOf))
		ledger.Targets = append(ledger.Targets, realize.Target{
			Path: tc.path, Mode: 0o644, Ownership: tc.ownership, OutputHash: hash,
			Entries: []realize.Entry{{
				Source: "vendor:example/orphan", ArtifactKind: realize.ArtifactFile, ArtifactID: "script",
				SourcePath: "hooks/script", Adapter: "codex", AdapterVersion: "1", ManagedHash: hash,
			}},
		})
	}
	if err := realize.ValidateLedger(ledger); err != nil {
		t.Fatal(err)
	}
	plan, _, err := planFinalization(root, projectInventory(t, root), ledger, migrate.AcceptedSet{})
	if err != nil {
		t.Fatal(err)
	}
	edits := planPaths(plan)
	if edit := edits[script]; edit.Operation != "delete" || string(edit.Before) != body {
		t.Fatalf("missing verified deletion: %+v", edit)
	}
	if _, ok := edits[unrelated]; ok {
		t.Errorf("unrecognized metadata scheduled for deletion: %s", unrelated)
	}
	for _, tc := range cases[1:] {
		if _, ok := edits[tc.path]; ok {
			t.Errorf("unproven deletion of %s", tc.path)
		}
	}
}
