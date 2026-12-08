//go:build fixture

package main

import (
	"context"
	"errors"
	"strconv"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
)

// bridge-trust fixture unbind|restore <userId> | pin-epoch|kv <userId> <delta>: the check stack's
// moves of a binding under a stalled effect (-tags fixture only; internal/trust/fixture.go).
func init() {
	fixtureCommand = func(ctx context.Context, store *trust.Store, args []string) error {
		switch {
		case len(args) == 2 && args[0] == "unbind":
			return store.FixtureUnbind(ctx, args[1])
		case len(args) == 2 && args[0] == "restore":
			return store.FixtureRestore(ctx, args[1])
		case len(args) == 3 && (args[0] == "pin-epoch" || args[0] == "kv"):
			delta, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				return errors.New("the delta is a number")
			}
			if args[0] == "kv" {
				return store.FixtureKV(ctx, args[1], delta)
			}
			return store.FixturePinEpoch(ctx, args[1], delta)
		}
		return errors.New("usage: bridge-trust fixture unbind|restore <userId> | pin-epoch|kv <userId> <delta>")
	}
}
