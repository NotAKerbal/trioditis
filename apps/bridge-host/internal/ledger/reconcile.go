package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
)

// Reconciled is what a reconciler run did, by count.
type Reconciled struct {
	Settled   int // logins open or crossed with no process running them: failed or unknown
	Finished  int // committed installs whose step 3 it ran
	Aborted   int // installs no host row names: unknown or failed
	Lost      int // installed rows whose host account is gone: unknown
	Stale     int // host accounts the ledger doesn't hold installed: deleted locally
	Skipped   int // accounts whose lock wasn't free (mid-install, mid-disconnect): the next run's
	Unchecked int // rows or accounts left for the next run (a load or a write that failed)
}

// Reconcile is the install reconciler: it compares the network's rows in the trust store with
// the host's database and leaves them agreeing. It runs at host start, after the connector has
// started and before any login connects, and then every RetryEvery for as long as the host runs
// (so a settling that ran out of retries is finished without a restart). The ledger, not the host,
// decides what is live:
//
//   - a login open or crossed that no process runs (live says which run here) settles: failed if
//     it never crossed, else unknown;
//   - a row installing that a host row names committed before a crash: its account is loaded
//     (frozen: the gate refuses it until step 3 lands) and step 3 runs; one no host row names
//     never committed, and settles as such (unknown if it crossed, else failed);
//   - a row installed with no host account (a host database restored from before it, or a
//     disconnect whose settling didn't land) goes unknown, the pointer cleared;
//   - a host account whose row isn't installed (superseded, released, unknown, failed, cleaned,
//     or gone), or that has no host row at all, is stale: deleted from the host locally
//     (LogoutRemote false), since what it left at the provider is its row's to clean.
//
// Each account is reconciled under its own lock (an install's or a disconnect's, which hold it
// from start to end), with both stores read again under it, so a run on a live host never acts on
// an account mid-install or mid-disconnect, nor on what it read before one finished. An account
// whose lock isn't free within AccountLockWait is left for the next run. It never removes
// anything at a provider.
func (l *Ledger) Reconcile(ctx context.Context, br *bridgev2.Bridge, live func(session string) bool) (Reconciled, error) {
	var out Reconciled
	cfg, st := l.config(), l.state()
	if !cfg.Enabled {
		return out, nil
	}
	var failed error
	note := func(err error) {
		if err != nil {
			out.Unchecked++
			failed = errors.Join(failed, err)
		}
	}
	// Logins with no process running them.
	logins, err := cfg.Trust.LedgerRows(ctx, cfg.Network, trust.LedgerOpen, trust.LedgerCrossed)
	if err != nil {
		return out, err
	}
	for _, r := range logins {
		if live != nil && live(r.LoginSession) {
			continue
		}
		if _, busy := st.busy.Load("session:" + r.LoginSession); busy {
			continue
		}
		if _, busy := st.busy.Load(r.ID); busy {
			continue // a registration after install of this process, between its steps
		}
		// Settled by its own kind: a device registration's row beside its account's (3c-2b).
		kind := ""
		if r.Kind == trust.RowKindDevice {
			kind = r.Kind
		}
		_, err := l.write(ctx, "login-settle", trust.LedgerRequest{Network: cfg.Network, Session: r.LoginSession, Kind: kind})
		if err == nil {
			out.Settled++
		}
		note(err)
	}
	// Every account either store knows of.
	accounts := map[string]bool{}
	rows, err := cfg.Trust.LedgerRows(ctx, cfg.Network, accountStates...)
	if err != nil {
		return out, err
	}
	for _, r := range rows {
		accounts[r.LoginID] = true
	}
	hostRows, err := cfg.Store.LedgerRows(ctx, cfg.Network)
	if err != nil {
		return out, err
	}
	for _, h := range hostRows {
		if h.Kind == store.LedgerKindAccount {
			accounts[h.LoginID] = true
		}
	}
	userIDs, err := br.DB.UserLogin.GetAllUserIDsWithLogins(ctx)
	if err != nil {
		return out, err
	}
	for _, userID := range userIDs {
		dbLogins, err := br.DB.UserLogin.GetAllForUser(ctx, userID)
		if err != nil {
			return out, err
		}
		for _, dl := range dbLogins {
			accounts[string(dl.ID)] = true
		}
	}
	for loginID := range accounts {
		if loginID == "" {
			continue
		}
		waitCtx, cancel := context.WithTimeout(ctx, AccountLockWait)
		unlock, err := st.locks.Acquire(waitCtx, AccountLock(cfg.Network, loginID), cfg.Network, nil)
		cancel()
		if err != nil {
			out.Skipped++
			continue
		}
		note(l.reconcileAccount(ctx, br, loginID, &out))
		unlock()
	}
	// A run that did or left something is told at info; an idle one (every 30 s on a quiet host)
	// only at debug.
	evt := cfg.Log.Debug()
	if out != (Reconciled{}) {
		evt = cfg.Log.Info()
	}
	evt.Int("settled", out.Settled).Int("finished", out.Finished).Int("aborted", out.Aborted).
		Int("lost", out.Lost).Int("stale", out.Stale).Int("skipped", out.Skipped).Int("unchecked", out.Unchecked).
		Msg("Ledger reconciled")
	return out, failed
}

// accountStates are the states of an account's rows the reconciler compares with the host.
var accountStates = []string{trust.LedgerInstalling, trust.LedgerInstalled, trust.LedgerDisconnecting}

// AccountLockWait is how long a reconciler run waits for one account's lock before leaving it for
// the next run. A variable so tests can shorten it.
var AccountLockWait = 2 * time.Second

// reconcileAccount reconciles one account, its lock held: both stores read again here.
func (l *Ledger) reconcileAccount(ctx context.Context, br *bridgev2.Bridge, loginID string, out *Reconciled) error {
	cfg, st := l.config(), l.state()
	rows, err := cfg.Trust.LedgerRowsFor(ctx, cfg.Network, loginID, accountStates...)
	if err != nil {
		return err
	}
	hostRow, err := cfg.Store.LedgerRow(ctx, cfg.Network, loginID, store.LedgerKindAccount)
	named := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	dbLogin, err := br.DB.UserLogin.GetByID(ctx, networkid.UserLoginID(loginID))
	if err != nil {
		return err
	}
	var failed error
	// The account's devices registered after install (3c-2b), alike, under the same lock.
	if err := l.reconcileDevices(ctx, loginID, rows, dbLogin != nil, out); err != nil {
		failed = errors.Join(failed, err)
	}
	kept := false // the host row names a row installed and the account exists
	for _, r := range rows {
		if r.Kind == trust.RowKindDevice {
			continue
		}
		if _, busy := st.busy.Load(r.ID); busy {
			// Between an install's steps in this process (it holds no lock now only while it
			// retries step 3 in the background, and then it holds this one): its own steps finish it.
			kept = kept || (named && hostRow == r.ID)
			continue
		}
		switch r.State {
		case trust.LedgerInstalling:
			if !named || hostRow != r.ID {
				if _, err := l.write(ctx, "install-abort", trust.LedgerRequest{Network: cfg.Network, Row: r.ID}); err != nil {
					failed = errors.Join(failed, err)
				} else {
					out.Aborted++
				}
				continue
			}
			if dbLogin == nil {
				if _, err := l.write(ctx, "lose", trust.LedgerRequest{Network: cfg.Network, Row: r.ID}); err != nil {
					failed = errors.Join(failed, err)
				} else {
					out.Lost++
				}
				continue
			}
			// Committed: load the account (its client made, not connected; the gate refuses it
			// until step 3 lands), then step 3.
			if ul, err := br.GetExistingUserLoginByID(ctx, networkid.UserLoginID(loginID)); err != nil || ul == nil {
				failed = errors.Join(failed, fmt.Errorf("ledger: loading a committed install's account: %w", err))
				kept = true // left frozen for the next run
				continue
			}
			_, err := l.write(ctx, "install-finish", trust.LedgerRequest{Network: cfg.Network, Row: r.ID, LoginID: loginID, Base: &r.Base})
			switch {
			case err == nil:
				out.Finished++
				kept = true
			case trust.LedgerCode(err) != "":
				// A stale finalizer: its account is deleted below, and its row settles as an
				// install that never committed.
				if _, err := l.write(ctx, "lose", trust.LedgerRequest{Network: cfg.Network, Row: r.ID}); err != nil {
					failed = errors.Join(failed, err)
				} else {
					out.Lost++
				}
			default:
				failed = errors.Join(failed, err)
				kept = true
			}
		case trust.LedgerDisconnecting:
			// A disconnect that didn't finish (a crash, or its settling out of retries): whatever
			// its logout came to isn't known here, so unknown; its account is deleted locally below
			// and never connects again.
			if _, err := l.write(ctx, "disconnect-settle", trust.LedgerRequest{Network: cfg.Network, Row: r.ID, Outcome: trust.LedgerUnknown}); err != nil {
				failed = errors.Join(failed, err)
			} else {
				out.Lost++
			}
		case trust.LedgerInstalled:
			if named && hostRow == r.ID && dbLogin != nil {
				kept = true
				continue
			}
			if _, err := l.write(ctx, "lose", trust.LedgerRequest{Network: cfg.Network, Row: r.ID}); err != nil {
				failed = errors.Join(failed, err)
				if named && hostRow == r.ID {
					kept = true // not settled: leave the host side as it is for the next run
				}
			} else {
				out.Lost++
			}
		}
	}
	if kept {
		return failed
	}
	// Stale: the host row first, so a crash in between leaves an account with no host row,
	// deleted the same way next time.
	if named {
		if err := cfg.Store.DeleteLedgerRow(ctx, cfg.Network, loginID, store.LedgerKindAccount, hostRow); err != nil {
			return errors.Join(failed, err)
		}
	}
	if dbLogin != nil {
		if l.installingAccount(loginID) {
			return failed
		}
		if err := l.deleteLocally(ctx, br, loginID, out); err != nil {
			return errors.Join(failed, err)
		}
	} else if named {
		out.Stale++
	}
	return failed
}

// installingAccount says an install of this process is between its steps for the account.
func (l *Ledger) installingAccount(loginID string) bool {
	found := false
	l.state().inflight.Range(func(_, v any) bool {
		if v.(string) == loginID {
			found = true
			return false
		}
		return true
	})
	return found
}

// deleteLocally deletes a stale account from the host: bridgev2's Delete with no remote logout
// (its session stays at the provider, which its row's cleanup owns).
func (l *Ledger) deleteLocally(ctx context.Context, br *bridgev2.Bridge, loginID string, out *Reconciled) error {
	ul, err := br.GetExistingUserLoginByID(ctx, networkid.UserLoginID(loginID))
	if err != nil {
		return err
	}
	if ul != nil {
		ul.Delete(ctx, status.BridgeState{StateEvent: status.StateLoggedOut, Reason: "TRIODITIS_LEDGER_STALE"},
			bridgev2.DeleteOpts{LogoutRemote: false, BlockingCleanup: true})
	}
	out.Stale++
	l.config().Log.Info().Msg("Ledger: a stale host account was deleted locally")
	return nil
}
