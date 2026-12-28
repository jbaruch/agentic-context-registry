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

func TestFinalizeRefusesRetainedHookReadingDocument(t *testing.T) {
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
		{".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"read-settings","args":["--input=.tessl/plugins\\example/orphan/.tessl-plugin/plugin.json"]}]}]}}`},
		{".github/hooks/windows.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","powershell":"Get-Content -Path .tessl\\plugins\\example\\orphan\\.tessl-plugin\\plugin.json,other.json"}]}}`},
		{".github/hooks/mixed.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","powershell":"Get-Content -Path '.tessl/plugins\\example/orphan\\.tessl-plugin/plugin.json'"}]}}`},
		{".github/hooks/nested.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"bash -lc 'cat \".tessl/plugins\\example/orphan/.tessl-plugin/plugin.json\"'"}]}}`},
		{".github/hooks/profile.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"bash --noprofile -c 'cat ` + manifest + `'"}]}}`},
		{".github/hooks/chain.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"printf ok && env -u DEBUG MODE=read bash -c 'cat ` + manifest + `'"}]}}`},
		{".github/hooks/timeout.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"timeout 30 bash -c 'cat ` + manifest + `'"}]}}`},
		{".github/hooks/signal.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"timeout --signal TERM -k 1s -- 30s env bash -lc 'cat ` + manifest + `'"}]}}`},
		{".github/hooks/bundled.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"timeout -vs TERM --kill-after=1s 30s bash -c 'cat ` + manifest + `'"}]}}`},
		{".github/hooks/abbreviated.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"timeout --sig TERM --k 1s 30 bash -c 'cat ` + manifest + `'"}]}}`},
		{".claude/settings.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/bin/bash","args":["-o","pipefail","-lc","cat ` + manifest + `"]}]}]}}`},
		{".grok/hooks/options.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"bash -c -o pipefail 'sh -c \"cat ` + manifest + `\"'"}]}]}}`},
		{".github/hooks/comments.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","powershell":"Write-Output '#keep' # don't stop\nGet-Content -Path <# it's a list #> other.json,` + manifest + `"}]}}`},
		{".codex/config.toml", "[[hooks.Stop]]\nhooks = [{type='command', command='echo keep', command_windows='Get-Content -Path other.json," + manifest + "'}]\n"},
		{".github/hooks/escaped.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","powershell":"Get-Content -Path \"a` + "`" + `\"b\",` + manifest + `"}]}}`},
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
			before := hashTreeWithModes(t, root)
			for _, dry := range []bool{false, true} {
				report, err := finalize(t, root, dry)
				if err == nil || !strings.Contains(err.Error(), tc.path) || !strings.Contains(err.Error(), manifest) ||
					report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
					t.Fatalf("expected write-free refusal naming the hook and its input, dry=%v wrote=%v err=%v", dry, report.Wrote, err)
				}
			}
		})
	}
}

func TestFinalizeKeepsPrintedShellCommand(t *testing.T) {
	const config = ".github/hooks/print.json"
	const manifest = ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json"
	const settings = `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"printf '%s\\n' bash --noprofile -c 'cat ` + manifest + `'"}]}}`
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, config, settings)
	coexist(t, root)
	report, err := finalize(t, root, false)
	if err != nil || !report.Wrote || readProjectFile(t, root, config) != settings {
		t.Fatalf("printed arguments must survive as data, wrote=%v err=%v", report.Wrote, err)
	}
	assertCleanFixtureAbsent(t, root, manifest)
}

func TestFinalizeRespectsManifestCaseOnProjectFilesystem(t *testing.T) {
	const manifest = ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json"
	const config = ".claude/settings.local.json"
	root := writeUnmappedConsumer(t)
	coexist(t, root)
	alias := strings.ToUpper(manifest)
	same := sameObject(t, filepath.Join(root, alias), filepath.Join(root, manifest))
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"command":"cat `+alias+`"}]}}`)
	report, err := finalize(t, root, false)
	if same {
		if err == nil || !strings.Contains(err.Error(), manifest) || report.Wrote {
			t.Fatalf("expected a conflict for a case alias, wrote=%v err=%v", report.Wrote, err)
		}
		return
	}
	if err != nil || !report.Wrote {
		t.Fatalf("distinct path blocked finalization: %v", err)
	}
	assertCleanFixtureAbsent(t, root, manifest)
}

func TestFinalizeKeepsPowerShellComments(t *testing.T) {
	const config = ".github/hooks/windows.json"
	const manifest = ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json"
	for name, command := range map[string]string{
		"line":  "Write-Output keep # don't remove this hook",
		"block": "Write-Output <# don't read " + manifest + " #> keep",
		"quote": "Write-Output 'keep'# don't remove this hook",
		"index": "Write-Output $args[0]# don't remove this hook",
	} {
		t.Run(name, func(t *testing.T) {
			settings := `{"version":1,"hooks":{"agentStop":[{"type":"command","powershell":"` + command + `"}]}}`
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, config, settings)
			coexist(t, root)
			report, err := finalize(t, root, false)
			if err != nil || !report.Wrote || readProjectFile(t, root, config) != settings {
				t.Fatalf("expected retained hook to survive, wrote=%v err=%v", report.Wrote, err)
			}
			assertCleanFixtureAbsent(t, root, manifest)
		})
	}
}

func TestFinalizeRefusesAmbiguousPowerShellList(t *testing.T) {
	const config = ".github/hooks/windows.json"
	const settings = `{"version":1,"hooks":{"agentStop":[{"type":"command","powershell":"Get-Content -Path 'other.json,.tessl/plugins/example/orphan/.tessl-plugin/plugin.json"}]}}`
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, config, settings)
	coexist(t, root)
	before := hashTreeWithModes(t, root)
	report, err := finalize(t, root, false)
	if err == nil || !strings.Contains(err.Error(), config) || !strings.Contains(err.Error(), "PowerShell") ||
		report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
		t.Fatalf("expected write-free refusal for unmatched quote, wrote=%v err=%v", report.Wrote, err)
	}
}

func TestFinalizeKeepsCommaInPowerShellFilename(t *testing.T) {
	const config = ".github/hooks/windows.json"
	const manifest = ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json"
	windows := strings.ReplaceAll(manifest, "/", `\`)
	for _, tc := range []struct{ name, operand, suffix string }{
		{"double quoted", `"` + windows + `,other.json"`, ",other.json"},
		{"single quoted", "'" + windows + ",other.json'", ",other.json"},
		{"escaped comma", windows + "`,other.json", ",other.json"},
		{"space and parentheses", `"` + windows + ` (copy),other.json"`, " (copy),other.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sibling := manifest + tc.suffix
			command, err := json.Marshal("Get-Content -LiteralPath " + tc.operand)
			if err != nil {
				t.Fatal(err)
			}
			settings := `{"version":1,"hooks":{"agentStop":[{"type":"command","powershell":` + string(command) + `}]}}`
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, sibling, "keep\n")
			writeProjectFile(t, root, config, settings)
			coexist(t, root)
			report, err := finalize(t, root, false)
			if err != nil || !report.Wrote || readProjectFile(t, root, config) != settings || readProjectFile(t, root, sibling) != "keep\n" {
				t.Fatalf("expected PowerShell hook and comma filename to survive, wrote=%v err=%v", report.Wrote, err)
			}
			assertCleanFixtureAbsent(t, root, manifest)
		})
	}
}

func TestFinalizeKeepsCommaInBashFilename(t *testing.T) {
	const config = ".github/hooks/local.json"
	const manifest = ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json"
	const sibling = manifest + ",other.json"
	const settings = `{"version":1,"hooks":{"agentStop":[{"type":"command","bash":"cat ` + sibling + `","powershell":"Write-Output keep"}]}}`
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, sibling, "keep\n")
	writeProjectFile(t, root, config, settings)
	coexist(t, root)
	report, err := finalize(t, root, false)
	if err != nil || !report.Wrote || readProjectFile(t, root, config) != settings || readProjectFile(t, root, sibling) != "keep\n" {
		t.Fatalf("expected Bash hook and comma filename to survive, wrote=%v err=%v", report.Wrote, err)
	}
	assertCleanFixtureAbsent(t, root, manifest)
}

func TestFinalizeLocalHookPathSpellings(t *testing.T) {
	const config = ".claude/settings.local.json"
	const plugin = ".tessl/plugins/example/orphan/"
	const rule = plugin + "my rules/extra.md"
	for _, tc := range []struct {
		name, command string
		block         bool
	}{
		{"escaped space", `cat ` + plugin + `my\ rules/extra.md`, true},
		{"Windows path", `type ".tessl\plugins\example\orphan\my rules\extra.md"`, true},
		{"explicit project", `cat "./` + rule + `"`, true},
		{"Claude directory", `cat "${CLAUDE_PROJECT_DIR}/` + rule + `"`, true},
		{"absolute path", `cat "PROJECT_ROOT/` + rule + `"`, true},
		{"home prefix", `cat ~PROJECT_ROOT/` + plugin + `my\ rules/extra.md`, false},
		{"unrelated name", `cat ~/other-tessl.json`, false},
		{"script name after long option", `bash --norc 'tessl.json (copy)'`, false},
		{"unrelated prefix", `cat other/` + plugin + `my\ rules/extra.md`, false},
		{"Windows prefix", `type "other\.tessl\plugins\example\orphan\my rules\extra.md"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, plugin+".tessl-plugin/plugin.json",
				`{"name":"example/orphan","version":"legacy","rules":["rules","my rules/extra.md"],"skills":["skills"]}`)
			writeProjectFile(t, root, rule, "# My rule\n")
			writeProjectFile(t, root, "other/"+rule, "# Other project\n")
			coexist(t, root)
			gitCommitFixture(t, root)
			command, err := json.Marshal(strings.ReplaceAll(tc.command, "PROJECT_ROOT", filepath.ToSlash(root)))
			if err != nil {
				t.Fatal(err)
			}
			settings := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":` + string(command) + `}]}]}}`
			writeProjectFile(t, root, config, settings)
			before := hashTreeWithModes(t, root)
			report, err := finalize(t, root, false)
			if tc.block {
				if err == nil || !strings.Contains(err.Error(), config) || !strings.Contains(err.Error(), rule) ||
					report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
					t.Fatalf("expected write-free rule refusal, wrote=%v err=%v", report.Wrote, err)
				}
				return
			}
			if err != nil || !report.Wrote || readProjectFile(t, root, config) != settings {
				t.Fatalf("unrelated hook prevented finalization or changed: wrote=%v err=%v", report.Wrote, err)
			}
			assertCleanFixtureAbsent(t, root, rule)
			if got := readProjectFile(t, root, "other/"+rule); got != "# Other project\n" {
				t.Fatalf("changed other project's input: %q", got)
			}
		})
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
				if err != nil || report.Wrote == dry {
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
			assertCleanFixtureAbsent(t, root, "tessl.json")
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
