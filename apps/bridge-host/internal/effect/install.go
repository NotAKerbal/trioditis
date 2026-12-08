package effect

import (
	"context"
	"fmt"
	"net/http"
	"sync"

	"maunium.net/go/mautrix/bridgev2"
)

// Hook is one fork package's hook: how Install sets it and how the host asks whether it is set.
type Hook struct {
	Package   string
	set       func()
	Installed func() bool
}

// hooks is every fork package that declares SetEffectGate in the modules the bridge host links.
// The census (census_test.go) fails unless every such package is here, set with its adapter and
// never nil. A fork's hook changes only with its patch, and its adapter then stops compiling,
// so there is no ABI to version.
var hooks = []Hook{
	{
		Package:   "maunium.net/go/mautrix/bridgev2",
		set:       func() { bridgev2.SetEffectGate(bridgev2Gate{}) },
		Installed: bridgev2.EffectGateInstalled,
	},
}

var installOnce sync.Once

// Install sets every fork's hook to an adapter over the process's gate and opens this
// package's own entry points (Check, Dial, Transport). The host calls it from
// internal/connector, where it sets mautrix's other hooks, before any network client is made;
// a second call does nothing (a hook can be set only once).
func Install() {
	installOnce.Do(func() {
		for _, h := range hooks {
			h.set()
		}
		installed.Store(true)
	})
}

// Verify asks every hook whether its gate is installed; the host exits before loading a
// connector if one says no.
func Verify() error { return verify(hooks) }

// VerifyHooks is Verify over a given list (the host's start check, which a test gives a hook
// left out of Install).
func VerifyHooks(list []Hook) error { return verify(list) }

func verify(list []Hook) error {
	if !installed.Load() {
		return fmt.Errorf("effect: the gate isn't installed")
	}
	for _, h := range list {
		if !h.Installed() {
			return fmt.Errorf("effect: %s has no effect gate installed", h.Package)
		}
	}
	return nil
}

// Hooks lists the hook packages (the census and the host's start check).
func Hooks() []Hook { return append([]Hook(nil), hooks...) }

// bridgev2Gate is bridgev2's adapter: its site, at and leases are the fork's own types, mapped
// onto the gate's.
type bridgev2Gate struct{}

func bridgev2Site(s bridgev2.EffectSite) Site {
	// The fork's classes are the gate's, in the same order; anything else is invalid and
	// refused.
	return Site{name: s.Name(), class: Class(s.Class())}
}

func (bridgev2Gate) Check(ctx context.Context, site bridgev2.EffectSite, at bridgev2.EffectAt) (context.Context, bridgev2.EffectLease, error) {
	ctx, lease, err := process.Check(ctx, bridgev2Site(site), At(at))
	if err != nil {
		return ctx, nil, err
	}
	return ctx, lease, nil
}

func (bridgev2Gate) Dial(ctx context.Context, site bridgev2.EffectSite, at bridgev2.EffectAt) (context.Context, bridgev2.EffectDialLease, error) {
	ctx, lease, err := process.Dial(ctx, bridgev2Site(site), At(at))
	if err != nil {
		return ctx, nil, err
	}
	return ctx, lease, nil
}

func (bridgev2Gate) Transport(table string, base http.RoundTripper) http.RoundTripper {
	return process.Transport(table, base)
}
