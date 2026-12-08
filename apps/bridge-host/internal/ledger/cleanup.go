package ledger

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/seal"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustclient"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// Cleanup as a granted effect (ADR 0016 of the v2 repository, phase 3 slice 3c-2b): a ledger row's
// removal, run only under a signed `loginCleanup` command and its Core `cleanup` grant (or an
// operator's audited order), each held to the targeting rule at admission and again here at the
// last check, with the row read uncached. Its crossing record is the row's compare-and-set to
// `cleanup-crossed` under the command, durable before anything reaches the provider; each pending
// entry's removal or check runs by its own policy, built only from the row's stored identifiers and
// the host's material for it, every provider-facing write passing the gate as a cleanup effect on
// the cleanup's own lease; and the row settles by the provider's word, for that command.

// Outcome is what one entry's removal or check came to.
type Outcome string

const (
	// Removed: the provider confirmed it removed the thing.
	Removed Outcome = "removed"
	// Absent: the provider (a removal's answer or a check's read) says it isn't there.
	Absent Outcome = "absent"
	// Left: anything else (no answer, a refusal, a best-effort removal the provider doesn't
	// confirm, a manual entry, material a restore lost): the entry stays for a retry or the
	// person.
	Left Outcome = "left"
)

// Material is a row's kept material of a kind, opened (ErrNoMaterial when the host has none: a
// restore lost it, or the step kept none).
type Material func(kind string) ([]byte, error)

// ErrNoMaterial is a row with no material of the kind asked for.
var ErrNoMaterial = errors.New("ledger: no material of that kind for the row")

// Remover is a network connector's cleanup: one pending entry's automatic removal or check, by
// the entry's policy, from the row's stored identifiers and the host's material for it, under ctx
// (the cleanup's permit, its every provider-facing write gated as a cleanup effect). It never
// reads anything a command carried.
type Remover interface {
	RemoveEntry(ctx context.Context, row *trust.LedgerRow, entry trust.LedgerEntry, material Material) Outcome
}

// RowChecks is the trust service's uncached row read (trustclient.Client).
type RowChecks interface {
	LedgerRow(ctx context.Context, network, id string) (*trust.LedgerRow, int64, bool, error)
}

// Refusal codes a ledger command is refused with (logged on the host; the relay sees only the
// coarse code).
const (
	RefusedOwner      = "ledger_owner"
	RefusedNetwork    = "ledger_network"
	RefusedGeneration = "ledger_generation"
	RefusedRevision   = "ledger_revision"
	RefusedState      = "ledger_state"
	RefusedReserved   = "ledger_reserved"
	RefusedTries      = "ledger_tries"
	RefusedManual     = "ledger_manual"
	RefusedFenced     = "ledger_fenced"
	RefusedUnknown    = "ledger_not_found"
	RefusedNoRemover  = "ledger_unsupported"
)

// TargetError is a ledger command refused by the targeting rule.
type TargetError struct{ Code string }

func (e *TargetError) Error() string { return "ledger: refused: " + e.Code }

// ErrUnavailable is the trust service not answering a targeting read.
var ErrUnavailable = errors.New("ledger: the trust service didn't answer the row's read")

// Target is what a ledger command names and acts for: the row and revision, and the person
// (the binding's (iss, sub), or an operator order's).
type Target struct {
	Network  string
	Row      string
	Revision int64
	Iss, Sub string
	// Cleanup is a loginCleanup's (else a manualDone's).
	Cleanup bool
}

// CheckTarget is the targeting rule, read uncached: the row's person is the command's, the row is
// on this host's network and in the current trust generation, at the revision named, and in a state
// the command may act on (unknown, superseded, or crossed into cleanup within its three tries,
// with something a cleanup can do, for a cleanup; those for manual-done); a cleanup is also refused
// while a row holding one of the row's keys is installing or installed. It answers the row.
func CheckTarget(ctx context.Context, rows RowChecks, t Target) (*trust.LedgerRow, error) {
	row, generation, reserved, err := rows.LedgerRow(ctx, t.Network, t.Row)
	switch {
	case errors.Is(err, trustclient.ErrNoRow):
		return nil, &TargetError{Code: RefusedUnknown}
	case err != nil:
		return nil, ErrUnavailable
	}
	switch {
	case row.Network != t.Network:
		return nil, &TargetError{Code: RefusedNetwork}
	case row.Iss != t.Iss || row.Sub != t.Sub:
		return nil, &TargetError{Code: RefusedOwner}
	case row.Generation != generation:
		return nil, &TargetError{Code: RefusedGeneration}
	case row.Revision != t.Revision:
		return nil, &TargetError{Code: RefusedRevision}
	case (row.State != trust.LedgerUnknown && row.State != trust.LedgerSuperseded && row.State != trust.LedgerCleanupCrossed) || !row.Pending():
		return nil, &TargetError{Code: RefusedState}
	}
	if !t.Cleanup {
		return row, nil
	}
	switch {
	case row.Tries >= trust.MaxCleanupTries:
		return nil, &TargetError{Code: RefusedTries}
	case !cleanable(row):
		return nil, &TargetError{Code: RefusedManual}
	case reserved:
		return nil, &TargetError{Code: RefusedReserved}
	}
	return row, nil
}

func cleanable(r *trust.LedgerRow) bool {
	for _, e := range r.Entries {
		if (e.Policy == trust.PolicyConfirmed || e.Policy == trust.PolicyBestEffort) &&
			(e.State == trust.EntryPending || e.State == trust.EntryCleanupCrossed) {
			return true
		}
	}
	return false
}

// CleanupRun is one cleanup: the permit it runs under (kind loginCleanup, its row named; a signed
// command's or an operator order's), what it targets, the operator's order (if it is one), and
// the last check before it crosses (the verifier's: the binding, its epochs and the fence, and the
// grant's deadline), run under the row's locks.
type CleanupRun struct {
	Permit    *effect.Permit
	Target    Target
	Order     string
	LastCheck func(ctx context.Context) error
}

// CleanupTimings. Variables so tests can shorten them.
var (
	// SettleRetries is how many times a cleanup's settling is tried again in the background
	// (every RetryEvery) after its quick retries: past them the row stays crossed, pending, for
	// its next try or the person.
	SettleRetries = 10
)

// Cleanup runs a granted cleanup of one ledger row. It takes the row's account lock and its keys'
// locks (no lease held while it waits, the wait ending at the permit's deadline), then the last
// check and the targeting rule again, uncached; then the crossing record; then each crossed
// entry's removal or check through the remover, on a context of its own (the permit's, never a
// login's: the gate refuses a cleanup under any lease not its own); and settles the row by what
// the provider said, for this command. Answered with the row as it stands after (nil if it never
// crossed) and an error for a refusal before the crossing.
func (l *Ledger) Cleanup(ctx context.Context, run CleanupRun, remover Remover, rows RowChecks) (*trust.LedgerRow, error) {
	cfg, st := l.config(), l.state()
	if !cfg.Enabled {
		return nil, &TargetError{Code: RefusedNoRemover}
	}
	if remover == nil {
		return nil, &TargetError{Code: RefusedNoRemover}
	}
	p := run.Permit
	if p == nil || p.LedgerRow != run.Target.Row || p.Kind != "loginCleanup" || p.CommandID == "" {
		return nil, errors.New("ledger: a cleanup needs its own permit naming its row")
	}
	// The row's account and keys, read to take their locks (read again under them).
	row, err := CheckTarget(ctx, rows, run.Target)
	if err != nil {
		return nil, err
	}
	// The account the row names is the fence scope its effects lease (with the host's).
	p.Account = row.LoginID
	waitCtx, cancel := ctx, context.CancelFunc(func() {})
	if p.GrantExp > 0 {
		waitCtx, cancel = context.WithDeadline(ctx, time.Unix(p.GrantExp, 0))
	}
	account := ""
	if row.LoginID != "" {
		account = AccountLock(cfg.Network, row.LoginID)
	}
	unlock, err := st.locks.Acquire(waitCtx, account, cfg.Network, row.Keys())
	cancel()
	if err != nil {
		return nil, fmt.Errorf("ledger: waiting for the row's locks: %w", err)
	}
	defer unlock()
	cfg.stall(ctx, "cleanup-before-check")
	// The last check, under the locks: the verifier's, then the targeting rule again, uncached.
	if run.LastCheck != nil {
		if err = run.LastCheck(ctx); err != nil {
			return nil, err
		}
	}
	if row, err = CheckTarget(ctx, rows, run.Target); err != nil {
		return nil, err
	}
	cfg.stall(ctx, "cleanup-before-cross")
	crossed, err := l.write(context.WithoutCancel(ctx), "cleanup-cross", trust.LedgerRequest{Network: cfg.Network, Row: row.ID,
		Revision: run.Target.Revision, CommandID: p.CommandID, Iss: run.Target.Iss, Sub: run.Target.Sub, Order: run.Order})
	if err != nil {
		if code := trust.LedgerCode(err); code != "" {
			return nil, &TargetError{Code: "ledger_" + code}
		}
		return nil, fmt.Errorf("ledger: the cleanup's crossing: %w", err)
	}
	cfg.Log.Info().Str("row", crossed.ID).Int64("tries", crossed.Tries).Str("command_id", p.CommandID).Msg("Cleanup crossed")
	cfg.stall(ctx, "cleanup-after-cross")
	// The removals, on a context of the cleanup's own (its permit; no lease of anyone else's).
	runCtx := effect.WithPermit(context.WithoutCancel(ctx), p)
	results := map[string]string{}
	material := func(kind string) ([]byte, error) {
		env, err := cfg.Store.LedgerMaterial(runCtx, crossed.ID, kind)
		if errors.Is(err, store.ErrNotFound) || cfg.BridgeKeyPair == nil {
			return nil, ErrNoMaterial
		} else if err != nil {
			return nil, err
		}
		return seal.Open(env, *cfg.BridgeKeyPair, materialContext(crossed.UserID, crossed.ID, kind))
	}
	for _, e := range crossed.Entries {
		if e.State != trust.EntryCleanupCrossed {
			continue
		}
		switch remover.RemoveEntry(runCtx, crossed, e, material) {
		case Removed:
			results[strconv.Itoa(e.Index)] = trust.EntryCleaned
		case Absent:
			results[strconv.Itoa(e.Index)] = trust.EntryAbsent
		}
	}
	cfg.stall(ctx, "cleanup-before-settle")
	req := trust.LedgerRequest{Network: cfg.Network, Row: crossed.ID, CommandID: p.CommandID, Results: results}
	settled, err := l.write(context.WithoutCancel(ctx), "cleanup-settle", req)
	if err == nil {
		cfg.Log.Info().Str("row", settled.ID).Str("state", settled.State).Int("confirmed", len(results)).Msg("Cleanup settled")
		return settled, nil
	}
	if trust.LedgerCode(err) != "" {
		// Crossed again since by another command: its word is the row's now.
		cfg.Log.Info().Str("row", crossed.ID).Str("code", trust.LedgerCode(err)).Msg("A cleanup's settling was refused")
		return crossed, nil
	}
	// Not answered: retried in the background, a bounded number of times; the row stays crossed
	// (pending, holding its keys) meanwhile and after.
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		ticker := time.NewTicker(RetryEvery)
		defer ticker.Stop()
		for range SettleRetries {
			<-ticker.C
			if !l.Current(cfg) {
				return
			}
			if _, err := l.write(context.Background(), "cleanup-settle", req); err == nil || trust.LedgerCode(err) != "" {
				return
			}
		}
		cfg.Log.Warn().Str("row", crossed.ID).Msg("A cleanup's settling ran out of retries; the row stays crossed")
	}()
	return crossed, nil
}

// ManualDone records the person's word that they removed what a row warned about (it changes only
// the ledger), after the targeting rule again, uncached.
func (l *Ledger) ManualDone(ctx context.Context, command string, t Target, rows RowChecks) (*trust.LedgerRow, error) {
	cfg := l.config()
	if !cfg.Enabled {
		return nil, &TargetError{Code: RefusedNoRemover}
	}
	if _, err := CheckTarget(ctx, rows, t); err != nil {
		return nil, err
	}
	row, err := l.write(context.WithoutCancel(ctx), "manual-done", trust.LedgerRequest{Network: cfg.Network, Row: t.Row,
		Revision: t.Revision, CommandID: command, Iss: t.Iss, Sub: t.Sub})
	if code := trust.LedgerCode(err); code != "" {
		return nil, &TargetError{Code: "ledger_" + code}
	}
	return row, err
}

// cleanups is the gate's Cleanups over the trust service: a cleanup's effect passes only while
// its row is crossed into cleanup by its own command, for its person, read fresh.
type cleanups struct{ rows RowChecks }

// GateCleanups is the gate's view of cleanup crossings, read fresh from the trust service.
func GateCleanups(rows RowChecks) effect.Cleanups { return cleanups{rows: rows} }

func (c cleanups) Crossed(ctx context.Context, p *effect.Permit) error {
	cfg := process.config()
	row, _, _, err := c.rows.LedgerRow(ctx, cfg.Network, p.LedgerRow)
	if err != nil {
		return err
	}
	if row.State != trust.LedgerCleanupCrossed || row.CleanupCommand != p.CommandID || row.Iss != p.Iss || row.Sub != p.Sub {
		return errors.New("ledger: the row isn't crossed into cleanup by this command")
	}
	return nil
}

// Bindings is the trust service's binding read, with the network's fence (trustclient.Client).
type Bindings interface {
	BindingFor(ctx context.Context, userID, network string) (*trustproto.HostBinding, error)
}

// RunOrders runs the network's operator cleanup orders (project.sh bridge-cleanup, audited by the
// trust service when ordered), each as a cleanup of its own: a permit from the order (its ID the
// command, the person the order named, the epochs and key version their binding holds now, the
// order's expiry its deadline), the same last check (the binding still the person's, the epochs
// the same, not fenced) and the targeting rule with the order's person; the order is taken in the
// crossing's own write. An order refused here is left to expire (OrderTTL) and not tried again by
// this process.
func (l *Ledger) RunOrders(ctx context.Context, remover Remover, rows RowChecks, bindings Bindings) {
	cfg, st := l.config(), l.state()
	if !cfg.Enabled || remover == nil || cfg.Trust == nil {
		return
	}
	orders, err := cfg.Trust.Orders(ctx, cfg.Network)
	if err != nil {
		return
	}
	for _, o := range orders {
		if _, done := st.orders.LoadOrStore(o.ID, struct{}{}); done {
			continue
		}
		// Each in its own goroutine: its wait for the row's locks (to the order's deadline) never
		// holds up the reconciler. The host's stop waits for it (Wait).
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			if err := l.runOrder(ctx, o, remover, rows, bindings); err != nil {
				cfg.Log.Info().Str("order", o.ID).Str("error_type", fmt.Sprintf("%T", err)).Str("code", targetCode(err)).
					Msg("An operator's cleanup order was refused")
			}
		}()
	}
}

func targetCode(err error) string {
	var t *TargetError
	if errors.As(err, &t) {
		return t.Code
	}
	return ""
}

func (l *Ledger) runOrder(ctx context.Context, o trust.Order, remover Remover, rows RowChecks, bindings Bindings) error {
	cfg := l.config()
	row, _, _, err := rows.LedgerRow(ctx, cfg.Network, o.Row)
	if err != nil {
		return err
	}
	b, err := bindings.BindingFor(ctx, row.UserID, cfg.Network)
	if err != nil {
		return err
	}
	if b.Iss != o.Iss || b.Sub != o.Sub {
		return &TargetError{Code: RefusedOwner}
	}
	p := &effect.Permit{CommandID: o.ID, Kind: "loginCleanup", UserID: row.UserID, Account: row.LoginID, Iss: b.Iss, Sub: b.Sub,
		Rep: b.Rep, BridgeEpoch: b.BridgeEpoch, PinEpoch: b.PinEpoch, KV: b.KV, GrantExp: o.ExpiresAt / 1000, LedgerRow: o.Row}
	last := func(ctx context.Context) error {
		now, err := bindings.BindingFor(ctx, row.UserID, cfg.Network)
		switch {
		case err != nil:
			return err
		case now.Fenced:
			return &TargetError{Code: RefusedFenced}
		case now.Sub != p.Sub || now.Rep != p.Rep || now.BridgeEpoch != p.BridgeEpoch || now.PinEpoch != p.PinEpoch || now.KV != p.KV:
			return &TargetError{Code: RefusedOwner}
		case !time.Now().Before(time.Unix(p.GrantExp, 0)):
			return &TargetError{Code: "expired"}
		}
		return nil
	}
	_, err = l.Cleanup(ctx, CleanupRun{Permit: p, Order: o.ID, LastCheck: last,
		Target: Target{Network: cfg.Network, Row: o.Row, Revision: o.Revision, Iss: o.Iss, Sub: o.Sub, Cleanup: true}}, remover, rows)
	return err
}
