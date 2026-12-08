// Trioditis: the install commit's hook in this package (ADR 0016 of the v2 repository, phase 3
// slice 3c-2). An account lives in the host's database (user_login) and its row in the trust
// service's provider-state ledger, so an install is one commit across two stores, ordered by
// the account's pointer: step 1 moves the ledger row to installing (Begin), step 2 writes
// user_login and the host's trioditis_login_ledger row in one database transaction (Commit runs
// inside it, and refuses an install whose base is no longer the account's), step 3 moves the row
// to installed and the pointer to it (Finish). The host sets the ledger once per process, before
// any connector loads; NewLogin fails closed without one, as without the effect gate. The
// account's locks are taken before the install's gate check, so no lease waits on a lock, and
// steps 1 and 2 run under the install lease's context.

package bridgev2

import (
	"context"
	"errors"
	"sync/atomic"

	"maunium.net/go/mautrix/bridgev2/database"
)

// LoginLedger is the host's install module.
type LoginLedger interface {
	// Lock takes the account's lock and its session's key locks, in the one lock order, for the
	// login's permit on ctx. It runs before the install's gate check, so no lease is held while it
	// waits; it gives up at the grant's deadline.
	Lock(ctx context.Context, login *database.UserLogin) (LedgerLock, error)
}

// LedgerLock is an install's locks, held until it finishes or aborts.
type LedgerLock interface {
	// Begin is step 1, under ctx, the install lease's context: refused if that context has ended
	// (the grant's deadline, a fence's revocation). On an error with no install it has released
	// the locks; with one (step 1 landed, then the lease ended), the caller aborts it once its
	// lease has ended.
	Begin(ctx context.Context) (LedgerInstall, error)
	// Release gives the locks up without beginning (the gate refused the install).
	Release()
}

// LedgerInstall is one install between its steps.
type LedgerInstall interface {
	// Commit runs inside step 2's database transaction, before the user_login write: it
	// refuses (rolling the transaction back) unless the account's host row still names the
	// install's base, and writes the host row naming the install's ledger row.
	Commit(ctx context.Context) error
	// Written runs inside step 2's transaction after the user_login write (a check's seam).
	Written(ctx context.Context) error
	// RetryCommit says whether step 2's transaction, which failed with err on its attempt'th try,
	// runs again from fresh reads (a PostgreSQL serialization failure or deadlock, 40001 or
	// 40P01, within a bounded number of tries, while the install lease's context is live), after
	// waiting its backoff on that context (3c-2b). Every statement of step 2 is idempotent with a
	// rolled-back try: the host row is compared with the base again, material is upserted, and
	// user_login is inserted or updated as the first try would have.
	RetryCommit(ctx context.Context, attempt int, err error) bool
	// Finish is step 3, once the transaction has committed. It never fails the install: what
	// doesn't land now is retried, and the account acts for no one until it does.
	Finish(ctx context.Context)
	// Abort settles an install that never committed (step 2 refused or failed, or NewLogin
	// returned before it).
	Abort(ctx context.Context)
}

// ErrLoginLedgerMissing is an install reached with no ledger set: nothing is written.
var ErrLoginLedgerMissing = errors.New("bridgev2: no login ledger installed")

type loginLedgerBox struct{ ledger LoginLedger }

var loginLedger atomic.Pointer[loginLedgerBox]

// SetLoginLedger sets the ledger, once. It panics on nil and on a second call.
func SetLoginLedger(l LoginLedger) {
	if l == nil {
		panic("bridgev2: SetLoginLedger(nil)")
	}
	if !loginLedger.CompareAndSwap(nil, &loginLedgerBox{ledger: l}) {
		panic("bridgev2: SetLoginLedger called twice")
	}
}

// LoginLedgerInstalled says whether the ledger is set.
func LoginLedgerInstalled() bool { return loginLedger.Load() != nil }

func loginLedgerLock(ctx context.Context, login *database.UserLogin) (LedgerLock, error) {
	box := loginLedger.Load()
	if box == nil {
		return nil, ErrLoginLedgerMissing
	}
	return box.ledger.Lock(ctx, login)
}
