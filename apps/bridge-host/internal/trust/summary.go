package trust

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// The person's word on their pending rows (ADR 0016 of the v2 repository, phase 3 slice 3c-2b):
// the receipt's bounded summary and its pages, on the direct route (the bind listener, which only
// the edge reaches), signed by BSK until 3p's TSK. Neither ever answers more than 16 KiB: listed
// rows are dropped to fit, never counts.

// answerSize is what an answer of these will weigh as JSON.
func answerSize(v any) int {
	data, _ := json.Marshal(v)
	return len(data) + 1 // the encoder's newline
}

// ledgerSummary is a receipt's summary: the person's pending rows counted per network and state,
// the networks with a trust-loss warning, the first SummaryRows pending rows in the order made, the
// snapshot and the page token for the rest; dropped listed rows until the whole receipt answer
// fits MaxAnswer.
func (s *Service) ledgerSummary(ctx context.Context, iss, sub, nonce string, receipt trustproto.Receipt) (*trustproto.Signed, error) {
	now := s.now()
	snapshot, err := s.Store.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	pending, err := s.Store.PersonPending(ctx, iss, sub, snapshot, 0, now.UnixMilli(), 0)
	if err != nil {
		return nil, err
	}
	sum := trustproto.LedgerSummary{V: 1, Iss: iss, Sub: sub, Nonce: nonce, Snapshot: snapshot,
		Token:  trustproto.PageToken(s.BSK, iss, sub, snapshot, nonce, now.Unix()+trustproto.PageTokenTTL),
		Counts: Counts(pending), TrustLoss: []string{}, Pending: int64(len(pending)), Rows: []trustproto.SummaryRow{}}
	for _, r := range pending {
		if len(sum.Rows) == trustproto.SummaryRows {
			break
		}
		row, _ := SummaryRowOf(r)
		sum.Rows = append(sum.Rows, row)
	}
	for {
		body, _ := json.Marshal(sum)
		signed := trustproto.SignBody(s.BSK, s.Kid, trustproto.LedgerSummaryDomain, nonce, body)
		if answerSize(map[string]any{"receipt": receipt, "ledger": signed}) <= trustproto.MaxAnswer || len(sum.Rows) == 0 {
			return &signed, nil
		}
		sum.Rows = sum.Rows[:len(sum.Rows)-1]
	}
}

// handlePage answers a page: the person's rows made at or before the token's snapshot and pending
// now, after the cursor, up to PageRows, signed over the nonce (whose token it is), the snapshot and
// the cursor. Refused: a token that isn't this service's for that person and nonce, or has
// expired; a cursor from another snapshot, past it, or naming a row that isn't the person's at
// that sequence.
func (s *Service) handlePage(w http.ResponseWriter, r *http.Request, state *State, req *bindRequest) {
	if req.Grant != "" || req.Keys != nil || req.Signature != "" || req.Sub == "" || len(req.Sub) > 256 {
		refuse(w, http.StatusBadRequest, "bad_request")
		return
	}
	now := s.now()
	snapshot, ok := trustproto.CheckPageToken(s.BSK, req.Token, state.Iss, req.Sub, req.Nonce, now.Unix())
	if !ok {
		refuse(w, http.StatusForbidden, "token")
		return
	}
	ctx := r.Context()
	after := int64(0)
	if c := req.Cursor; c != nil {
		if c.Snapshot != snapshot || c.Seq < 1 || c.Seq > snapshot || !rowID(c.ID) {
			refuse(w, http.StatusForbidden, "cursor")
			return
		}
		row, err := s.Store.LedgerRowByID(ctx, c.ID)
		if err != nil || row.Seq != c.Seq || row.Iss != state.Iss || row.Sub != req.Sub {
			refuse(w, http.StatusForbidden, "cursor")
			return
		}
		after = c.Seq
	}
	rows, err := s.Store.PersonPending(ctx, state.Iss, req.Sub, snapshot, after, now.UnixMilli(), trustproto.PageRows+1)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	page := trustproto.LedgerPage{V: 1, Iss: state.Iss, Sub: req.Sub, Nonce: req.Nonce, Snapshot: snapshot,
		Cursor: req.Cursor, Rows: []trustproto.SummaryRow{}}
	for i, r := range rows {
		if i == trustproto.PageRows {
			break
		}
		row, _ := SummaryRowOf(r)
		page.Rows = append(page.Rows, row)
	}
	for {
		page.Next = nil
		// More to come: a row past this page's (it read one more than a page), or one dropped to fit.
		if n := len(page.Rows); n > 0 && n < len(rows) {
			last := page.Rows[n-1]
			page.Next = &trustproto.PageCursor{Snapshot: snapshot, Seq: last.Seq, ID: last.ID}
		}
		body, _ := json.Marshal(page)
		signed := trustproto.SignBody(s.BSK, s.Kid, trustproto.LedgerPageDomain, req.Nonce, body)
		out := map[string]any{"page": signed}
		if answerSize(out) <= trustproto.MaxAnswer || len(page.Rows) == 0 {
			answer(w, http.StatusOK, out)
			return
		}
		page.Rows = page.Rows[:len(page.Rows)-1]
	}
}

// LogPending logs each pending row (its ID, network and state, nothing else) at start and every
// hour, until ctx ends: the operator sees rows no one cleans even if every other report is lost.
func (s *Service) LogPending(ctx context.Context, every time.Duration) {
	logOnce := func() {
		rows, err := s.Store.AllPending(ctx, s.now().UnixMilli())
		if err != nil {
			s.Log.Warn().Str("error_type", errorType(err)).Msg("The ledger's pending rows couldn't be read")
			return
		}
		for _, r := range rows {
			s.Log.Info().Str("row", r.ID).Str("network", r.Network).Str("state", r.State).Msg("Ledger row pending")
		}
		s.Log.Info().Int("pending", len(rows)).Msg("Ledger rows pending")
	}
	logOnce()
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			logOnce()
		}
	}
}
