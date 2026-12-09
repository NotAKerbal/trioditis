package trust

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// Cleanup as a granted effect, in the store (ADR 0016 of the v2 repository, phase 3 slice 3c-2b):
// a cleanup's crossing record and its settling, both named by the cleanup's command; the person's
// manual-done; the operator's cleanup orders; and what the person and the operator read of the
// rows still pending.

// schema4 is the store's step from version 3: a ledger command's ID on the row (a cleanup's
// crossing names it, so only that cleanup settles it), when the row became pending (rows pending
// now count from their last change), and the operator's cleanup orders.
const schema4 = `
ALTER TABLE trust_ledger_row ADD COLUMN cleanup_command TEXT NOT NULL DEFAULT '';
ALTER TABLE trust_ledger_row ADD COLUMN cleanup_by TEXT NOT NULL DEFAULT '';
ALTER TABLE trust_ledger_row ADD COLUMN pending_since BIGINT NOT NULL DEFAULT 0;
ALTER TABLE trust_ledger_entry ADD COLUMN cleanup_seq BIGINT NOT NULL DEFAULT 0;
UPDATE trust_ledger_row SET pending_since=updated_at
	WHERE id IN (SELECT row_id FROM trust_ledger_entry WHERE state IN ('pending', 'cleanup-crossed'));
CREATE INDEX trust_ledger_row_person_seq ON trust_ledger_row (iss, sub, seq);
CREATE TABLE trust_ledger_order (
	id         TEXT   PRIMARY KEY,
	row_id     TEXT   NOT NULL,
	revision   BIGINT NOT NULL,
	network    TEXT   NOT NULL,
	iss        TEXT   NOT NULL,
	sub        TEXT   NOT NULL,
	created_at BIGINT NOT NULL,
	expires_at BIGINT NOT NULL,
	taken_by   TEXT   NOT NULL DEFAULT ''
)`

// What crossed a row (trustproto's).
const (
	CleanupBySigned = trustproto.CleanupBySigned
	CleanupByOrder  = trustproto.CleanupByOrder
)

// OrderTTL is how long an operator's cleanup order waits for its host to take it.
const OrderTTL = 10 * time.Minute

// automatic says a policy has a removal or a check a cleanup runs; a manual entry waits for the
// person, and a pasted session's (`none`) is never touched.
func automatic(policy string) bool { return policy == PolicyConfirmed || policy == PolicyBestEffort }

// cleanable says a row has an entry a cleanup can act on: pending or crossed into cleanup, with an
// automatic policy.
func cleanable(r *LedgerRow) bool {
	for _, e := range r.Entries {
		if automatic(e.Policy) && (e.State == EntryPending || e.State == EntryCleanupCrossed) {
			return true
		}
	}
	return false
}

// cleanupEligible is a row's state a cleanup may cross from: unknown or superseded, or crossed
// into cleanup already (a retry within its three tries), with something pending.
func cleanupEligible(r *LedgerRow) bool {
	return (r.State == LedgerUnknown || r.State == LedgerSuperseded || r.State == LedgerCleanupCrossed) && r.Pending()
}

// CleanupCross is a cleanup's crossing: the row and the revision its command names, the command
// (a signed ledger command's ID, or an operator order's), the person it acts for (the binding's
// (iss, sub), or the order's), and the operator's order, if it is one.
type CleanupCross struct {
	Network  string
	Row      string
	Revision int64
	Command  string
	Iss, Sub string
	Order    string
}

// owned is the targeting rule's half the store checks in every ledger command's write: the row is
// on the network and the person's, and in the current trust generation.
func (s *Store) owned(ctx context.Context, r *LedgerRow, network, iss, sub string) error {
	if r.Network != network || r.Iss != iss || r.Sub != sub {
		return ErrLedgerOwner
	}
	gen, err := s.generation(ctx)
	if err != nil {
		return err
	}
	if r.Generation != gen {
		return ErrLedgerGeneration
	}
	return nil
}

// CrossCleanup is a cleanup's crossing record: the row's compare-and-set (its revision) to
// `cleanup-crossed` under the cleanup's command, so two commands for one row cross once, and a
// retry of the same command whose answer was lost is answered as it stands. Only the person's
// own row on this network in the current generation, at the named revision, eligible (unknown,
// superseded, or crossed already within its three tries), with an entry a cleanup can act on
// (else `manual`, costing no try). Refused, by the fingerprint reservation, while any row holding
// one of its keys is installing or installed, read in the same transaction. Its automatic entries
// cross with it; a manual one stays pending for manual-done. An operator's order is taken in the
// same write, once.
func (s *Store) CrossCleanup(ctx context.Context, c CleanupCross) (*LedgerRow, error) {
	if !rowID(c.Row) || !tokenish(c.Command, 128) || c.Iss == "" || c.Sub == "" || c.Revision < 1 ||
		(c.Order != "" && c.Order != c.Command) {
		return nil, ErrLedgerBadRequest
	}
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, c.Row)
		if err != nil {
			return err
		}
		if err = s.owned(ctx, r, c.Network, c.Iss, c.Sub); err != nil {
			return err
		}
		by := CleanupBySigned
		if c.Order != "" {
			by = CleanupByOrder
		}
		if r.State == LedgerCleanupCrossed && r.CleanupBy == by && r.CleanupCommand == c.Command && r.Revision == c.Revision+1 {
			// Crossed already by this very command, of this kind (a retry whose answer was lost, or
			// one redelivered after the host's database was restored): an order's retry is still
			// held to its order, taken by this crossing.
			if c.Order != "" {
				if err = s.takeOrder(ctx, c); err != nil {
					return err
				}
			}
			out = r
			return nil
		}
		if r.Revision != c.Revision {
			return ErrLedgerRevision
		}
		if !cleanupEligible(r) {
			return ErrLedgerState
		}
		if r.Tries >= MaxCleanupTries {
			return ErrLedgerTries
		}
		if !cleanable(r) {
			return ErrLedgerManual
		}
		keys := r.Keys()
		holders, err := s.holders(ctx, c.Network, r.ID, keys)
		if err != nil {
			return err
		}
		for _, h := range holders {
			if h.State == LedgerInstalling || h.State == LedgerInstalled {
				return ErrLedgerReserved
			}
		}
		if c.Order != "" {
			if err = s.takeOrder(ctx, c); err != nil {
				return err
			}
		}
		for i, e := range r.Entries {
			if e.State == EntryPending && automatic(e.Policy) {
				if err = s.setEntry(ctx, r, i, EntryCleanupCrossed, e.Identity, e.Policy); err != nil {
					return err
				}
			}
		}
		r.State, r.Tries, r.CleanupCommand, r.CleanupBy = LedgerCleanupCrossed, r.Tries+1, c.Command, by
		if err = s.save(ctx, r); err != nil {
			return err
		}
		out = r
		if err = s.bump(ctx, c.Network, keys); err != nil {
			return err
		}
		// Each crossed entry records the ledger's creation sequence at this crossing: an install
		// whose login was under way by then is refused from here on, even once this cleanup has
		// settled (it would hold what was removed).
		seq, err := s.Snapshot(ctx)
		if err != nil {
			return err
		}
		if _, err = s.db.Exec(ctx, `UPDATE trust_ledger_entry SET cleanup_seq=$2 WHERE row_id=$1 AND state=$3`, r.ID, seq, EntryCleanupCrossed); err != nil {
			return err
		}
		for i := range r.Entries {
			if r.Entries[i].State == EntryCleanupCrossed {
				r.Entries[i].CleanupSeq = seq
			}
		}
		return nil
	})
	return out, err
}

// SettleCleanup settles what a cleanup's removals came to, entry by entry, only for the cleanup
// whose command crossed the row last: an entry the provider confirmed removed is `cleaned`, one it
// says isn't there (a removal's answer or a check's read) `absent`; an entry the results don't name
// stays as it was (a removal whose answer was lost stays crossed and may be retried; a best-effort
// one waits for the person's check; a manual one for manual-done). With nothing left pending the
// row is `cleaned` (or `absent`, if nothing it settled was removed); otherwise it stays crossed
// and holds its keys. Answered as it stands when this command already settled it.
func (s *Store) SettleCleanup(ctx context.Context, network, row, command, by string, results map[int]string) (*LedgerRow, error) {
	if !rowID(row) || !tokenish(command, 128) || (by != CleanupBySigned && by != CleanupByOrder) {
		return nil, ErrLedgerBadRequest
	}
	for _, outcome := range results {
		if outcome != EntryCleaned && outcome != EntryAbsent {
			return nil, ErrLedgerBadRequest
		}
	}
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, row)
		if err != nil {
			return err
		}
		if r.Network != network {
			return ErrLedgerOwner
		}
		if r.CleanupCommand != command || r.CleanupBy != by {
			// Crossed again since by another command (or never by this one): this cleanup's word is
			// no longer the row's to take; the later one settles it.
			return ErrLedgerStale
		}
		if r.State != LedgerCleanupCrossed {
			if r.State == LedgerCleaned || r.State == LedgerAbsent {
				out = r // settled already by this command
				return nil
			}
			return ErrLedgerState
		}
		changed := false
		for idx, outcome := range results {
			if idx < 0 || idx >= len(r.Entries) {
				return ErrLedgerBadRequest
			}
			e := r.Entries[idx]
			if e.State != EntryCleanupCrossed {
				continue
			}
			if err = s.setEntry(ctx, r, idx, outcome, e.Identity, e.Policy); err != nil {
				return err
			}
			changed = true
		}
		if !r.Pending() {
			r.State = LedgerAbsent
			for _, e := range r.Entries {
				if e.State == EntryCleaned {
					r.State = LedgerCleaned
				}
			}
			changed = true
		}
		out = r
		if !changed {
			return nil
		}
		keys := r.Keys()
		if err = s.save(ctx, r); err != nil {
			return err
		}
		return s.bump(ctx, network, keys)
	})
	return out, err
}

// ManualReq is a manual-done: the row and revision the person's command names, its command, and
// the person.
type ManualReq struct {
	Network  string
	Row      string
	Revision int64
	Command  string
	Iss, Sub string
}

// ManualDone records that the person removed what a row warned about themselves: it changes only
// the ledger, under the same targeting rule as a cleanup (the person's own row on this network,
// current generation, the named revision, unknown, superseded or crossed into cleanup, something
// pending). Answered as it stands when this command already recorded it.
func (s *Store) ManualDone(ctx context.Context, m ManualReq) (*LedgerRow, error) {
	if !rowID(m.Row) || !tokenish(m.Command, 128) || m.Iss == "" || m.Sub == "" || m.Revision < 1 {
		return nil, ErrLedgerBadRequest
	}
	var out *LedgerRow
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, m.Row)
		if err != nil {
			return err
		}
		if err = s.owned(ctx, r, m.Network, m.Iss, m.Sub); err != nil {
			return err
		}
		if r.State == LedgerManualDone && r.CleanupBy == CleanupBySigned && r.CleanupCommand == m.Command {
			out = r
			return nil
		}
		if r.Revision != m.Revision {
			return ErrLedgerRevision
		}
		if !cleanupEligible(r) {
			return ErrLedgerState
		}
		keys := r.Keys()
		r.State, r.CleanupCommand, r.CleanupBy = LedgerManualDone, m.Command, CleanupBySigned
		if err = s.moveEntries(ctx, r, EntryManualDone, EntryPending, EntryCleanupCrossed); err != nil {
			return err
		}
		if err = s.save(ctx, r); err != nil {
			return err
		}
		out = r
		return s.bump(ctx, m.Network, keys)
	})
	return out, err
}

// Order is an operator's cleanup order (project.sh bridge-cleanup): the targeting rule checked
// with the person the operator named, the row's revision then, audited; the row's host takes it
// once, within OrderTTL, and runs the cleanup under its own permit and lease.
type Order = trustproto.Order

func newOrderID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "order-" + hex.EncodeToString(b)
}

// OrderCleanup is the operator's cleanup of a person's row: refused unless the person the
// operator names (their Messages user ID) is bound at iss and the row is theirs, in the current
// generation, eligible, with something a cleanup can do. Every outcome is audited.
func (s *Store) OrderCleanup(ctx context.Context, iss, userID, row string, now time.Time) (*Order, error) {
	if !trustproto.ValidUserID(userID) {
		return nil, ErrLedgerBadRequest
	}
	b, err := s.ForUser(ctx, iss, userID)
	if err != nil {
		if auditErr := s.audit(ctx, "bridge-cleanup", iss, "", "refused:unbound"); auditErr != nil {
			return nil, auditErr
		}
		return nil, err
	}
	return s.OrderCleanupFor(ctx, b.Iss, b.Sub, row, now)
}

// OrderCleanupFor is OrderCleanup for a person already resolved to (iss, sub).
func (s *Store) OrderCleanupFor(ctx context.Context, iss, sub, row string, now time.Time) (*Order, error) {
	if !rowID(row) || iss == "" || sub == "" {
		return nil, ErrLedgerBadRequest
	}
	var out *Order
	err := s.txn(ctx, func(ctx context.Context) error {
		r, err := s.LedgerRowByID(ctx, row)
		if err != nil {
			return err
		}
		if err = s.owned(ctx, r, r.Network, iss, sub); err != nil {
			return err
		}
		if !cleanupEligible(r) {
			return ErrLedgerState
		}
		if r.Tries >= MaxCleanupTries {
			return ErrLedgerTries
		}
		if !cleanable(r) {
			return ErrLedgerManual
		}
		out = &Order{ID: newOrderID(), Row: r.ID, Revision: r.Revision, Network: r.Network, Iss: iss, Sub: sub,
			ExpiresAt: now.Add(OrderTTL).UnixMilli()}
		_, err = s.db.Exec(ctx, `INSERT INTO trust_ledger_order (id, row_id, revision, network, iss, sub, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, out.ID, out.Row, out.Revision, out.Network, out.Iss, out.Sub, now.UnixMilli(), out.ExpiresAt)
		return err
	})
	outcome := "ordered"
	if err != nil {
		outcome = "refused:" + LedgerCode(err)
	}
	if auditErr := s.audit(ctx, "bridge-cleanup", iss, sub, outcome); auditErr != nil && err == nil {
		return nil, auditErr
	}
	return out, err
}

// Orders lists a network's orders no host has taken, unexpired at now.
func (s *Store) Orders(ctx context.Context, network string, now time.Time) ([]Order, error) {
	rows, err := s.db.Query(ctx, `SELECT id, row_id, revision, network, iss, sub, expires_at FROM trust_ledger_order
		WHERE network=$1 AND taken_by='' AND expires_at>$2 ORDER BY created_at`, network, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Order
	for rows.Next() {
		var o Order
		if err = rows.Scan(&o.ID, &o.Row, &o.Revision, &o.Network, &o.Iss, &o.Sub, &o.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// takeOrder takes an operator's order for the cleanup crossing under it: this row, revision,
// network and person, unexpired, untaken (or taken by this very command, a retry).
func (s *Store) takeOrder(ctx context.Context, c CleanupCross) error {
	var o Order
	var taken string
	err := s.db.QueryRow(ctx, `SELECT id, row_id, revision, network, iss, sub, expires_at, taken_by FROM trust_ledger_order WHERE id=$1`, c.Order).
		Scan(&o.ID, &o.Row, &o.Revision, &o.Network, &o.Iss, &o.Sub, &o.ExpiresAt, &taken)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLedgerOrder
	} else if err != nil {
		return err
	}
	if o.Row != c.Row || o.Revision != c.Revision || o.Network != c.Network || o.Iss != c.Iss || o.Sub != c.Sub ||
		o.ExpiresAt <= nowMs() || (taken != "" && taken != c.Command) {
		return ErrLedgerOrder
	}
	_, err = s.db.Exec(ctx, `UPDATE trust_ledger_order SET taken_by=$2 WHERE id=$1`, o.ID, c.Command)
	return err
}

// PendingNow says a row may have left something at the provider that isn't settled: an entry
// pending or crossed into cleanup, or a login crossed or installing past its deadline (as after a
// crash the reconciler hasn't reached).
func PendingNow(r *LedgerRow, nowMs int64) bool {
	if r.Pending() {
		return true
	}
	return (r.State == LedgerCrossed || r.State == LedgerInstalling) && r.Deadline < nowMs
}

// unsettled are the states a pending row can be in (settled rows are never read for summaries).
var unsettled = []string{LedgerOpen, LedgerCrossed, LedgerInstalling, LedgerUnknown, LedgerSuperseded,
	LedgerCleanupCrossed, LedgerDisconnecting}

func statesIn(first int, states []string) (string, []any) {
	marks, args := "", make([]any, 0, len(states))
	for i, st := range states {
		if i > 0 {
			marks += ","
		}
		marks += "$" + strconv.Itoa(first+i)
		args = append(args, st)
	}
	return marks, args
}

// Reserved says a row holding one of r's keys is installing or installed: a cleanup of r is
// refused while it is (the targeting rule's read; the crossing reads it again in its write).
func (s *Store) Reserved(ctx context.Context, r *LedgerRow) (bool, error) {
	holders, err := s.holders(ctx, r.Network, r.ID, r.Keys())
	if err != nil {
		return false, err
	}
	for _, h := range holders {
		if h.State == LedgerInstalling || h.State == LedgerInstalled {
			return true, nil
		}
	}
	return false, nil
}

// Generation is the trust generation now (the store's marker), 0 for a blank store.
func (s *Store) Generation(ctx context.Context) (int64, error) { return s.generation(ctx) }

// Snapshot is the ledger's creation sequence now: rows made after it wait for a later read.
func (s *Store) Snapshot(ctx context.Context) (int64, error) {
	var seq int64
	err := s.db.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM trust_ledger_row`).Scan(&seq)
	return seq, err
}

// PersonPending lists a person's rows made at or before snapshot and after afterSeq, pending at
// now, in the order made, at most limit (0: all).
func (s *Store) PersonPending(ctx context.Context, iss, sub string, snapshot, afterSeq int64, nowMs int64, limit int) ([]*LedgerRow, error) {
	marks, args := statesIn(5, unsettled)
	rows, err := s.ledgerRows(ctx, `iss=$1 AND sub=$2 AND seq<=$3 AND seq>$4 AND state IN (`+marks+`)`,
		append([]any{iss, sub, snapshot, afterSeq}, args...)...)
	if err != nil {
		return nil, err
	}
	var out []*LedgerRow
	for _, r := range rows {
		if PendingNow(r, nowMs) {
			out = append(out, r)
			if limit > 0 && len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

// AllPending lists every pending row at now, in the order made (the operator's listing, status,
// the hourly log).
func (s *Store) AllPending(ctx context.Context, nowMs int64) ([]*LedgerRow, error) {
	marks, args := statesIn(1, unsettled)
	rows, err := s.ledgerRows(ctx, `state IN (`+marks+`)`, args...)
	if err != nil {
		return nil, err
	}
	var out []*LedgerRow
	for _, r := range rows {
		if PendingNow(r, nowMs) {
			out = append(out, r)
		}
	}
	return out, nil
}

// SummaryRowOf is a row as the person sees it: its ID, sequence, revision, network, state, tries
// left and the step and policy of each pending entry (no identifier), within its bound.
func SummaryRowOf(r *LedgerRow) (trustproto.SummaryRow, []byte) {
	out := trustproto.SummaryRow{ID: r.ID, Seq: r.Seq, Revision: r.Revision, Network: r.Network, State: r.State,
		TriesLeft: max(0, MaxCleanupTries-r.Tries), Entries: []trustproto.SummaryEntry{}}
	for _, e := range r.Entries {
		if e.State == EntryPending || e.State == EntryCleanupCrossed || (e.State == EntryLive && PendingNow(r, nowMs())) {
			out.Entries = append(out.Entries, trustproto.SummaryEntry{Step: e.Step, Policy: e.Policy})
		}
	}
	return trustproto.RowJSON(out)
}

// Counts are a person's pending rows by network and state, sorted.
func Counts(rows []*LedgerRow) []trustproto.SummaryCount {
	by := map[[2]string]int64{}
	for _, r := range rows {
		by[[2]string{r.Network, r.State}]++
	}
	out := make([]trustproto.SummaryCount, 0, len(by))
	for k, n := range by {
		out = append(out, trustproto.SummaryCount{Network: k[0], State: k[1], N: n})
	}
	slices.SortFunc(out, func(a, b trustproto.SummaryCount) int {
		if a.Network != b.Network {
			if a.Network < b.Network {
				return -1
			}
			return 1
		}
		if a.State < b.State {
			return -1
		} else if a.State > b.State {
			return 1
		}
		return 0
	})
	return out
}
