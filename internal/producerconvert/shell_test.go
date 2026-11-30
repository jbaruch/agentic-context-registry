package producerconvert

import "testing"

// The fixtures are source strings provided directly to the converter.
func TestStaticShellSourceProof(t *testing.T) {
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
		{"local print function", "printf() { :; }\nprintf '%s' 'tessl label'\n", "line 2: " + unresolvedShellContext},
		{"explicit system print", "printf() { :; }\n/usr/bin/printf '%s' 'tessl label'\n", ""},
		{"local launcher function", "env() { :; }\nenv -u tessl /usr/bin/printf '%s' label\n", "line 2: " + unresolvedShellContext},
		{"local interpreter function", "sh() { :; }\nsh -nc 'tessl label'\n", "line 2: " + unresolvedShellContext},
		{"print utility with changed search path", "PATH=./fixture\nprintf '%s' 'tessl label'\n", "line 2: " + unresolvedShellContext},
		{"unknown script body", "sh -- missing.sh 'tessl label'\n", "line 1: " + unresolvedShellContext},
		{"unproven shell name slot", "sh -c 'printf \"%s\" \"$1\"' 'tessl label' 'sample'\n", "line 1: " + unresolvedShellContext},
		{"invalid numeric utility", "2 >fixture-output 'tessl label'\n", "line 1: " + unresolvedShellContext},
		{"unrecognized split executable", "env -S '\"fixture/tessl example\" fixture'\n", "line 1: " + unresolvedShellContext},
		{"unterminated argument", "printf '%s' 'tessl plugin lint .\n", "line 1: " + operationReason("plugin", "lint", nil)},
		{"state evidence in a print argument", "printf '%s' 'tessl.json'\n", "line 1: " + statePatterns[0].reason},
		{"state evidence in a redirection", "printf '%s' 'sample' > tessl.json\n", "line 1: " + statePatterns[0].reason},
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
