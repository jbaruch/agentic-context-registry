package realizeapp

import (
	"fmt"
	"os"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/setuptest"
)

// Use an empty agent home for default-layout and subprocess tests.
func TestMain(m *testing.M) {
	restoreMachine, err := setuptest.IsolateMachine()
	if err != nil {
		fmt.Fprintf(os.Stderr, "isolate the test machine: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	if err := restoreMachine(); err != nil {
		fmt.Fprintf(os.Stderr, "remove the isolated machine: %v\n", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}
