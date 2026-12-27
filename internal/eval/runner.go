package eval

type invocationRole string

const (
	solve invocationRole = "solve"
	judge invocationRole = "judge"
)

// A prepared invocation belongs to one scenario and arm. The pairing loop
// retains its returned evidence alongside that scenario's rubric.
type invocation struct {
	scenarioID string
	role       invocationRole
	dir        string
	prompt     []byte
	// Keys are realized Claude skill names; values are manifest artifact IDs.
	skills map[string]string
}

type invocationResult struct {
	scenarioID    string
	answer        string
	model         string
	activated     []string
	activationErr error
}
