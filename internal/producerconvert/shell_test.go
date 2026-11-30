package producerconvert

import (
	"strings"
	"testing"
)

// The fixtures are source strings provided directly to the converter.
func TestStaticShellSourceProof(t *testing.T) {
	const url = "https://github.com/example/orbit/blob/main/.tessl-plugin/plugin.json"
	const unsupported = "Tessl plugin lint is not a proven standalone validation of the selected repository-root package"
	for _, tc := range []struct {
		name, source, reason string
	}{
		{"lexical comment after a command", ":\n# Previously used tessl.json\n", ""},
		{"lexical comment in a literal body", "sh -c '# Previous config: tessl.json\nprintf %s sample'\n", ""},
		{"escaped literal in a print argument", "printf '%s' \"\\$(tessl plugin lint .)\"\n", ""},
		{"nested print data", "printf '%s' \"$(printf '%s' 'tessl label')\"\n", ""},
		{"fixed shell name and first argument", "sh -c 'printf \"%s\" \"$0\" \"$1\"' 'tessl label' 'tessl heading'\n", ""},
		{"fixed split string and remaining argument", "env -S 'printf %s' 'tessl label'\n", ""},
		{"standard output path", "printf '%s' 'sample' > tessl\n", ""},
		{"syntax check", "sh -nc 'tessl example'\n", ""},
		{"syntax check proves only the body", "sh -nc ':' 'tessl label'\n", "line 1: " + unresolvedShellContext},
		{"local print function", "printf() { :; }\nprintf '%s' 'tessl label'\n", "line 2: " + unresolvedShellContext},
		{"explicit system print", "printf() { :; }\n/usr/bin/printf '%s' 'tessl label'\n", ""},
		{"local launcher function", "env() { :; }\nenv -u tessl /usr/bin/printf '%s' label\n", "line 2: " + unresolvedShellContext},
		{"local interpreter function", "sh() { :; }\nsh -nc 'tessl label'\n", "line 2: " + unresolvedShellContext},
		{"print utility with changed search path", "PATH=./fixture\nprintf '%s' 'tessl label'\n", "line 2: " + unresolvedShellContext},
		{"unknown script body", "sh -- missing.sh 'tessl label'\n", "line 1: " + unresolvedShellContext},
		{"unproven shell name slot", "sh -c 'printf \"%s\" \"$1\"' 'tessl label' 'sample'\n", "line 1: " + unresolvedShellContext},
		{"invalid numeric utility", "2 >fixture-output 'tessl label'\n", "line 1: " + unresolvedShellContext},
		{"unrecognized split executable", "env -S '\"fixture/tessl example\" fixture'\n", "line 1: " + unresolvedShellContext},
		{"unterminated argument", "printf '%s' 'tessl plugin lint .\n", "line 1: " + unsupported},
		{"literal filename as print data", "printf '%s' 'tessl.json'\n", ""},
		{"empty fixed format", "printf ''\n", ""},
		{"literal command text in a fixed format", "printf 'Example: tessl plugin lint .\\n'\n", ""},
		{"decoded state beside literal command text", "printf 'Example: tessl plugin lint .\nReference: te'ssl.json\n", "line 2: " + statePatterns[0].reason},
		{"state beside literal command text in a split format", "env -S \"printf 'Example: tessl plugin lint . tessl.json'\"\n", "line 1: " + statePatterns[0].reason},
		{"raw metadata beside literal command text", "printf 'Example: tessl plugin lint . .tessl-plugin'-notes\n", "line 1: " + retiredMetadataDependency},
		{"live command beside a fixed format with state", "printf 'Example: tessl plugin lint .\nReference: tessl.json'; tessl plugin lint .\n", "line 2: " + statePatterns[0].reason + "; line 2: " + unsupported},
		{"dispatcher name as ordinary data", ": builtin\nprintf '%s' 'tessl.json'\n", ""},
		{"opaque command with no evidence", "fixture-step\n", ""},
		{"opaque command before lexical comment", "fixture-step\n# Formerly tessl.json\n", ""},
		{"opaque command after proven data", "printf '%s' 'tessl.json'\nfixture-step\n", ""},
		{"opaque command before bare print", "fixture-step\nprintf '%s' 'tessl.json'\n", "line 2: " + statePatterns[0].reason},
		{"opaque command before explicit print", "fixture-step\n/usr/bin/printf '%s' 'tessl.json'\n", "line 2: " + statePatterns[0].reason},
		{"explicit print after literal lookup change", "PATH=./fixture\n/usr/bin/printf '%s' 'tessl.json'\n", ""},
		{"unsupported list before decoded data", ": | :\nprintf '%s' 'te'ssl.json\n", "line 2: " + statePatterns[0].reason},
		{"incomplete redirection before decoded data", ": >\nprintf '%s' 'te'ssl.json\n", "line 2: " + statePatterns[0].reason},
		{"nesting bound before decoded data", strings.Repeat("$(", maxShellDepth+1) + ":" + strings.Repeat(")", maxShellDepth+1) + "\nprintf '%s' 'te'ssl.json\n", "line 2: " + statePatterns[0].reason},
		{"opaque nested effect before print data", "printf '%s' \"$(fixture-step)\" 'tessl.json'\n", "line 1: " + statePatterns[0].reason},
		{"literal print with a proven nested effect", "printf '%s' \"$(printf %s sample)\" 'tessl.json'\n", ""},
		{"opaque command before syntax check", "fixture-step\n/bin/sh -nc 'tessl example'\n", "line 2: " + unresolvedShellContext},
		{"public URL in the proven target slot", "curl '" + url + "'\n", ""},
		{"opaque command before public URL target", "fixture-step\n/usr/bin/curl '" + url + "'\n", "line 2: " + statePatterns[0].reason},
		{"literal provenance as print data", "printf '%s\\n' '" + url + "'\n", ""},
		{"local redirection beside proven print data", "printf '%s' 'tessl.json' > tessl.json\n", "line 1: " + statePatterns[0].reason},
		{"expanded sibling beside proven print data", "printf '%s' '" + url + "' \"$FIXTURE/tessl.json\"\n", "line 1: " + statePatterns[0].reason},
		{"local utility receives the filename", "printf() { :; }\nprintf '%s' 'tessl.json'\n", "line 2: " + statePatterns[0].reason},
		{"filename as an unproven format", "printf 'tessl.json'\n", "line 1: " + statePatterns[0].reason},
		{"runtime-selected operation", "tessl \"$OPERATION\"\n", "line 1: " + unresolvedOperation},
		{"runtime-selected subcommand", "tessl plugin \"$OPERATION\"\n", "line 1: " + unresolvedOperation},
		{"fixed unsupported target", "tessl plugin lint 'fixture/$TARGET'\n", "line 1: " + unsupported},
		{"unresolved target", "tessl plugin lint \"fixture/$TARGET\"\n", "line 1: Tessl plugin lint has an unresolved validation target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, reason := producerInstructions("fixture.sh", fileState{Content: []byte(tc.source), Mode: 0o755}, false, true, false, sourceSpan{})
			if reason != tc.reason || string(data) != tc.source {
				t.Fatalf("reason = %q, want %q; bytes changed = %t", reason, tc.reason, string(data) != tc.source)
			}
		})
	}
}

func TestStaticShellFenceSourceProof(t *testing.T) {
	const code = "printf '%s' 'tessl label'\n"
	for _, tc := range []struct{ name, closing, reason string }{
		{"closed", "```\n", ""},
		{"unclosed", "", "line 4: " + unresolvedShellContext},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := "# Guide\n\n```sh\n" + code + tc.closing
			data, reason := producerInstructions("README.md", fileState{Content: []byte(source)}, false, true, false, sourceSpan{})
			if reason != tc.reason || string(data) != source {
				t.Fatalf("reason = %q, want %q; bytes changed = %t", reason, tc.reason, string(data) != source)
			}
		})
	}
}
