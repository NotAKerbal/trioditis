// Package effect is the effect gate (ADR 0016 of the v2 repository, phase 3 slice 3c; gap 19):
// the one check every byte a bridge host sends to a provider passes, immediately before it
// leaves. A command's connector work runs under a context carrying its permit (the command, its
// kind, the grant's deadline and the epochs and key version it was admitted under); each
// library's lowest submission points (a socket frame's write, an HTTP request, a dial) call
// Check, Dial or a gated Transport with a declared site. The gate reads the fence, the trust
// files and the person's binding fresh (no cache), compares the grant's deadline, and takes a
// fence lease that covers the write, so a fence lands before the check or after the
// submission, never between.
//
// Host code calls this package directly. The vendored libraries can't import it (they keep
// their upstream module paths, so Go's internal rule refuses the import; gap 22): each fork's
// patch adds a trioditis_effect.go with its own hook (EffectGate, EffectSite, SetEffectGate,
// EffectGateInstalled, ErrEffectGateMissing), which fails closed, and Install sets every one of
// them to an adapter over the one gate (install.go).
package effect

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Class is what a site's bytes do, and so what they need to pass.
type Class uint8

const (
	// ClassRead is the account's own session: receiving, keep-alives, delivery
	// acknowledgments, key refills, history and contact fetches, and the dial that opens it.
	// It passes while the account's owner is bound and nothing is fenced.
	ClassRead Class = iota + 1
	// ClassAmbient is typing and read marks: an effect, under the person's ambient grant
	// (120 s), whose permit's kind is read or typing.
	ClassAmbient
	// ClassAct is anything another party, the person's other devices or the provider's state
	// sees: messages, edits, reactions, redactions, media uploads, chat creation, history or
	// contact-sync requests sent to the person's own devices. It needs a live permit whose
	// kind covers the site.
	ClassAct
	// ClassLogin is a login step that reaches the provider, under the login's permit.
	ClassLogin
	// ClassInstall is the account's install (bridgev2's NewLogin), under the login's permit.
	ClassInstall
	// ClassCleanup is a granted cleanup's removal or check (3c-2b): under a loginCleanup permit
	// whose ledger row is crossed into cleanup by that very command, on its own lease (never one
	// it would join from another command: a login's, revoked or not), ending at its deadline.
	ClassCleanup
	// ClassRedelivery is a message that already crossed, sent again at a recipient's request
	// (a retry receipt): it passes only for a send whose crossing record exists.
	ClassRedelivery
)

var classNames = map[Class]string{
	ClassRead: "read", ClassAmbient: "ambient", ClassAct: "act", ClassLogin: "login",
	ClassInstall: "install", ClassCleanup: "cleanup", ClassRedelivery: "redelivery",
}

func (c Class) String() string {
	if name, ok := classNames[c]; ok {
		return name
	}
	return fmt.Sprintf("class(%d)", c)
}

func (c Class) valid() bool { _, ok := classNames[c]; return ok }

// needsPermit is every class but a read's and a redelivery's.
func (c Class) needsPermit() bool { return c != ClassRead && c != ClassRedelivery }

// Site is a declared submission point: a package-level value made once, beside the call it
// serves, by Declare with constant arguments (the census checks every call passes one), with
// an entry in the site registry (sites.go). Its fields are unexported, so only Declare makes
// one; the zero Site is refused everywhere.
type Site struct {
	name  string
	class Class
}

// Declare makes a site. It panics on an empty name or an unknown class: sites are declared at
// package level, so a bad one stops the process at start.
func Declare(name string, class Class) Site {
	if name == "" || !class.valid() {
		panic(fmt.Sprintf("effect: bad site %q (%v)", name, class))
	}
	return Site{name: name, class: class}
}

// Name is the site's registry name.
func (s Site) Name() string { return s.name }

// Class is the site's declared class.
func (s Site) Class() Class { return s.class }

// At is where a shared writer is: its name and the role of the connection it writes on (an
// account's session, a login's pairing socket). A site the registry doesn't list for that
// writer or role is refused, so a read site can't be passed to a send's writer, or a site for
// another connection used on this one.
type At struct {
	Writer string
	Role   string
}

// Permit is what a command's connector work runs under: who, what kind of command, and what it
// was admitted under. Every class but a read needs one.
type Permit struct {
	CommandID string
	// Kind is the signed command's kind (internal/command's Kind*): it decides which sites the
	// permit covers (the registry's Kinds).
	Kind string
	// UserID is the person (Messages' user ID); Account their network account (login ID), if
	// the command names one; LoginSession the login it drives, for login work.
	UserID       string
	Account      string
	LoginSession string
	// SendID is a send's or an edit's sendId (upstream's clientMessageId): before its first
	// effect crosses, the gate writes its crossing record.
	SendID string
	// What it was admitted under (core mode): the binding's person and the epochs and key
	// version, and the grant's deadline (seconds since the epoch, exclusive).
	// A permit with no Sub wasn't admitted from a signed command, and core mode refuses it.
	Iss, Sub                   string
	Rep, BridgeEpoch, PinEpoch int64
	KV                         int64
	GrantExp                   int64
	// LedgerRow is the ledger row a cleanup acts on (3c-2b): the gate passes its effects only
	// while that row is crossed into cleanup by this permit's command.
	LedgerRow string
	// ByOrder says the permit is an operator's order's (its CommandID the order's ID), not a
	// signed command's: the two IDs' domains overlap, so a cleanup's crossing record is matched on
	// both (3c-2b review repair).
	ByOrder bool
}

// Account is an account's own session, for a read that runs under no command (receiving,
// keep-alives, the account's dial and its reconnects).
type Account struct {
	UserID  string
	LoginID string
}

// Redelivery names a send asked for again (a retry receipt): it passes only if that attempt's
// crossing record exists (the command that crossed it).
type Redelivery struct {
	UserID    string
	SendID    string
	CommandID string
}

type ctxKey int

const (
	permitKey ctxKey = iota
	accountKey
	leaseKey
	redeliveryKey
)

// WithPermit carries a command's permit to the connector work it runs.
func WithPermit(ctx context.Context, p *Permit) context.Context {
	return context.WithValue(ctx, permitKey, p)
}

// PermitFrom is the permit ctx carries, or nil.
func PermitFrom(ctx context.Context) *Permit {
	p, _ := ctx.Value(permitKey).(*Permit)
	return p
}

// WithAccount carries the account a read acts for.
func WithAccount(ctx context.Context, a Account) context.Context {
	return context.WithValue(ctx, accountKey, a)
}

// AccountFrom is the account ctx carries.
func AccountFrom(ctx context.Context) (Account, bool) {
	a, ok := ctx.Value(accountKey).(Account)
	return a, ok
}

// WithRedelivery carries the send a redelivery is of.
func WithRedelivery(ctx context.Context, r Redelivery) context.Context {
	return context.WithValue(ctx, redeliveryKey, r)
}

// Refusal is a gated effect refused, with its reason code. It wraps ErrRefused.
type Refusal struct {
	Code string
	Site string
}

func (r *Refusal) Error() string { return "effect: refused at " + r.Site + ": " + r.Code }

func (r *Refusal) Is(target error) bool { return target == ErrRefused }

// Errors the gate refuses with.
var (
	// ErrRefused is any refusal (errors.Is); Refusal carries the code.
	ErrRefused = errors.New("effect: refused")
	// ErrGateMissing is a gated path reached with no gate installed: nothing is written or
	// dialled (fail closed).
	ErrGateMissing = errors.New("effect: no gate installed")
	// ErrRevoked is a lease the fence revoked: its operation is cut off, and everything after it
	// is refused.
	ErrRevoked = errors.New("effect: the lease was revoked by a fence")
)

// Reason codes.
const (
	CodeSite             = "site"
	CodeNoPermit         = "no_permit"
	CodeNoAccount        = "no_account"
	CodeKind             = "kind"
	CodeExpired          = "expired"
	CodeFenced           = "fenced"
	CodeEpoch            = "epoch"
	CodeUnbound          = "unbound"
	CodeTrustUnavailable = "trust_unavailable"
	CodeRevoked          = "revoked"
	CodeCrossing         = "crossing"
	CodeNotCrossed       = "not_crossed"
	// CodeLedger is a login whose ledger row refused the effect (it settled, or the ledger
	// didn't answer), or an account whose two stores don't agree (3c-2); or a cleanup whose row
	// isn't crossed into cleanup by its command (3c-2b).
	CodeLedger = "ledger"
	// CodeLease is a cleanup reached under a lease that isn't its own (3c-2b).
	CodeLease = "lease"
)

// identityKey carries a state-changing login step's identity: the fingerprint digest of the
// provider's identifier for exactly the thing the step leaves, where the host knows it before the
// step (a key it made, a device it registers), so the ledger holds it even if the answer is lost.
type identityKey struct{}

// WithIdentity names the identity of the state-changing step about to run on ctx.
func WithIdentity(ctx context.Context, digest string) context.Context {
	return context.WithValue(ctx, identityKey{}, digest)
}

// IdentityFrom is the identity ctx names, or "".
func IdentityFrom(ctx context.Context) string {
	d, _ := ctx.Value(identityKey{}).(string)
	return d
}

func refuse(site Site, code string) error { return &Refusal{Code: code, Site: site.name} }

// CodeOf is a refusal's code, or "" for any other error.
func CodeOf(err error) string {
	var r *Refusal
	if errors.As(err, &r) {
		return r.Code
	}
	if errors.Is(err, ErrRevoked) {
		return CodeRevoked
	}
	return ""
}

// Bounds of a lease (gap 21). Variables so tests can shorten them; nothing else sets them.
var (
	// HandshakeLimit is a dial's deadline for its connect and handshake, fenced or not.
	HandshakeLimit = 15 * time.Second
	// DrainLimit is how long a fence waits for live leases before revoking them.
	DrainLimit = 10 * time.Second
	// AckLimit is how long a revoked operation has to end before its scope is marked as not
	// acknowledging (stuck, until `bridge-fence recover`).
	AckLimit = 2 * time.Second
)

// InstallSession is the session an install holds (3c-2), named by the connector on NewLogin's
// context: its ledger entry's kind and cleanup policy, its origin (made by the login, or the
// person's own pasted session), its identity (the session's canonical fingerprint digest) and
// the secret material a cleanup of it would need, if any.
type InstallSession struct {
	Kind     string
	Policy   string
	Origin   string
	Identity string
	Material []byte
}

type installKey struct{}

// WithInstallSession names the session the install on ctx holds.
func WithInstallSession(ctx context.Context, s InstallSession) context.Context {
	return context.WithValue(ctx, installKey{}, s)
}

// InstallSessionFrom is the session ctx names.
func InstallSessionFrom(ctx context.Context) (InstallSession, bool) {
	s, ok := ctx.Value(installKey{}).(InstallSession)
	return s, ok
}

// Outcome is what a removal at the provider came to (a disconnect's remote logout, 3c-2; a
// cleanup's, 3c-2b), as the connector reports it. Only removed and absent are evidence that
// nothing of the session is left; anything else leaves it pending.
type Outcome string

const (
	// OutcomeRemoved: the provider confirmed it removed the session.
	OutcomeRemoved Outcome = "removed"
	// OutcomeAbsent: the provider says no such session exists.
	OutcomeAbsent Outcome = "absent"
	// OutcomeFailed: the provider refused or failed, or the request never left (the gate refused
	// it): the session may still be live.
	OutcomeFailed Outcome = "failed"
	// OutcomeUnknown: no answer, or a connector that reports none.
	OutcomeUnknown Outcome = "unknown"
)
