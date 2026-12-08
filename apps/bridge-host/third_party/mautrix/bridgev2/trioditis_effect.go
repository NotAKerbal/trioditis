// Trioditis: the effect gate's hook in this package (ADR 0016 of the v2 repository, phase 3
// slice 3c, gap 22). This module keeps its upstream path, so it can't import the bridge host's
// internal/effect; the host installs an adapter over its one gate here (effect.Install) before
// any network client is made, and exits before loading a connector if EffectGateInstalled says
// no. Every submission point and dial in this package reaches the gate only through the helpers
// below, which fail closed: with no gate set, every check, dial and transport refuses with
// ErrEffectGateMissing and nothing is written or dialled. SetEffectGate panics on a nil gate and
// on a second call, so nothing can remove or replace one. The names are the same in every fork;
// the code isn't shared.

package bridgev2

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
)

// EffectClass is what a site's bytes do (the gate's classes, in the same order).
type EffectClass uint8

const (
	EffectRead EffectClass = iota + 1
	EffectAmbient
	EffectAct
	EffectLogin
	EffectInstall
	EffectCleanup
	EffectRedelivery
)

// EffectSite is a declared submission point. Its fields are unexported: only DeclareEffectSite
// makes one, at package level with constant arguments, and the zero value is refused.
type EffectSite struct {
	name  string
	class EffectClass
}

// DeclareEffectSite makes a site.
func DeclareEffectSite(name string, class EffectClass) EffectSite {
	if name == "" || class < EffectRead || class > EffectRedelivery {
		panic("bridgev2: bad effect site " + name)
	}
	return EffectSite{name: name, class: class}
}

// Name is the site's name in the host's site registry.
func (s EffectSite) Name() string { return s.name }

// Class is the site's declared class.
func (s EffectSite) Class() EffectClass { return s.class }

// EffectAt is the shared writer a site is passed to, and the role of its connection.
type EffectAt struct {
	Writer string
	Role   string
}

// EffectLease covers one gated operation: Give hands it what to close if a fence revokes it,
// End ends it.
type EffectLease interface {
	Give(io.Closer)
	End()
}

// EffectDialLease covers a dial through its handshake; Register ends it and registers the
// connection with the fence in the same step.
type EffectDialLease interface {
	Give(io.Closer)
	Register(io.Closer) error
	End()
}

// EffectGate is the host's gate.
type EffectGate interface {
	Check(ctx context.Context, site EffectSite, at EffectAt) (context.Context, EffectLease, error)
	Dial(ctx context.Context, site EffectSite, at EffectAt) (context.Context, EffectDialLease, error)
	Transport(table string, base http.RoundTripper) http.RoundTripper
}

// ErrEffectGateMissing is a gated path reached with no gate installed.
var ErrEffectGateMissing = errors.New("bridgev2: no effect gate installed")

type effectGateBox struct{ gate EffectGate }

var effectGate atomic.Pointer[effectGateBox]

// SetEffectGate installs the gate, once. It panics on nil and on a second call.
func SetEffectGate(gate EffectGate) {
	if gate == nil {
		panic("bridgev2: SetEffectGate(nil)")
	}
	if !effectGate.CompareAndSwap(nil, &effectGateBox{gate: gate}) {
		panic("bridgev2: SetEffectGate called twice")
	}
}

// EffectGateInstalled says whether the gate is installed.
func EffectGateInstalled() bool { return effectGate.Load() != nil }

func effectCheck(ctx context.Context, site EffectSite, at EffectAt) (context.Context, EffectLease, error) {
	box := effectGate.Load()
	if box == nil {
		return ctx, nil, ErrEffectGateMissing
	}
	return box.gate.Check(ctx, site, at)
}

func effectDial(ctx context.Context, site EffectSite, at EffectAt) (context.Context, EffectDialLease, error) {
	box := effectGate.Load()
	if box == nil {
		return ctx, nil, ErrEffectGateMissing
	}
	return box.gate.Dial(ctx, site, at)
}

// effectTransport gates a transport; built before the gate is installed, it refuses every
// request until then.
func effectTransport(table string, base http.RoundTripper) http.RoundTripper {
	return effectLateTransport{table: table, base: base}
}

type effectLateTransport struct {
	table string
	base  http.RoundTripper
}

func (t effectLateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	box := effectGate.Load()
	if box == nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrEffectGateMissing
	}
	return box.gate.Transport(t.table, t.base).RoundTrip(req)
}
