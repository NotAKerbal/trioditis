package connector

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ledger"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
)

// The ledger commands (ADR 0016 of the v2 repository, phase 3 slice 3c-2b): a `loginCleanup`
// runs a granted cleanup of one provider-state ledger row; a `manualDone` records the person's
// word that they removed what a row warned about. Both name a row's ID and revision and nothing
// else, and both are held to the targeting rule at admission (Prepare) and again at the last
// check, reading the row uncached: the row is the command's person's (a cleanup grant proves who
// signed, not whose row it is), on this host's network, in the current trust generation, at the
// revision named, and in a state the command may act on.

// ledgerTarget is what a ledger command names, for the person it was admitted under.
func (c *Connector) ledgerTarget(cmd *protocol.Command) ledger.Target {
	t := ledger.Target{Network: c.Network, Row: cmd.LedgerRow, Revision: cmd.LedgerRevision,
		Cleanup: cmd.Type == protocol.CommandLoginCleanup, Command: cmd.CommandID}
	if a := cmd.Admitted; a != nil {
		t.Iss, t.Sub = a.Iss, a.Sub
	}
	return t
}

// ledgerRefusal is a ledger command refused: its reason logged on the host (a code), the relay
// told only the coarse code.
func ledgerRefusal(ctx context.Context, err error) error {
	var t *ledger.TargetError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &t):
		return refusal(ctx, http.StatusConflict, protocol.ErrInvalidCommand, t.Code)
	case errors.Is(err, ledger.ErrUnavailable):
		return refusal(ctx, http.StatusServiceUnavailable, protocol.ErrTrustUnavailable, "trust_unavailable")
	}
	var cmdErr *CommandError
	if errors.As(err, &cmdErr) {
		return err
	}
	return refusal(ctx, http.StatusServiceUnavailable, protocol.ErrTrustUnavailable, "ledger")
}

// ledgerCommandsOK says this host takes ledger commands: core mode at the gate, with the signed
// command's admission.
func (c *Connector) ledgerCommandsOK(cmd *protocol.Command) error {
	if !c.atGate() || cmd.Admitted == nil || cmd.LedgerRow == "" {
		return conflict(protocol.ErrUnsupported, "ledger commands run only at the gate, signed")
	}
	return nil
}

// cleanupsRun counts cleanups this connector has finished running (tests wait on it).
var cleanupsRun atomic.Int64

// lastRefused counts cleanups refused at their last check (or by their crossing), by code.
var lastRefused sync.Map // code → *atomic.Int64

// LastCheckRefusals is how many cleanups this process refused at their last check, by code
// (tests).
func LastCheckRefusals(code string) int64 {
	if n, ok := lastRefused.Load(code); ok {
		return n.(*atomic.Int64).Load()
	}
	return 0
}

// CleanupsRun is how many cleanups this process has finished running, refused or not.
func CleanupsRun() int64 { return cleanupsRun.Load() }

// Remover is the network connector's cleanup, if it has one (the host's operator orders use it).
func (c *Connector) Remover() ledger.Remover { return c.remover() }

// remover is the network connector's cleanup, if it has one.
func (c *Connector) remover() ledger.Remover {
	if c.Bridge == nil {
		return nil
	}
	r, _ := c.Bridge.Network.(ledger.Remover)
	return r
}

func (c *Connector) handleLoginCleanup(ctx context.Context, cmd *protocol.Command, check bool) error {
	if err := c.ledgerCommandsOK(cmd); err != nil {
		return err
	}
	remover := c.remover()
	if remover == nil {
		return conflict(protocol.ErrUnsupported, "this network has no cleanup")
	}
	target := c.ledgerTarget(cmd)
	if check {
		_, err := ledger.CheckTarget(ctx, c.Trust, target)
		return ledgerRefusal(ctx, err)
	}
	permit := permitFor(cmd)
	// The connector's own logger: the worker's context carries none, and a refusal at the last
	// check must be in the host's log like one at admission.
	log := c.Log.With().Str("signed_command_id", cmd.CommandID).Str("kind", "loginCleanup").Logger()
	ledger.Process().Go(func() {
		defer cleanupsRun.Add(1)
		bg := log.WithContext(c.Bridge.BackgroundCtx)
		// The last check under the row's locks: the verifier's (the binding, the epochs, the
		// grant's deadline) and the fence, before the crossing.
		last := func(ctx context.Context) error {
			if err := c.lastCheck(ctx, cmd); err != nil {
				return err
			}
			b, err := c.Trust.BindingFor(ctx, cmd.UserID, c.Network)
			if err != nil {
				return ledger.ErrUnavailable
			}
			if b.Fenced {
				return &ledger.TargetError{Code: ledger.RefusedFenced}
			}
			return nil
		}
		row, err := ledger.Process().Cleanup(bg, ledger.CleanupRun{Permit: permit, Target: target, LastCheck: last}, remover, c.Trust)
		if err != nil {
			// Refused at the last check (or by the crossing): logged with its reason, as admission's.
			code := "other"
			var te *ledger.TargetError
			var ce *CommandError
			if errors.As(err, &te) {
				code = te.Code
			} else if errors.As(err, &ce) {
				code = ce.Detail
			}
			n, _ := lastRefused.LoadOrStore(code, new(atomic.Int64))
			n.(*atomic.Int64).Add(1)
			_ = ledgerRefusal(bg, err)
			return
		}
		log.Info().Str("row", row.ID).Str("state", row.State).Msg("Cleanup ran")
	})
	return nil
}

func (c *Connector) handleManualDone(ctx context.Context, cmd *protocol.Command, check bool) error {
	if err := c.ledgerCommandsOK(cmd); err != nil {
		return err
	}
	target := c.ledgerTarget(cmd)
	if check {
		_, err := ledger.CheckTarget(ctx, c.Trust, target)
		return ledgerRefusal(ctx, err)
	}
	row, err := ledger.Process().ManualDone(ctx, cmd.CommandID, target, c.Trust)
	if err != nil {
		return ledgerRefusal(ctx, err)
	}
	c.Log.Info().Str("signed_command_id", cmd.CommandID).Str("row", row.ID).Str("state", row.State).Msg("Manual-done recorded")
	if row.State != trust.LedgerManualDone {
		return conflict(protocol.ErrInvalidCommand, "the row wasn't settled")
	}
	return nil
}
