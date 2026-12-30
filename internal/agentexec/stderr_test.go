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

func TestCleanDiagnostic(t *testing.T) {
	t.Setenv("CODEX_API_KEY", "FAKE_CONFIGURED_431")
	if SafeIdentifier("FAKE_CONFIGURED_431") || SafeIdentifier("ghp_FAKE_431") {
		t.Fatal("accepted a credential as a model or CLI version")
	}
	if got := CleanDiagnostic("FAKE_CONFIGURED_431 token limit exceeded FAKE_CONFIGURED_431"); got != "[redacted] token limit exceeded [redacted]" {
		t.Fatal(got)
	}
	if got := NativeFailure("cursor", "error", "password: fake\nquota exceeded"); got != ErrAccount {
		t.Fatal(got)
	}
	if got := CleanDiagnostic("backend access token FAKE_VALUE_431"); got != "backend [rest withheld because it may contain a credential]" {
		t.Errorf("access token diagnostic = %q", got)
	}
}
