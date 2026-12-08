package trust

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/fingerprint"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// The provider-state ledger (ADR 0016 of the v2 repository, phase 3 slice 3c-2; gap 1, gap 23):
// what a login may have left at a provider, kept here and not in a host's database, so it
// outlives every restore that leaves the trust disk in place. A row is made at a login's first
// provider-facing effect; its first state-changing byte crosses it (the login is then poisoned:
// whatever ends it short of an install is `unknown`, never `failed`); its install is one commit
// across two stores, ordered by the account pointer; a later install of the same account
// supersedes or releases it. Every change is a compare-and-set on the row's state (and, where a
// caller names one, its revision) in one store transaction, and raises the row's revision.

// The ledger's wire types and constants are trustproto's (the hosts read and write them).
type (
	LedgerError = trustproto.LedgerError
	LedgerEntry = trustproto.LedgerEntry
	LedgerRow   = trustproto.LedgerRow
	Pointer     = trustproto.Pointer
	EntrySpec   = trustproto.EntrySpec
)

const (
	LedgerOpen           = trustproto.LedgerOpen
	LedgerCrossed        = trustproto.LedgerCrossed
	LedgerInstalling     = trustproto.LedgerInstalling
	LedgerInstalled      = trustproto.LedgerInstalled
	LedgerFailed         = trustproto.LedgerFailed
	LedgerUnknown        = trustproto.LedgerUnknown
	LedgerCleaned        = trustproto.LedgerCleaned
	LedgerSuperseded     = trustproto.LedgerSuperseded
	LedgerReleased       = trustproto.LedgerReleased
	LedgerCleanupCrossed = trustproto.LedgerCleanupCrossed
	LedgerAbsent         = trustproto.LedgerAbsent
	LedgerManualDone     = trustproto.LedgerManualDone
	LedgerDisconnecting  = trustproto.LedgerDisconnecting

	EntryLive           = trustproto.EntryLive
	EntryPending        = trustproto.EntryPending
	EntryReleased       = trustproto.EntryReleased
	EntryCleanupCrossed = trustproto.EntryCleanupCrossed
	EntryCleaned        = trustproto.EntryCleaned
	EntryAbsent         = trustproto.EntryAbsent
	EntryManualDone     = trustproto.EntryManualDone

	PolicyConfirmed  = trustproto.PolicyConfirmed
	PolicyBestEffort = trustproto.PolicyBestEffort
	PolicyManual     = trustproto.PolicyManual
	PolicyNone       = trustproto.PolicyNone

	OriginMade   = trustproto.OriginMade
	OriginPasted = trustproto.OriginPasted
)

// RowKindAccount is an account's row (a device registered after install, 3l, is `device`).
const RowKindAccount = "account"

// MaxCleanupTries is how many cleanups a row's warning sends before it falls to manual.
const MaxCleanupTries = 3

// Errors a ledger write is refused with. Each is a LedgerError with its code.
var (
	ErrLedgerNotFound   = &LedgerError{Code: "not_found"}
	ErrLedgerState      = &LedgerError{Code: "state"}
	ErrLedgerRevision   = &LedgerError{Code: "revision"}
	ErrLedgerOwner      = &LedgerError{Code: "owner"}
	ErrLedgerInstalling = &LedgerError{Code: "installing"}
	ErrLedgerReserved   = &LedgerError{Code: "reserved"}
	ErrLedgerStale      = &LedgerError{Code: "stale"}
	ErrLedgerTries      = &LedgerError{Code: "tries"}
	ErrLedgerBadRequest = &LedgerError{Code: "bad_request"}
)

// LedgerCode is a ledger refusal's code, or "" for another error.
func LedgerCode(err error) string {
	var e *LedgerError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

const ledgerSchema = `
CREATE TABLE trust_ledger_row (
	seq           INTEGER PRIMARY KEY AUTOINCREMENT,
	id            TEXT    NOT NULL UNIQUE,
	generation    BIGINT  NOT NULL,
	revision      BIGINT  NOT NULL,
	iss           TEXT    NOT NULL,
	sub           TEXT    NOT NULL,
	user_id       TEXT    NOT NULL,
	network       TEXT    NOT NULL,
	kind          TEXT    NOT NULL,
	login_session TEXT    NOT NULL,
	command_id    TEXT    NOT NULL,
	login_id      TEXT    NOT NULL DEFAULT '',
	state         TEXT    NOT NULL,
	crossed       BOOLEAN NOT NULL DEFAULT FALSE,
	step          TEXT    NOT NULL DEFAULT '',
	origin        TEXT    NOT NULL DEFAULT '',
	fingerprint   TEXT    NOT NULL DEFAULT '',
	base_row      TEXT    NOT NULL DEFAULT '',
	base_revision BIGINT  NOT NULL DEFAULT 0,
	tries         BIGINT  NOT NULL DEFAULT 0,
	deadline      BIGINT  NOT NULL,
	created_at    BIGINT  NOT NULL,
	updated_at    BIGINT  NOT NULL,
	UNIQUE (network, kind, login_session)
);
CREATE INDEX trust_ledger_row_account ON trust_ledger_row (network, login_id, state);
CREATE INDEX trust_ledger_row_person ON trust_ledger_row (iss, sub, state);
CREATE TABLE trust_ledger_entry (
	row_id   TEXT    NOT NULL,
	idx      INTEGER NOT NULL,
	kind     TEXT    NOT NULL,
	step     TEXT    NOT NULL,
	policy   TEXT    NOT NULL,
	identity TEXT    NOT NULL DEFAULT '',
	state    TEXT    NOT NULL,
	effect   TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (row_id, idx)
);
CREATE UNIQUE INDEX trust_ledger_entry_effect ON trust_ledger_entry (row_id, effect) WHERE effect <> '';
CREATE INDEX trust_ledger_entry_identity ON trust_ledger_entry (identity);
CREATE TABLE trust_ledger_pointer (
	network  TEXT   NOT NULL,
	login_id TEXT   NOT NULL,
	row_id   TEXT   NOT NULL,
	revision BIGINT NOT NULL,
	PRIMARY KEY (network, login_id)
);
CREATE TABLE trust_ledger_reservation (
	network  TEXT   NOT NULL,
	key      TEXT   NOT NULL,
	revision BIGINT NOT NULL,
	PRIMARY KEY (network, key)
)`

func validEntry(e EntrySpec) bool {
	return tokenish(e.Kind, 32) && tokenish(e.Step, 64) &&
		(e.Policy == PolicyConfirmed || e.Policy == PolicyBestEffort || e.Policy == PolicyManual || e.Policy == PolicyNone) &&
		(e.Identity == "" || fingerprint.Digest(e.Identity).Valid())
}

// tokenish is a short printable ASCII name: kinds, steps, sessions, command and login IDs.
func tokenish(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	for _, r := range s {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

func newRowID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func nowMs() int64 { return time.Now().UnixMilli() }

const rowColumns = `id, seq, generation, revision, iss, sub, user_id, network, kind, login_session, command_id,
	login_id, state, crossed, step, origin, fingerprint, base_row, base_revision, tries, deadline, created_at, updated_at,
	disconnect_command`

func scanRow(row interface{ Scan(...any) error }) (*LedgerRow, error) {
	var r LedgerRow
	err := row.Scan(&r.ID, &r.Seq, &r.Generation, &r.Revision, &r.Iss, &r.Sub, &r.UserID, &r.Network, &r.Kind,
		&r.LoginSession, &r.CommandID, &r.LoginID, &r.State, &r.Crossed, &r.Step, &r.Origin, &r.Fingerprint,
		&r.Base.Row, &r.Base.Revision, &r.Tries, &r.Deadline, &r.CreatedAt, &r.UpdatedAt, &r.DisconnectCommand)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrLedgerNotFound
	}
	return &r, err
}

func (s *Store) entries(ctx context.Context, rowID string) ([]LedgerEntry, error) {
	rows, err := s.db.Query(ctx, `SELECT idx, kind, step, policy, identity, state FROM trust_ledger_entry WHERE row_id=$1 ORDER BY idx`, rowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LedgerEntry
	for rows.Next() {
		var e LedgerEntry
		if err = rows.Scan(&e.Index, &e.Kind, &e.Step, &e.Policy, &e.Identity, &e.State); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) ledgerRow(ctx context.Context, where string, args ...any) (*LedgerRow, error) {
	r, err := scanRow(s.db.QueryRow(ctx, `SELECT `+rowColumns+` FROM trust_ledger_row WHERE `+where, args...))
	if err != nil {
		return nil, err
	}
	if r.Entries, err = s.entries(ctx, r.ID); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *Store) ledgerRows(ctx context.Context, where string, args ...any) ([]*LedgerRow, error) {
	rows, err := s.db.Query(ctx, `SELECT `+rowColumns+` FROM trust_ledger_row WHERE `+where+` ORDER BY seq`, args...)
	if err != nil {
		return nil, err
	}
	var out []*LedgerRow
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	for _, r := range out {
		if r.Entries, err = s.entries(ctx, r.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// LedgerRowByID reads one row.
func (s *Store) LedgerRowByID(ctx context.Context, id string) (*LedgerRow, error) {
	return s.ledgerRow(ctx, `id=$1`, id)
}

// LoginRow is a login session's account row on a network.
func (s *Store) LoginRow(ctx context.Context, network, session string) (*LedgerRow, error) {
	return s.ledgerRow(ctx, `network=$1 AND kind=$2 AND login_session=$3`, network, RowKindAccount, session)
}

// LedgerRows lists a network's rows in the given states (every state if none), in creation
// order.
func (s *Store) LedgerRows(ctx context.Context, network string, states ...string) ([]*LedgerRow, error) {
	if len(states) == 0 {
		return s.ledgerRows(ctx, `network=$1`, network)
	}
	args := []any{network}
	marks := make([]string, len(states))
	for i, st := range states {
		args = append(args, st)
		marks[i] = fmt.Sprintf("$%d", i+2)
	}
	return s.ledgerRows(ctx, `network=$1 AND state IN (`+strings.Join(marks, ",")+`)`, args...)
}

// LedgerRowsFor lists one account's rows (by login ID) on a network in the given states (every
// state if none), in creation order.
func (s *Store) LedgerRowsFor(ctx context.Context, network, loginID string, states ...string) ([]*LedgerRow, error) {
	args := []any{network, loginID}
	where := `network=$1 AND login_id=$2`
	if len(states) > 0 {
		marks := make([]string, len(states))
		for i, st := range states {
			args = append(args, st)
			marks[i] = fmt.Sprintf("$%d", i+3)
		}
		where += ` AND state IN (` + strings.Join(marks, ",") + `)`
	}
	return s.ledgerRows(ctx, where, args...)
}

// AccountPointer reads an account's pointer, and whether a row is installing for it.
func (s *Store) AccountPointer(ctx context.Context, network, loginID string) (Pointer, bool, error) {
	p, err := s.pointer(ctx, network, loginID)
	if err != nil {
		return p, false, err
	}
	var n int
	err = s.db.QueryRow(ctx, `SELECT COUNT(*) FROM trust_ledger_row WHERE network=$1 AND login_id=$2 AND state=$3`,
		network, loginID, LedgerInstalling).Scan(&n)
	return p, n > 0, err
}

func (s *Store) pointer(ctx context.Context, network, loginID string) (Pointer, error) {
	var p Pointer
	err := s.db.QueryRow(ctx, `SELECT row_id, revision FROM trust_ledger_pointer WHERE network=$1 AND login_id=$2`,
		network, loginID).Scan(&p.Row, &p.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return Pointer{}, nil
	}
	return p, err
}

// setPointer moves an account's pointer, raising its revision. Only a caller that compared the
// pointer in the same transaction calls it.
func (s *Store) setPointer(ctx context.Context, network, loginID, row string, prev Pointer) error {
	_, err := s.db.Exec(ctx, `INSERT INTO trust_ledger_pointer (network, login_id, row_id, revision) VALUES ($1, $2, $3, $4)
		ON CONFLICT (network, login_id) DO UPDATE SET row_id=excluded.row_id, revision=excluded.revision`,
		network, loginID, row, prev.Revision+1)
	return err
}

// generation is the trust generation rows are made under (the store's marker), 0 for a blank
// store.
func (s *Store) generation(ctx context.Context) (int64, error) {
	m, err := s.meta(ctx)
	if err != nil || m == nil {
		return 0, err
	}
	return m.Generation, nil
}

// save writes a row's columns back with its revision raised, compared with the revision read:
// the store's writer lock and the transaction serialize writes, so this fails only on a bug, and
// then nothing of the transaction lands.
func (s *Store) save(ctx context.Context, r *LedgerRow) error {
	r.UpdatedAt = nowMs()
	res, err := s.db.Exec(ctx, `UPDATE trust_ledger_row SET revision=revision+1, login_id=$3, state=$4, crossed=$5, step=$6,
		origin=$7, fingerprint=$8, base_row=$9, base_revision=$10, tries=$11, updated_at=$12, disconnect_command=$13
		WHERE id=$1 AND revision=$2`,
		r.ID, r.Revision, r.LoginID, r.State, r.Crossed, r.Step, r.Origin, r.Fingerprint, r.Base.Row, r.Base.Revision,
		r.Tries, r.UpdatedAt, r.DisconnectCommand)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrLedgerRevision
	}
	r.Revision++
	return nil
}

func (s *Store) addEntry(ctx context.Context, r *LedgerRow, e EntrySpec) error {
	return s.addEntryFor(ctx, r, e, "")
}

// addEntryFor adds an entry for one effect (its ID, "" for none): an effect's entry is added once.
func (s *Store) addEntryFor(ctx context.Context, r *LedgerRow, e EntrySpec, effect string) error {
	idx := len(r.Entries)
	_, err := s.db.Exec(ctx, `INSERT INTO trust_ledger_entry (row_id, idx, kind, step, policy, identity, state, effect) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		r.ID, idx, e.Kind, e.Step, e.Policy, e.Identity, EntryLive, effect)
	if err == nil {
		r.Entries = append(r.Entries, LedgerEntry{Index: idx, Kind: e.Kind, Step: e.Step, Policy: e.Policy, Identity: e.Identity, State: EntryLive})
	}
	return err
}

func (s *Store) setEntry(ctx context.Context, r *LedgerRow, idx int, state, identity, policy string) error {
	_, err := s.db.Exec(ctx, `UPDATE trust_ledger_entry SET state=$3, identity=$4, policy=$5 WHERE row_id=$1 AND idx=$2`,
		r.ID, idx, state, identity, policy)
	if err == nil {
		r.Entries[idx].State, r.Entries[idx].Identity, r.Entries[idx].Policy = state, identity, policy
	}
	return err
}

// moveEntries moves every entry in one of from to: to (a pasted session's `none` entries go
// `released` where they would go `pending`).
func (s *Store) moveEntries(ctx context.Context, r *LedgerRow, to string, from ...string) error {
	for i, e := range r.Entries {
		if !slices.Contains(from, e.State) {
			continue
		}
		target := to
		if to == EntryPending && e.Policy == PolicyNone {
			target = EntryReleased
		}
		if err := s.setEntry(ctx, r, i, target, e.Identity, e.Policy); err != nil {
			return err
		}
	}
	return nil
}

// bump raises the reservation records of keys on a network: every write that sets a row's keys,
// or moves a row with keys into or out of installing, installed or cleanup-crossed, does, so
// two such writes on one key serialize on its record.
func (s *Store) bump(ctx context.Context, network string, keys []string) error {
	for _, k := range keys {
		if _, err := s.db.Exec(ctx, `INSERT INTO trust_ledger_reservation (network, key, revision) VALUES ($1, $2, 1)
			ON CONFLICT (network, key) DO UPDATE SET revision=trust_ledger_reservation.revision+1`, network, k); err != nil {
			return err
		}
	}
	return nil
}

// holders are the other rows on a network with an entry whose identity is one of keys.
func (s *Store) holders(ctx context.Context, network, self string, keys []string) ([]*LedgerRow, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	args := []any{network, self}
	marks := make([]string, len(keys))
	for i, k := range keys {
		args = append(args, k)
		marks[i] = fmt.Sprintf("$%d", i+3)
	}
	return s.ledgerRows(ctx, `network=$1 AND id<>$2 AND id IN (SELECT row_id FROM trust_ledger_entry WHERE identity IN (`+
		strings.Join(marks, ",")+`))`, args...)
}

// LoginEffect is a login's provider-facing effect as the gate reports it, before its bytes leave.
type LoginEffect struct {
	Iss, Sub, UserID string
	Network          string
	Session          string
	CommandID        string
	// Deadline is the login's deadline (Unix milliseconds): past it, a row that crossed or is
	// installing is pending even before anything settles it.
	Deadline int64
	// Cross is the entry a state-changing step adds; nil for a step that leaves nothing the
	// provider keeps (a dial, an acknowledgment).
	Cross *EntrySpec
	// Effect names the one effect (random, per gate check): a write retried after its answer was
	// lost adds its entry once.
	Effect string
}

func (e *LoginEffect) valid() bool {
	return e.Iss != "" && e.Sub != "" && tokenish(e.UserID, 128) && fenceScope.MatchString(e.Network) &&
		e.Network != AllNetworks && tokenish(e.Session, 128) && tokenish(e.CommandID, 128) && e.Deadline > 0 &&
		(e.Cross == nil || validEntry(*e.Cross)) && (e.Effect == "" || tokenish(e.Effect, 64))
}

// openRow finds the login's row, making it `open` if there is none; another person's is refused,
// and so is one in any state but open or crossed (a settled login is over: another needs a new
// connect command, so a new session).
func (s *Store) openRow(ctx context.Context, e *LoginEffect) (*LedgerRow, error) {
	r, err := s.LoginRow(ctx, e.Network, e.Session)
	switch {
	case errors.Is(err, ErrLedgerNotFound):
		gen, err := s.generation(ctx)
		if err != nil {
			return nil, err
		}
		now := nowMs()
		r = &LedgerRow{ID: newRowID(), Generation: gen, Revision: 1, Iss: e.Iss, Sub: e.Sub, UserID: e.UserID,
			Network: e.Network, Kind: RowKindAccount, LoginSession: e.Session, CommandID: e.CommandID, State: LedgerOpen,
			Deadline: e.Deadline, CreatedAt: now, UpdatedAt: now}
		if _, err = s.db.Exec(ctx, `INSERT INTO trust_ledger_row (id, generation, revision, iss, sub, user_id, network, kind,
			login_session, command_id, state, deadline, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			r.ID, r.Generation, r.Revision, r.Iss, r.Sub, r.UserID, r.Network, r.Kind, r.LoginSession, r.CommandID, r.State,
			r.Deadline, r.CreatedAt, r.UpdatedAt); err != nil {
			return nil, err
		}
		return s.LedgerRowByID(ctx, r.ID)
	case err != nil:
		return nil, err
	case r.Iss != e.Iss || r.Sub != e.Sub || r.UserID != e.UserID:
		return nil, ErrLedgerOwner
	case r.State != LedgerOpen && r.State != LedgerCrossed:
		return nil, ErrLedgerState
	}
	return r, nil
}

// RecordLoginEffect is the gate's ledger write for a login effect, durable before the gate
// returns: the row is made at the login's first provider-facing effect, and a state-changing
// step adds its entry and crosses it (its crossing record), from which the login is poisoned.
// A login whose row has settled (failed, unknown, or anything past) is refused: nothing of it
// reaches the provider again.
func (s *Store) RecordLoginEffect(ctx context.Context, e LoginEffect) (*LedgerRow, error) {
	if !e.valid() {
		return nil, ErrLedgerBadRequest
	}
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.openRow(ctx, &e)
		if err != nil {
			return err
		}
		if e.Cross != nil && e.Effect != "" {
			var n int
			if err = s.db.QueryRow(ctx, `SELECT COUNT(*) FROM trust_ledger_entry WHERE row_id=$1 AND effect=$2`, r.ID, e.Effect).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				out = r // crossed already: a retry whose answer was lost
				return nil
			}
		}
		if e.Cross != nil {
			if err = s.addEntryFor(ctx, r, *e.Cross, e.Effect); err != nil {
				return err
			}
			if !r.Crossed {
				r.Step = e.Cross.Step
			}
			r.State, r.Crossed = LedgerCrossed, true
			if err = s.save(ctx, r); err != nil {
				return err
			}
			if e.Cross.Identity != "" {
				if err = s.bump(ctx, r.Network, []string{e.Cross.Identity}); err != nil {
					return err
				}
			}
		}
		out = r
		return nil
	})
	return out, err
}

// SettleLogin ends a login that didn't install: `failed` if nothing state-changing of it may have
// left (no crossing record), else `unknown`, its entries pending (poisoned). A row past open and
// crossed is left as it is (an install settles its own); the answer is the row as it stands.
func (s *Store) SettleLogin(ctx context.Context, network, session string) (*LedgerRow, error) {
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LoginRow(ctx, network, session)
		if err != nil {
			return err
		}
		out = r
		switch r.State {
		case LedgerOpen:
			r.State = LedgerFailed
		case LedgerCrossed:
			r.State = LedgerUnknown
			if err = s.moveEntries(ctx, r, EntryPending, EntryLive); err != nil {
				return err
			}
		default:
			return nil
		}
		return s.save(ctx, r)
	})
	return out, err
}

// Begin is step 1 of an install.
type Begin struct {
	LoginEffect
	LoginID string
	Origin  string
	// Session is the installed session's entry: its kind, policy and identity (its fingerprint).
	Session EntrySpec
}

// BeginInstall is step 1: the login's row goes `installing` with its login ID, origin and
// fingerprint, recording as its base the account's pointer as read in the same write. Refused
// for any state but open or crossed, while another row is installing for the account, and by
// the fingerprint reservation (a row holding one of its keys crossed into cleanup, or another
// person's pending row holding one). In the same write, a pending entry of the same person and
// network whose kind and identity equal one the new row holds is adopted (released: the install
// now holds exactly that thing); a row with nothing left pending is released.
func (s *Store) BeginInstall(ctx context.Context, b Begin) (*LedgerRow, error) {
	if !b.LoginEffect.valid() || !tokenish(b.LoginID, 256) || (b.Origin != OriginMade && b.Origin != OriginPasted) ||
		!validEntry(b.Session) || b.Session.Identity == "" {
		return nil, ErrLedgerBadRequest
	}
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		// Landed already (a retry whose answer was lost): the same login's row installing this
		// account and session, by the same person.
		if r, err := s.LoginRow(ctx, b.Network, b.LoginEffect.Session); err == nil && r.State == LedgerInstalling &&
			r.LoginID == b.LoginID && r.Fingerprint == b.Session.Identity && r.Iss == b.Iss && r.Sub == b.Sub {
			out = r
			return nil
		}
		r, err := s.openRow(ctx, &b.LoginEffect)
		if err != nil {
			return err
		}
		_, installing, err := s.AccountPointer(ctx, b.Network, b.LoginID)
		if err != nil {
			return err
		}
		if installing {
			return ErrLedgerInstalling
		}
		// The session's entry: the one a crossed step made for this kind with no identity yet
		// (its answer carried the identifier), else a new one.
		found := false
		for i, e := range r.Entries {
			if e.Kind == b.Session.Kind && e.Identity == "" && e.State == EntryLive {
				if err = s.setEntry(ctx, r, i, EntryLive, b.Session.Identity, b.Session.Policy); err != nil {
					return err
				}
				found = true
				break
			}
		}
		if !found {
			if err = s.addEntry(ctx, r, b.Session); err != nil {
				return err
			}
		}
		keys := r.Keys()
		holders, err := s.holders(ctx, r.Network, r.ID, keys)
		if err != nil {
			return err
		}
		for _, h := range holders {
			if h.State == LedgerCleanupCrossed || (h.Pending() && (h.Iss != r.Iss || h.Sub != r.Sub)) {
				return ErrLedgerReserved
			}
		}
		// Adoption: effect-specific, same person and network, kind and identity equal.
		for _, h := range holders {
			if h.Iss != r.Iss || h.Sub != r.Sub || (h.State != LedgerUnknown && h.State != LedgerSuperseded) {
				continue
			}
			changed := false
			for i, he := range h.Entries {
				if he.State != EntryPending || he.Identity == "" {
					continue
				}
				for _, e := range r.Entries {
					if e.Kind == he.Kind && e.Identity == he.Identity {
						if err = s.setEntry(ctx, h, i, EntryReleased, he.Identity, he.Policy); err != nil {
							return err
						}
						changed = true
						break
					}
				}
			}
			if changed {
				if !h.Pending() {
					h.State = LedgerReleased
				}
				if err = s.save(ctx, h); err != nil {
					return err
				}
			}
		}
		base, err := s.pointer(ctx, b.Network, b.LoginID)
		if err != nil {
			return err
		}
		r.State, r.LoginID, r.Origin, r.Fingerprint, r.Base = LedgerInstalling, b.LoginID, b.Origin, b.Session.Identity, base
		if err = s.save(ctx, r); err != nil {
			return err
		}
		if err = s.bump(ctx, r.Network, keys); err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

// FinishInstall is step 3: the row goes from installing to installed, for its login only, and
// only while the account's pointer is still at the base it recorded; the pointer moves to it, and
// the base's row, if still installed, settles by replacement: superseded (pending, cleaned like an
// unknown row) when it made its session and its fingerprint differs, released otherwise (the
// person's own pasted session, or the same session reused). A stale finalizer is refused and
// writes nothing.
func (s *Store) FinishInstall(ctx context.Context, network, rowID, loginID string, base Pointer) (*LedgerRow, error) {
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, rowID)
		if err != nil {
			return err
		}
		if r.Network != network {
			return ErrLedgerOwner
		}
		if r.State != LedgerInstalling || r.LoginID != loginID || r.Base != base {
			if r.State == LedgerInstalled && r.LoginID == loginID && r.Base == base {
				out = r // landed already (a retry whose answer was lost)
				return nil
			}
			return ErrLedgerState
		}
		current, err := s.pointer(ctx, network, loginID)
		if err != nil {
			return err
		}
		if current != base {
			return ErrLedgerStale
		}
		r.State = LedgerInstalled
		if err = s.save(ctx, r); err != nil {
			return err
		}
		if err = s.setPointer(ctx, network, loginID, r.ID, current); err != nil {
			return err
		}
		keys := r.Keys()
		if base.Row != "" {
			old, err := s.LedgerRowByID(ctx, base.Row)
			if err != nil && !errors.Is(err, ErrLedgerNotFound) {
				return err
			}
			if old != nil && old.State == LedgerInstalled {
				if old.Origin == OriginMade && old.Fingerprint != r.Fingerprint {
					old.State = LedgerSuperseded
					err = s.moveEntries(ctx, old, EntryPending, EntryLive)
				} else {
					old.State = LedgerReleased
					err = s.moveEntries(ctx, old, EntryReleased, EntryLive)
				}
				if err == nil {
					err = s.save(ctx, old)
				}
				if err != nil {
					return err
				}
				keys = append(keys, old.Keys()...)
			}
		}
		if err = s.bump(ctx, network, keys); err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

// AbortInstall settles an install that never committed (step 2 refused or failed, or no host row
// names it): `unknown` if it crossed, its entries pending, else `failed`, its entries released
// (nothing state-changing of it left). The account's freeze lifts with it.
func (s *Store) AbortInstall(ctx context.Context, network, rowID string) (*LedgerRow, error) {
	return s.settleInstalling(ctx, network, rowID, false)
}

func (s *Store) settleInstalling(ctx context.Context, network, rowID string, alsoInstalled bool) (*LedgerRow, error) {
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, rowID)
		if err != nil {
			return err
		}
		if r.Network != network {
			return ErrLedgerOwner
		}
		if r.State != LedgerInstalling && !(alsoInstalled && r.State == LedgerInstalled) {
			return ErrLedgerState
		}
		keys := r.Keys()
		if r.State == LedgerInstalled {
			// Lost its host account: whatever it made may still be live at the provider.
			r.State = LedgerUnknown
			err = s.moveEntries(ctx, r, EntryPending, EntryLive)
			if err == nil {
				var p Pointer
				if p, err = s.pointer(ctx, network, r.LoginID); err == nil && p.Row == r.ID {
					err = s.setPointer(ctx, network, r.LoginID, "", p)
				}
			}
		} else if r.Crossed {
			r.State = LedgerUnknown
			err = s.moveEntries(ctx, r, EntryPending, EntryLive)
		} else {
			r.State = LedgerFailed
			err = s.moveEntries(ctx, r, EntryReleased, EntryLive)
		}
		if err == nil {
			err = s.save(ctx, r)
		}
		if err == nil {
			err = s.bump(ctx, network, keys)
		}
		out = r
		return err
	})
	return out, err
}

// LoseAccount settles an installing or installed row whose host account is gone or stale (the
// reconciler: a host database restored from before it, or a host row naming another): installing
// settles as an install that never committed; installed goes `unknown`, pending, and the pointer,
// if it names it, moves to none.
func (s *Store) LoseAccount(ctx context.Context, network, rowID string) (*LedgerRow, error) {
	return s.settleInstalling(ctx, network, rowID, true)
}

// BeginDisconnect is a disconnect's durable intent, recorded before the provider is contacted: an
// installed row goes `disconnecting` under the disconnect's command, its entries pending (the
// session may or may not outlive what follows) and the account's pointer cleared, so the account
// acts for no one but that command's own logout. Answered as it stands when the same command's
// intent is already recorded (a retry whose answer was lost).
func (s *Store) BeginDisconnect(ctx context.Context, network, rowID, loginID, command string) (*LedgerRow, error) {
	if !tokenish(command, 128) {
		return nil, ErrLedgerBadRequest
	}
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, rowID)
		if err != nil {
			return err
		}
		if r.Network != network || r.LoginID != loginID {
			return ErrLedgerOwner
		}
		if r.State == LedgerDisconnecting && r.DisconnectCommand == command {
			out = r
			return nil
		}
		if r.State != LedgerInstalled {
			return ErrLedgerState
		}
		p, err := s.pointer(ctx, network, loginID)
		if err != nil {
			return err
		}
		if p.Row == r.ID {
			if err = s.setPointer(ctx, network, loginID, "", p); err != nil {
				return err
			}
		}
		r.State, r.DisconnectCommand = LedgerDisconnecting, command
		if err = s.moveEntries(ctx, r, EntryPending, EntryLive); err != nil {
			return err
		}
		if err = s.save(ctx, r); err != nil {
			return err
		}
		out = r
		return s.bump(ctx, network, r.Keys())
	})
	return out, err
}

// SettleDisconnect settles a disconnecting row by what came of its logout: `cleaned` (the
// provider confirmed the session's removal) or `absent` (it says there is no such session), only
// on the provider's own word; `unknown` otherwise (refused, no answer, a connector that reports
// nothing, a crash), its entries left pending. Answered as it stands when already settled so.
func (s *Store) SettleDisconnect(ctx context.Context, network, rowID, outcome string) (*LedgerRow, error) {
	if outcome != LedgerCleaned && outcome != LedgerAbsent && outcome != LedgerUnknown {
		return nil, ErrLedgerBadRequest
	}
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, rowID)
		if err != nil {
			return err
		}
		if r.Network != network {
			return ErrLedgerOwner
		}
		if r.State == outcome && r.DisconnectCommand != "" {
			out = r
			return nil
		}
		if r.State != LedgerDisconnecting {
			return ErrLedgerState
		}
		r.State = outcome
		if outcome != LedgerUnknown {
			if err = s.moveEntries(ctx, r, outcome, EntryPending); err != nil {
				return err
			}
		}
		if err = s.save(ctx, r); err != nil {
			return err
		}
		out = r
		return s.bump(ctx, network, r.Keys())
	})
	return out, err
}

// AccountState is the gate's word on an account: its pointer, whether a row is installing for
// it, and a disconnect under way (its row and command).
func (s *Store) AccountState(ctx context.Context, network, loginID string) (trustproto.AccountLedger, error) {
	p, installing, err := s.AccountPointer(ctx, network, loginID)
	if err != nil {
		return trustproto.AccountLedger{}, err
	}
	out := trustproto.AccountLedger{Row: p.Row, Revision: p.Revision, Installing: installing}
	rows, err := s.LedgerRowsFor(ctx, network, loginID, LedgerDisconnecting)
	if err != nil {
		return out, err
	}
	if len(rows) > 0 {
		out.Disconnecting, out.DisconnectingCommand = rows[0].ID, rows[0].DisconnectCommand
	}
	return out, nil
}

// CrossCleanup is a cleanup's crossing record: the row's compare-and-set (its revision) to
// `cleanup-crossed`, so two commands for one row cross once. Eligible: unknown or superseded, or
// cleanup-crossed again within its three tries, with something pending. Refused, by the
// fingerprint reservation, while any row holding one of its keys is installing or installed, read
// in the same transaction.
func (s *Store) CrossCleanup(ctx context.Context, network, rowID string, revision int64) (*LedgerRow, error) {
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, rowID)
		if err != nil {
			return err
		}
		if r.Network != network {
			return ErrLedgerOwner
		}
		if r.Revision != revision {
			return ErrLedgerRevision
		}
		if (r.State != LedgerUnknown && r.State != LedgerSuperseded && r.State != LedgerCleanupCrossed) || !r.Pending() {
			return ErrLedgerState
		}
		if r.Tries >= MaxCleanupTries {
			return ErrLedgerTries
		}
		keys := r.Keys()
		holders, err := s.holders(ctx, network, r.ID, keys)
		if err != nil {
			return err
		}
		for _, h := range holders {
			if h.State == LedgerInstalling || h.State == LedgerInstalled {
				return ErrLedgerReserved
			}
		}
		r.State, r.Tries = LedgerCleanupCrossed, r.Tries+1
		if err = s.moveEntries(ctx, r, EntryCleanupCrossed, EntryPending); err != nil {
			return err
		}
		if err = s.save(ctx, r); err != nil {
			return err
		}
		out = r
		return s.bump(ctx, network, keys)
	})
	return out, err
}

// SettleCleanup settles a cleanup the provider answered: `cleaned` (it confirmed the removal) or
// `absent` (a read confirmed nothing landed).
func (s *Store) SettleCleanup(ctx context.Context, network, rowID string, revision int64, outcome string) (*LedgerRow, error) {
	if outcome != LedgerCleaned && outcome != LedgerAbsent {
		return nil, ErrLedgerBadRequest
	}
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, rowID)
		if err != nil {
			return err
		}
		if r.Network != network {
			return ErrLedgerOwner
		}
		if r.Revision != revision {
			return ErrLedgerRevision
		}
		if r.State != LedgerCleanupCrossed {
			return ErrLedgerState
		}
		r.State = outcome
		if err = s.moveEntries(ctx, r, outcome, EntryCleanupCrossed, EntryPending); err != nil {
			return err
		}
		if err = s.save(ctx, r); err != nil {
			return err
		}
		out = r
		return s.bump(ctx, network, r.Keys())
	})
	return out, err
}

// ManualDone records that the person removed what a row warned about themselves: it changes only
// the ledger.
func (s *Store) ManualDone(ctx context.Context, network, rowID string, revision int64) (*LedgerRow, error) {
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, rowID)
		if err != nil {
			return err
		}
		if r.Network != network {
			return ErrLedgerOwner
		}
		if r.Revision != revision {
			return ErrLedgerRevision
		}
		if r.State != LedgerUnknown && r.State != LedgerSuperseded && r.State != LedgerCleanupCrossed {
			return ErrLedgerState
		}
		keys := r.Keys()
		r.State = LedgerManualDone
		if err = s.moveEntries(ctx, r, EntryManualDone, EntryPending, EntryCleanupCrossed); err != nil {
			return err
		}
		if err = s.save(ctx, r); err != nil {
			return err
		}
		out = r
		return s.bump(ctx, network, keys)
	})
	return out, err
}

// ReservationRevision reads a key's reservation record (tests).
func (s *Store) ReservationRevision(ctx context.Context, network, key string) (int64, error) {
	var rev int64
	err := s.db.QueryRow(ctx, `SELECT revision FROM trust_ledger_reservation WHERE network=$1 AND key=$2`, network, key).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return rev, err
}
