package migrateapp

import (
	"strings"
	"testing"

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

func TestFinalizeRefusesExtraHookArguments(t *testing.T) {
	const path = ".claude/settings.json"
	for _, tc := range []struct{ name, handler string }{
		{"dispatcher", `{"type":"command","command":"tessl hook run","args":["keep"]}`},
		{"plugin script", `{"type":"command","command":"bash","args":[".tessl/plugins/example/orphan/hooks/run.sh","keep"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, ".tessl/plugins/example/orphan/hooks/run.sh", "#!/bin/sh\n")
			writeProjectFile(t, root, path, `{"hooks":{"Stop":[{"hooks":[`+tc.handler+`]}]}}`)
			plan, _, err := planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{})
			if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || len(plan.Edits) != 0 {
				t.Fatalf("expected a hooks.Stop conflict without edits, got %d edits, err=%v", len(plan.Edits), err)
			}
		})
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

func TestFinalizeProtectsScriptsUsedByRetainedHooks(t *testing.T) {
	const script = ".tessl/plugins/example/orphan/hooks/run.sh"
	for _, tc := range []struct{ name, path, handler string }{
		{"command arguments", ".claude/settings.json", `{"command":"bash .tessl/plugins/example/orphan/hooks/run.sh --keep"}`},
		{"shell chain", ".claude/settings.json", `{"command":"echo start && \"${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/orphan/hooks/run.sh\""}`},
		{"bundled shell options", ".claude/settings.json", `{"command":"bash -lc 'exec .tessl/plugins/example/orphan/hooks/run.sh'"}`},
		{"additional shell options", ".claude/settings.json", `{"command":"bash -c -e -- 'exec .tessl/plugins/example/orphan/hooks/run.sh'"}`},
		{"nested shells", ".claude/settings.json", `{"command":"bash -c \"sh -ec 'exec .tessl/plugins/example/orphan/hooks/run.sh --keep'\""}`},
		{"argument list", ".claude/settings.json", `{"command":"wrapper","args":["--script",".tessl/plugins/example/orphan/hooks/run.sh"]}`},
		{"local config", ".claude/settings.local.json", `{"command":"bash .tessl/plugins/example/orphan/hooks/run.sh"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, script, "#!/bin/sh\n")
			writeProjectFile(t, root, tc.path, `{"hooks":{"Stop":[{"hooks":[`+tc.handler+`]}]}}`)
			coexist(t, root)
			before := hashTreeWithModes(t, root)
			report, err := finalize(t, root, false)
			if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatalf("expected a retained caller to block all writes, wrote=%v, err=%v", report.Wrote, err)
			}
		})
	}
}

func TestFinalizeMatchesDeclaredScriptArguments(t *testing.T) {
	const manifest = ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json"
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
			if err != nil || string(planPaths(plan)[settings].After) != `{"hooks":{"SessionStart":[]}}` {
				t.Fatalf("exact declared invocation should be removed: %v", err)
			}
			writeProjectFile(t, root, settings, strings.Replace(content, "session-end", "user-argument", 1))
			plan, _, err = planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{})
			if err == nil || !strings.Contains(err.Error(), "hooks.SessionStart") || len(plan.Edits) != 0 {
				t.Fatalf("changed argument should block all edits: %v", err)
			}
		})
	}
}

func TestFinalizeProtectsShellEscapedScript(t *testing.T) {
	for _, tc := range []struct{ name, handler string }{
		{"escaped space", `"command":"bash .tessl/plugins/example/orphan/hooks/my\\ hook.sh --keep"`},
		{"quoted script", `"command":"bash \".tessl/plugins/example/orphan/hooks/my hook.sh\" --keep"`},
		{"literal argument", `"command":"bash","args":[".tessl/plugins/example/orphan/hooks/my hook.sh"]`},
		{"shell wrapper", `"command":"/bin/bash -c 'bash .tessl/plugins/example/orphan/hooks/my\\ hook.sh'"`},
		{"Windows path", `"command":"bash \".tessl\\plugins\\example\\orphan\\hooks\\my hook.sh\""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, ".tessl/plugins/example/orphan/hooks/my hook.sh", "#!/bin/sh\n")
			writeProjectFile(t, root, ".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command",`+tc.handler+`}]}]}}`)
			coexist(t, root)
			before := hashTreeWithModes(t, root)
			report, err := finalize(t, root, false)
			if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatalf("retained script reference should block all writes, wrote=%v, err=%v", report.Wrote, err)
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
	assertCleanFixtureAbsent(t, root, script)
	if got := readProjectFile(t, root, settings); got != before || !strings.Contains(got, caller) {
		t.Fatalf("expected the unrelated caller and settings to survive intact, got %q", got)
	}
	if got := readProjectFile(t, root, "other/"+script); got != "echo keep\n" {
		t.Fatalf("unrelated script changed to %q", got)
	}
}
