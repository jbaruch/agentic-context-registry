package agentexec

import "testing"

func TestSplitProviderLimit(t *testing.T) {
	for _, parts := range [][2]string{{"Your API project has reached its sp", "end limit."}, {"You’ve hit your team’s API rat", "e limit."}} {
		var stderr Stderr
		for _, part := range parts {
			stderr.Write([]byte(part))
		}
		if stderr.Failure != "quota exhausted" {
			t.Errorf("split %q: got %q", parts, stderr.Failure)
		}
	}
}
