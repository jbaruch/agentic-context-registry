package preserve

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestRealizeAfterForeignHookRewrite(t *testing.T) {
	const pre = "[[hooks.PreToolUse]]\n"
	const start = "[[hooks.SessionStart]]\n"
	const foreign = "hooks = [{type='command', command='tessl-dispatcher'}]\n"
	const guard = "  matcher = 'Bash'\n\n  [[hooks.PreToolUse.hooks]]\n    command = \"printf '%s}' ready\"\n    type = 'command'\n    timeout = 600\n"
	const ready = "[[hooks.SessionStart.hooks]]\n  command = 'echo ready'\n  type = 'command'\n"
	request := adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: ".codex/config.toml", Observed: ptrObserved(".codex/config.toml", []byte(start+foreign+pre+foreign))},
		Format: adapter.ConfigTOML,
		Desired: []adapter.ConfigEntry{
			testConfigEntry(adapter.ConfigTOML, []string{"hooks", "PreToolUse"}, adapter.ConfigElement, "guard", `{ matcher = "Bash", hooks = [{type="command", command="printf '%s}' ready", timeout=600}] }`),
			managedTOMLHook(),
		},
	}
	request.Desired[0].Representation = adapter.ConfigEntryTOMLHookTables
	initial, err := NewCompiler().CompileConfig(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	request.Target.Previous = ptrTarget(configTarget(request.Target.Path, initial.Candidate.Content, realize.OwnershipShared, initial.Managed))
	// The SessionStart dispatcher disappears. The PreToolUse dispatcher changes
	// command and moves behind ACR. The writer reserializes both managed groups.
	rewrite := pre + guard + pre + strings.ReplaceAll(foreign, "dispatcher", "plugin-path-hook") + start + ready
	request.Target.Observed = ptrObserved(request.Target.Path, []byte(rewrite))
	result, err := NewCompiler().CompileConfig(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(result.Candidate.Content, []byte(rewrite)) || len(result.Managed) != len(initial.Managed) {
		t.Fatalf("realize changed the rewritten hooks:\n%s", result.Candidate.Content)
	}
	for i := range initial.Managed {
		if result.Managed[i].ManagedHash != initial.Managed[i].ManagedHash {
			t.Fatalf("realize changed hash of %s", initial.Managed[i].Owner.ArtifactID)
		}
	}

	for _, tc := range []struct{ old, replacement string }{
		{"600", "0x258"},
		{"600", "601"},
		{"matcher = 'Bash'", "Matcher = 'Bash'"},
		{"type = 'command'", "enabled = true\n    type = 'command'"},
		{"type = 'command'", "type = 'command' # keep"},
		{"timeout = 600", "timeout = 600\n[other]\n[hooks.PreToolUse.hooks.extra]\nkeep = true"},
	} {
		t.Run(tc.replacement, func(t *testing.T) {
			changed := request
			changed.Target.Observed = ptrObserved(request.Target.Path, []byte(strings.Replace(rewrite, tc.old, tc.replacement, 1)))
			_, err := NewCompiler().CompileConfig(t.Context(), changed)
			if err == nil || !strings.Contains(err.Error(), CodeConfigConflict) || !strings.Contains(err.Error(), request.Desired[0].Owner.ArtifactID) {
				t.Fatalf("expected conflict on guard, got %v", err)
			}
		})
	}

	t.Run("upgrade uses the recorded value", func(t *testing.T) {
		upgrade := request
		upgrade.Desired = append([]adapter.ConfigEntry(nil), request.Desired...)
		upgrade.Desired[0].EncodedValue = bytes.Replace(request.Desired[0].EncodedValue, []byte("600"), []byte("601"), 1)
		updated, err := NewCompiler().CompileConfig(t.Context(), upgrade)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(updated.Candidate.Content, []byte("timeout = 601")) || !bytes.HasSuffix(updated.Candidate.Content, []byte(strings.TrimPrefix(rewrite, pre+guard))) {
			t.Fatalf("upgrade did not update only the guard: %s", updated.Candidate.Content)
		}
		// The observed edit happens to equal the upgrade. It still lacks
		// the previous ledger's digest, so the upgrade cannot adopt it.
		upgrade.Target.Observed = ptrObserved(request.Target.Path, []byte(strings.Replace(rewrite, "600", "601", 1)))
		_, err = NewCompiler().CompileConfig(t.Context(), upgrade)
		if err == nil || !strings.Contains(err.Error(), CodeConfigConflict) {
			t.Fatalf("upgrade over edited entry = %v", err)
		}
	})

	t.Run("ambiguous after rewrite", func(t *testing.T) {
		duplicate := request
		duplicate.Target.Observed = ptrObserved(request.Target.Path, []byte(rewrite+pre+guard))
		_, err := NewCompiler().CompileConfig(t.Context(), duplicate)
		if err == nil || !strings.Contains(err.Error(), CodeDuplicateConfigEntry) {
			t.Fatalf("duplicate guard conflict = %v", err)
		}
	})

	original := strings.Replace(string(initial.Candidate.Content), "timeout = 600", "timeout = 600 # keep", 1)
	for _, tc := range []struct{ name, content string }{
		{"commented original and Tessl copy", original + pre + guard},
		{"split original and Tessl copy", strings.Replace(original, "[[hooks.PreToolUse.hooks]]", "[mcp_servers.docs]\ncommand = \"docs\"\n[[hooks.PreToolUse.hooks]]", 1) + pre + guard},
	} {
		t.Run("uninstall with "+tc.name, func(t *testing.T) {
			uninstall := request
			uninstall.Desired = nil
			uninstall.Target.Observed = ptrObserved(request.Target.Path, []byte(tc.content))
			result, err := NewCompiler().CompileConfig(t.Context(), uninstall)
			if err == nil || !strings.Contains(err.Error(), CodeDuplicateConfigEntry) || result.Candidate != nil {
				t.Fatalf("uninstall accepted an ambiguous guard: %v, %v", result.Action, err)
			}
		})
	}

	t.Run("unrelated split hook", func(t *testing.T) {
		split := pre + "matcher = \"Read\"\n[mcp_servers.docs]\ncommand = \"docs\"\n[[hooks.PreToolUse.hooks]]\ntype = \"command\"\ncommand = \"mine\"\n"
		uninstall := request
		uninstall.Desired = nil
		uninstall.Target.Observed = ptrObserved(request.Target.Path, []byte(rewrite+split))
		result, err := NewCompiler().CompileConfig(t.Context(), uninstall)
		if err != nil || result.Candidate == nil || !bytes.Contains(result.Candidate.Content, []byte(split)) {
			t.Fatalf("unrelated split hook blocked uninstall: %v, %v", result.Action, err)
		}
	})

	t.Run("uninstall keeps a copy under another event", func(t *testing.T) {
		other := "[hooks]\nPostToolUse = [" + string(request.Desired[0].EncodedValue) + "]\n"
		uninstall := request
		uninstall.Desired = nil
		uninstall.Target.Observed = ptrObserved(request.Target.Path, []byte(other+rewrite))
		result, err := NewCompiler().CompileConfig(t.Context(), uninstall)
		if err != nil || result.Candidate == nil || !bytes.Contains(result.Candidate.Content, []byte(other)) {
			t.Fatalf("uninstall lost the other event's copy: %v, %v", result.Action, err)
		}
	})

	_, _, err = RemoveForeignConfigEntries(request.Format, request.Target.Path, []byte(rewrite),
		[]ForeignSelector{{Container: request.Desired[0].Container, Kind: adapter.ConfigElement, Raw: []byte(pre + guard)}},
		[]string{request.Target.Previous.Entries[0].ManagedHash, request.Target.Previous.Entries[1].ManagedHash})
	if err == nil || !strings.Contains(err.Error(), "refuse to remove ACR-managed") {
		t.Fatalf("foreign removal of reformatted guard = %v", err)
	}
}

func TestUninstallRefusesUnsupportedHookLayout(t *testing.T) {
	entry := managedTOMLHook()
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	previous := configTarget("config.toml", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	for _, moved := range []string{
		"hooks = { SessionStart = [" + string(entry.EncodedValue) + "] }\n",
		"[[hooks.SessionStart]]\nhooks = [{type='command', command='echo ready'}]\n",
		"[[hooks]]\n" + string(initial.Candidate.Content),
	} {
		result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
			Target: adapter.SharedTarget{Path: previous.Path, Previous: &previous, Observed: ptrObserved(previous.Path, []byte(moved))},
			Format: adapter.ConfigTOML,
		})
		if err == nil || !strings.Contains(err.Error(), CodeConfigConflict) || result.Candidate != nil {
			t.Errorf("uninstall accepted an unsupported hook layout: %s, %v", moved, err)
		}
	}
}

// A legacy entry can still match its exact bytes. After a reorder, reconstruct
// only a current writer's spelling, including every field in the digest.
func TestUninstallRejectsUnprovenJSONRewrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, written, observed string }{
		{"extra field", `{"hooks":[{"type":"command","command":"run"}]}`, `{"hooks":[{"command":"run","enabled":true,"type":"command"}]}`},
		{"invalid Unicode", `{"hooks":[{"type":"command","command":"�"}]}`, `{"hooks":[{"command":"\ud800","type":"command"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks", "Stop"}, adapter.ConfigElement, "stop", tc.written)
			initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
			prev := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
			content := bytes.Replace(initial.Candidate.Content, []byte(tc.written), []byte(tc.observed), 1)
			result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
				Format: adapter.ConfigJSON,
				Target: adapter.SharedTarget{Previous: &prev, Path: prev.Path, Observed: ptrObserved(prev.Path, content)},
			})
			if err == nil || !strings.Contains(err.Error(), CodeConfigConflict) || result.Candidate != nil {
				t.Fatalf("uninstall accepted an unproven rewrite: %v, %v", result.Action, err)
			}
		})
	}
}

func TestReorderedLegacyArgsHook(t *testing.T) {
	t.Parallel()
	for _, args := range []string{`[]`, `["--quiet"]`} {
		written := `{"hooks":[{"type":"command","command":"run","args":` + args + `}]}`
		entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks", "Stop"}, adapter.ConfigElement, "stop", written)
		initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
		prev := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
		content := []byte(`{"hooks":{"Stop":[{"hooks":[{"args":` + args + `,"command":"run","type":"command"}]}]},"keep":true}`)
		result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
			Format: adapter.ConfigJSON,
			Target: adapter.SharedTarget{Previous: &prev, Path: prev.Path, Observed: ptrObserved(prev.Path, content)},
		})
		if err != nil || result.Candidate == nil || strings.Contains(string(result.Candidate.Content), `"run"`) {
			t.Errorf("uninstall with args %s: %v, %v", args, result.Action, err)
		}
	}
}

func TestRealizeRefusesSplitHookWithoutLedger(t *testing.T) {
	t.Parallel()
	entry := managedTOMLHook()
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	content := string(initial.Candidate.Content) + "[mcp_servers.docs]\ncommand = \"docs\"\n[[hooks.SessionStart.hooks]]\ntype = \"command\"\ncommand = \"mine\"\n"
	result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
		Format: adapter.ConfigTOML, Desired: []adapter.ConfigEntry{entry},
		Target: adapter.SharedTarget{Path: "config.toml", Observed: ptrObserved("config.toml", []byte(content))},
	})
	if err == nil || !strings.Contains(err.Error(), CodeConfigConflict) || result.Candidate != nil {
		t.Fatalf("realize added a second copy of the split hook: %v, %v", result.Action, err)
	}
}

func TestUninstallRefusesLegacyJSONCopy(t *testing.T) {
	t.Parallel()
	const written = `{"hooks":[{"type":"command","command":"run","args":[]}]}`
	entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks", "Stop"}, adapter.ConfigElement, "stop", written)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	prev := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	content := []byte(`{"hooks":{"Stop":[{"hooks":[{"args":[],"command":"run","type":"command"}]}, {"hooks": [{"type": "command", "command": "run", "args": []}]}]}}`)
	result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
		Format: adapter.ConfigJSON,
		Target: adapter.SharedTarget{Previous: &prev, Path: prev.Path, Observed: ptrObserved(prev.Path, content)},
	})
	if err == nil || !strings.Contains(err.Error(), CodeDuplicateConfigEntry) || result.Candidate != nil {
		t.Fatalf("uninstall claimed the reindented copy: %v, %v", result.Action, err)
	}
}

func TestUninstallConfigCopyUnderAnotherEvent(t *testing.T) {
	t.Parallel()
	const written = `{"hooks":[{"type":"command","command":"run"}]}`
	const reordered = `{"hooks":[{"command":"run","type":"command"}]}`
	entry := testConfigEntry(adapter.ConfigJSON, []string{"hooks", "Stop"}, adapter.ConfigElement, "stop", written)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	prev := configTarget("settings.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	for _, value := range []string{reordered, written} {
		content := []byte(`{"hooks":{"Stop":[` + value + `],"Start":[` + written + `]}}`)
		result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
			Format: adapter.ConfigJSON,
			Target: adapter.SharedTarget{Previous: &prev, Path: prev.Path, Observed: ptrObserved(prev.Path, content)},
		})
		if err != nil || result.Candidate == nil || !bytes.Contains(result.Candidate.Content, []byte(`"Start":[`+written+`]`)) || bytes.Count(result.Candidate.Content, []byte(written)) != 1 {
			t.Fatalf("uninstall should keep only the other event's copy: %v, %v", result.Action, err)
		}
	}
}

func TestReorderedNamedHookField(t *testing.T) {
	t.Parallel()
	entry := testConfigEntry(adapter.ConfigJSON, nil, adapter.ConfigField, "acr__example__start",
		`{"SessionStart":[{"command":"run","timeout":600,"type":"command"}]}`)
	initial := compileMissingConfig(t, adapter.ConfigJSON, entry)
	prev := configTarget("hooks.json", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	content := []byte(`{"acr__example__start":{"SessionStart":[{"type":"command","timeout":600,"command":"run"}]},"mine":{"SessionStart":[{"type":"command","timeout":600,"command":"run"}]}}`)
	result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
		Format: adapter.ConfigJSON, Target: adapter.SharedTarget{Previous: &prev, Path: prev.Path, Observed: ptrObserved(prev.Path, content)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(result.Candidate.Content); got != `{"mine":{"SessionStart":[{"type":"command","timeout":600,"command":"run"}]}}` {
		t.Fatalf("uninstall left %s", got)
	}
}
