package dependency_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/setuptest"
)

// TestMain hides the developer's installed agents from the acr binaries these
// tests build and run, so realize and check report the same notices on every
// machine. It lives in the external test package because setuptest imports
// setup, which imports dependency.
func TestMain(m *testing.M) {
	restoreMachine, err := setuptest.IsolateMachine()
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate the test machine: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	if err := dependency.RemoveCallerBinary(); err != nil {
		fmt.Fprintf(os.Stderr, "remove the shared acr build: %v\n", err)
		code = 1
	}
	if err := restoreMachine(); err != nil {
		fmt.Fprintf(os.Stderr, "remove the isolated machine: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
