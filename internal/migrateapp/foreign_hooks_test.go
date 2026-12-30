package migrateapp

import (
	"archive/zip"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
	"github.com/pelletier/go-toml/v2"
)

func TestFinalizeRewrittenInlineHooks(t *testing.T) {
	const path = ".codex/config.toml"
	const user = "{type='command',command='echo keep'}"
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
	plan, _, err := migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{}, "")
	if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || len(plan.Edits) != 0 {
		t.Fatalf("expected a hooks.Stop conflict without edits, got %d edits, err=%v", len(plan.Edits), err)
	}
}

func TestFinalizeSelectsOnlyRenderedHookCommands(t *testing.T) {
	const path = ".claude/settings.json"
	const keep = `{"command":"tessl hook runner"},{"command":"echo keep"},` +
		`{"command":"bash '.tessl/plugins/example/alpha/hooks/session-start.sh'.bak"},` +
		`{"command":"other/.tessl/plugins/example/alpha/hooks/session-start.sh"}`
	const other = `"note":[{"command":"tessl hook run"}]`
	const dispatcher = `{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/alpha\" --event=\"SessionStart\" --agent=claude-code --schema-version=1"}]}`
	const script = `{"hooks":[{"type":"command","command":"bash","args":["${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/alpha/hooks/session-start.sh"]}]}`
	root := seedConsumer(t)
	writeProjectFile(t, root, path, `{`+other+`,"hooks":{"SessionStart":[`+keep+`,`+dispatcher+`,`+script+`]}}`)
	plan, _, err := migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{}, "")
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
	const prefix = "# keep\r\nv = [1, true, 1.5, 1979-05-27, [2, 3], {a = 4}]\r\n"
	const group = "[[hooks.Stop]]\r\n[[hooks.Stop.hooks]]\r\ntype = \"command\"\r\n" +
		`command = "tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"Stop\" --agent=codex --schema-version=1"` + "\r\n"
	const flat = `{"command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"stop\" --agent=cursor --schema-version=1"}`
	writeProjectFile(t, root, codex, prefix+group)
	writeProjectFile(t, root, cursor, `{"version":1,"hooks":{"stop":[`+flat+`,{"command":"keep"}]}}`)
	plan, _, err := migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{}, "")
	if err != nil {
		t.Fatal(err)
	}
	edits := planPaths(plan)
	if string(edits[codex].After) != prefix || string(edits[cursor].After) != `{"version":1,"hooks":{"stop":[{"command":"keep"}]}}` {
		t.Fatalf("unexpected retained bytes: Codex %q, Cursor %q", edits[codex].After, edits[cursor].After)
	}
}

func assertRetryArgs(t *testing.T, command string, want []string) {
	t.Helper()
	// Replace acr with an argv recorder. The shell must pass every word literally.
	out, err := exec.Command("sh", "-c", `set -eu
acr() { printf '%s\0' acr "$@"; }
`+command).Output()
	if err != nil || !slices.Equal(strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), want) {
		t.Fatalf("retry %q yielded %q, %v; want %q", command, out, err, want)
	}
}

func TestDuplicateDispatcherConflictOutput(t *testing.T) {
	const path = ".claude/settings.json"
	const group = `{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"Stop\" --agent=claude-code --schema-version=1"}]}`

	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, path, `{"hooks":{"Stop":[`+group+`,`+group+`]}}`)
	coexist(t, root)
	app := &Application{service: newService(vendorPanicRemote{}), fallback: cli.UnavailableApplication{}}
	project := filepath.Join(t.TempDir(), "team's $(echo wrong)\n")
	if err := os.Rename(root, project); err != nil {
		t.Fatal(err)
	}
	root = project
	before := hashTreeWithModes(t, root)
	for _, tc := range []struct {
		name  string
		flags []string
		json  bool
	}{
		{"apply", []string{"--project", root, "--vendor-unmapped", "--finalize"}, false},
		{"preview", []string{"--finalize", "--project=" + root, "--vendor-unmapped", "--dry-run", "--non-interactive"}, false},
		{"JSON", []string{"--project", root, "--vendor-unmapped", "--finalize", "--json", "--map", "other/one=github:a/b", "--map=other/two=github:c/d"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"migrate", "tessl"}, tc.flags...)
			stdout, stderr, code := runCLI(t, app, args...)
			if code != cli.ExitConflict || stdout != "" || strings.Contains(stderr, "Tessl-owned (frozen)") {
				t.Fatalf("expected a concise conflict, exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
			advice := stderr
			if tc.json {
				envelope := decodeAcceptanceEnvelope(t, stderr)
				report := envelope.Result
				if envelope.Error.Code != "finalization_blocked" || report.Wrote || report.FinalizationReady || !ownershipNames(report.TesslOwned, path) || len(report.Blockers) != 1 || report.Blockers[0].Path != path {
					t.Fatalf("expected one actionable JSON blocker with inventory, error=%v blockers=%+v", envelope.Error, report.Blockers)
				}
				advice = report.Blockers[0].Remedy
			} else {
				for _, want := range []string{"No files were written", path, "hooks.Stop", "duplicate"} {
					if strings.Count(stderr, want) != 1 {
						t.Errorf("expected %q once in %q", want, stderr)
					}
				}
			}
			_, command, found := strings.Cut(strings.TrimSpace(advice), "Preview with ")
			if !found || strings.Count(advice, "acr migrate tessl") != 1 {
				t.Fatalf("expected a single preview in %q", advice)
			}
			want := append([]string{"acr"}, args...)
			if !slices.Contains(args, "--dry-run") {
				want = append(want, "--dry-run")
			}
			assertRetryArgs(t, command, want)
		})
	}
	if !mapsEqual(before, hashTreeWithModes(t, root)) {
		t.Fatal("duplicate dispatcher refusal changed the project")
	}
}

func TestFinalizeRemovesIndentedDispatcher(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const config = ".claude/settings.json"
	const user = `{"hooks":[{"type":"command","command":"echo keep"}]}`
	command, err := json.Marshal(dispatcherCommand(".tessl/plugins/example/orphan", "Stop", "claude-code"))
	if err != nil {
		t.Fatal(err)
	}
	group := "{\n  \"hooks\": [ {\n    \"type\": \"command\", \"command\": " + string(command) + "\n  } ]\n}"
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[`+group+","+user+`]}}`)
	plan, _, err := migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{}, "")
	if got := string(planPaths(plan)[config].After); err != nil || got != `{"hooks":{"Stop":[`+user+`]}}` {
		t.Fatalf("expected only the indented dispatcher to retire: %s, %v", got, err)
	}
}

func TestFinalizeRequiresExactDispatcher(t *testing.T) {
	const codex = ".codex/config.toml"
	const claude = ".claude/settings.json"
	const start = "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = "
	const command = `tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"Stop\" --agent=codex --schema-version=1`
	const native = start + "\"" + command + "\"\n"
	t.Run("EOF without a newline", func(t *testing.T) {
		root := writeUnmappedConsumer(t)
		const prefix = "# user settings\n"
		writeProjectFile(t, root, codex, prefix+strings.TrimSuffix(native, "\n"))
		plan, _, err := migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{}, "")
		if got := string(planPaths(plan)[codex].After); err != nil || got != prefix {
			t.Fatalf("expected only the final dispatcher to retire: %q, %v", got, err)
		}
	})
	t.Run("duplicates across EOF", func(t *testing.T) {
		root := writeUnmappedConsumer(t)
		writeProjectFile(t, root, codex, "# keep\n"+native+strings.TrimSuffix(native, "\n"))
		coexist(t, root)
		before := hashTreeWithModes(t, root)
		for _, dry := range []bool{true, false} {
			report, err := finalize(t, root, dry)
			if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatalf("ambiguous EOF group must refuse without writing dry=%v: %v", dry, err)
			}
		}
	})
	const group = `{"hooks":[{"type":"command","command":"tessl hook run --plugin-path=\".tessl/plugins/example/orphan\" --event=\"Stop\" --agent=claude-code --schema-version=1"}]}`
	const settings = `{"hooks":{"Stop":[` + group + `]}}`
	for _, tc := range []struct{ name, path, config string }{
		{"CRLF in LF host", codex, "# config\n" + strings.ReplaceAll(native, "\n", "\r\n")},
		{"unbound CRLF dispatcher", codex, strings.ReplaceAll(start+"\"tessl hook run\"\n", "\n", "\r\n")},
		{"triple quoted", codex, start + "\"\"\"" + command + "\"\"\"\n"},
		{"event array", codex, "[hooks]\nStop = [{hooks=[{type='command',command=\"" + command + "\"}]}]\n"},
		{"escaped command", claude, strings.Replace(settings, "run", `\u0072un`, 1)},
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
			plan, _, err := migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{}, "")
			edits := planPaths(plan)
			if err != nil || string(edits[settings].After) != `{"hooks":{"SessionStart":[]}}` || edits[script].Operation != "" {
				t.Fatalf("remove only the exact invocation and retain the script: %v", err)
			}
			writeProjectFile(t, root, settings, strings.Replace(content, "session-end", "user-argument", 1))
			plan, _, err = migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{}, "")
			edits = planPaths(plan)
			if err != nil || edits[settings].Operation != "" || edits[script].Operation != "" {
				t.Fatalf("changed argument must keep both invocation and script: %v", err)
			}
		})
	}
}

func TestFinalizeMatchesDeclaredHookMatcher(t *testing.T) {
	root := seedConsumer(t)
	const settings = ".claude/settings.json"
	const group = `{"matcher":"Bash","hooks":[{"type":"command","command":"bash \"${TESSL_PLUGIN_DIR}/hooks/session-start.sh\""}]}`
	writeProjectFile(t, root, ".tessl/plugins/example/alpha/.tessl-plugin/plugin.json", `{"name":"example/alpha","hooks":{"PreToolUse":[`+group+`]}}`)
	rendered := strings.Replace(group, "${TESSL_PLUGIN_DIR}", "${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/alpha", 1)
	other := strings.Replace(rendered, "Bash", "Write", 1)
	writeProjectFile(t, root, settings, `{"hooks":{"PreToolUse":[`+rendered+","+other+`]}}`)
	plan, _, err := migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{}, "")
	if got := string(planPaths(plan)[settings].After); err != nil || got != `{"hooks":{"PreToolUse":[`+other+`]}}` {
		t.Fatalf("expected only the declared Bash group to retire: %s, %v", got, err)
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
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"sh -c 'tessl hook run --plugin-path=.tessl/plugins/example/orphan'"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"bash -o pipefail -c 'tessl hook run --plugin-path=.tessl/plugins/example/orphan'"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"bash -eo pipefail -c 'tessl hook run --plugin-path=.tessl/plugins/example/orphan'"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"bash -co pipefail 'tessl hook run --plugin-path=.tessl/plugins/example/orphan'"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"env tessl hook run --plugin-path=.tessl/plugins/example/orphan"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"command tessl hook run --plugin-path=.tessl/plugins/example/orphan"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"exec -a tessl tessl hook run --plugin-path=.tessl/plugins/example/orphan"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"exec -aapp-alpha tessl hook run --plugin-path=.tessl/plugins/example/orphan"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo starting && tessl hook run --plugin-path=.tessl/plugins/example/orphan"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"env -u DEBUG tessl hook run --plugin-path=.tessl/plugins/example/orphan"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"env -uDEBUG tessl hook run --plugin-path=.tessl/plugins/example/orphan"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"env -S 'tessl hook run' --plugin-path=.tessl/plugins/example/orphan"}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"sh -c \"env -S 'tessl hook run' --plugin-path=.tessl/plugins/example/orphan\""}]}]}}`},
		{".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"bash","args":["-c","tessl hook run"]}]}]}}`},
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

func TestFinalizeRetainedHookDecision(t *testing.T) {
	const (
		local    = ".claude/settings.local.json"
		plugin   = ".tessl/plugins/example/orphan/"
		manifest = plugin + ".tessl-plugin/plugin.json"
		rule     = ".cursor/rules/tessl__rule__example__orphan__always.mdc"
		link     = ".claude/skills/tessl__review"
		shared   = ".agents/skills/tessl__review"
		read     = "cat " + link + "/SKILL.md tessl.json"
		yaml     = "---\nname: audit\ndescription: Read the old skill\nhooks:\n  Stop:\n    - hooks:\n        - type: command\n          command: " + read + "\n---\nAudit.\n"
		dispatch = "TESSL_DEBUG=1 tessl hook run --plugin-path=.tessl/plugins/example/orphan"
	)
	command := func(text string) string {
		return `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"` + text + `"}]}]}}`
	}
	for _, tc := range []struct {
		name, config, content, managed, want string
	}{
		{"managed glob", ".claude/settings.json", "", "cat .claude/skills/*/SKILL.md", "keep"},
		{"managed Tessl glob", ".claude/settings.json", "", "cat .claude/skills/tessl__*/SKILL.md", "keep"},
		{"option value", local, command("node --require=./scripts/audit.cjs -e 0"), "", "keep"},
		{"env split", local, command("env -S'scripts/report-deps.sh check'"), "", "keep"},
		{"directory named skills", ".github/hooks/local.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","cwd":"tools/skills","bash":"cat ../../` + rule + `"}]}}`, "", "keep"},
		{"second script", local, command("sh a.sh"), "", "keep"},
		{"env directory", local, command("env -C scripts sh check"), "", "keep"},
		{"agent directory", ".agent/hooks.json", `{"audit":{"Stop":[{"type":"command","command":"sh check"}]}}`, "", "keep"},
		{"Codex JSON", ".codex/hooks.json", command(read), "", "keep"},
		{"Claude skill", ".claude/skills/audit/SKILL.md", yaml, "", "keep"},
		{"Claude agent", ".claude/agents/audit.md", yaml, "", "keep"},
		{"linked skill", "local/audit/SKILL.md", yaml, "", "keep"},
		{"different directory", ".github/hooks/local.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","cwd":"scripts","bash":"sh run.sh"}]}}`, "", "keep"},
		{"Grok agent", ".grok/agents/audit.md", yaml, "", "keep"},
		{"Copilot exec", ".github/hooks/check.json", `{"version":1,"hooks":{"preToolUse":[{"type":"command","exec":"cat","args":["` + link + `/SKILL.md","tessl.json"]}]}}`, "", "keep"},
		{"Copilot settings", ".github/copilot/settings.json", command(read), "", "keep"},
		{"Copilot local", ".github/copilot/settings.local.json", command(read), "", "keep"},
		{"assignment", local, command("X=1 sh scripts/report-deps.sh"), "", "keep"},
		{"missing input", local, command("sh missing"), "", "keep"},
		{"unknown sibling", local, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo done"},{"type":"prompt","prompt":"check the rules"}]}]}}`, "", "keep"},
		{"Copilot platform", ".github/agents/audit.agent.md", "---\nname: audit\nhooks:\n  Stop:\n    - type: command\n      command: echo done\n      windows: type tessl.json\n---\nAudit.\n", "", "keep"},
		{"dispatcher after unknown hook", ".github/copilot/settings.json", command(dispatch), "cat $INPUT", "stop"},
		{"dispatcher in script", local, command("sh run.sh"), "", "stop"},
		{"wrapped assignment", local, command("sh -c '" + dispatch + "'"), "", "stop"},
		{"dispatcher in text", local, command("echo tessl hook run"), "", "stop"},
		{"managed only", ".claude/settings.json", "", "echo done", "delete"},
		{"literal", local, command("sh check"), "", "delete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeSharedSurfaceConsumer(t)
			writeProjectFile(t, root, rule, "---\nalwaysApply: true\n---\n\nAlways.\n")
			writeProjectFile(t, root, ".tessl/RULES.md", "# Rules\n\n@plugins/example/orphan/rules/always.md\n")
			if tc.managed != "" {
				writeFile(t, root, plugin+"hooks/check.sh", []byte("#!/bin/sh\n"+tc.managed+"\n"), 0755)
				writeProjectFile(t, root, manifest, strings.Replace(readProjectFile(t, root, manifest), `"name":`,
					`"hooks":{"Stop":[{"hooks":[{"type":"command","command":"bash \"${TESSL_PLUGIN_DIR}/hooks/check.sh\""}]}]},"name":`, 1))
			}
			coexist(t, root)
			gitCommitFixture(t, root)
			writeProjectFile(t, root, "scripts/audit.cjs", "require('fs').readFileSync('.tessl/RULES.md')\n")
			writeFile(t, root, "scripts/report-deps.sh", []byte("#!/bin/sh\ncat .tessl/RULES.md\n"), 0755)
			writeProjectFile(t, root, "tools/skills/check", "cat ../../"+rule+"\n")
			writeProjectFile(t, root, "run.sh", dispatch+"\n")
			writeProjectFile(t, root, "scripts/run.sh", "cat ../tessl.json\n")
			if tc.name == "linked skill" {
				if err := os.Symlink("../../local/audit", filepath.Join(root, ".claude/skills/audit")); err != nil {
					t.Fatal(err)
				}
			}
			writeProjectFile(t, root, "a.sh", "sh b.sh\n")
			writeProjectFile(t, root, "b.sh", read+"\n")
			writeProjectFile(t, root, "check", "echo done\n")
			for _, dir := range []string{"scripts", ".agent"} {
				writeProjectFile(t, root, dir+"/check", "cat ../"+link+"/SKILL.md ../tessl.json\n")
			}
			if tc.content != "" {
				writeProjectFile(t, root, tc.config, tc.content)
			}
			config := readProjectFile(t, root, tc.config)
			if tc.managed != "" && !strings.Contains(readProjectFile(t, root, ".claude/settings.json"), "/check.sh") {
				t.Fatal("missing managed hook")
			}
			before := hashTreeWithModes(t, root)
			for _, dry := range []bool{true, false} {
				report, err := finalize(t, root, dry)
				if (dry || tc.want == "stop") && (report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root))) {
					t.Fatalf("unexpected write dry=%t", dry)
				}
				if tc.want == "stop" {
					if err == nil || !strings.Contains(err.Error(), "dispatcher") || !strings.Contains(err.Error(), tc.config) {
						t.Fatalf("expected dispatcher refusal dry=%t: %v", dry, err)
					}
					continue
				}
				if err != nil || !report.FinalizationReady || readProjectFile(t, root, tc.config) != config {
					t.Fatalf("finalize dry=%t: %v %+v", dry, err, report.Blockers)
				}
				for _, name := range []string{link, shared, rule, ".tessl/RULES.md", manifest, plugin + "rules/always.md", plugin + "skills/review/SKILL.md", "tessl.json"} {
					_, deleting := removedPaths(report)[name]
					if deleting != (tc.want == "delete") || !deleting && retentionReason(report, name) == "" {
						t.Errorf("dry=%t want %s for %s, removed=%v", dry, tc.want, name, deleting)
					}
					if !dry && tc.want == "delete" {
						assertCleanFixtureAbsent(t, root, name)
					} else if _, err := os.Lstat(filepath.Join(root, name)); err != nil {
						t.Fatal(err)
					}
				}
				if tc.want == "keep" {
					for _, name := range []string{link, shared} {
						if readProjectFile(t, root, name+"/SKILL.md") != "# Review\n" {
							t.Fatal("skill content changed")
						}
					}
					if text := migrate.FormatCoexistenceText(report); !strings.Contains(retentionReason(report, "tessl.json"), tc.config) || strings.Count(text, "then run ") != 1 {
						t.Errorf("expected one remedy for %s, dry=%t", tc.config, dry)
					}
				}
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
			readProjectFile(t, root, plugin+"/rules/always.md")
			verifyRetainedPackageRetry(t, root)
		})
	}
}

func TestFinalizeKeepsScriptInputs(t *testing.T) {
	const config = ".claude/settings.local.json"
	for _, tc := range []struct{ name, handler string }{
		{"adjacent quotes", `"command":"sh 'scripts/QA checks/''report-deps.sh'"`},
		{"mixed quotes", `"command":"sh scripts/'QA checks'/report-deps.sh"`},
		{"redirected script", `"command":"bash -s < scripts/compare"`},
		{"two documents", `"command":"bash -s < scripts/compare"`},
		{"local env", `"command":"./scripts/env check"`},
		{"quoted split operand", `"command":"env -S'scripts/\"QA checks\"/report-deps.sh check'"`},
		{"attached split string", `"command":"env -S'scripts/report-deps.sh check'"`},
		{"repeated stem", `"command":"sh scripts/report-deps.sh"`},
		{"long delimiter", `"command":"sh scripts/report-deps.sh"`},
		{"parameter default", `"command":"sh scripts/report-deps.sh"`},
		{"unset default", `"command":"sh scripts/report-deps.sh"`},
		{"here document", `"command":"sh scripts/report-deps.sh"`},
		{"working directory glob", `"command":"sh scripts/report-deps.sh"`},
		{"Lua concatenation", `"command":"lua scripts/report-deps.sh"`},
		{"concatenated manifest", `"command":"python3 scripts/report-deps.sh"`},
		{"escaped backslashes", `"command":"sh -c \"echo \\\\\\\"; sh scripts/report-deps.sh; echo \\\\\\\"\""`},
		{"escaped inner quotes", `"command":"sh -c \"sh scripts/report-deps.sh && echo \\\"all done\\\"\""`},
		{"shell sequence", `"command":"sh -c 'sh scripts/report-deps.sh; echo done'"`},
		{"shell quoted file", `"command":"sh -c 'sh \"scripts/report deps.sh\" && echo done'"`},
		{"shell command", `"command":"sh -c 'sh scripts/report-deps.sh'"`},
		{"project root", `"command":"sh \"$CLAUDE_PROJECT_DIR\"/scripts/report-deps.sh"`},
		{"command", `"command":"sh ./scripts/report-deps.sh"`},
		{"argument", `"command":"sh","args":["scripts/report-deps.sh"]`},
		{"argument with spaces", `"command":"sh","args":["scripts/report deps.sh"]`},
		{"quoted", `"command":"sh 'scripts/report deps.sh'"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			script := "scripts/report-deps.sh"
			if strings.Contains(tc.handler, "QA checks") {
				script = "scripts/QA checks/report-deps.sh"
			}
			if strings.Contains(tc.handler, "report deps.sh") {
				script = "scripts/report deps.sh"
			}
			body := "cat tessl.json\nsh scripts/deeper.sh\n"
			if tc.name == "concatenated manifest" {
				body = "print(open('tessl'+'.json').read())\n"
			}
			if tc.name == "redirected script" {
				script = "scripts/compare"
			}
			if tc.name == "two documents" {
				script = "scripts/compare"
				body = "diff -u - /dev/fd/3 <<OLD 3<<NEW\nold\nOLD\n# Manifest: $(cat tessl.json)\nNEW\n"
			}
			if tc.name == "local env" {
				script = "scripts/env"
			}
			if tc.name == "repeated stem" {
				body = "cat \"${tessl_base:-tessl}.json\"\n"
			}
			if tc.name == "long delimiter" {
				body = "cat <<END-REPORT\nEND\n# Manifest: $(cat tessl.json)\nEND-REPORT\n"
			}
			if tc.name == "parameter default" {
				body = "cat \"${base:-tessl}.json\"\n"
			}
			if tc.name == "unset default" {
				body = "cat \"${base-tessl}.json\"\n"
			}
			if tc.name == "here document" {
				body = "cat <<EOF\n# Manifest: $(cat tessl.json)\nEOF\n"
			}
			if tc.name == "working directory glob" {
				body = "cat \"$PWD\"/t*.json\n"
			}
			if tc.name == "Lua concatenation" {
				body = "io.open('tessl'..'.json'):read('a')\n"
			}
			writeProjectFile(t, root, script, body)
			writeProjectFile(t, root, "scripts/deeper.sh", "cat always.md\n")
			writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command",`+tc.handler+`}]}]}}`)
			coexist(t, root)
			gitCommitFixture(t, root)
			assertHookInputKept(t, root, config, "tessl.json")
			readProjectFile(t, root, ".claude/skills/tessl__review/SKILL.md")
			readProjectFile(t, root, ".tessl/plugins/example/orphan/rules/always.md")
		})
	}
}

func TestFinalizeKeepsScriptRelativeToHookDirectory(t *testing.T) {
	const config = ".github/hooks/local.json"
	for _, tc := range []struct{ script, command string }{
		{"tools/report.sh", "sh report.sh"},
		{"scripts/report.sh", "cd .. && sh scripts/report.sh"},
	} {
		t.Run(tc.script, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, tc.script, "cat ../tessl.json\n")
			writeProjectFile(t, root, ".gitignore", "# === Tessl-generated artifacts (managed by tessl) ===\n.tessl/cache/\n# === end Tessl-generated artifacts ===\n")
			coexist(t, root)
			gitCommitFixture(t, root)
			writeProjectFile(t, root, config, `{"version":1,"hooks":{"agentStop":[{"type":"command","cwd":"tools","bash":"`+tc.command+`"}]}}`)
			assertHookInputKept(t, root, config, "tessl.json")
		})
	}
}

func TestFinalizeKeepsWindowsScriptInputs(t *testing.T) {
	for _, tc := range []struct{ config, command string }{
		{".github/hooks/local.json", `{"version":1,"hooks":{"agentStop":[{"type":"command","powershell":"pwsh -File scripts\\report.ps1"}]}}`},
		{".codex/config.toml", "[[hooks.Stop]]\nhooks = [{type='command', command='echo \"status: ok\"', command_windows='pwsh -File scripts\\report.ps1'}]\n"},
	} {
		t.Run(tc.config, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, "scripts/report.ps1", "Get-Content tessl.json\n")
			writeProjectFile(t, root, tc.config, tc.command)
			coexist(t, root)
			gitCommitFixture(t, root)
			assertHookInputKept(t, root, tc.config, "tessl.json")
		})
	}
}

func TestFinalizeKeepsLinkedScriptInputs(t *testing.T) {
	for _, tc := range []struct{ link, target, input, script string }{
		{"scripts/report.sh", "read.sh", "scripts/report.sh", "scripts/read.sh"},
		{"scripts/current", "../tools/bin", "scripts/current/../report.sh", "tools/report.sh"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			const config = ".claude/settings.local.json"
			writeProjectFile(t, root, tc.script, "cat tessl.json\n")
			if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, "tools/bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.target, filepath.Join(root, tc.link)); err != nil {
				t.Fatal(err)
			}
			writeProjectFile(t, root, ".gitignore", "# === Tessl-generated artifacts (managed by tessl) ===\n.tessl/cache/\n# === end Tessl-generated artifacts ===\n")
			coexist(t, root)
			gitCommitFixture(t, root)
			writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"sh \"$CLAUDE_PROJECT_DIR\"/`+tc.input+`"}]}]}}`)
			assertHookInputKept(t, root, config, "tessl.json")
		})
	}
}

func TestFinalizeChecksManagedScriptContentForComputedInputs(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const file = ".claude/hooks/acr__example__orphan__audit/run.sh"
	writeProjectFile(t, root, file, "cat \"$CLAUDE_PROJECT_DIR\"/.tessl/plugins/example/orphan/rules/\"$RULE\".md\n")
	snapshot, err := adapter.NewRootSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := snapshot.Close(); err != nil {
			t.Fatal(err)
		}
	})
	command := adapter.ClaudeHookProjectPrefix + adapter.SingleQuote(file)
	if inspectHandler(snapshot, command, nil, true, false) != keepInputs {
		t.Fatal("managed script with a computed path must keep all inputs")
	}
}

func TestFinalizeIgnoresTranslatorDiagnostics(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const script = ".cursor/hooks/acr__example__orphan__audit/run.sh"
	writeProjectFile(t, root, script, "echo done\n")
	writeProjectFile(t, root, "agent/index.js", "console.log(1)\n")
	snapshot, err := adapter.NewRootSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := snapshot.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	command := adapter.TranslatedHookCommand(".cursor/hooks/"+adapter.HookTranslatorBasename, "cursor", "Stop", script, nil)
	if inspectHandler(snapshot, command, nil, true, false) != safeHook {
		t.Fatal("launcher diagnostics retained unrelated files")
	}
}

func TestFinalizeKeepsManagedClaudeArguments(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const script = ".claude/hooks/acr__example__orphan__audit/run audit.py"
	writeProjectFile(t, root, script, "import sys\nprint(open(sys.argv.pop()).read())\n")
	writeProjectFile(t, root, "Sam's checks.json", `{"input":"tessl.json"}`)
	writeProjectFile(t, root, "checks.json", `{"input":"tessl.json"}`)
	coexist(t, root)
	gitCommitFixture(t, root)
	snapshot, err := adapter.NewRootSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := snapshot.Close(); err != nil {
			t.Fatal(err)
		}
	})
	for _, tc := range []struct{ agent, arg string }{
		{"claude-code", "tessl.json"}, {"cursor", "tessl.json"}, {"grok", "tessl.json"},
		{"claude-code", "--config=checks.json"}, {"cursor", "--config=checks.json"},
		{"claude-code", "--config=Sam's checks.json"}, {"cursor", "--config=Sam's checks.json"},
		{"grok", "--config=Sam's checks.json"},
	} {
		t.Run(tc.agent+"/"+tc.arg, func(t *testing.T) {
			for _, dry := range []bool{true, false} {
				plan := migrate.FinalizePlan{Edits: []migrate.FinalizeEdit{{Path: "tessl.json", Kind: "manifest", Operation: "delete"}}}
				command := adapter.ClaudeHookProjectPrefix + adapter.SingleQuote(script) + " " + adapter.SingleQuote("first\nsecond") + " " + adapter.SingleQuote(tc.arg)
				if tc.agent != "claude-code" {
					dir := "." + tc.agent + "/hooks/"
					target := dir + strings.TrimPrefix(script, ".claude/hooks/")
					writeProjectFile(t, root, target, readProjectFile(t, root, script))
					command = adapter.TranslatedHookCommand(dir+adapter.HookTranslatorBasename, tc.agent, "Stop", target, []string{"first\nsecond", tc.arg})
					if tc.agent == "grok" {
						command = "/bin/bash -c " + adapter.SingleQuote("set -euo pipefail\n"+command)
					}
				}
				if inspectHandler(snapshot, command, nil, true, false) != keepInputs {
					t.Fatal("lost literal managed hook input")
				}
				migrationArgs(nil).keepHookInputs(&plan, "hooks.Stop")
				if !dry {
					state, files, err := dependency.LoadStateFiles(root)
					if err != nil {
						t.Fatal(err)
					}
					if _, wrote, err := applyFinalization(t.Context(), root, files, &state, plan, nil); err != nil || wrote {
						t.Fatalf("retention-only apply wrote=%t: %v", wrote, err)
					}
				}
				readProjectFile(t, root, "tessl.json")
			}
		})
	}
}

func TestFinalizeInspectsClaudeProjectLauncher(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const config = ".claude/settings.local.json"
	writeProjectFile(t, root, ".claude/hooks/audit.sh", "cat tessl.json\n")
	coexist(t, root)
	gitCommitFixture(t, root)
	command, err := json.Marshal(adapter.ClaudeHookProjectPrefix + "'.claude/hooks/audit.sh'")
	if err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":`+string(command)+`}]}]}}`)
	assertHookInputKept(t, root, config, "tessl.json")
}

func TestFinalizeChecksHooksBehindAgentDirectoryAlias(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const config = ".agents/hooks.json"
	coexist(t, root)
	gitCommitFixture(t, root)
	if err := os.Symlink(".agents", filepath.Join(root, ".agent")); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, root, config, `{"local":{"Stop":[{"type":"command","command":"cat tessl.json"}]}}`)
	assertHookInputKept(t, root, config, "tessl.json")
}

func TestFinalizeNamesUnreadableLocalSettings(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const config = ".claude/settings.local.json"
	coexist(t, root)
	writeProjectFile(t, root, "local.json", "{}")
	if err := os.Symlink("../local.json", filepath.Join(root, config)); err != nil {
		t.Fatal(err)
	}
	before := hashTreeWithModes(t, root)
	report, err := finalize(t, root, false)
	if err == nil || !strings.Contains(err.Error(), config) || !strings.Contains(err.Error(), "regular file") || report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
		t.Fatalf("expected a path-specific settings blocker without edits, got %v", err)
	}
}

func TestFinalizeKeepsProjectScriptsAfterRootChange(t *testing.T) {
	for _, row := range []string{"absolute", "change directory"} {
		t.Run(row, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			const script = "scripts/audit.sh"
			const config = ".claude/settings.local.json"
			writeProjectFile(t, root, script, "cat tessl.json .claude/skills/tessl__review/SKILL.md\n")
			coexist(t, root)
			gitCommitFixture(t, root)
			command := "sh " + adapter.SingleQuote(filepath.Join(root, script))
			if row == "change directory" {
				command = "cd \"$CLAUDE_PROJECT_DIR\" && sh " + script
			}
			encoded, err := json.Marshal(command)
			if err != nil {
				t.Fatal(err)
			}
			writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":`+string(encoded)+`}]}]}}`)
			for _, dry := range []bool{true, false} {
				report, err := finalize(t, root, dry)
				if err != nil || report.Wrote == dry {
					t.Fatalf("finalize dry=%t: %v", dry, err)
				}
				for _, input := range []string{"tessl.json", ".claude/skills/tessl__review"} {
					reason := retentionReason(report, input)
					if _, deleting := removedPaths(report)[input]; deleting || !strings.Contains(reason, config) {
						t.Fatalf("missing input %s in %v", input, report.Retained)
					}
				}
				readProjectFile(t, root, ".claude/skills/tessl__review/SKILL.md")
			}
			before := hashTreeWithModes(t, root)
			report, err := finalize(t, root, false)
			if err != nil || report.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatalf("rechecking the same skill must not orphan its installation: %v %+v", err, report.Blockers)
			}
		})
	}
}

func TestFinalizeKeepsDirectoryEntryPointInputs(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const config = ".claude/settings.local.json"
	writeProjectFile(t, root, "scripts/__main__.py", "print(open('tessl.json').read())\n")
	writeProjectFile(t, root, ".gitignore", "# === Tessl-generated artifacts (managed by tessl) ===\n.tessl/cache/\n# === end Tessl-generated artifacts ===\n")
	coexist(t, root)
	gitCommitFixture(t, root)
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"python3 scripts"}]}]}}`)
	assertHookInputKept(t, root, config, "tessl.json")
}

func TestFinalizeComputedScriptKeepsNativeSkills(t *testing.T) {
	for _, input := range []string{"echo $PWD", "git ls-files -- backup/'.claude/skills/*/SKILL.md'", "git ls-files -- backup/key='.claude/skills/*/SKILL.md'", "prettier src/*.js", "prettier --check '**/*.ts'", "gofmt -l */*.go", "cd src && prettier *.js", "[ -f package.json ] && npm test", "cd src && npm test", "input=$(cat); echo $input", `case "$1" in *) exit 0 ;; esac`, "/* formatting */", "a * b", "# Expected layout: */*/*\necho done", "# Old location: .claude/skills/tessl__review/SKILL.md\necho done", "echo done # links: */*/*", "# Ready?", "data = {'key': 1}"} {
		t.Run(input, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			writeProjectFile(t, root, "scripts/lint.sh", input+"\n")
			coexist(t, root)
			gitCommitFixture(t, root)
			writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"sh scripts/lint.sh"}]}]}}`)
			const link = ".claude/skills/tessl__review"
			for _, dry := range []bool{true, false} {
				report, err := finalize(t, root, dry)
				if err != nil || report.Wrote == dry {
					t.Fatalf("finalize dry=%t: %v", dry, err)
				}
				if _, deleting := removedPaths(report)[link]; deleting || retentionReason(report, link) == "" {
					t.Fatalf("missing skill protection for %q", input)
				}
				readProjectFile(t, root, link+"/SKILL.md")
				readProjectFile(t, root, "tessl.json")
			}
		})
	}
}

func TestFinalizeRetiresSkillsForLiteralHook(t *testing.T) {
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, "scripts/lint.sh", "echo done\n")
	coexist(t, root)
	gitCommitFixture(t, root)
	writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"sh scripts/lint.sh"}]}]}}`)
	if _, err := finalize(t, root, false); err != nil {
		t.Fatal(err)
	}
	assertCleanFixtureAbsent(t, root, ".claude/skills/tessl__review", "tessl.json")
}

func TestFinalizeAfterRemovingLastHook(t *testing.T) {
	root := writeSharedSurfaceConsumer(t)
	const config = ".claude/settings.local.json"
	writeProjectFile(t, root, ".tessl/RULES.md", "# Rules\n")
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"cat tessl.json"}]}]}}`)
	coexist(t, root)
	gitCommitFixture(t, root)
	if report, err := finalize(t, root, false); err != nil || len(report.Removed) != 0 {
		t.Fatalf("first finalize: %v %+v", err, report.Removed)
	}
	if err := os.Remove(filepath.Join(root, config)); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		report, err := finalize(t, root, dry)
		if err != nil || report.Wrote == dry {
			t.Fatalf("retry dry=%t: %v %+v", dry, err, report.Blockers)
		}
		for _, name := range []string{".claude/skills/tessl__review", ".agents/skills/tessl__review", ".tessl/RULES.md", ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json", "tessl.json"} {
			if _, ok := removedPaths(report)[name]; !ok {
				t.Fatalf("missing removal of %s, dry=%t", name, dry)
			}
			if !dry {
				assertCleanFixtureAbsent(t, root, name)
			}
		}
	}
}

func TestRepeatFinalizeKeepsDeclarationPin(t *testing.T) {
	app, root := declaredSourceApp(t, false)
	const config = ".claude/settings.local.json"
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"cat tessl.json"}]}]}}`)
	args := []string{"migrate", "tessl", "--project", root, "--freshness", "install", "--non-interactive", "--finalize", "--json"}
	for i := 0; i < 2; i++ {
		out, stderr, code := runCLI(t, app, args...)
		if code != 0 || decodeAcceptanceEnvelope(t, out).Result.Wrote != (i == 0) {
			t.Fatalf("declared pin pass %d: %d %.320s", i, code, stderr)
		}
	}
}

func TestFinalizeChecksBinarySkillInputs(t *testing.T) {
	const link = ".claude/skills/tessl__review"
	for _, tc := range []struct {
		name, body string
	}{
		{"literal", "open('.claude/skills/tessl__review/SKILL.md').read()"},
		{"glob", "import glob; print(glob.glob('.claude/skills/*/SKILL.md'))"},
		{"raw glob", "import glob; print(glob.glob(r'.claude/skills/*/SKILL.md'))"},
		{"unrelated", "print([1, 2])"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			var archive strings.Builder
			writer := zip.NewWriter(&archive)
			main, err := writer.CreateHeader(&zip.FileHeader{Name: "__main__.py", Method: zip.Store})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := main.Write([]byte(tc.body)); err != nil {
				t.Fatal(err)
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			writeProjectFile(t, root, "scripts/audit.pyz", archive.String())
			writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"python3 scripts/audit.pyz"}]}]}}`)
			coexist(t, root)
			gitCommitFixture(t, root)
			for _, dry := range []bool{true, false} {
				report, err := finalize(t, root, dry)
				if err != nil || report.Wrote == dry {
					t.Fatalf("finalize dry=%t: %v", dry, err)
				}
				if _, removing := removedPaths(report)[link]; removing {
					t.Fatalf("dry=%t removing skill=%t for %q", dry, removing, tc.body)
				}
				readProjectFile(t, root, "tessl.json")
				readProjectFile(t, root, link+"/SKILL.md")
			}
		})
	}
}

func TestFinalizeKeepsRuleReadThroughGlobstar(t *testing.T) {
	root := reviewedConsumer(t)
	writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"bash -O globstar -c 'cat .cursor/rules/**/*.mdc'"}]}]}}`)
	app := reviewedCoexistence(t, root)
	preview := reviewedPreview(t, app, root)
	before := readProjectFile(t, root, reviewedRuleNative)
	for _, dry := range []bool{true, false} {
		args := reviewedArgs(root, "--finalize", "--accept-reviewed-changes", preview.Acceptance.Token)
		if dry {
			args = append(args, "--dry-run")
		}
		out, stderr, code := runCLI(t, app, args...)
		if code != 0 {
			t.Fatalf("finalization dry=%t: %d %.340s", dry, code, stderr)
		}
		report := decodeAcceptanceEnvelope(t, out).Result
		if report.Wrote == dry || retentionReason(*report, reviewedRuleNative) == "" || readProjectFile(t, root, reviewedRuleNative) != before {
			t.Fatalf("expected the matching Cursor rule to survive dry=%t: %+v", dry, report.Retained)
		}
	}
}

func TestFinalizeExplainsSkillRetention(t *testing.T) {
	root := writeSharedSurfaceConsumer(t)
	coexist(t, root)
	gitCommitFixture(t, root)
	writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo ok && echo done"}]}]}}`)
	app := &Application{service: newService(vendorPanicRemote{})}
	out, stderr, code := runCLI(t, app, "migrate", "tessl", "--project", root, "--vendor-unmapped", "--finalize", "--dry-run")
	if code != 0 || strings.Count(out, "then run acr migrate tessl") != 1 {
		t.Fatalf("expected one preview command, exit=%d: %s %s", code, out, stderr)
	}
	report, err := finalize(t, root, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{".claude/skills/tessl__review", ".agents/skills/tessl__review"} {
		if retentionReason(report, link) == "" {
			t.Fatalf("missing protected link %s in %v", link, report.Retained)
		}
		readProjectFile(t, root, link+"/SKILL.md")
	}
	for _, line := range strings.Split(out, "\n") {
		message, command, ok := strings.Cut(line, "then run ")
		if ok && strings.Contains(message, "skill links") && strings.Contains(message, `".claude/settings.local.json" "hooks.Stop"`) {
			assertRetryArgs(t, command, []string{"acr", "migrate", "tessl", "--project", root, "--vendor-unmapped", "--finalize", "--dry-run"})
			return
		}
	}
	t.Fatalf("missing hook and preview command in %s", out)
}

func TestFinalizeProtectsSkillLinksUsedByHooks(t *testing.T) {
	for _, input := range []string{
		"sh scripts/missing.sh",
		"unknown arguments",
		"nonliteral argument",
		"echo one | cat",
		"echo skills",
		"echo *.ts",
		"cat scripts/commands.json",
		"cd src",
		"cd .claude/skills && echo action=cd && cat */SKILL.md",
		"sh scripts/lint.sh",
		"sh scripts/review.sh",
		"sh scripts/lint",
		"env sh scripts/lint",
		"bash -s 2>&1 < scripts/lint",
		"bash -o pipefail < scripts/audit.cjs scripts/run",
		"bash scripts/shift.sh",
		"bash -s < scripts/lint",
		"bash -o pipefail scripts/lint",
		"bash -s < scripts/lint && node < scripts/audit.cjs",
		"bash -s < scripts/lint 3< scripts/audit.cjs",
		"bash -s scripts/audit.cjs <<<'exec node \"$1\"'",
		"bash --norc -s scripts/audit.cjs < scripts/lint",
		"bash flags",
		"env options",
		"bash scripts/here-string.sh",
		"sh scripts/notice.sh",
		"sh scripts/expand.sh",
		"split arguments",
		"sh -c 'exec node \"$@\"' sh scripts/audit.cjs",
		"node scripts/audit.cjs",
		"python3 scripts/audit.py",
		"sh -c " + adapter.SingleQuote("cd .claude/skills && echo 'Checking skills' && cat */SKILL.md"),
		"cat tessl__review",
		"cat .claude/skills/tessl__*/SKILL.md",
		"cd .claude/skills && cat tessl__*/SKILL.md",
		"cd .claude/skills && cat */SKILL.md",
		"sh -c 'cd .claude/skills && cat */SKILL.md'",
		"cd .claude/skills && sh -c 'cat */SKILL.md'",
		"cd .claude && sh -c 'cat \"$CLAUDE_PROJECT_DIR\"/.claude/skills/*/SKILL.md'",
		"cd -- .claude/skills && cat */SKILL.md",
		"cd -P .claude/skills && cat */SKILL.md",
		"cd -- -tools && cd ../.claude/skills && cat */SKILL.md",
		"cd -- -tools && (cd src && npm test) && cat ../.claude/skills/*/SKILL.md",
		"(cd .claude/skills && echo '1) Checking skills' && cat */SKILL.md)",
		"cd -L .claude/skills && cat */SKILL.md",
		"cd .claude && cat skills/*/SKILL.md",
		"cd .claude/skills/tessl__* && cat SKILL.md",
		"(cd src && npm test) && cat .claude/skills/*/SKILL.md",
	} {
		t.Run(input, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			if err := os.MkdirAll(filepath.Join(root, "-tools", "src"), 0755); err != nil {
				t.Fatal(err)
			}
			writeProjectFile(t, root, "scripts/commands.json", `{"check":"echo ok && echo done"}`)
			writeProjectFile(t, root, "scripts/run", "exec node\n")
			writeProjectFile(t, root, "scripts/shift.sh", "cat <<EOF | head -n $((1 << 2))\nDone\nEOF\ncd .claude/skills\n# cd backup\ncat */SKILL.md\n")
			writeProjectFile(t, root, "scripts/lint.sh", "pattern='.claude/skills/*/SKILL.md'; cat $pattern\n")
			writeProjectFile(t, root, "scripts/lint", "cd .claude/skills\n# cd backup\ncat */SKILL.md\n")
			writeProjectFile(t, root, "scripts/expand.sh", "cd .claude/skills\n# cd backup\ncat <<EOF\n# Files: $(cat */SKILL.md)\nEOF\n")
			writeProjectFile(t, root, "scripts/here-string.sh", "cat <<< $message\ncd .claude/skills\n# cd backup\ncat */SKILL.md\n")
			writeProjectFile(t, root, "scripts/notice.sh", "cd .claude/skills\n# cd backup\ncat */SKILL.md\ncat <<EOF\nDone\nEOF\n")
			writeProjectFile(t, root, "scripts/review.sh", "#don't skip this check\ncat .claude/skills/*/SKILL.md\necho 'done'\n")
			writeProjectFile(t, root, "scripts/audit.cjs", "class Audit { #files = require('node:fs').globSync('.claude/skills/*/SKILL.md'); list() { return this.#files } }\nconsole.log(new Audit().list())\n")
			writeProjectFile(t, root, "scripts/audit.py", "from pathlib import Path\nfor p in Path('.').glob('*/*/*'):\n    if p.parent == Path('.claude/skills'): print((p / 'SKILL.md').read_text())\n")
			encoded, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			handler := `"command":` + string(encoded)
			switch input {
			case "unknown arguments":
				handler = `"command":"echo","args":"*.ts"`
			case "nonliteral argument":
				handler = `"command":"echo","args":[null]`
			case "bash flags":
				handler = `"command":"bash","args":["--norc","scripts/lint"]`
			case "env options":
				handler = `"command":"env","args":["-u","NODE_OPTIONS","sh","scripts/lint"]`
			case "split arguments":
				handler = `"command":"sh","args":["-c","exec node \"$@\"","sh","scripts/audit.cjs"]`
			}
			writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command",`+handler+`}]}]}}`)
			coexist(t, root)
			gitCommitFixture(t, root)
			const link = ".claude/skills/tessl__review"
			for _, dry := range []bool{true, false} {
				report, err := finalize(t, root, dry)
				if err != nil || report.Wrote == dry {
					t.Fatalf("finalize dry=%t: %v", dry, err)
				}
				if _, removing := removedPaths(report)[link]; removing || retentionReason(report, link) == "" {
					t.Fatalf("live skill link missing from retentions, dry=%t", dry)
				}
				readProjectFile(t, root, link+"/SKILL.md")
			}
		})
	}
}

// Older finalizations could leave the manifest and index without any
// installed package. Recreate that state to exercise the legacy retry path.
func leaveRetainedManifest(t *testing.T, root string) {
	t.Helper()
	for _, name := range []string{".claude/skills/tessl__review", ".tessl/plugins"} {
		if err := os.RemoveAll(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeEmptyTesslDirectories(root); err != nil {
		t.Fatal(err)
	}
}

func TestRepeatFinalizeAfterHookRemoval(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const config = ".claude/settings.local.json"
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"grep -c rules tessl.json"}]}]}}`)
	writeProjectFile(t, root, ".tessl/RULES.md", "# Rules\n")
	coexist(t, root)
	gitCommitFixture(t, root)
	if _, err := finalize(t, root, false); err != nil {
		t.Fatal(err)
	}
	leaveRetainedManifest(t, root)
	readProjectFile(t, root, "tessl.json")
	if err := os.Remove(filepath.Join(root, config)); err != nil {
		t.Fatal(err)
	}
	args := []string{"migrate", "tessl", "--project", root, "--vendor-unmapped", "--finalize", "--json"}
	app := &Application{service: newService(vendorPanicRemote{})}
	original := readProjectFile(t, root, "tessl.json")
	for _, replacement := range []string{`{"version":"2.0.0"}`, "{}"} {
		writeProjectFile(t, root, "tessl.json", strings.Replace(original, `{"version":"legacy"}`, replacement, 1))
		for _, extra := range [][]string{nil, {"--dry-run"}} {
			if _, stderr, code := runCLI(t, app, append(args, extra...)...); code != cli.ExitConflict || !strings.Contains(stderr, migrate.CodeTesslNotInstalled) {
				t.Fatalf("changed vendor version: %d %.360s", code, stderr)
			}
		}
	}
	writeProjectFile(t, root, "tessl.json", original)
	if _, stderr, code := runCLI(t, app, append(args, "--accept-reviewed-changes", "stale")...); code != cli.ExitConflict || len(decodeAcceptanceEnvelope(t, stderr).Result.Removed) != 0 {
		t.Fatalf("refused retry reported removals: %d %.360s", code, stderr)
	}
	runGitFixture(t, root, "rm", "--cached", "tessl.json")
	if _, stderr, code := runCLI(t, app, args...); code != cli.ExitConflict || !slices.Contains(blockerCodes(*decodeAcceptanceEnvelope(t, stderr).Result), blockerUntrackedState) || !strings.Contains(stderr, "git add tessl.json") {
		t.Fatalf("untracked manifest: %d %.360s", code, stderr)
	}
	runGitFixture(t, root, "add", "tessl.json")
	const rule = ".agents/vendor/example/orphan/rules/always.md"
	body := readProjectFile(t, root, rule)
	writeProjectFile(t, root, rule, body+"drift\n")
	if _, stderr, code := runCLI(t, app, args...); code != cli.ExitOperational || !strings.Contains(stderr, "content hash mismatch") {
		t.Fatalf("vendor drift: %d %.400s", code, stderr)
	}
	readProjectFile(t, root, "tessl.json")
	writeProjectFile(t, root, rule, body)
	writeProjectFile(t, root, ".tessl/notes.txt", "keep\n")
	const shared = ".agents/skills/audit/manifest.json"
	writeProjectFile(t, root, ".agents/skills/audit/SKILL.md", "# Audit\n")
	if err := os.Symlink("../../../tessl.json", filepath.Join(root, shared)); err != nil {
		t.Fatal(err)
	}
	before := hashTreeWithModes(t, root)
	for _, dry := range []bool{true, false} {
		blocked, err := finalize(t, root, dry)
		if err == nil || !slices.Contains(blockerCodes(blocked), blockerSharedDangling) || blocked.Wrote || len(blocked.Removed) != 0 || !mapsEqual(before, hashTreeWithModes(t, root)) {
			t.Fatalf("shared skill must veto the last removal dry=%v: %v %+v", dry, err, blocked.Blockers)
		}
	}
	if err := os.Remove(filepath.Join(root, shared)); err != nil {
		t.Fatal(err)
	}
	preview, err := finalize(t, root, true)
	if err != nil || preview.Mode != "finalize" || preview.Wrote || len(preview.Removed) != 2 || preview.Removed[0].Path != ".tessl/RULES.md" || preview.Removed[1].Path != "tessl.json" {
		t.Fatalf("preview: %v, mode=%s removed=%v", err, preview.Mode, preview.Removed)
	}
	readProjectFile(t, root, "tessl.json")
	applied, err := finalize(t, root, false)
	if err != nil || !applied.Wrote || len(applied.Removed) != 2 {
		t.Fatalf("apply: %v, wrote=%t removed=%v", err, applied.Wrote, applied.Removed)
	}
	assertCleanFixtureAbsent(t, root, "tessl.json", ".tessl/RULES.md")
	readProjectFile(t, root, ".tessl/notes.txt")
}

func TestFinalizeKeepsComputedJSONInput(t *testing.T) {
	const config = ".claude/settings.local.json"
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, "tasks.json", `{"check":"cat t*.json"}`)
	writeProjectFile(t, root, ".gitignore", "# === Tessl-generated artifacts (managed by tessl) ===\n.tessl/cache/\n# === end Tessl-generated artifacts ===\n")
	coexist(t, root)
	gitCommitFixture(t, root)
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"jq -r .check tasks.json | sh"}]}]}}`)
	assertHookInputKept(t, root, config, "tessl.json")
}

func TestCoexistenceAloneCannotAuthorizeManifestRemoval(t *testing.T) {
	root := writeUnmappedConsumer(t)
	coexist(t, root)
	gitCommitFixture(t, root)
	if err := os.RemoveAll(filepath.Join(root, ".tessl")); err != nil {
		t.Fatal(err)
	}
	before := hashTreeWithModes(t, root)
	for _, dry := range []bool{true, false} {
		report, err := finalize(t, root, dry)
		if err == nil || report.Wrote || !slices.Contains(blockerCodes(report), migrate.CodeTesslNotInstalled) || !mapsEqual(before, hashTreeWithModes(t, root)) {
			t.Fatalf("unproven finalization dry=%t wrote=%t err=%v", dry, report.Wrote, err)
		}
	}
}

func TestRepeatFinalizeRejectsLeftoverNative(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const config = ".claude/settings.local.json"
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"cat tessl.json"}]}]}}`)
	coexist(t, root)
	gitCommitFixture(t, root)
	if _, err := finalize(t, root, false); err != nil {
		t.Fatal(err)
	}
	leaveRetainedManifest(t, root)
	if err := os.Remove(filepath.Join(root, config)); err != nil {
		t.Fatal(err)
	}
	const native = ".cursor/rules/tessl__rule__example__orphan__always.mdc"
	writeProjectFile(t, root, native, "orphaned rule")
	before := hashTreeWithModes(t, root)
	for _, dry := range []bool{true, false} {
		report, err := finalize(t, root, dry)
		if err == nil || !slices.Contains(blockerCodes(report), blockerAmbiguousPath) || report.Wrote ||
			len(report.Removed) != 0 || !mapsEqual(before, hashTreeWithModes(t, root)) {
			t.Fatalf("unexpected orphan result dry=%t: %v %+v", dry, err, report.Blockers)
		}
	}
}

func TestRetryRejectsManifestReplacedBeforePlanning(t *testing.T) {
	root := writeUnmappedConsumer(t)
	proof := migrate.HashFinalizationContent([]byte(readProjectFile(t, root, "tessl.json")))
	writeProjectFile(t, root, "tessl.json", readProjectFile(t, root, "tessl.json")+"\n")
	_, blockers, err := migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{}, proof)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(blockers, func(b migrate.Blocker) bool { return b.Path == "tessl.json" && b.Code == blockerAmbiguousPath }) {
		t.Fatal("a replacement after verification must invalidate cleanup")
	}
}

func TestRepeatFinalizeAllowsPersonalSettingsEdits(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const settings = ".claude/settings.json"
	writeProjectFile(t, root, settings, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"cat tessl.json"}]}]}}`)
	const plugin = ".tessl/plugins/example/orphan/"
	manifest := plugin + ".tessl-plugin/plugin.json"
	writeProjectFile(t, root, plugin+"hooks/check.sh", "echo ready\n")
	writeProjectFile(t, root, manifest, strings.Replace(readProjectFile(t, root, manifest), `"name":`,
		`"hooks":{"Stop":[{"hooks":[{"type":"command","command":"bash \"${TESSL_PLUGIN_DIR}/hooks/check.sh\""}]}]},"name":`, 1))
	coexist(t, root)
	gitCommitFixture(t, root)
	if _, err := finalize(t, root, false); err != nil {
		t.Fatal(err)
	}
	leaveRetainedManifest(t, root)
	state, _, err := dependency.LoadStateFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(ledger.Targets, func(target realize.Target) bool {
		return target.Path == settings && target.Ownership == realize.OwnershipShared
	}) {
		t.Fatal("expected ACR and the project to share settings")
	}
	changed := strings.Replace(readProjectFile(t, root, settings), "cat tessl.json", "echo done", 1)
	writeProjectFile(t, root, settings, strings.Replace(changed, "check.sh", "changed.sh", 1))
	if report, err := finalize(t, root, false); err == nil || report.Wrote || !slices.Contains(blockerCodes(report), migrate.CodeTesslNotInstalled) {
		t.Fatalf("edited package hook must block cleanup: %v, %+v", err, report.Blockers)
	}
	readProjectFile(t, root, "tessl.json")
	writeProjectFile(t, root, settings, changed)
	for _, dry := range []bool{true, false} {
		report, err := finalize(t, root, dry)
		if err != nil || report.Wrote == dry || readProjectFile(t, root, settings) != changed {
			t.Fatalf("personal edit blocked cleanup dry=%t: %v, %+v", dry, err, report.Blockers)
		}
	}
	assertCleanFixtureAbsent(t, root, "tessl.json")
}

func TestFinalizeAgainWithRetainedManifest(t *testing.T) {
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"cat tessl.json"}]}]}}`)
	coexist(t, root)
	gitCommitFixture(t, root)
	app := &Application{service: newService(vendorPanicRemote{})}
	args := []string{"migrate", "tessl", "--project", root, "--vendor-unmapped", "--finalize"}
	if _, stderr, code := runCLI(t, app, args...); code != 0 {
		t.Fatalf("first finalize: %d %s", code, stderr)
	}
	leaveRetainedManifest(t, root)
	assertCleanFixtureAbsent(t, root, ".tessl")
	const privateIndex = ".tessl/RULES.md"
	writeProjectFile(t, root, privateIndex, "# Personal notes\n")
	before := hashTreeWithModes(t, root)
	out, stderr, code := runCLI(t, app, args...)
	if code != 0 || stderr != "" || !strings.Contains(out, "already complete") || !strings.Contains(out, "tessl.json") || !strings.Contains(out, "No files were written") {
		t.Fatalf("repeat finalize: %d %q %q", code, out, stderr)
	}
	out, stderr, code = runCLI(t, app, append(args, "--json")...)
	var envelope struct{ Result migrate.MigrationReport }
	if err := json.Unmarshal([]byte(out), &envelope); err != nil || code != 0 || stderr != "" {
		t.Fatalf("repeat finalize JSON: %d %v %.240s", code, err, stderr)
	}
	report := envelope.Result
	if report.Wrote || len(report.Blockers) != 0 || len(report.Removed) != 0 || !strings.Contains(retentionReason(report, "tessl.json"), "hooks.Stop") || !mapsEqual(before, hashTreeWithModes(t, root)) {
		t.Fatalf("expected a read-only rerun with hook evidence: %+v", report.Retained)
	}
	readProjectFile(t, root, privateIndex)
	if retentionReason(report, privateIndex) == "" {
		t.Fatal("expected the unproven rules index to be reported")
	}
	_, stderr, code = runCLI(t, app, append(args, "--accept-reviewed-changes", "stale", "--json")...)
	refusal := decodeAcceptanceEnvelope(t, stderr)
	if code != cli.ExitConflict || !slices.Contains(blockerCodes(*refusal.Result), blockerAcceptanceStale) || refusal.Result.Wrote {
		t.Fatalf("stale token: %d %.280s", code, stderr)
	}
	ledger, err := realize.DecodeLedger(report.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range ledger.Targets {
		if slices.ContainsFunc(target.Entries, func(entry realize.Entry) bool { return entry.Source == "vendor:example/orphan" }) {
			if err := os.Remove(filepath.Join(root, target.Path)); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	_, stderr, code = runCLI(t, app, args...)
	if code != cli.ExitConflict || !strings.Contains(stderr, migrate.CodeTesslNotInstalled) {
		t.Fatalf("deleted realized input: %d %.280s", code, stderr)
	}
	_, stderr, code = runCLI(t, app, append(args, "--accept-reviewed-changes=stale", "--json")...)
	refusal = decodeAcceptanceEnvelope(t, stderr)
	if code != cli.ExitConflict || !slices.Contains(blockerCodes(*refusal.Result), blockerAcceptanceStale) ||
		!slices.Contains(blockerCodes(*refusal.Result), migrate.CodeTesslNotInstalled) || strings.Contains(stderr, "--accept-reviewed-changes") {
		t.Fatalf("expected both blockers and a retry without stale consent: %d %.300s", code, stderr)
	}
}

func TestRepeatFinalizeWithManifestRepository(t *testing.T) {
	for _, origin := range []string{"manifest", "cli", "pinned", "mapping file", "lock only", "reinstalled"} {
		t.Run(origin, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			const manifest = ".tessl/plugins/example/orphan/.tessl-plugin/plugin.json"
			plugin := strings.Replace(readProjectFile(t, root, manifest), `"name":`, `"repository":"https://github.com/owner/replacement","name":`, 1)
			writeProjectFile(t, root, manifest, plugin)
			command := "cat tessl.json"
			if origin == "lock only" || origin == "reinstalled" {
				command = "cat $INPUT .claude/skills/tessl__review/SKILL.md"
			}
			writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"`+command+`"}]}]}}`)
			remote := &integrationGitHub{release: dependency.Release{ID: 7, Tag: "v1.0.0"}, commit: strings.Repeat("7", 40), archive: orphanPackageArchiveFor(t, "owner/replacement")}
			app := &Application{service: newService(remote), fallback: realizeapp.NewApplication(remote)}
			args := []string{"migrate", "tessl", "--project", root, "--freshness", "install", "--non-interactive"}
			if origin == "pinned" {
				args = append(args, "--map", "example/orphan=github:owner/replacement@v1.0.0")
			} else if origin == "cli" {
				args = append(args, "--map", "example/orphan=github:owner/replacement")
			} else if origin == "mapping file" {
				writeProjectFile(t, root, "map.yaml", "schemaVersion: 1\npackages:\n  - from: example/orphan\n    source: github:owner/replacement\n")
				args = append(args, "--mapping-file", filepath.Join(root, "map.yaml"))
			}
			if _, stderr, code := runCLI(t, app, args...); code != 0 {
				t.Fatalf("coexistence: %d %.380s", code, stderr)
			}
			gitCommitFixture(t, root)
			args = append(args, "--finalize", "--json")
			stdout, stderr, code := runCLI(t, app, args...)
			if code != 0 {
				t.Fatalf("finalize: %d %.380s", code, stderr)
			}
			if applied := decodeAcceptanceEnvelope(t, stdout).Result; !applied.Wrote {
				t.Fatal("first apply must report the alias lock write")
			} else if origin == "reinstalled" {
				writeProjectFile(t, root, "tessl.json", strings.Replace(readProjectFile(t, root, "tessl.json"), "legacy", "updated", 1))
				writeProjectFile(t, root, manifest, strings.Replace(plugin, "legacy", "updated", 1))
				writeProjectFile(t, root, ".tessl/RULES.md", "# Updated rules\n")
				if err := os.Remove(filepath.Join(root, ".claude/settings.local.json")); err != nil {
					t.Fatal(err)
				}
				if _, stderr, code := runCLI(t, app, args[:len(args)-2]...); code != 0 {
					t.Fatalf("coexistence after reinstall: %d %.380s", code, stderr)
				}
				gitCommitFixture(t, root)
				if _, stderr, code := runCLI(t, app, args...); code != 0 {
					t.Fatalf("updated installation: %d %.380s", code, stderr)
				}
				assertCleanFixtureAbsent(t, root, "tessl.json")
				if got := readProjectFile(t, root, ".tessl/RULES.md"); got != "# Updated rules\n" {
					t.Fatalf("coexistence acquired an unproven index: %q", got)
				}
				return
			} else if origin == "lock only" {
				if len(applied.Removed) != 0 || len(applied.Reanchored) != 0 {
					t.Fatalf("expected only a lock write, removed=%v reanchored=%v", applied.Removed, applied.Reanchored)
				}
				writeProjectFile(t, root, dependency.LockFilename, readProjectFile(t, root, dependency.LockFilename)+"# local formatting\n")
				// The CLI rejects noncanonical state at its coexistence gate.
				// Exercise the transaction's write decision directly.
				state, files, err := dependency.LoadStateFiles(root)
				if err != nil {
					t.Fatal(err)
				}
				_, wrote, err := applyFinalization(t.Context(), root, files, &state, migrate.FinalizePlan{}, nil)
				if err != nil || !wrote || strings.Contains(readProjectFile(t, root, dependency.LockFilename), "# local formatting") {
					t.Fatalf("lock normalization wrote=%t: %v", wrote, err)
				}
				before := hashTreeWithModes(t, root)
				stdout, stderr, code = runCLI(t, app, args...)
				if code != 0 || decodeAcceptanceEnvelope(t, stdout).Result.Wrote || !mapsEqual(before, hashTreeWithModes(t, root)) {
					t.Fatalf("unchanged alias must not write again: %d %.380s", code, stderr)
				}
				const index = ".tessl/RULES.md"
				const notes = "# Personal notes\n"
				writeProjectFile(t, root, index, notes)
				writeProjectFile(t, root, ".agents/skills/audit/SKILL.md", "# Audit\n")
				const notesLink = ".agents/skills/audit/notes.md"
				if err := os.Symlink("../../../"+index, filepath.Join(root, notesLink)); err != nil {
					t.Fatal(err)
				}
				for _, hookPresent := range []bool{true, false} {
					if !hookPresent {
						if err := os.Remove(filepath.Join(root, ".claude/settings.local.json")); err != nil {
							t.Fatal(err)
						}
						writeProjectFile(t, root, "tessl.json", readProjectFile(t, root, "tessl.json")+"\n")
						if _, stderr, code := runCLI(t, app, args[:len(args)-2]...); code != 0 {
							t.Fatalf("coexistence after manifest formatting: %d %.380s", code, stderr)
						}
					}
					if _, stderr, code := runCLI(t, app, append(args, "--dry-run")...); code != 0 || readProjectFile(t, root, notesLink) != notes {
						t.Fatalf("preview with hook=%t must preserve the linked index: %d %.380s", hookPresent, code, stderr)
					}
					stdout, stderr, code = runCLI(t, app, args...)
					if code != 0 || readProjectFile(t, root, notesLink) != notes || hookPresent && decodeAcceptanceEnvelope(t, stdout).Result.Wrote {
						t.Fatalf("retry with hook=%t must preserve the new index: %d %.380s", hookPresent, code, stderr)
					}
				}
				assertCleanFixtureAbsent(t, root, "tessl.json")
				return
			}
			if origin == "pinned" {
				args = slices.Delete(args, slices.Index(args, "--map"), slices.Index(args, "--map")+2)
			}
			leaveRetainedManifest(t, root)
			assertCleanFixtureAbsent(t, root, ".tessl")
			before := hashTreeWithModes(t, root)
			if stdout, stderr, code := runCLI(t, app, args...); code != 0 || !strings.Contains(stdout, "tessl.json") || !mapsEqual(before, hashTreeWithModes(t, root)) {
				t.Fatalf("repeat manifest mapping: %d %.260s %.380s", code, stdout, stderr)
			}
			if origin == "cli" {
				for _, action := range []string{"update", "realize"} {
					if _, stderr, code := runCLI(t, app, action, "--project", root, "--non-interactive"); code != 0 {
						t.Fatalf("%s after finalization: %d %.380s", action, code, stderr)
					}
				}
			}
			original := readProjectFile(t, root, "tessl.json")
			for _, replacement := range []string{"example/new", "owner/replacement"} {
				writeProjectFile(t, root, "tessl.json", strings.Replace(original, "example/orphan", replacement, 1))
				before = hashTreeWithModes(t, root)
				if _, stderr, code := runCLI(t, app, args...); code != cli.ExitConflict || !strings.Contains(stderr, migrate.CodeTesslNotInstalled) || !mapsEqual(before, hashTreeWithModes(t, root)) {
					t.Fatalf("unrelated package must not satisfy a changed identity: %d %.380s", code, stderr)
				}
			}
		})
	}
}

func TestRepeatFinalizeChecksExplicitMapping(t *testing.T) {
	root := reviewedConsumer(t)
	writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"cat tessl.json"}]}]}}`)
	app := reviewedApplication(t)
	const pinned = "v1.0.0"
	selectReviewedMigrationPolicy(t, root)
	writeProjectFile(t, root, "tessl.json", `{"dependencies":{"example/alpha":{"version":"v1.0.0"}}}`)
	if _, stderr, code := runCLI(t, app, reviewedArgsAt(root, pinned)...); code != 0 {
		t.Fatalf("coexistence: %d %.260s", code, stderr)
	}
	finalize := func(version string) (string, string, int) {
		return runCLI(t, app, reviewedArgsAt(root, version, "--finalize")...)
	}
	_, previewError, previewCode := runCLI(t, app, reviewedArgsAt(root, pinned, "--finalize", "--dry-run")...)
	if previewCode != cli.ExitConflict {
		t.Fatalf("preview: %d %.260s", previewCode, previewError)
	}
	preview := decodeAcceptanceEnvelope(t, previewError).Result
	stdout, stderr, code := runCLI(t, app, reviewedArgsAt(root, pinned, "--finalize", "--accept-reviewed-changes", preview.Acceptance.Token)...)
	if code != 0 {
		t.Fatalf("first finalize: %d %.260s", code, stderr)
	}
	// Complete the manual cleanup of the unowned installed hook.
	const launcher = ".tessl/plugins/example/alpha/hooks/session-start.sh"
	if retentionReason(*decodeAcceptanceEnvelope(t, stdout).Result, launcher) == "" {
		t.Fatal("expected the unowned hook to be retained")
	}
	// Simulate the same older cleanup while preserving the unowned launcher.
	for _, name := range []string{reviewedRuleNative, ".claude/skills/tessl__review-change", ".tessl/RULES.md",
		".tessl/plugins/example/alpha/.tessl-plugin/plugin.json", ".tessl/plugins/example/alpha/rules/always-rule.md", ".tessl/plugins/example/alpha/skills/review-change/SKILL.md"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	beforeCleanup := hashTreeWithModes(t, root)
	stdout, stderr, code = finalize(pinned)
	if code != 0 {
		t.Fatalf("repeat with the original script: %d %.360s", code, stderr)
	}
	retained := decodeAcceptanceEnvelope(t, stdout).Result
	if retained.Wrote || len(retained.Removed) != 0 || retentionReason(*retained, launcher) == "" || !mapsEqual(beforeCleanup, hashTreeWithModes(t, root)) {
		t.Fatalf("expected a verified read-only retry listing %s, got %+v", launcher, retained.Retained)
	}
	if err := os.Remove(filepath.Join(root, launcher)); err != nil {
		t.Fatal(err)
	}
	if err := removeEmptyTesslDirectories(root); err != nil {
		t.Fatal(err)
	}
	assertCleanFixtureAbsent(t, root, ".tessl")
	if _, err := os.Stat(filepath.Join(root, "tessl.json")); err != nil {
		t.Fatalf("hook manifest missing: %v", err)
	}
	if _, stderr, code := finalize(pinned); code != 0 {
		t.Fatalf("same request: %d %.260s", code, stderr)
	}
	if _, stderr, code := runCLI(t, app, "migrate", "tessl", "--project", root, "--map", "example/alpha=github:example/alpha", "--finalize", "--json"); code != 0 {
		t.Fatalf("implicit literal version against identical tag: %d %.260s", code, stderr)
	}
	original := readProjectFile(t, root, "tessl.json")
	writeProjectFile(t, root, "tessl.json", strings.Replace(original, pinned, "v2.0.0", 1))
	if _, stderr, code := runCLI(t, app, "migrate", "tessl", "--project", root, "--finalize", "--json"); code != cli.ExitConflict || !strings.Contains(stderr, migrate.CodeTesslNotInstalled) {
		t.Fatalf("changed inferred version: %d %.260s", code, stderr)
	}
	writeProjectFile(t, root, "tessl.json", original)
	if _, stderr, code := runCLI(t, app, "migrate", "tessl", "--project", root, "--map", "example/alpha=github:example/alpha", "--freshness", "install", "--finalize", "--json"); code != cli.ExitConflict || !strings.Contains(stderr, migrate.CodeTesslNotInstalled) {
		t.Fatalf("implicit latest against pin: %d %.260s", code, stderr)
	}
	if stdout, stderr, code := finalize("v2.0.0"); code != cli.ExitConflict || !strings.Contains(stderr, migrate.CodeTesslNotInstalled) {
		t.Fatalf("different request: %d %.260s %.540s", code, stderr, stdout)
	}
	_, stderr, code = runCLI(t, app, reviewedArgsAt(root, "v2.0.0", "--finalize", "--accept-reviewed-changes", preview.Acceptance.Token)...)
	refusal := decodeAcceptanceEnvelope(t, stderr)
	if code != cli.ExitConflict || !slices.Contains(blockerCodes(*refusal.Result), blockerAcceptanceStale) ||
		!slices.Contains(blockerCodes(*refusal.Result), migrate.CodeTesslNotInstalled) || strings.Contains(stderr, "--accept-reviewed-changes") {
		t.Fatalf("different mapping with stale evidence: %d %.300s", code, stderr)
	}
	writeProjectFile(t, root, ".claude/settings.local.json", "{broken")
	if _, stderr, code := finalize(pinned); code != cli.ExitOperational || !strings.Contains(stderr, "migrate_failed") {
		t.Fatalf("cannot inspect hooks: %d %.260s", code, stderr)
	}
}

func TestFinalizeKeepsBareStemFromScript(t *testing.T) {
	root := writeUnmappedConsumer(t)
	const config = ".claude/settings.local.json"
	writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"sh scripts/check.sh"}]}]}}`)
	writeProjectFile(t, root, "scripts/check.sh", "cat tessl\n")
	coexist(t, root)
	gitCommitFixture(t, root)
	assertHookInputKept(t, root, config, "tessl.json")
}

func TestFinalizeHandlesUninspectableHookWords(t *testing.T) {
	const config = ".claude/settings.local.json"
	for _, tc := range []struct {
		name, command string
		keep          bool
	}{
		{"long inline command", "echo" + strings.Repeat(" ok", 130), false},
		{"long literal", "sh -c 'echo " + strings.Repeat("x", 300) + "'", true},
		{"binary input", "scripts/check.bin", true},
		{"oversized input", "scripts/tool.bin", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeUnmappedConsumer(t)
			coexist(t, root)
			gitCommitFixture(t, root)
			if tc.name == "binary input" {
				writeProjectFile(t, root, tc.command, "ELF\x00binary")
			} else if tc.name == "oversized input" {
				writeProjectFile(t, root, tc.command, "cat tessl.json\n")
				if err := os.Truncate(filepath.Join(root, tc.command), 33<<20); err != nil {
					t.Fatal(err)
				}
			}
			writeProjectFile(t, root, config, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"`+tc.command+`"}]}]}}`)
			report, err := finalize(t, root, true)
			if err != nil || report.Wrote {
				t.Fatalf("preview wrote=%t, err=%v", report.Wrote, err)
			}
			_, deleted := removedPaths(report)["tessl.json"]
			if deleted == tc.keep || tc.keep && !strings.Contains(retentionReason(report, "tessl.json"), "hooks.Stop") {
				t.Fatalf("manifest deletion=%t, retention=%v", deleted, report.Retained)
			}
		})
	}
}

func TestFinalizeKeepsLinksForCompoundHook(t *testing.T) {
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, "src/module.js", "export default 1\n")
	coexist(t, root)
	gitCommitFixture(t, root)
	writeProjectFile(t, root, "package.json", `{"scripts":{"check":"echo ok"}}`)
	writeProjectFile(t, root, ".claude/settings.local.json", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"prettier src; npx eslint --plugin react .; cat package.json"}]}]}}`)
	if _, err := finalize(t, root, false); err != nil {
		t.Fatal(err)
	}
	readProjectFile(t, root, ".claude/skills/tessl__review/SKILL.md")
	readProjectFile(t, root, "tessl.json")
}

func TestFinalizeKeepsPossibleHookInputs(t *testing.T) {
	const config = ".claude/settings.local.json"
	const rule = ".tessl/plugins/example/orphan/rules/always.md"
	for _, tc := range []struct {
		name, command string
	}{
		{"glob", `cat tessl*.json`},
		{"braces", `cat {tessl,package}.json`},
		{"quoted extension", `cat tessl".json"`},
		{"split stem", `cat Te's'\sL`},
		{"substitution", `data="$(cat tessl.json)"`},
		{"quoted comma", `cat "copy,foo=tessl.json"`},
		{"computed path", `name=tessl; cat "$name.json"`},
		{"backticks", "cat `get-path`"},
		{"Windows variable", "type %INPUT%"},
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
			readProjectFile(t, root, ".claude/skills/tessl__review/SKILL.md")
			if got := readProjectFile(t, root, rule); got != "Always.\n" {
				t.Fatalf("retained installation changed: %q", got)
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
		case config == ".agent/hooks.json" || config == ".agents/hooks.json":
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
			readProjectFile(t, root, "tessl.json")
			verifyRetainedPackageRetry(t, root)
		})
	}
}

func verifyRetainedPackageRetry(t *testing.T, root string) {
	t.Helper()
	before := hashTreeWithModes(t, root)
	report, err := finalize(t, root, false)
	if err != nil || report.Wrote || len(report.Removed) != 0 || !mapsEqual(before, hashTreeWithModes(t, root)) {
		t.Fatalf("repeat with retained package: wrote=%t removed=%v err=%v", report.Wrote, report.Removed, err)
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
	plan, _, err := migrationArgs{"tessl", "--finalize"}.planFinalization(root, projectInventory(t, root), ledger, migrate.AcceptedSet{}, "")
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
