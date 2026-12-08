//go:build fixture

package trust

import (
	"context"
	"errors"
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
