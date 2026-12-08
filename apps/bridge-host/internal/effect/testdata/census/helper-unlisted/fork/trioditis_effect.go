// Package fork is a census fixture's vendored library with its own hook.
package fork

import (
	"context"
	"errors"
)

type EffectClass uint8

const EffectRead EffectClass = 1

type EffectSite struct {
	name  string
	class EffectClass
}

func DeclareEffectSite(name string, class EffectClass) EffectSite {
	return EffectSite{name: name, class: class}
}

func (s EffectSite) Name() string { return s.name }

type EffectGate interface {
	Check(ctx context.Context, site EffectSite) (context.Context, error)
}

var gate EffectGate

func SetEffectGate(g EffectGate) { gate = g }

func EffectGateInstalled() bool { return gate != nil }

var ErrEffectGateMissing = errors.New("fork: no gate")

func effectCheck(ctx context.Context, site EffectSite) (context.Context, error) {
	if gate == nil {
		return ctx, ErrEffectGateMissing
	}
	return gate.Check(ctx, site)
}
