// Package ledger is a bridge host's side of the provider-state ledger (ADR 0016 of the v2
// repository, phase 3 slice 3c-2): the install module bridgev2's NewLogin calls (ledger.Install's
// three steps, as bridgev2.LoginLedger), the gate's record of login effects (effect.Logins), the
// login's settling when it ends, a disconnect's, and the reconciler that leaves the host's
// database and the trust store agreeing after a crash or a restore.
//
// It is enabled where the gate decides outcomes: core mode on a gated network. Elsewhere an
// install writes no ledger row (as before 3c-2) and nothing here reaches the trust service.
package ledger

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ledgerapi"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/seal"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustclient"
)

// Trust is the trust service's ledger routes (trustclient.Client).
type Trust interface {
	Ledger(ctx context.Context, route string, req trust.LedgerRequest) (*trust.LedgerRow, error)
	LedgerRows(ctx context.Context, network string, states ...string) ([]*trust.LedgerRow, error)
	LedgerRowsFor(ctx context.Context, network, loginID string, states ...string) ([]*trust.LedgerRow, error)
	// LedgerRow and Orders are 3c-2b's: a row read uncached (the targeting rule), and the
	// operator's cleanup orders for the network.
	LedgerRow(ctx context.Context, network, id string) (*trust.LedgerRow, int64, bool, error)
	Orders(ctx context.Context, network string) ([]trust.Order, error)
}

// Config is a host's ledger.
type Config struct {
	// Enabled: core mode on a gated network.
	Enabled bool
	// Network is the host's network (its bridge ID).
	Network   string
	Trust     Trust
	Store     *store.Store
	BridgeKey seal.PublicKey
	// BridgeKeyPair opens a row's kept material for its cleanup (3c-2b).
	BridgeKeyPair *seal.KeyPair
	// Stall holds an install at a named point (the fixture's test seam; nil elsewhere).
	Stall func(ctx context.Context, point string)
	Log   zerolog.Logger
}

// Timings. Variables so tests can shorten them.
var (
	// RetryEvery is how often an install's step 3 (or its abort), and the reconciler, try again
	// once their quick retries are spent: the account stays fenced meanwhile.
	RetryEvery = 30 * time.Second
	// Attempts, FirstBackoff and MaxBackoff are the quick retries of one write: at most 5
	// attempts in all, jittered, from 50 ms doubling to 1 s.
	Attempts     = 5
	FirstBackoff = 50 * time.Millisecond
	MaxBackoff   = time.Second
)

// Ledger is the process's ledger: bridgev2's hook and the gate's Logins point at it, and each
// host configures it as it starts.
type Ledger struct {
	cfg atomic.Pointer[Config]
	st  atomic.Pointer[state]
	wg  sync.WaitGroup
}

// state is what a host's ledger holds in memory, made afresh at each host's start (a process has
// one host; tests start several in a row, and a crash loses all of it).
type state struct {
	locks Locks
	// rows is each login session's row as the trust service last answered (its keys, for the
	// install's key locks).
	rows sync.Map // session → *trust.LedgerRow
	// busy is the rows an install of this host is between its steps for (the reconciler leaves
	// them alone).
	busy sync.Map // row ID → struct{}
	// inflight is the accounts an install of this host holds the lock of (the reconciler leaves
	// their host accounts alone).
	inflight sync.Map // *install token → login ID
	// stale counts disconnects that found their account replaced (ErrStaleDisconnect).
	stale atomic.Int64
	// orders is the operator cleanup orders this host has run or refused (3c-2b): each once.
	orders sync.Map // order ID → struct{}
}

// StaleDisconnects is how many disconnects of this host found their account replaced for another
// person while they waited, and did nothing (tests wait on it).
func (l *Ledger) StaleDisconnects() int64 { return l.state().stale.Load() }

func (l *Ledger) state() *state {
	if s := l.st.Load(); s != nil {
		return s
	}
	l.st.CompareAndSwap(nil, &state{})
	return l.st.Load()
}

var process = &Ledger{}

// Process is the process's ledger.
func Process() *Ledger { return process }

var installOnce sync.Once

// Install sets bridgev2's login ledger to the process's, once (the host calls it beside
// effect.Install, before any connector loads).
func Install() {
	installOnce.Do(func() {
		bridgev2.SetLoginLedger(process)
		ledgerapi.SetDevices(process)
	})
}

// Configure sets the host's ledger, with nothing in memory from an earlier host, and returns its
// configuration (Current says whether it is still the process's).
func (l *Ledger) Configure(cfg Config) *Config {
	l.st.Store(&state{})
	l.cfg.Store(&cfg)
	return &cfg
}

// Current says cfg is the process's configuration still (no later host has configured the
// ledger): a host's background work stops once it isn't.
func (l *Ledger) Current(cfg *Config) bool { return l.cfg.Load() == cfg }

// Wait waits for the background retries of this process's installs, and its cleanups (a host's
// stop, in tests).
func (l *Ledger) Wait() { l.wg.Wait() }

// Go runs fn in the background as the ledger's own work, which Wait waits for (a cleanup a
// command started, 3c-2b).
func (l *Ledger) Go(fn func()) {
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		fn()
	}()
}

func (l *Ledger) config() *Config {
	if c := l.cfg.Load(); c != nil {
		return c
	}
	return &Config{Log: zerolog.Nop()}
}

func (c *Config) stall(ctx context.Context, point string) {
	if c.Stall != nil {
		c.Stall(ctx, point)
	}
}

// retryable is a write that may land on another try: the trust service not answering, or a
// database's serialization failure or deadlock (40001, 40P01) or a busy SQLite.
func retryable(err error) bool {
	if errors.Is(err, trustclient.ErrUnavailable) {
		return true
	}
	return store.Retryable(err)
}

// retry runs fn until it succeeds, fails for good, or Attempts are spent, with jittered backoff.
// Each attempt reads afresh (fn does its own reads): nothing read before a failure is reused.
func retry(ctx context.Context, fn func() error) error {
	backoff := FirstBackoff
	var err error
	for attempt := 1; attempt <= Attempts; attempt++ {
		if err = fn(); err == nil || !retryable(err) {
			return err
		}
		if attempt == Attempts {
			break
		}
		wait := backoff/2 + time.Duration(rand.Int64N(int64(backoff)))
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
		backoff = min(2*backoff, MaxBackoff)
	}
	return err
}

func (l *Ledger) write(ctx context.Context, route string, req trust.LedgerRequest) (*trust.LedgerRow, error) {
	cfg := l.config()
	var row *trust.LedgerRow
	err := retry(ctx, func() error {
		var err error
		row, err = cfg.Trust.Ledger(ctx, route, req)
		return err
	})
	if err != nil && retryable(err) {
		cfg.Log.Warn().Str("route", route).Msg("A ledger write ran out of retries")
	}
	return row, err
}

func randomEffectID() string {
	b := make([]byte, 12)
	_, _ = cryptorand.Read(b)
	return hex.EncodeToString(b)
}

func deadlineOf(p *effect.Permit) int64 {
	if p.GrantExp > 0 {
		return p.GrantExp * 1000
	}
	return time.Now().Add(time.Minute).UnixMilli()
}

// Effect is the gate's record of a login's effect (effect.Logins): the row made at the login's
// first provider-facing effect, and a state-changing step's entry and crossing, durable when it
// returns. A refusal (the row settled, another person's session) or a trust service that
// doesn't answer refuses the effect.
func (l *Ledger) Effect(ctx context.Context, p *effect.Permit, site effect.Site, change *effect.Change, identity string) error {
	cfg := l.config()
	if !cfg.Enabled {
		return nil
	}
	req := trust.LedgerRequest{UserID: p.UserID, Network: cfg.Network, Session: p.LoginSession, CommandID: p.CommandID,
		Deadline: deadlineOf(p)}
	if change != nil {
		// A registration after install is its own row beside the account's (3c-2b).
		req.Kind = change.Row
		req.Cross = &trust.EntrySpec{Kind: change.Kind, Step: site.Name(), Policy: change.Policy, Identity: identity}
		// One ID per effect: a retry after a lost answer adds its entry once.
		req.Effect = randomEffectID()
	}
	row, err := l.write(context.WithoutCancel(ctx), "login-effect", req)
	if err != nil {
		cfg.Log.Info().Str("site", site.Name()).Str("code", trust.LedgerCode(err)).Str("command_id", p.CommandID).
			Msg("A login effect's ledger record was refused")
		return err
	}
	if req.Kind == "" {
		l.state().rows.Store(p.LoginSession, row)
	}
	return nil
}

// materialContext binds a row's material to it.
func materialContext(userID, row, kind string) seal.Context {
	return seal.Context{Kind: "ledger-material", OwnerUserID: userID, ObjectID: row + "/" + kind}
}

// Material keeps a login's secret cleanup material, sealed to the bridge key, keyed by its row,
// before the step it is for leaves; the row is made first if the login has none yet.
func (l *Ledger) Material(ctx context.Context, p *effect.Permit, kind string, secret []byte) error {
	cfg := l.config()
	if !cfg.Enabled {
		return nil
	}
	row, err := l.write(context.WithoutCancel(ctx), "login-effect", trust.LedgerRequest{UserID: p.UserID, Network: cfg.Network,
		Session: p.LoginSession, CommandID: p.CommandID, Deadline: deadlineOf(p)})
	if err != nil {
		return err
	}
	l.state().rows.Store(p.LoginSession, row)
	return l.keep(ctx, p.UserID, row.ID, kind, secret)
}

func (l *Ledger) keep(ctx context.Context, userID, row, kind string, secret []byte) error {
	return keepWith(ctx, l.config(), userID, row, kind, secret)
}

func keepWith(ctx context.Context, cfg *Config, userID, row, kind string, secret []byte) error {
	sealed, err := seal.Seal(secret, []seal.PublicKey{cfg.BridgeKey}, materialContext(userID, row, kind))
	if err != nil {
		return err
	}
	return cfg.Store.PutLedgerMaterial(ctx, row, kind, sealed)
}

// SettleLogin ends a login that didn't install: failed if it never crossed, else unknown (the
// trust service decides from its own row). Called before the login's end is reported.
func (l *Ledger) SettleLogin(ctx context.Context, session string) error {
	cfg := l.config()
	if !cfg.Enabled || session == "" {
		return nil
	}
	defer l.state().rows.Delete(session)
	row, err := l.write(context.WithoutCancel(ctx), "login-settle", trust.LedgerRequest{Network: cfg.Network, Session: session})
	if trust.LedgerCode(err) == "not_found" {
		return nil
	}
	if err == nil {
		cfg.Log.Info().Str("row", row.ID).Str("state", row.State).Msg("Login settled in the ledger")
	}
	return err
}

// Lock takes an install's locks (bridgev2.LoginLedger): the account's and its session's keys',
// in the one order, before the install's gate check, so no lease is held while it waits. It gives
// up at the login's grant deadline (an install past it would be refused anyway). The connector
// names the session on ctx (effect.WithInstallSession); an install without one is refused.
func (l *Ledger) Lock(ctx context.Context, login *database.UserLogin) (bridgev2.LedgerLock, error) {
	cfg, st := l.config(), l.state()
	if !cfg.Enabled {
		return noLock{}, nil
	}
	p := effect.Resolve(ctx)
	if p == nil || p.LoginSession == "" {
		return nil, errors.New("ledger: an install needs its login's permit")
	}
	sess, ok := effect.InstallSessionFrom(ctx)
	if !ok || sess.Identity == "" {
		return nil, errors.New("ledger: an install must name the session it holds")
	}
	keys := []string{sess.Identity}
	if raw, ok := st.rows.Load(p.LoginSession); ok {
		keys = append(keys, raw.(*trust.LedgerRow).Keys()...)
	}
	waitCtx := ctx
	if p.GrantExp > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithDeadline(ctx, time.Unix(p.GrantExp, 0))
		defer cancel()
	}
	unlock, err := st.locks.Acquire(waitCtx, AccountLock(cfg.Network, string(login.ID)), cfg.Network, keys)
	if err != nil {
		cfg.Log.Info().Str("command_id", p.CommandID).Msg("An install gave up waiting for its account's lock")
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			// Its grant's deadline passed: refused for that, as the gate would refuse it.
			return nil, fmt.Errorf("ledger: waiting for the account's lock: %w", &effect.Refusal{Code: effect.CodeExpired, Site: "bridgev2/install"})
		}
		return nil, fmt.Errorf("ledger: waiting for the account's lock: %w", err)
	}
	token := new(byte)
	st.inflight.Store(token, string(login.ID))
	// The session is this install's from here (the row's ID comes with step 1's answer): a
	// reconciler running meanwhile leaves its row alone.
	sessionKey := "session:" + p.LoginSession
	st.busy.Store(sessionKey, struct{}{})
	var once sync.Once
	release := func() {
		once.Do(func() {
			st.busy.Delete(sessionKey)
			st.inflight.Delete(token)
			unlock()
		})
	}
	return &held{l: l, st: st, cfg: cfg, p: p, sess: sess, loginID: string(login.ID), release: release}, nil
}

// held is an install's locks, between Lock and Begin.
type held struct {
	l       *Ledger
	st      *state
	cfg     *Config
	p       *effect.Permit
	sess    effect.InstallSession
	loginID string
	release func()
}

func (h *held) Release() { h.release() }

// ErrStaleDisconnect is a disconnect whose account was replaced, for another person, while it
// waited for the account's lock: it does nothing.
var ErrStaleDisconnect = errors.New("ledger: the account was replaced while the disconnect waited")

// errLeaseEnded is an install whose lease ended (its grant's deadline, or a fence's revocation)
// before it wrote.
var errLeaseEnded = errors.New("ledger: the install's lease has ended")

// Begin is step 1 of an install, under the install lease's context (leaseCtx): refused, writing
// nothing, once that context has ended; the row goes installing with its base. Should the lease
// end while step 1 is answered, the install settles as one that never committed.
func (h *held) Begin(leaseCtx context.Context) (bridgev2.LedgerInstall, error) {
	cfg, st, p, sess := h.cfg, h.st, h.p, h.sess
	cfg.stall(leaseCtx, "ledger-before-begin")
	if leaseCtx.Err() != nil {
		h.release()
		cfg.Log.Info().Str("command_id", p.CommandID).Msg("An install's lease ended before its first step; nothing written")
		return nil, errLeaseEnded
	}
	// Step 1's request runs on the lease's context, so a fence's revocation cuts it (and its
	// retries) off at once. Cut off mid-request it may have landed: the row is then installing
	// with no host row naming it, and the reconciler settles it as an install that never committed.
	row, err := h.l.write(leaseCtx, "install-begin", trust.LedgerRequest{UserID: p.UserID, Network: cfg.Network,
		Session: p.LoginSession, CommandID: p.CommandID, Deadline: deadlineOf(p), LoginID: h.loginID, Origin: sess.Origin,
		Installed: &trust.EntrySpec{Kind: sess.Kind, Step: "install", Policy: sess.Policy, Identity: sess.Identity}})
	if err != nil {
		h.release()
		if leaseCtx.Err() != nil {
			cfg.Log.Info().Str("command_id", p.CommandID).Msg("An install's lease ended during its first step; the reconciler settles it")
			return nil, errLeaseEnded
		}
		cfg.Log.Warn().Str("code", trust.LedgerCode(err)).Str("command_id", p.CommandID).Msg("An install's first step was refused")
		return nil, fmt.Errorf("ledger: step 1: %w", err)
	}
	st.busy.Store(row.ID, struct{}{})
	st.rows.Delete(p.LoginSession)
	cfg.Log.Info().Str("row", row.ID).Str("base", row.Base.Row).Msg("Install: the ledger row is installing")
	inst := &install{l: h.l, st: st, cfg: cfg, row: row, userID: p.UserID, loginID: h.loginID, material: sess.Material,
		release: h.release, leaseCtx: leaseCtx}
	cfg.stall(leaseCtx, "ledger-after-begin")
	if leaseCtx.Err() != nil {
		// Aborted by the caller once its lease has ended.
		return inst, errLeaseEnded
	}
	return inst, nil
}

type noLock struct{}

func (noLock) Begin(context.Context) (bridgev2.LedgerInstall, error) { return noInstall{}, nil }
func (noLock) Release()                                              {}

type noInstall struct{}

func (noInstall) Commit(context.Context) error                 { return nil }
func (noInstall) Written(context.Context) error                { return nil }
func (noInstall) RetryCommit(context.Context, int, error) bool { return false }
func (noInstall) Finish(context.Context)                       {}
func (noInstall) Abort(context.Context)                        {}

type install struct {
	l        *Ledger
	st       *state
	cfg      *Config
	row      *trust.LedgerRow
	userID   string
	loginID  string
	material []byte
	release  func()
	// leaseCtx is the install lease's context: step 2 is refused once it has ended.
	leaseCtx context.Context
}

// SessionMaterial is the kind an install's own session is kept under.
const SessionMaterial = ledgerapi.SessionMaterial

// Commit is the host's half of step 2, inside the transaction that writes user_login: the host
// row names the install's row only if it still names the base; the session's material is kept
// keyed by the row.
func (i *install) Commit(ctx context.Context) error {
	i.cfg.stall(ctx, "ledger-before-commit")
	if i.leaseCtx != nil && i.leaseCtx.Err() != nil {
		i.cfg.Log.Info().Str("row", i.row.ID).Msg("An install's lease ended before its host transaction; rolled back")
		return errLeaseEnded
	}
	if err := inject(ctx, "step2-host-row"); err != nil {
		return err
	}
	if err := i.cfg.Store.CommitLedgerRow(ctx, i.cfg.Network, i.loginID, store.LedgerKindAccount, i.row.ID, i.row.Base.Row, i.row.Generation); err != nil {
		return err
	}
	if err := inject(ctx, "step2-material"); err != nil {
		return err
	}
	if len(i.material) > 0 {
		if err := keepWith(ctx, i.cfg, i.userID, i.row.ID, SessionMaterial, i.material); err != nil {
			return err
		}
	}
	// A test seam: the host row written, user_login not yet (the transaction is open).
	i.cfg.stall(ctx, "ledger-after-host-row")
	return nil
}

// Written is step 2's last statement's seam: user_login written, the transaction open.
func (i *install) Written(ctx context.Context) error { return inject(ctx, "step2-user-login") }

// StepTwoAttempts bounds step 2's transaction's tries on a serialization failure or deadlock.
// A variable so tests can change it.
var StepTwoAttempts = 5

// RetryCommit is step 2's retry (3c-2b): on a serialization failure or deadlock (40001, 40P01; a
// busy SQLite alike), within StepTwoAttempts tries, after a jittered backoff waited on the
// install lease's context; never once the lease has ended (its deadline, a fence's revocation),
// so a retry never outlives the lease that authorized it.
func (i *install) RetryCommit(ctx context.Context, attempt int, err error) bool {
	if !store.Retryable(err) || attempt >= StepTwoAttempts {
		if store.Retryable(err) {
			i.cfg.Log.Warn().Str("row", i.row.ID).Int("attempts", attempt).Msg("Install: step 2 ran out of retries; rolled back")
		}
		return false
	}
	lease := i.leaseCtx
	if lease == nil {
		lease = ctx
	}
	backoff := min(FirstBackoff<<(attempt-1), MaxBackoff)
	wait := backoff/2 + time.Duration(rand.Int64N(int64(backoff)))
	select {
	case <-lease.Done():
		return false
	case <-time.After(wait):
	}
	if lease.Err() != nil {
		return false
	}
	i.cfg.Log.Info().Str("row", i.row.ID).Int("attempt", attempt+1).Msg("Install: step 2 serialized out; running it again")
	return true
}

// Inject is a test seam: an error to return at a named statement of step 2 ("step2-host-row",
// "step2-material", "step2-user-login"); nil everywhere but the tests.
var injectFn atomic.Pointer[func(ctx context.Context, point string) error]

// SetInject sets the test seam (nil clears it).
func SetInject(fn func(ctx context.Context, point string) error) {
	if fn == nil {
		injectFn.Store(nil)
		return
	}
	injectFn.Store(&fn)
}

func inject(ctx context.Context, point string) error {
	if fn := injectFn.Load(); fn != nil {
		return (*fn)(ctx, point)
	}
	return nil
}

// Finish is step 3: the row installed and the pointer moved, retried until it lands. The locks
// are released only once it has (or the trust service refused it for good).
func (i *install) Finish(ctx context.Context) {
	i.cfg.stall(ctx, "ledger-after-commit")
	i.cfg.stall(ctx, "ledger-before-finish")
	if i.finish(ctx) {
		return
	}
	i.l.wg.Add(1)
	go func() {
		defer i.l.wg.Done()
		ticker := time.NewTicker(RetryEvery)
		defer ticker.Stop()
		for range ticker.C {
			// A test seam: hold a retrying install here (it holds its locks, no lease).
			i.cfg.stall(context.Background(), "ledger-retry-finish")
			if i.finish(context.Background()) {
				return
			}
		}
	}()
}

// finish tries step 3 once (with its quick retries); true once it is done with, landed or
// refused for good.
func (i *install) finish(ctx context.Context) bool {
	row, err := i.l.write(ctx, "install-finish", trust.LedgerRequest{Network: i.cfg.Network, Row: i.row.ID, LoginID: i.loginID, Base: &i.row.Base})
	switch {
	case err == nil:
		i.cfg.Log.Info().Str("row", row.ID).Msg("Install: the ledger row is installed")
		i.cfg.stall(ctx, "ledger-after-finish")
	case retryable(err):
		return false
	default:
		// A stale finalizer: its account acts for no one, and the reconciler settles it.
		i.cfg.Log.Warn().Str("row", i.row.ID).Str("code", trust.LedgerCode(err)).Msg("Install: step 3 was refused; the account stays fenced")
	}
	i.st.busy.Delete(i.row.ID)
	i.release()
	return true
}

// Abort settles an install that never committed: unknown if it crossed, else failed.
func (i *install) Abort(ctx context.Context) {
	if i.abort(ctx) {
		return
	}
	i.l.wg.Add(1)
	go func() {
		defer i.l.wg.Done()
		ticker := time.NewTicker(RetryEvery)
		defer ticker.Stop()
		for range ticker.C {
			if i.abort(context.Background()) {
				return
			}
		}
	}()
}

func (i *install) abort(ctx context.Context) bool {
	row, err := i.l.write(ctx, "install-abort", trust.LedgerRequest{Network: i.cfg.Network, Row: i.row.ID})
	if err != nil && retryable(err) {
		return false
	}
	if err == nil {
		i.cfg.Log.Info().Str("row", row.ID).Str("state", row.State).Msg("Install: an install that didn't commit settled")
	} else {
		i.cfg.Log.Warn().Str("row", i.row.ID).Str("code", trust.LedgerCode(err)).Msg("Install: settling an install that didn't commit was refused")
	}
	i.st.busy.Delete(i.row.ID)
	i.release()
	return true
}

// Disconnect is a disconnect's ledger side. It takes the account's lock (so no install of the
// account runs between it and its logout: a replacement waits, or the disconnect waits for one,
// up to deadline), captures the ledger row the host names for the account, and records the
// disconnect's durable intent (the row `disconnecting` under command, the pointer cleared: the
// account acts for no one but this command's own logout) before the provider is contacted; if the
// intent can't be recorded, nothing is done. Then remote (the logout at the provider) and local
// (the local delete), and the captured row is settled by what the provider said: `cleaned` on
// removed, `absent` on absent, `unknown` otherwise, its entries pending. The host row goes once
// that has landed. After a crash anywhere from the intent on, or a settling that ran out of its
// retries, the reconciler deletes the local account (never reconnecting it) and settles the row
// unknown. Outside the ledger, remote and local just run.
func (l *Ledger) Disconnect(ctx context.Context, loginID, command string, deadline time.Time, current func() bool,
	remote func(context.Context) effect.Outcome, local func(context.Context)) error {
	cfg, st := l.config(), l.state()
	if !cfg.Enabled {
		remote(ctx)
		local(ctx)
		return nil
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	unlock, err := st.locks.Acquire(waitCtx, AccountLock(cfg.Network, loginID), cfg.Network, nil)
	cancel()
	if err != nil {
		return fmt.Errorf("ledger: waiting for the account's lock: %w", err)
	}
	defer unlock()
	// The account it was asked to disconnect, still: an install that ran while it waited may have
	// replaced the account under the same login ID for another person (bridgev2's
	// DeleteOnConflict), and then nothing of it is this disconnect's to touch. The former owner's
	// row was settled by that replacement (superseded, pending).
	if !current() {
		cfg.Log.Info().Str("command_id", command).Msg("A disconnect's account was replaced while it waited; left as it is")
		st.stale.Add(1)
		return ErrStaleDisconnect
	}
	row, err := cfg.Store.LedgerRow(ctx, cfg.Network, loginID, store.LedgerKindAccount)
	if errors.Is(err, store.ErrNotFound) {
		// No ledger row: an account the ledger never held (stale). It is deleted locally only;
		// nothing of it is the ledger's to say at the provider.
		local(ctx)
		return nil
	} else if err != nil {
		return err
	}
	st.busy.Store(row, struct{}{})
	defer st.busy.Delete(row)
	if _, err = l.write(context.WithoutCancel(ctx), "disconnect-begin", trust.LedgerRequest{Network: cfg.Network, Row: row,
		LoginID: loginID, CommandID: command}); err != nil {
		cfg.Log.Warn().Str("code", trust.LedgerCode(err)).Msg("A disconnect's intent couldn't be recorded; nothing was done")
		return fmt.Errorf("ledger: recording the disconnect: %w", err)
	}
	cfg.stall(ctx, "ledger-before-logout")
	outcome := remote(ctx)
	cfg.stall(ctx, "ledger-after-logout")
	local(ctx)
	cfg.stall(ctx, "ledger-before-disconnect-settle")
	req := trust.LedgerRequest{Network: cfg.Network, Row: row, LoginID: loginID, Outcome: trust.LedgerUnknown}
	switch outcome {
	case effect.OutcomeRemoved:
		req.Outcome = trust.LedgerCleaned
	case effect.OutcomeAbsent:
		req.Outcome = trust.LedgerAbsent
	}
	settled, err := l.write(context.WithoutCancel(ctx), "disconnect-settle", req)
	if err != nil {
		// The reconciler settles it unknown (its next run, under this account's lock).
		return fmt.Errorf("ledger: settling the disconnect: %w", err)
	}
	cfg.Log.Info().Str("row", settled.ID).Str("state", settled.State).Str("outcome", string(outcome)).Msg("Disconnect settled in the ledger")
	return cfg.Store.DeleteLedgerRow(ctx, cfg.Network, loginID, store.LedgerKindAccount, row)
}

// SessionMaterialOf reads a row's kept material of kind (tests and, later, cleanup).
func (l *Ledger) SessionMaterialOf(ctx context.Context, kp seal.KeyPair, userID, row, kind string) ([]byte, error) {
	cfg := l.config()
	env, err := cfg.Store.LedgerMaterial(ctx, row, kind)
	if err != nil {
		return nil, err
	}
	return seal.Open(env, kp, materialContext(userID, row, kind))
}
