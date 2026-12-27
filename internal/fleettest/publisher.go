// Package fleettest checks out the same publisher the converted caller runs.
package fleettest

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// Checkout uses the local object store when available. A shallow CI clone
// needs only the exact publisher commit, fetched into the temporary clone.
func Checkout(t *testing.T, pin string) string {
	t.Helper()
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	source, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	git("clone", "--quiet", "--shared", "--no-checkout", source, ".")
	if exec.Command("git", "-C", root, "cat-file", "-e", pin+"^{commit}").Run() != nil {
		git("fetch", "--quiet", "--depth=1", "https://github.com/jbaruch/agentic-context-registry.git", pin)
	}
	git("checkout", "--quiet", "--detach", pin)
	return root
}
