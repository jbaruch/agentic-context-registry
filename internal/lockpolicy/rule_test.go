package lockpolicy

import (
	"strings"
	"testing"
)

const (
	ignoreBlock = "# BEGIN ACR LOCK POLICY\n/registry.lock\n# END ACR LOCK POLICY\n"
	commitBlock = "# BEGIN ACR LOCK POLICY\n!/registry.lock\n# END ACR LOCK POLICY\n"
)

func TestRewriteStatesTheDecisionAndKeepsOtherBytes(t *testing.T) {
	for _, test := range []struct {
		name   string
		before string
		ignore bool
		want   string
	}{
		{name: "absent file, ignore", before: "", ignore: true, want: ignoreBlock},
		{name: "absent file, commit", before: "", ignore: false, want: commitBlock},
		{name: "appended after user rules", before: "/.acr-applied.json\nnotes/\n", ignore: true, want: "/.acr-applied.json\nnotes/\n" + ignoreBlock},
		{name: "unterminated last line", before: "notes/", ignore: false, want: "notes/\n" + commitBlock},
		{name: "replaced where it stands", before: "first\r\n" + commitBlock + "!/registry.lock\nlast", ignore: true, want: "first\r\n" + ignoreBlock + "!/registry.lock\nlast"},
		{name: "CRLF block", before: strings.ReplaceAll(ignoreBlock, "\n", "\r\n") + "last\r\n", ignore: false, want: commitBlock + "last\r\n"},
		{name: "edited block body", before: "# BEGIN ACR LOCK POLICY\nanything\n# END ACR LOCK POLICY\n", ignore: true, want: ignoreBlock},
		{name: "already ignore", before: "a\n" + ignoreBlock + "b\n", ignore: true, want: "a\n" + ignoreBlock + "b\n"},
		{name: "already commit", before: commitBlock, ignore: false, want: commitBlock},
		{name: "user rule for the same path stays", before: "/registry.lock\n", ignore: false, want: "/registry.lock\n" + commitBlock},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := Rewrite([]byte(test.before), test.ignore)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != test.want {
				t.Fatalf("Rewrite = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRewriteRefusesMarkersThatAreNotOneBlock(t *testing.T) {
	for name, before := range map[string]string{
		"begin without end": "# BEGIN ACR LOCK POLICY\n/registry.lock\n",
		"end without begin": "/registry.lock\n# END ACR LOCK POLICY\n",
		"end before begin":  "# END ACR LOCK POLICY\n# BEGIN ACR LOCK POLICY\n",
		"two blocks":        ignoreBlock + commitBlock,
		"nested begin":      "# BEGIN ACR LOCK POLICY\n# BEGIN ACR LOCK POLICY\n# END ACR LOCK POLICY\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Rewrite([]byte(before), true)
			if err == nil {
				t.Fatalf("Rewrite = %q, want a refusal", got)
			}
			if !strings.Contains(err.Error(), IgnorePath) || !strings.Contains(err.Error(), "acr init") {
				t.Fatalf("error = %v, want the file and the retry command", err)
			}
		})
	}
}
