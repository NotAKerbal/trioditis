//go:build fixture

package trust

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Fixture-only moves of a binding (built with -tags fixture, as only test images are): the
// check stack's way to move a person's binding under a stalled effect (ADR 0016 of the v2
// repository, phase 3 slice 3c, the boundary matrix). Rotation and replacement on the direct
// route are 3d's; a server's trust service never has these.

// FixtureUnbind moves a binding aside (removed, as far as every read can tell).
func (s *Store) FixtureUnbind(ctx context.Context, userID string) error {
	return s.txn(ctx, func(ctx context.Context) error {
		if _, err := s.db.Exec(ctx, `CREATE TABLE IF NOT EXISTS trust_fixture_aside AS SELECT * FROM trust_binding WHERE 0`); err != nil {
			return err
		}
		res, err := s.db.Exec(ctx, `INSERT INTO trust_fixture_aside SELECT * FROM trust_binding WHERE user_id=$1`, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrUnbound
		}
		_, err = s.db.Exec(ctx, `DELETE FROM trust_binding WHERE user_id=$1`, userID)
		return err
	})
}

// FixtureRestore puts a binding moved aside back.
func (s *Store) FixtureRestore(ctx context.Context, userID string) error {
	return s.txn(ctx, func(ctx context.Context) error {
		res, err := s.db.Exec(ctx, `INSERT INTO trust_binding SELECT * FROM trust_fixture_aside WHERE user_id=$1`, userID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("trust: nothing set aside for that user")
		}
		_, err = s.db.Exec(ctx, `DELETE FROM trust_fixture_aside WHERE user_id=$1`, userID)
		return err
	})
}

// FixtureKV moves a binding's key version by delta (the person's keys replaced, as far as an
// effect admitted under the old ones can tell).
func (s *Store) FixtureKV(ctx context.Context, userID string, delta int64) error {
	res, err := s.db.Exec(ctx, `UPDATE trust_binding SET kv = kv + $2 WHERE user_id=$1`, userID, delta)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrUnbound
	}
	return nil
}

// FixturePinEpoch moves a binding's pin epoch by delta (a replacement, as far as an effect
// admitted under the old one can tell).
func (s *Store) FixturePinEpoch(ctx context.Context, userID string, delta int64) error {
	res, err := s.db.Exec(ctx, `UPDATE trust_binding SET pin_epoch = pin_epoch + $2 WHERE user_id=$1`, userID, delta)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrUnbound
	}
	return nil
}

// FixturePlant makes n of a person's ledger rows on a network, each a login that crossed four
// state-changing steps and settled unknown (the check stack's bounded receipts and its targeting
// of another network's row, 3c-2b). Their sessions are named by prefix and index.
func (s *Store) FixturePlant(ctx context.Context, iss, userID, network, prefix string, n int) ([]string, error) {
	b, err := s.ForUser(ctx, iss, userID)
	if err != nil {
		return nil, err
	}
	var ids []string
	for i := range n {
		session := fmt.Sprintf("%s-%04d", prefix, i)
		e := LoginEffect{Iss: b.Iss, Sub: b.Sub, UserID: userID, Network: network, Session: session,
			CommandID: "cmd-" + session, Deadline: time.Now().Add(time.Minute).UnixMilli()}
		for _, spec := range []EntrySpec{
			{Kind: "fixture-session", Step: "fixture/login-step", Policy: PolicyConfirmed},
			{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed},
			{Kind: "fixture-secret", Step: "fixture/login-secret", Policy: PolicyBestEffort},
			{Kind: "fixture-pin", Step: "fixture/login-pin", Policy: PolicyManual},
		} {
			e.Cross = &spec
			if _, err = s.RecordLoginEffect(ctx, e); err != nil {
				return nil, err
			}
		}
		r, err := s.SettleLogin(ctx, network, session)
		if err != nil {
			return nil, err
		}
		ids = append(ids, r.ID)
	}
	return ids, nil
}

// FixtureAge moves a row's pending-since back by seconds (the operator's 15-minute alert, without
// waiting 15 minutes).
func (s *Store) FixtureAge(ctx context.Context, row string, seconds int64) error {
	_, err := s.db.Exec(ctx, `UPDATE trust_ledger_row SET pending_since = pending_since - $2 WHERE id=$1 AND pending_since > 0`,
		row, seconds*1000)
	return err
}
