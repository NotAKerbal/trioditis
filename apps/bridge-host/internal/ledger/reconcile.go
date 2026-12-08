package ledger

import (
	"context"
	"errors"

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
	Unchecked int // rows or accounts left for the next run (a load or a write that failed)
}

// Reconcile is the install reconciler: it compares the network's rows in the trust store with
// the host's database and leaves them agreeing. It runs at host start, after the connector has
// started and before any login connects (and again in the background, if a run couldn't finish).
// The ledger, not the host, decides what is live:
//
//   - a login open or crossed that no process runs (live says which run here) settles: failed if
//     it never crossed, else unknown;
//   - a row installing that a host row names committed before a crash: its account is loaded
//     (frozen: the gate refuses it until step 3 lands) and step 3 runs; one no host row names
//     never committed, and settles as such (unknown if it crossed, else failed);
//   - a row installed with no host account (a host database restored from before it) goes
//     unknown, the pointer cleared;
//   - a host account whose row isn't installed (superseded, released, unknown, failed, cleaned,
//     or gone), or that has no host row at all, is stale: deleted from the host locally
//     (LogoutRemote false), since what it left at the provider is its row's to clean.
//
// It never removes anything at a provider.
func (l *Ledger) Reconcile(ctx context.Context, br *bridgev2.Bridge, live func(session string) bool) (Reconciled, error) {
	var out Reconciled
	cfg := l.config()
	if !cfg.Enabled {
		return out, nil
	}
	rows, err := cfg.Trust.LedgerRows(ctx, cfg.Network, trust.LedgerOpen, trust.LedgerCrossed, trust.LedgerInstalling, trust.LedgerInstalled)
	if err != nil {
		return out, err
	}
	hostRows, err := cfg.Store.LedgerRows(ctx, cfg.Network)
	if err != nil {
		return out, err
	}
	host := map[string]store.HostLedgerRow{}
	for _, h := range hostRows {
		if h.Kind == store.LedgerKindAccount {
			host[h.LoginID] = h
		}
	}
	installed := map[string]bool{} // row IDs installed once this run is done
	var failed error
	note := func(err error) {
		if err != nil {
			out.Unchecked++
			failed = errors.Join(failed, err)
		}
	}
	for _, r := range rows {
		_, busyRow := l.state().busy.Load(r.ID)
		_, busySession := l.state().busy.Load("session:" + r.LoginSession)
		if busyRow || busySession {
			// Between an install's steps in this process: its own steps finish it.
			installed[r.ID] = true
			continue
		}
		switch r.State {
		case trust.LedgerOpen, trust.LedgerCrossed:
			if live != nil && live(r.LoginSession) {
				continue
			}
			_, err := l.write(ctx, "login-settle", trust.LedgerRequest{Network: cfg.Network, Session: r.LoginSession})
			if err == nil {
				out.Settled++
			}
			note(err)
		case trust.LedgerInstalling:
			h, named := host[r.LoginID]
			if !named || h.LedgerRow != r.ID {
				_, err := l.write(ctx, "install-abort", trust.LedgerRequest{Network: cfg.Network, Row: r.ID})
				if err == nil {
					out.Aborted++
				}
				note(err)
				continue
			}
			// Committed: load the account (its client made, not connected; the gate refuses it
			// until step 3 lands), then step 3.
			ul, err := br.GetExistingUserLoginByID(ctx, networkid.UserLoginID(r.LoginID))
			if err != nil || ul == nil {
				if err == nil {
					err = errors.New("ledger: a committed install's account is missing")
					_, lerr := l.write(ctx, "lose", trust.LedgerRequest{Network: cfg.Network, Row: r.ID})
					if lerr == nil {
						out.Lost++
						continue
					}
				}
				note(err)
				continue
			}
			_, err = l.write(ctx, "install-finish", trust.LedgerRequest{Network: cfg.Network, Row: r.ID, LoginID: r.LoginID, Base: &r.Base})
			switch {
			case err == nil:
				out.Finished++
				installed[r.ID] = true
			case trust.LedgerCode(err) != "":
				// A stale finalizer: its account is the reconciler's to delete below, and its
				// row settles as an install that never committed.
				_, err = l.write(ctx, "lose", trust.LedgerRequest{Network: cfg.Network, Row: r.ID})
				if err == nil {
					out.Lost++
				}
				note(err)
			default:
				note(err)
			}
		case trust.LedgerInstalled:
			h, named := host[r.LoginID]
			exists := false
			if named && h.LedgerRow == r.ID {
				dbLogin, err := br.DB.UserLogin.GetByID(ctx, networkid.UserLoginID(r.LoginID))
				if err != nil {
					note(err)
					installed[r.ID] = true // unchecked: left as it is
					continue
				}
				exists = dbLogin != nil
			}
			if exists {
				installed[r.ID] = true
				continue
			}
			_, err := l.write(ctx, "lose", trust.LedgerRequest{Network: cfg.Network, Row: r.ID})
			if err == nil {
				out.Lost++
			}
			note(err)
		}
	}
	// Stale host accounts: a host row naming a row that isn't installed, and accounts with no
	// host row. The host row goes first: a crash between the two leaves an account with no host
	// row, which the next run deletes the same way.
	for _, h := range host {
		if installed[h.LedgerRow] {
			continue
		}
		if _, busy := l.state().busy.Load(h.LedgerRow); busy {
			continue
		}
		if err := cfg.Store.DeleteLedgerRow(ctx, cfg.Network, h.LoginID, h.Kind, h.LedgerRow); err != nil {
			note(err)
			continue
		}
		note(l.deleteLocally(ctx, br, h.LoginID, &out))
	}
	userIDs, err := br.DB.UserLogin.GetAllUserIDsWithLogins(ctx)
	if err != nil {
		note(err)
	}
	for _, userID := range userIDs {
		logins, err := br.DB.UserLogin.GetAllForUser(ctx, userID)
		if err != nil {
			note(err)
			continue
		}
		for _, dbLogin := range logins {
			if _, err := cfg.Store.LedgerRow(ctx, cfg.Network, string(dbLogin.ID), store.LedgerKindAccount); errors.Is(err, store.ErrNotFound) {
				if l.installingAccount(string(dbLogin.ID)) {
					continue
				}
				note(l.deleteLocally(ctx, br, string(dbLogin.ID), &out))
			} else if err != nil {
				note(err)
			}
		}
	}
	cfg.Log.Info().Int("settled", out.Settled).Int("finished", out.Finished).Int("aborted", out.Aborted).
		Int("lost", out.Lost).Int("stale", out.Stale).Int("unchecked", out.Unchecked).Msg("Ledger reconciled")
	return out, failed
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
