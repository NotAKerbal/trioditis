package ledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
)

// Registrations after install (ADR 0016 of the v2 repository, phase 3 slice 3c-2b; Meta's
// encrypted-chat device, 3l): a write after an account's install that registers something with the
// provider and keeps an id, not idempotent (a second registration is a second device). It is a
// transaction of its own on the install's rules: its own ledger row (kind `device`) made before its
// bytes leave, its material kept and its identity named first, its crossing record at the gate; a
// lost answer settles the row unknown (pending, cleanable) and nothing registers again on its own
// (the registration's site needs the login's permit, which a later connect doesn't have); an
// answered one commits across both stores like an install: step 1 (installing, under the
// account's device pointer), step 2 (the host's `device` row in the same transaction as the
// account's metadata save) and step 3 (installed, the pointer moved, an earlier device superseded).

// Device is one registration after install.
type Device struct {
	// LoginID is the account the device is registered for.
	LoginID string
	// Kind and Policy are its ledger entry's; Identity the fingerprint digest of the id the host
	// made before the step; Material what a cleanup of it needs, kept before the step leaves.
	Kind, Policy, Identity string
	Material               []byte
	// Register is the provider-facing registration, under ctx (the login's permit and the
	// identity): its every byte passes the gate as the device's login effect.
	Register func(ctx context.Context) error
	// Save writes the device's id into the account's metadata, inside step 2's transaction.
	Save func(ctx context.Context) error
}

// DeviceMaterial is the kind a device's material is kept under.
const DeviceMaterial = "device"

// RegisterDevice runs a registration after install under ctx's login permit.
func (l *Ledger) RegisterDevice(ctx context.Context, d Device) error {
	cfg, st := l.config(), l.state()
	if !cfg.Enabled {
		return d.Register(ctx)
	}
	p := effect.Resolve(ctx)
	if p == nil || p.LoginSession == "" {
		return errors.New("ledger: a registration after install needs its login's permit")
	}
	unlock, err := st.locks.Acquire(ctx, AccountLock(cfg.Network, d.LoginID), cfg.Network, []string{d.Identity})
	if err != nil {
		return fmt.Errorf("ledger: waiting for the account's lock: %w", err)
	}
	defer unlock()
	// The row first, then the material keyed by it, before anything leaves.
	base := trust.LedgerRequest{UserID: p.UserID, Network: cfg.Network, Session: p.LoginSession, CommandID: p.CommandID,
		Deadline: deadlineOf(p), Kind: trust.RowKindDevice}
	row, err := l.write(context.WithoutCancel(ctx), "login-effect", base)
	if err != nil {
		return fmt.Errorf("ledger: the device's row: %w", err)
	}
	st.busy.Store(row.ID, struct{}{})
	defer st.busy.Delete(row.ID)
	if err = keepWith(ctx, cfg, p.UserID, row.ID, DeviceMaterial, d.Material); err != nil {
		l.settleDevice(ctx, p.LoginSession)
		return err
	}
	cfg.stall(ctx, "device-before-register")
	if err = d.Register(effect.WithIdentity(ctx, d.Identity)); err != nil {
		// Lost or refused: unknown if its bytes crossed (pending, the device may exist), else
		// failed. Nothing registers again on its own.
		l.settleDevice(ctx, p.LoginSession)
		return err
	}
	cfg.stall(ctx, "device-after-register")
	begin := base
	begin.LoginID, begin.Origin = d.LoginID, trust.OriginMade
	begin.Installed = &trust.EntrySpec{Kind: d.Kind, Step: "install", Policy: d.Policy, Identity: d.Identity}
	row, err = l.write(context.WithoutCancel(ctx), "install-begin", begin)
	if err != nil {
		l.settleDevice(ctx, p.LoginSession)
		return fmt.Errorf("ledger: the device's step 1: %w", err)
	}
	err = cfg.Store.Txn(ctx, func(ctx context.Context) error {
		if err := cfg.Store.CommitLedgerRow(ctx, cfg.Network, d.LoginID, trust.RowKindDevice, row.ID, row.Base.Row, row.Generation); err != nil {
			return err
		}
		return d.Save(ctx)
	})
	if err != nil {
		if _, aerr := l.write(context.WithoutCancel(ctx), "install-abort", trust.LedgerRequest{Network: cfg.Network, Row: row.ID}); aerr != nil {
			cfg.Log.Warn().Str("row", row.ID).Msg("A device's install didn't commit and its settling didn't land; the reconciler settles it")
		}
		return fmt.Errorf("ledger: the device's step 2: %w", err)
	}
	if _, err = l.write(context.WithoutCancel(ctx), "install-finish", trust.LedgerRequest{Network: cfg.Network, Row: row.ID,
		LoginID: d.LoginID, Base: &row.Base}); err != nil {
		cfg.Log.Warn().Str("row", row.ID).Str("code", trust.LedgerCode(err)).Msg("A device's step 3 didn't land; the reconciler finishes it")
	}
	cfg.Log.Info().Str("row", row.ID).Msg("A device registered after install is installed")
	return nil
}

func (l *Ledger) settleDevice(ctx context.Context, session string) {
	cfg := l.config()
	row, err := l.write(context.WithoutCancel(ctx), "login-settle", trust.LedgerRequest{Network: cfg.Network, Session: session, Kind: trust.RowKindDevice})
	if err != nil {
		cfg.Log.Warn().Str("code", trust.LedgerCode(err)).Msg("A device registration's settling didn't land; the reconciler settles it")
		return
	}
	cfg.Log.Info().Str("row", row.ID).Str("state", row.State).Msg("A device registration settled in the ledger")
}

// reconcileDevices compares an account's device rows with its host `device` row, under the
// account's lock: an installing row the host row names is finished (step 3), one it doesn't is
// aborted; an installed row no host row names goes unknown; a host row naming no installed row is
// stale and goes (the device id the account's metadata may still hold acts for no one: its row
// isn't installed). With the account itself gone, its device is lost with it.
func (l *Ledger) reconcileDevices(ctx context.Context, loginID string, rows []*trust.LedgerRow, accountLive bool, out *Reconciled) error {
	cfg, st := l.config(), l.state()
	hostRow, err := cfg.Store.LedgerRow(ctx, cfg.Network, loginID, trust.RowKindDevice)
	named := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	var failed error
	kept := false
	for _, r := range rows {
		if r.Kind != trust.RowKindDevice {
			continue
		}
		if _, busy := st.busy.Load(r.ID); busy {
			kept = kept || (named && hostRow == r.ID)
			continue
		}
		switch {
		case r.State == trust.LedgerInstalling && named && hostRow == r.ID && accountLive:
			if _, err := l.write(ctx, "install-finish", trust.LedgerRequest{Network: cfg.Network, Row: r.ID, LoginID: loginID, Base: &r.Base}); err != nil {
				failed = errors.Join(failed, err)
			} else {
				out.Finished++
			}
			kept = true
		case r.State == trust.LedgerInstalling && !(named && hostRow == r.ID):
			if _, err := l.write(ctx, "install-abort", trust.LedgerRequest{Network: cfg.Network, Row: r.ID}); err != nil {
				failed = errors.Join(failed, err)
			} else {
				out.Aborted++
			}
		case r.State == trust.LedgerInstalled && named && hostRow == r.ID && accountLive:
			kept = true
		case r.State == trust.LedgerInstalled || r.State == trust.LedgerInstalling:
			// No host row names it, or its account is gone: lost (installing: as never committed).
			if _, err := l.write(ctx, "lose", trust.LedgerRequest{Network: cfg.Network, Row: r.ID}); err != nil {
				failed = errors.Join(failed, err)
			} else {
				out.Lost++
			}
		}
	}
	if named && !kept {
		if err := cfg.Store.DeleteLedgerRow(ctx, cfg.Network, loginID, trust.RowKindDevice, hostRow); err != nil {
			return errors.Join(failed, err)
		}
		out.Stale++
	}
	return failed
}
