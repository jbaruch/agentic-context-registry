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
		mixed        bool
	}{
		{"separate groups", "{hooks=[" + user + "]}, {hooks=[" + dispatcher + "]}", false},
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
			if tc.mixed {
				if err == nil || !strings.Contains(err.Error(), "hooks.Stop") || report.Wrote || got != before {
					t.Fatalf("mixed handlers must block finalization without writes: wrote=%v, err=%v, config=%.180s", report.Wrote, err, got)
				}
				return
			}
			if err != nil || got != strings.Replace(before, ", {hooks=["+dispatcher+"]}", "", 1) {
				t.Fatalf("expected only the dispatcher to be removed: %v, config=%.180s", err, got)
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

func TestFinalizeSelectsDecodedHookCommands(t *testing.T) {
	const path = ".claude/settings.json"
	const keep = `{"command":"tessl hook runner"},{"command":"tessl hook run && echo keep"},` +
		`{"command":"echo","args":[".tessl/plugins/example/orphan/hooks/run.sh"]},` +
		`{"command":"bash .tessl/plugins/example/orphan/hooks/run.sh && echo keep"},` +
		`{"command":"bash '.tessl/plugins/example/orphan/hooks/run.sh'.bak"},` +
		`{"command":"other/.tessl/plugins/example/orphan/hooks/run.sh"}`
	const other = `"note":[{"command":"tessl hook run"}]`
	const dispatcher = `{"hooks":[{"type":"command","command":"tessl hook \u0072un --event=Stop"}]}`
	const script = `{"command":"bash","args":["${CLAUDE_PROJECT_DIR}/.tessl/plugins/example/orphan/hooks/run.sh"]}`
	root := writeUnmappedConsumer(t)
	writeProjectFile(t, root, ".tessl/plugins/example/orphan/hooks/run.sh", "#!/bin/sh\n")
	writeProjectFile(t, root, path, `{`+other+`,"hooks":{"Stop":[`+keep+`,`+dispatcher+`,`+script+`]}}`)
	plan, _, err := planFinalization(root, projectInventory(t, root), realize.Ledger{}, migrate.AcceptedSet{})
	if err != nil {
		t.Fatal(err)
	}
	after := string(planPaths(plan)[path].After)
	if after != `{`+other+`,"hooks":{"Stop":[`+keep+`]}}` {
		t.Fatalf("expected only the escaped dispatcher and installed plugin script to be removed: %s", after)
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
