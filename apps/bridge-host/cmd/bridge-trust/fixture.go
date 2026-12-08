//go:build fixture

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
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
		case len(args) == 5 && args[0] == "plant":
			// plant <userId> <network> <prefix> <n>: a person's n unknown rows (3c-2b).
			n, err := strconv.Atoi(args[4])
			if err != nil || n < 1 || n > 1000 {
				return errors.New("n is 1 to 1000")
			}
			state, err := trust.Read(env("TRUST_FILES_DIR", "/trust"))
			if err != nil {
				return err
			}
			ids, err := store.FixturePlant(ctx, state.Iss, args[1], args[2], args[3], n)
			if err != nil {
				return err
			}
			return json.NewEncoder(os.Stdout).Encode(ids)
		case len(args) == 3 && args[0] == "age":
			seconds, err := strconv.ParseInt(args[2], 10, 64)
			if err != nil {
				return errors.New("the age is a number of seconds")
			}
			return store.FixtureAge(ctx, args[1], seconds)
		}
		return errors.New("usage: bridge-trust fixture unbind|restore <userId> | pin-epoch|kv <userId> <delta> | plant <userId> <network> <prefix> <n> | age <row> <seconds>")
	}
}
