package dependency

import (
	"context"
)

type fakeHoldPolicy struct {
	calls    int
	decision HoldDecision
	err      error
}

func (policy *fakeHoldPolicy) Resolve(_ context.Context, _ Declaration, _ *LockedDependency, _ Release) (HoldDecision, error) {
	policy.calls++
	return policy.decision, policy.err
}
