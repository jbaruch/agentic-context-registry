package preserve

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/pelletier/go-toml/v2"
)

// A managed native hook, as the Codex adapter realizes one.
func managedTOMLHook() adapter.ConfigEntry {
	entry := testConfigEntry(adapter.ConfigTOML, []string{"hooks", "SessionStart"}, adapter.ConfigElement, "owner-key", `{ hooks = [{ type = "command", command = "echo ready" }] }`)
	entry.Representation = adapter.ConfigEntryTOMLHookTables
	return entry
}

func compileObservedTOML(content []byte) (adapter.SharedCompilation, error) {
	return NewCompiler().CompileConfig(context.Background(), adapter.ConfigCompileRequest{
		Target:  adapter.SharedTarget{Path: "config.toml", Observed: ptrObserved("config.toml", content)},
		Format:  adapter.ConfigTOML,
		Desired: []adapter.ConfigEntry{managedTOMLHook()},
	})
}

// Issue #167: valid foreign TOML that Tessl and Codex write into .codex/config.toml.
func TestTOMLPreservesValidForeignArrayTablesAndTablesAfterNativeHooks(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"repeated-array-of-tables":  "[[t.\"p/q\"]]\nx = 1\n\n[[t.\"p/q\"]]\nx = 2\n",
		"nested-arrays-per-element": "[[t.p]]\nx = 1\n[[t.p.h]]\ny = 1\n\n[[t.p]]\nx = 2\n[[t.p.h]]\ny = 2\n",
		"subtable-per-element":      "[[t]]\nx = 1\n[t.sub]\ny = 1\n\n[[t]]\nx = 2\n[t.sub]\ny = 2\n",
		"tables-after-leading-native-hook-group": "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"x\"\n\n" +
			"[hooks.state.\"/p/.codex/config.toml:stop:0:0\"]\nenabled = true\n\n" +
			"[hooks.state.\"/p/.codex/config.toml:stop:1:0\"]\nenabled = true\n",
		"tessl-and-codex-trust-state-together": "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"x\"\n\n" +
			"[hooks.state.\"a\"]\nenabled = true\ntrusted_hash = \"sha256:1\"\n\n[hooks.state.\"b\"]\nenabled = true\ntrusted_hash = \"sha256:2\"\n\n" +
			"[[tessl.native.\"jbaruch/coding-policy\"]]\nevent = \"Stop\"\n[[tessl.native.\"jbaruch/coding-policy\".hookEntry.hooks]]\ncommand = \"a\"\n\n" +
			"[[tessl.native.\"jbaruch/coding-policy\"]]\nevent = \"SessionEnd\"\n[[tessl.native.\"jbaruch/coding-policy\".hookEntry.hooks]]\ncommand = \"b\"\n",
		"user-hook-with-timeout":                  "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"user-command\"\ntimeout = 30\n",
		"empty-last-handler-before-foreign-table": "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"x\"\n[[hooks.Stop.hooks]]\n[tools]\nweb_search = true\n",
		"bare-group-header-before-foreign-table":  "[[hooks.Stop]]\n[tools]\nweb_search = true\n",
		// A4: hook-group body with a multiline array-of-arrays; continuation lines
		// start with '[', which the old line-based scanner mistook for a table header.
		"hook-group-multiline-array-of-arrays": "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"x\"\npairs = [\n  [1, 2],\n  [3, 4],\n]\n",
		// A4: 1-D multiline array whose first continuation line starts with '['.
		"hook-group-multiline-1d-array-bracket-start": "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"x\"\nflags = [\n  \"--config\",\n  \"--run\",\n]\n",
		// A4: multiline array containing ']' and '#' inside a string value.
		"hook-group-multiline-array-special-chars-in-string": "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"x\"\nargs = [\n  \"a]b\",\n  \"c#notacomment\",\n]\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			compiled, err := compileObservedTOML([]byte(content))
			if err != nil {
				t.Fatalf("valid foreign TOML refused: %v", err)
			}
			if got := compiled.Candidate.Content; !bytes.Contains(got, []byte(content)) ||
				!bytes.Contains(got, []byte("command = \"echo ready\"")) {
				t.Fatalf("foreign TOML not preserved beside the managed hook:\n%s", got)
			}
		})
	}
}

func TestTOMLNativeHookGroupTrailingCommentPreservedOnRemoval(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		content string
		comment string
	}{
		{
			name:    "LF empty-handler trailing comment",
			content: "[[hooks.Stop]]\n[[hooks.Stop.hooks]] # trailing comment\n",
			comment: "# trailing comment",
		},
		{
			name:    "CRLF empty-handler trailing comment",
			content: "[[hooks.Stop]]\r\n[[hooks.Stop.hooks]] # trailing comment\r\n",
			comment: "# trailing comment",
		},
		{
			// Populated handler before the empty last handler: key/value pairs
			// extend current.end past the first nested header, so the second
			// (empty) header is still the last span boundary.
			name: "LF populated-then-empty with comment",
			content: "[[hooks.Stop]]\n" +
				"[[hooks.Stop.hooks]]\n" +
				"type = \"command\"\n" +
				"command = \"x\"\n" +
				"[[hooks.Stop.hooks]] # end comment\n",
			comment: "# end comment",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			content := []byte(tc.content)
			groups, err := scanNativeTOMLHookGroups("config.toml", content)
			if err != nil {
				t.Fatalf("scanNativeTOMLHookGroups error: %v", err)
			}
			if len(groups) != 1 {
				t.Fatalf("got %d groups, want 1", len(groups))
			}
			group := groups[0]
			// The group span must NOT include the trailing comment.
			span := content[group.start:group.end]
			if bytes.Contains(span, []byte(tc.comment)) {
				t.Errorf("group span includes trailing comment %q; span =\n%q", tc.comment, span)
			}
			// A removal edit [group.start, group.end) must leave the comment intact.
			remaining, err := applyConfigEdits(content, []configEdit{{start: group.start, end: group.end}})
			if err != nil {
				t.Fatalf("applyConfigEdits error: %v", err)
			}
			if !bytes.Contains(remaining, []byte(tc.comment)) {
				t.Errorf("trailing comment %q removed by edit; remaining =\n%q", tc.comment, remaining)
			}
			if bytes.Contains(remaining, []byte("[[hooks.Stop.hooks]]")) {
				t.Errorf("hook sub-table still present after removal; remaining =\n%q", remaining)
			}
			if bytes.Contains(remaining, []byte("[[hooks.Stop]]")) {
				t.Errorf("hook group header still present after removal; remaining =\n%q", remaining)
			}
		})
	}
}

func TestTOMLStillRefusesDuplicatesAroundArraysOfTables(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"nested-inline-table-duplicate-key": "items = [{ a = 1, a = 2 }]\n",
		"qualified-key-twice-by-syntax":     "a.b = 1\n[a]\nb = 2\n",
		"scalar-used-as-table-prefix":       "a = 1\na.b = 2\n",
		"key-twice-in-one-element":          "[[t]]\nx = 1\nx = 2\n",
		"plain-table-twice":                 "[t]\nk = 1\n[t]\nj = 1\n",
		"table-then-array":                  "[t]\nk = 1\n[[t]]\nk = 2\n",
		"array-then-table":                  "[[t]]\nk = 1\n[t]\nk = 2\n",
		"key-shadows-array":                 "[[t.p]]\nx = 1\n[t]\np = 1\n",
		"array-shadows-key":                 "[t]\np = 1\n[[t.p]]\nx = 1\n",
		"subtable-twice-in-an-element":      "[[t]]\n[t.sub]\ny = 1\n[t.sub]\ny = 2\n",
		"table-twice-after-native-hook-group": "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"x\"\n\n" +
			"[a]\nk = 1\n[a]\nj = 2\n",
		// A4: duplicate detection must still fire after a hook group whose body
		// contains a multiline array (guards against loosening duplicate detection).
		"table-twice-after-hook-group-with-multiline-array": "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"x\"\npairs = [\n  [1, 2],\n  [3, 4],\n]\n\n" +
			"[a]\nk = 1\n[a]\nj = 2\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := compileObservedTOML([]byte(content)); err == nil || !strings.Contains(err.Error(), CodeDuplicateConfigEntry) {
				t.Fatalf("duplicate TOML error = %v", err)
			}
		})
	}
}

// Issue #475: an empty inline array under [hooks] means "no hooks" for that
// event, so the managed [[hooks.E]] group may take its place.
func TestTOMLEmptyHookArrayYieldsToManagedGroup(t *testing.T) {
	t.Parallel()

	content := "[hooks]\nSessionStart = []\nUserPromptSubmit = []\n\n[[hooks.SessionEnd]]\n[[hooks.SessionEnd.hooks]]\ntype = \"command\"\ncommand = \"x\"\n"
	compiled, err := compileObservedTOML([]byte(content))
	if err != nil {
		t.Fatalf("empty hook array refused: %v", err)
	}
	got := compiled.Candidate.Content
	for _, want := range []string{"UserPromptSubmit = []\n", "[[hooks.SessionEnd]]\n[[hooks.SessionEnd.hooks]]\ntype = \"command\"\ncommand = \"x\"\n", "[[hooks.SessionStart]]", "command = \"echo ready\""} {
		if !bytes.Contains(got, []byte(want)) {
			t.Fatalf("candidate lacks %q:\n%s", want, got)
		}
	}
	if bytes.Contains(got, []byte("SessionStart = []")) {
		t.Fatalf("empty array left beside the managed group:\n%s", got)
	}
	var decoded map[string]any
	if err := toml.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("candidate is invalid TOML: %v\n%s", err, got)
	}

	// Non-empty inline arrays still refuse.
	if _, err := compileObservedTOML([]byte("[hooks]\nSessionStart = [{ hooks = [] }]\n")); err == nil {
		t.Fatal("non-empty inline hook array accepted")
	}
}
