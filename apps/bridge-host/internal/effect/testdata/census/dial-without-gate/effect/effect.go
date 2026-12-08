// Package effect is a census fixture's stand-in for the gate.
package effect

import (
	"context"
	"net/http"
)

type Class uint8

const (
	ClassRead Class = iota + 1
	ClassAmbient
	ClassAct
	ClassLogin
	ClassInstall
	ClassCleanup
	ClassRedelivery
)

type Site struct {
	name  string
	class Class
}

func Declare(name string, class Class) Site { return Site{name: name, class: class} }

type At struct{ Writer, Role string }

type Lease struct{}

func (*Lease) End() {}

func Check(ctx context.Context, site Site, at At) (context.Context, *Lease, error) {
	return ctx, &Lease{}, nil
}

func Dial(ctx context.Context, site Site, at At) (context.Context, *Lease, error) {
	return ctx, &Lease{}, nil
}

func Transport(table string, base http.RoundTripper) http.RoundTripper { return base }
