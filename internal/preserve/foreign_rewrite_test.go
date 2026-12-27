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
	const guard = "  matcher = 'Bash'\n\n  [[hooks.PreToolUse.hooks]]\n    command = '''printf '%s}' ready'''\n    type = 'command'\n    timeout = 600\n"
	const ready = "hooks = [{command='echo ready', type='command'}]\n"
	request := adapter.ConfigCompileRequest{
		Target: adapter.SharedTarget{Path: ".codex/config.toml", Observed: ptrObserved(".codex/config.toml", []byte(pre+foreign+start+foreign))},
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

	for _, tc := range []struct{ old, replacement, hint string }{
		{"600", "601", "hooks.PreToolUse[0].hooks[0].timeout differs"},
		{"matcher = 'Bash'", "Matcher = 'Bash'", "no current element at hooks.PreToolUse"},
		{"type = 'command'", "enabled = true\n    type = 'command'", "hooks.PreToolUse[0].hooks[0].enabled is additional"},
		{"type = 'command'", "type = 'command' # keep", "comment"},
		{"timeout = 600", "timeout = 600\n[other]\n[hooks.PreToolUse.hooks.extra]\nkeep = true", "continues outside the entry span at hooks.PreToolUse.hooks.extra"},
	} {
		t.Run(tc.hint, func(t *testing.T) {
			changed := request
			changed.Target.Observed = ptrObserved(request.Target.Path, []byte(strings.Replace(rewrite, tc.old, tc.replacement, 1)))
			_, err := NewCompiler().CompileConfig(t.Context(), changed)
			if err == nil || !strings.Contains(err.Error(), "hook-guard") || !strings.Contains(err.Error(), tc.hint) {
				t.Fatalf("expected conflict identifying %s on hook-guard, got %v", tc.hint, err)
			}
			// The foreign dispatcher has no matcher, so it is not the guard.
			if strings.Contains(err.Error(), "PreToolUse[1]") {
				t.Fatalf("conflict compared the guard with a neighbour: %v", err)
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
		if err == nil || !strings.Contains(err.Error(), "no current entry matches recorded hash") {
			t.Fatalf("upgrade over edited entry = %v", err)
		}
	})

	t.Run("ambiguous after rewrite", func(t *testing.T) {
		duplicate := request
		duplicate.Target.Observed = ptrObserved(request.Target.Path, []byte(rewrite+pre+guard))
		_, err := NewCompiler().CompileConfig(t.Context(), duplicate)
		if err == nil || !strings.Contains(err.Error(), CodeDuplicateConfigEntry) || !strings.Contains(err.Error(), "hook-guard") {
			t.Fatalf("duplicate guard conflict = %v", err)
		}
	})

	t.Run("uninstall from inline event array", func(t *testing.T) {
		remove := request
		remove.Desired = nil
		const userHook = "{hooks=[{type='command',command='tessl-dispatcher'}]}"
		const inline = "[hooks]\nPreToolUse=[" + userHook + ", {matcher='Bash',hooks=[{timeout=600,command='''printf '%s}' ready''',type='command'}]}]\nSessionStart=[{hooks=[{command='echo ready',type='command'}]}]\n"
		remove.Target.Observed = ptrObserved(request.Target.Path, []byte(inline))
		result, err := NewCompiler().CompileConfig(t.Context(), remove)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(result.Candidate.Content); got != "[hooks]\nPreToolUse=["+userHook+"]\nSessionStart=[]\n" {
			t.Fatalf("uninstall from rewritten inline arrays left %s", got)
		}
	})

	_, _, err = RemoveForeignConfigEntries(request.Format, request.Target.Path, []byte(rewrite),
		[]ForeignSelector{{Container: request.Desired[0].Container, Kind: adapter.ConfigElement, Raw: []byte(pre + guard)}},
		[]string{request.Target.Previous.Entries[0].ManagedHash, request.Target.Previous.Entries[1].ManagedHash})
	if err == nil || !strings.Contains(err.Error(), "refuse to remove ACR-managed") {
		t.Fatalf("foreign removal of reformatted guard = %v", err)
	}
}

func TestUninstallRefusesHookUnderArrayParent(t *testing.T) {
	entry := managedTOMLHook()
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	previous := configTarget("config.toml", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	for _, moved := range []string{
		"[[hooks]]\nSessionStart = [" + string(entry.EncodedValue) + "]\n",
		"[[hooks]]\n" + string(initial.Candidate.Content),
	} {
		result, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
			Target: adapter.SharedTarget{Path: previous.Path, Previous: &previous, Observed: ptrObserved(previous.Path, []byte(moved))},
			Format: adapter.ConfigTOML,
		})
		if err == nil || !strings.Contains(err.Error(), CodeConfigConflict) || result.Candidate != nil {
			t.Errorf("uninstall accepted a moved hook under an array: %s, %v", moved, err)
		}
	}
}

func TestForeignRemovalRefusesContinuation(t *testing.T) {
	const header = "[[hooks.SessionStart]]\n[[hooks.SessionStart.hooks]]\ntype = 'command'\n"
	const user = header + "command = 'user'\n"
	const foreign = header + "command = 'tessl hook run'\n"
	const descendant = "[other]\n[hooks.SessionStart.hooks.extra]\nkeep = true\n"
	selector := ForeignSelector{Container: []string{"hooks", "SessionStart"}, Kind: adapter.ConfigElement, Raw: []byte(foreign)}
	got, removed, err := RemoveForeignConfigEntries(adapter.ConfigTOML, "config.toml", []byte(user+foreign+descendant), []ForeignSelector{selector}, nil)
	if err == nil || !strings.Contains(err.Error(), "hooks.SessionStart.hooks.extra") || got != nil || len(removed) != 0 {
		t.Fatalf("removing the dispatcher would attach its descendant to the user hook: %s, %v", got, err)
	}
}

func TestInlineDispatcherRemovalPreservesArrayComments(t *testing.T) {
	const user = "{hooks=[{type='command',command='echo keep'}]}"
	const dispatcher = "{hooks=[{type='command',command='tessl hook run'}]}"
	const other = "{hooks=[{type='command',command='tessl hook run --event=Stop'}]}"
	for _, tc := range []struct {
		name, members, want string
		remove              []string
	}{
		{"after user", user + ", # keep this note\n " + dispatcher, user + " # keep this note\n ", []string{dispatcher}},
		{"before delimiter", dispatcher + " # keep, including comma\r\n, " + user, " # keep, including comma\r\n " + user, []string{dispatcher}},
		{"adjacent removals", dispatcher + ", # between\n " + other + ", # trailing\n", " # between\n  # trailing\n", []string{dispatcher, other}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prefix = "hooks = { Stop = ["
			const suffix = "] }\n"
			var selectors []ForeignSelector
			for _, raw := range tc.remove {
				selectors = append(selectors, ForeignSelector{Container: []string{"hooks", "Stop"}, Kind: adapter.ConfigElement, Raw: []byte(raw)})
			}
			got, _, err := RemoveForeignConfigEntries(adapter.ConfigTOML, "config.toml", []byte(prefix+tc.members+suffix), selectors, nil)
			if err != nil || string(got) != prefix+tc.want+suffix {
				t.Fatalf("expected only dispatchers and delimiters removed, got %q, %v", got, err)
			}
		})
	}
}

func TestInlineHooksTableRewrite(t *testing.T) {
	entry := managedTOMLHook()
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	previous := configTarget("config.toml", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	const prefix = "hooks = { Stop = [], 'SessionStart' = [{hooks=[{command='user',type='command'}]}"
	const managed = "{hooks=[{command='echo ready',type='command'}]}"
	const suffix = "], state = {enabled=true} } # keep\n"
	const observed = prefix + ", " + managed + suffix
	request := adapter.ConfigCompileRequest{
		Target:  adapter.SharedTarget{Path: previous.Path, Previous: &previous, Observed: ptrObserved(previous.Path, []byte(observed))},
		Format:  adapter.ConfigTOML,
		Desired: []adapter.ConfigEntry{entry},
	}
	result, err := NewCompiler().CompileConfig(t.Context(), request)
	if err != nil || string(result.Candidate.Content) != observed || result.Managed[0].ManagedHash != initial.Managed[0].ManagedHash {
		t.Fatalf("inline hook should retain its layout and ledger hash: %#v, %v", result, err)
	}
	request.Desired[0].EncodedValue = bytes.Replace(entry.EncodedValue, []byte("ready"), []byte("updated"), 1)
	result, err = NewCompiler().CompileConfig(t.Context(), request)
	if err != nil || string(result.Candidate.Content) != prefix+", "+string(request.Desired[0].EncodedValue)+suffix {
		t.Fatalf("inline upgrade should replace just the managed element: %#v, %v", result, err)
	}
	request.Desired = nil
	result, err = NewCompiler().CompileConfig(t.Context(), request)
	if err != nil || string(result.Candidate.Content) != prefix+suffix {
		t.Fatalf("inline uninstall should preserve the other fields and handler: %#v, %v", result, err)
	}
}

func TestChangedMatcherDoesNotImplicateNeighbour(t *testing.T) {
	entry := testConfigEntry(adapter.ConfigTOML, []string{"hooks", "PreToolUse"}, adapter.ConfigElement, "guard",
		`{ matcher = "Bash", hooks = [{type="command", command="guard"}] }`)
	entry.Representation = adapter.ConfigEntryTOMLHookTables
	initial := compileMissingConfig(t, adapter.ConfigTOML, entry)
	previous := configTarget("config.toml", initial.Candidate.Content, realize.OwnershipShared, initial.Managed)
	neighbour := strings.Replace(string(initial.Candidate.Content), "guard", "foreign", 1)
	edited := strings.Replace(string(initial.Candidate.Content), "Bash", "Read", 1)
	_, err := NewCompiler().CompileConfig(t.Context(), adapter.ConfigCompileRequest{
		Target:  adapter.SharedTarget{Path: previous.Path, Previous: &previous, Observed: ptrObserved(previous.Path, []byte(neighbour+edited))},
		Format:  adapter.ConfigTOML,
		Desired: []adapter.ConfigEntry{entry},
	})
	if err == nil || !strings.Contains(err.Error(), "hooks.PreToolUse") || !strings.Contains(err.Error(), `matcher "Bash"`) || strings.Contains(err.Error(), "PreToolUse[") {
		t.Fatalf("want an event and expected matcher without blaming a handler, got %v", err)
	}
}
