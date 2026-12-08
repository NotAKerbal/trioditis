package effect

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// TrustState is what an effect is checked against, read fresh for every check (the trust
// service's binding, with the fence, and the trust files): never cached.
type TrustState struct {
	Iss, Sub                   string
	Rep, BridgeEpoch, PinEpoch int64
	KV                         int64
	// Fenced is the trust service's fence for this host's network (3d's runner sets it).
	Fenced bool
}

// Errors an Authority answers with.
var (
	ErrUnbound          = errors.New("effect: the person has no binding")
	ErrTrustUnavailable = errors.New("effect: the trust service or files didn't answer")
)

// Authority is core mode's source of truth: the person's binding, the trust files and the
// fence, uncached.
type Authority interface {
	State(ctx context.Context, userID string) (*TrustState, error)
}

// Crossings is the host's durable record of sends that may have crossed (gap 4). Cross runs
// before a send's first effect leaves and returns only once the record is durable; a send whose
// record can't be written (another attempt owns it, or it was settled meanwhile) is refused.
type Crossings interface {
	Cross(ctx context.Context, p *Permit) error
	Crossed(ctx context.Context, userID, sendID, commandID string) (bool, error)
}

// Config is a host's policy. With no Authority the gate is in legacy mode (a host not in core
// mode: dev, tests and the Embedded era, which have no grants): sites, the registry and the fence
// are still enforced, permits and the trust state aren't.
type Config struct {
	Authority Authority
	Crossings Crossings
	// Resolve finds the permit of a context the host didn't make (bridgev2's own handler
	// context for a Matrix event), when it carries none.
	Resolve func(ctx context.Context) *Permit
	// Now is the clock the grant's deadline is compared with.
	Now func() time.Time
	Log zerolog.Logger
}

// Gate is the one effect gate of a process.
type Gate struct {
	Fence *Fence
	cfg   atomic.Pointer[Config]
	// refused counts refusals by code (tests and the host's status).
	refusedLock sync.Mutex
	refused     map[string]int64
}

// NewGate makes a gate in legacy mode with an open fence.
func NewGate() *Gate {
	g := &Gate{Fence: NewFence(), refused: make(map[string]int64)}
	g.cfg.Store(&Config{Log: zerolog.Nop()})
	return g
}

// Configure sets the host's policy. A process has one gate (the hooks point at it); each host
// configures it as it starts.
func (g *Gate) Configure(cfg Config) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	g.cfg.Store(&cfg)
}

func (g *Gate) config() *Config { return g.cfg.Load() }

// Refusals is how many checks were refused, by code.
func (g *Gate) Refusals() map[string]int64 {
	g.refusedLock.Lock()
	defer g.refusedLock.Unlock()
	out := make(map[string]int64, len(g.refused))
	for k, v := range g.refused {
		out[k] = v
	}
	return out
}

func (g *Gate) refuse(site Site, code string, p ...*Permit) error {
	g.refusedLock.Lock()
	g.refused[code]++
	g.refusedLock.Unlock()
	cfg := g.config()
	evt := cfg.Log.Info().Str("site", site.name).Str("code", code)
	// The command it ran under (a signed command's ID, as the verifier logs it), if any.
	if len(p) > 0 && p[0] != nil && p[0].CommandID != "" {
		evt = evt.Str("command_id", p[0].CommandID)
	}
	evt.Msg("Effect refused at the gate")
	return refuse(site, code)
}

func leaseFrom(ctx context.Context) *Lease {
	l, _ := ctx.Value(leaseKey).(*Lease)
	return l
}

// Check is the gate before a write: immediately before bytes leave. It returns a context
// carrying the lease, and the lease, which the caller ends once the write has returned (a
// socket frame's one write; a queued writer's, after dequeuing). Reached under a live lease, it
// joins it.
func (g *Gate) Check(ctx context.Context, site Site, at At) (context.Context, *Lease, error) {
	return g.check(ctx, site, at)
}

// Dial is the gate before a connection that presents the person's credentials is opened (a
// socket's dial and handshake, a provisioning socket, every reconnect). Its context has the
// handshake deadline; its lease is given the raw connection before the handshake and ends by
// Register once the handshake is done, or End if it failed.
func (g *Gate) Dial(ctx context.Context, site Site, at At) (context.Context, *Lease, error) {
	ctx, lease, err := g.check(ctx, site, at)
	if err != nil {
		return ctx, nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, HandshakeLimit)
	lease.Give(cancelCloser(cancel))
	return dialCtx, lease, nil
}

type cancelCloser context.CancelFunc

func (c cancelCloser) Close() error { c(); return nil }

func (g *Gate) check(ctx context.Context, site Site, at At) (context.Context, *Lease, error) {
	entry, ok := registry[site.name]
	if !ok || !site.class.valid() || entry.Class != site.class {
		return ctx, nil, g.refuse(site, CodeSite)
	}
	if at.Writer != "" && !contains(entry.Writers, at.Writer) {
		return ctx, nil, g.refuse(site, CodeSite)
	}
	if at.Role != "" && !contains(entry.Roles, at.Role) {
		return ctx, nil, g.refuse(site, CodeSite)
	}
	if len(entry.Writers) > 0 && at.Writer == "" {
		// A shared writer always says which it is; a call without one isn't through it.
		return ctx, nil, g.refuse(site, CodeSite)
	}
	if len(entry.Roles) > 0 && at.Role == "" {
		// Likewise the connection: a site kept to some roles is refused where none is named
		// (review repair).
		return ctx, nil, g.refuse(site, CodeSite)
	}
	cfg := g.config()

	// Whom it acts for, and under what.
	p := PermitFrom(ctx)
	if p == nil && cfg.Resolve != nil {
		p = cfg.Resolve(ctx)
	}
	var userID, loginID string
	if p != nil {
		userID, loginID = p.UserID, p.Account
	} else if a, ok := AccountFrom(ctx); ok {
		userID, loginID = a.UserID, a.LoginID
	}
	switch {
	case site.class == ClassRedelivery:
		r, ok := ctx.Value(redeliveryKey).(Redelivery)
		if !ok || cfg.Crossings == nil {
			return ctx, nil, g.refuse(site, CodeNotCrossed, p)
		}
		crossed, err := cfg.Crossings.Crossed(ctx, r.UserID, r.SendID, r.CommandID)
		if err != nil || !crossed {
			return ctx, nil, g.refuse(site, CodeNotCrossed, p)
		}
		userID = r.UserID
	case site.class.needsPermit():
		if p == nil {
			return ctx, nil, g.refuse(site, CodeNoPermit, p)
		}
		if !contains(entry.Kinds, p.Kind) {
			return ctx, nil, g.refuse(site, CodeKind, p)
		}
	case userID == "":
		// A read acts for the account's owner, who must be named.
		return ctx, nil, g.refuse(site, CodeNoAccount, p)
	}

	// Core mode: the binding, the trust files and the fence, fresh; the epochs and key version
	// the permit was admitted under; the grant's deadline.
	if cfg.Authority != nil {
		if userID == "" {
			return ctx, nil, g.refuse(site, CodeNoAccount, p)
		}
		state, err := cfg.Authority.State(ctx, userID)
		switch {
		case errors.Is(err, ErrUnbound):
			return ctx, nil, g.refuse(site, CodeUnbound, p)
		case err != nil:
			return ctx, nil, g.refuse(site, CodeTrustUnavailable, p)
		case state.Fenced:
			return ctx, nil, g.refuse(site, CodeFenced, p)
		}
		if site.class.needsPermit() {
			if p.Sub == "" || p.Sub != state.Sub || p.Iss != state.Iss || p.Rep != state.Rep ||
				p.BridgeEpoch != state.BridgeEpoch || p.PinEpoch != state.PinEpoch || p.KV != state.KV {
				return ctx, nil, g.refuse(site, CodeEpoch, p)
			}
			// The grant's exp is exclusive, to the nanosecond, with no skew after it.
			if p.GrantExp <= 0 || !cfg.Now().Before(time.Unix(p.GrantExp, 0)) {
				return ctx, nil, g.refuse(site, CodeExpired, p)
			}
		}
	}

	// A send's first effect writes its crossing record, durable before anything leaves, on
	// every path that lets it through, a joined lease's included (review repair: a send reached
	// beneath a live read or dial lease must cross like any other).
	crosses := p != nil && p.SendID != "" && site.class == ClassAct && cfg.Crossings != nil

	// Under a live lease: join it (every check above ran; no second lease).
	if parent := leaseFrom(ctx); parent != nil {
		if parent.Revoked() {
			return ctx, nil, g.refuse(site, CodeRevoked, p)
		}
		if parent.Live() {
			if !parent.open() {
				return ctx, nil, g.refuse(site, CodeFenced, p)
			}
			if crosses {
				if err := cfg.Crossings.Cross(ctx, p); err != nil {
					if parent.Revoked() {
						return ctx, nil, g.refuse(site, CodeRevoked, p)
					}
					return ctx, nil, g.refuse(site, CodeCrossing, p)
				}
				// Revoked or fenced while the record was written: nothing leaves.
				if parent.Revoked() || !parent.Live() {
					return ctx, nil, g.refuse(site, CodeRevoked, p)
				}
				if !parent.open() {
					return ctx, nil, g.refuse(site, CodeFenced, p)
				}
			}
			return ctx, &Lease{fence: g.Fence, parent: parent, site: site}, nil
		}
	}

	scopes := []string{HostScope}
	if loginID != "" {
		scopes = append(scopes, AccountScope(loginID))
	}
	lease, ok := g.Fence.acquire(scopes, site)
	if !ok {
		return ctx, nil, g.refuse(site, CodeFenced, p)
	}
	leaseCtx, cancel := context.WithCancel(ctx)
	lease.mu.Lock()
	lease.cancel = cancel
	lease.mu.Unlock()
	leaseCtx = context.WithValue(leaseCtx, leaseKey, lease)

	if crosses {
		if err := cfg.Crossings.Cross(leaseCtx, p); err != nil {
			lease.End()
			cancel()
			if lease.Revoked() {
				return ctx, nil, g.refuse(site, CodeRevoked, p)
			}
			return ctx, nil, g.refuse(site, CodeCrossing, p)
		}
	}
	// Revoked while the record was written: nothing leaves.
	if lease.Revoked() {
		lease.End()
		return ctx, nil, g.refuse(site, CodeRevoked, p)
	}
	return leaseCtx, lease, nil
}

// Transport gates an HTTP transport: each request is classed by the table (method, host,
// path) and refused if the table has no line for it; a request's lease lasts to its response
// headers (for an upload, the body too), and a fence that revokes it cancels the request.
func (g *Gate) Transport(table string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &gatedTransport{gate: g, table: table, base: base}
}

type gatedTransport struct {
	gate  *Gate
	table string
	base  http.RoundTripper
}

func (t *gatedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	site, ok := classify(t.table, req)
	if !ok {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, t.gate.refuse(Site{name: t.table + " " + req.Method + " " + req.URL.Path}, CodeSite)
	}
	ctx, lease, err := t.gate.Check(req.Context(), site, At{Writer: t.table})
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	root := lease.root()
	root.mu.Lock()
	cancel := root.cancel
	if lease.parent == nil {
		root.keepCtx = true
	}
	root.mu.Unlock()
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	lease.End()
	if lease.Revoked() || err != nil {
		if resp != nil {
			_ = resp.Body.Close()
		}
		if lease.parent == nil && cancel != nil {
			cancel()
		}
		if err == nil {
			err = ErrRevoked
		}
		return nil, err
	}
	if lease.parent == nil && cancel != nil {
		resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	}
	return resp, nil
}

// cancelOnClose ends a request's context once its body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// The process's gate: every hook's adapter and this package's functions reach it, once Install
// has run. Before that, every check, dial and transport refuses with ErrGateMissing.
var (
	process   = NewGate()
	installed atomic.Bool
)

// Process is the process's gate, for the host to configure and fence.
func Process() *Gate { return process }

func active() *Gate {
	if !installed.Load() {
		return nil
	}
	return process
}

// Resolve is the permit a context carries, or the one the host's resolver finds for it.
func Resolve(ctx context.Context) *Permit {
	if p := PermitFrom(ctx); p != nil {
		return p
	}
	if cfg := process.config(); cfg.Resolve != nil {
		return cfg.Resolve(ctx)
	}
	return nil
}

// Check is the process gate's Check, or ErrGateMissing before Install.
func Check(ctx context.Context, site Site, at At) (context.Context, *Lease, error) {
	g := active()
	if g == nil {
		return ctx, nil, ErrGateMissing
	}
	return g.Check(ctx, site, at)
}

// Dial is the process gate's Dial, or ErrGateMissing before Install.
func Dial(ctx context.Context, site Site, at At) (context.Context, *Lease, error) {
	g := active()
	if g == nil {
		return ctx, nil, ErrGateMissing
	}
	return g.Dial(ctx, site, at)
}

// Transport is the process gate's gated transport. Built before Install, it refuses every
// request until then.
func Transport(table string, base http.RoundTripper) http.RoundTripper {
	return &lateTransport{table: table, base: base}
}

type lateTransport struct {
	table string
	base  http.RoundTripper
}

func (t *lateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	g := active()
	if g == nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrGateMissing
	}
	return g.Transport(t.table, t.base).RoundTrip(req)
}
