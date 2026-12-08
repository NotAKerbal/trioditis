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

// ErrLedger is an account whose two stores don't agree (3c-2): the host's ledger row for it
// isn't the account pointer's installed row, or a row is installing for it. It acts for no one.
var ErrLedger = errors.New("effect: the account's ledger rows don't agree")

// Authority is core mode's source of truth: the person's binding, the trust files and the
// fence, uncached. loginID, when not empty, is the account an effect acts for (its network login
// ID): the Authority then also checks, in the same read, that the account's stores agree, and
// answers ErrLedger when they don't.
type Authority interface {
	// commandID is the command the effect runs under, "" for none: an account whose disconnect is
	// under way passes only for that disconnect's own command.
	State(ctx context.Context, userID, loginID, commandID string) (*TrustState, error)
}

// Logins is the provider-state ledger's side of the gate (3c-2): a login's effect is recorded
// before its bytes leave, the row made at its first, and a state-changing step's crossing
// record (its entry, with the identity the connector put on the context, if any) durable when
// Effect returns. A login whose row has settled is refused, so nothing of it leaves again.
type Logins interface {
	Effect(ctx context.Context, p *Permit, site Site, change *Change, identity string) error
	// Material keeps a login's secret cleanup material (a key it made, before the step that
	// registers it leaves) in the host's database, keyed by the login's ledger row.
	Material(ctx context.Context, p *Permit, kind string, secret []byte) error
}

// KeepMaterial keeps a login's secret cleanup material, under the permit ctx carries, before
// the step it is for leaves (3c-2): a fork's patch keeps what upstream deletes after a failed
// write. Outside core mode on a gated network there is no ledger, and nothing is kept.
func KeepMaterial(ctx context.Context, kind string, secret []byte) error {
	cfg := process.config()
	if cfg.Logins == nil {
		return nil
	}
	p := Resolve(ctx)
	if p == nil || p.LoginSession == "" {
		return ErrRefused
	}
	return cfg.Logins.Material(ctx, p, kind, secret)
}

// Cleanups is the ledger's word on a cleanup (3c-2b): Crossed answers nil only while the permit's
// ledger row is crossed into cleanup by the permit's own command, for the permit's person, read
// fresh. A cleanup never reaches the provider without that durable crossing record.
type Cleanups interface {
	Crossed(ctx context.Context, p *Permit) error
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
	// Logins is the ledger's record of login effects (core mode on a gated network).
	Logins Logins
	// Cleanups is the ledger's cleanup crossing records (core mode on a gated network); with none
	// every cleanup is refused.
	Cleanups Cleanups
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
	// the permit was admitted under; the grant's deadline. An account's own session (every
	// class but a login's and an install's, which act for no account yet) is fenced until both
	// its stores agree (3c-2).
	if cfg.Authority != nil {
		if userID == "" {
			return ctx, nil, g.refuse(site, CodeNoAccount, p)
		}
		account := loginID
		if site.class == ClassLogin || site.class == ClassInstall || site.class == ClassCleanup {
			// A login's and an install's act for no account yet; a cleanup's row is one no account
			// holds installed (the targeting rule), so its account's stores aren't its to agree.
			account = ""
		}
		commandID := ""
		if p != nil {
			commandID = p.CommandID
		}
		state, err := cfg.Authority.State(ctx, userID, account, commandID)
		switch {
		case errors.Is(err, ErrLedger):
			return ctx, nil, g.refuse(site, CodeLedger, p)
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
	// A login's effect is the ledger's (3c-2): recorded, and for a state-changing step crossed,
	// durably, before anything leaves; a login whose row has settled is refused.
	logs := p != nil && p.LoginSession != "" && site.class == ClassLogin && cfg.Logins != nil
	// A cleanup's effect passes only under its row's crossing record, made by its own command
	// (3c-2b), read under the lease; with no ledger there is none, and nothing passes.
	cleans := site.class == ClassCleanup
	if cleans && (cfg.Cleanups == nil || p.LedgerRow == "") {
		return ctx, nil, g.refuse(site, CodeLedger, p)
	}
	record := func(ctx context.Context) error {
		if cleans {
			if err := cfg.Cleanups.Crossed(ctx, p); err != nil {
				return &Refusal{Code: CodeLedger, Site: site.name}
			}
		}
		if crosses {
			if err := cfg.Crossings.Cross(ctx, p); err != nil {
				return &Refusal{Code: CodeCrossing, Site: site.name}
			}
		}
		if logs {
			if err := cfg.Logins.Effect(ctx, p, site, entry.Changes, IdentityFrom(ctx)); err != nil {
				return &Refusal{Code: CodeLedger, Site: site.name}
			}
		}
		return nil
	}

	// Under a live lease: join it (every check above ran; no second lease).
	if parent := leaseFrom(ctx); parent != nil {
		if parent.Revoked() {
			return ctx, nil, g.refuse(site, CodeRevoked, p)
		}
		// A cleanup runs on its own lease: it joins only one its own permit took, never a
		// login's or another command's (a revoked one is refused above).
		if cleans && parent.Live() && parent.root().permit != p {
			return ctx, nil, g.refuse(site, CodeLease, p)
		}
		if parent.Live() {
			if !parent.open() {
				return ctx, nil, g.refuse(site, CodeFenced, p)
			}
			if crosses || logs || cleans {
				if err := record(ctx); err != nil {
					if parent.Revoked() {
						return ctx, nil, g.refuse(site, CodeRevoked, p)
					}
					return ctx, nil, g.refuse(site, CodeOf(err), p)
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
	lease.permit = p
	leaseCtx, cancel := context.WithCancel(ctx)
	// A login effect's and an install's lease end at the grant's deadline (3c-2): a state-changing
	// step whose answer never comes is cut off there, and the login settles unknown; an install
	// whose lease has ended writes nothing more. Only the lease's
	// context has it, never the caller's, so a check made after the deadline is still refused for
	// it (expired), not for a trust read that couldn't start.
	if (site.class == ClassLogin || site.class == ClassInstall || site.class == ClassCleanup) && p != nil && p.GrantExp > 0 && cfg.Authority != nil {
		withDeadline, stop := context.WithDeadline(leaseCtx, time.Unix(p.GrantExp, 0))
		revoke := cancel
		leaseCtx, cancel = withDeadline, func() { stop(); revoke() }
	}
	lease.mu.Lock()
	lease.cancel = cancel
	lease.mu.Unlock()
	leaseCtx = context.WithValue(leaseCtx, leaseKey, lease)

	if crosses || logs || cleans {
		if err := record(leaseCtx); err != nil {
			lease.End()
			cancel()
			if lease.Revoked() {
				return ctx, nil, g.refuse(site, CodeRevoked, p)
			}
			return ctx, nil, g.refuse(site, CodeOf(err), p)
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
