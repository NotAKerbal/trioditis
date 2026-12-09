package ledger

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ledgerapi"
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

// The connector-facing types are ledgerapi's (a leaf package, so a network's census reaches
// nothing of the ledger's own).
type (
	Outcome  = ledgerapi.Outcome
	Material = ledgerapi.Material
	Remover  = ledgerapi.Remover
)

const (
	Removed = ledgerapi.Removed
	Absent  = ledgerapi.Absent
	Left    = ledgerapi.Left
)

// ErrNoMaterial is a row with no material of the kind asked for.
var ErrNoMaterial = ledgerapi.ErrNoMaterial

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
	// Command is the ledger command's ID (an operator order's ID for an order) and ByOrder which
	// of the two it is: the one command that may resume what it already recorded (resumable). The
	// two IDs' domains overlap, so a record is matched on both.
	Command string
	ByOrder bool
}

// by is the kind of command a target's record names.
func (t Target) by() string {
	if t.ByOrder {
		return trust.CleanupByOrder
	}
	return trust.CleanupBySigned
}

// resumable says the row holds this very command's own record, one revision on from the one the
// command named: a cleanup it crossed (still crossed into cleanup) or a manual-done it recorded.
// That command, redelivered (a host database restored to before it, so its admission runs again in
// full), goes on from its record: the store's write answers it as it stands, the cleanup's removals
// and its settling run for it, and no try is spent. Anything else at that revision (another
// command's record, or the same command's at any other revision, so after anything moved the row
// since, its own settling included) is refused like any stale command.
func resumable(row *trust.LedgerRow, t Target) bool {
	if t.Command == "" || row.CleanupCommand != t.Command || row.CleanupBy != t.by() || row.Revision != t.Revision+1 {
		return false
	}
	if t.Cleanup {
		return row.State == trust.LedgerCleanupCrossed && row.Pending()
	}
	return row.State == trust.LedgerManualDone
}

// CheckTarget is the targeting rule, read uncached: the row's person is the command's, the row is
// on this host's network and in the current trust generation, at the revision named, and in a state
// the command may act on (unknown, superseded, or crossed into cleanup within its three tries,
// with something a cleanup can do, for a cleanup; those for manual-done); a cleanup is also refused
// while a row holding one of the row's keys is installing or installed. The one exception to the
// revision, state, tries and reservation clauses is the command's own record (resumable), checked
// only once the person, network and generation are the command's. It answers the row.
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
	case resumable(row, t):
		return row, nil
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
	if p == nil || p.LedgerRow != run.Target.Row || p.Kind != "loginCleanup" || p.CommandID == "" ||
		run.Target.Command != p.CommandID || run.Target.ByOrder != p.ByOrder || p.ByOrder != (run.Order != "") ||
		(run.Order != "" && run.Order != p.CommandID) {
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
	req := trust.LedgerRequest{Network: cfg.Network, Row: crossed.ID, CommandID: p.CommandID, Order: run.Order, Results: results}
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
	if t.Command != command {
		return nil, errors.New("ledger: a manual-done's target names its own command")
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
	by := trust.CleanupBySigned
	if p.ByOrder {
		by = trust.CleanupByOrder
	}
	if row.State != trust.LedgerCleanupCrossed || row.CleanupCommand != p.CommandID || row.CleanupBy != by ||
		row.Iss != p.Iss || row.Sub != p.Sub {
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
		Rep: b.Rep, BridgeEpoch: b.BridgeEpoch, PinEpoch: b.PinEpoch, KV: b.KV, GrantExp: o.ExpiresAt / 1000, LedgerRow: o.Row,
		ByOrder: true}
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
		Target: Target{Network: cfg.Network, Row: o.Row, Revision: o.Revision, Iss: o.Iss, Sub: o.Sub, Cleanup: true,
			Command: o.ID, ByOrder: true}}, remover, rows)
	return err
}
