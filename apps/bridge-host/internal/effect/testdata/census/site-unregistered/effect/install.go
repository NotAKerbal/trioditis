package effect

import (
	"context"

	"census.invalid/fx/fork"
)

type forkGate struct{}

func (forkGate) Check(ctx context.Context, site fork.EffectSite) (context.Context, error) {
	return ctx, nil
}

// Install sets every fork's hook.
func Install() { fork.SetEffectGate(forkGate{}) }
