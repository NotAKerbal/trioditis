package trust

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"time"
)

// The trust service's fence (ADR 0016 of the v2 repository, phase 3 slice 3c): a record per
// network (or "*" for every network) that a bridge host's effect gate reads, uncached, with every
// check, and that its fence watcher polls, so a fence set here closes the host's scope (its
// leases drained, then revoked) and every effect after it is refused until it is lifted. 3d's
// runner sets and lifts it inside its fenced order; `bridge-trust fence` is the operator's.

// AllNetworks is the fence scope that covers every network.
const AllNetworks = "*"

var fenceScope = regexp.MustCompile(`^(\*|[a-z][a-z0-9-]{0,31})$`)

// ErrFenceScope is a fence scope that isn't "*" or a network's name.
var ErrFenceScope = errors.New("trust: a fence scope is * or a network's name")

// SetFence fences a network (or every network).
func (s *Store) SetFence(ctx context.Context, scope string, now time.Time) error {
	if !fenceScope.MatchString(scope) {
		return ErrFenceScope
	}
	return s.txn(ctx, func(ctx context.Context) error {
		if _, err := s.db.Exec(ctx, `INSERT INTO trust_fence (scope, since) VALUES ($1, $2) ON CONFLICT (scope) DO NOTHING`, scope, now.UnixMilli()); err != nil {
			return err
		}
		return s.audit(ctx, "fence", "", "", "set:"+scope)
	})
}

// LiftFence lifts a fence.
func (s *Store) LiftFence(ctx context.Context, scope string) error {
	if !fenceScope.MatchString(scope) {
		return ErrFenceScope
	}
	return s.txn(ctx, func(ctx context.Context) error {
		if _, err := s.db.Exec(ctx, `DELETE FROM trust_fence WHERE scope=$1`, scope); err != nil {
			return err
		}
		return s.audit(ctx, "fence", "", "", "lift:"+scope)
	})
}

// Fenced says whether a network is fenced (by its own record or "*").
func (s *Store) Fenced(ctx context.Context, network string) (bool, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT COUNT(*) FROM trust_fence WHERE scope=$1 OR scope=$2`, network, AllNetworks).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return n > 0, err
}

// FenceAnswer is GET /v1/fence's answer.
type FenceAnswer struct {
	Network string `json:"network"`
	Fenced  bool   `json:"fenced"`
}

func (s *Service) handleFence(w http.ResponseWriter, r *http.Request) {
	network := r.URL.Query().Get("network")
	if !fenceScope.MatchString(network) || network == AllNetworks {
		refuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	fenced, err := s.Store.Fenced(r.Context(), network)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	answer(w, http.StatusOK, FenceAnswer{Network: network, Fenced: fenced})
}
