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
		{name: "unterminated last line", before: "notes/", ignore: false, want: "notes/\n" + commitBlock},
		{name: "CRLF block", before: strings.ReplaceAll(ignoreBlock, "\n", "\r\n") + "last\r\n", ignore: false, want: commitBlock + "last\r\n"},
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
		"nested begin":      "# BEGIN ACR LOCK POLICY\n# BEGIN ACR LOCK POLICY\n# END ACR LOCK POLICY\n",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Rewrite([]byte(before), true)
			if err == nil {
				t.Fatalf("Rewrite = %q, want a refusal", got)
			}
			if !strings.Contains(err.Error(), IgnorePath) || !strings.Contains(err.Error(), "remove the stray") {
				t.Fatalf("error = %v, want the file and the marker repair", err)
			}
		})
	}
}
