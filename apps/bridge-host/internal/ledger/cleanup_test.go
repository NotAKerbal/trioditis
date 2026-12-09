package ledger

import (
	"context"
	"testing"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trust"
)

// oneRow answers a single row, the trust generation and whether it is reserved.
type oneRow struct {
	row        *trust.LedgerRow
	generation int64
	reserved   bool
}

func (o oneRow) LedgerRow(ctx context.Context, network, id string) (*trust.LedgerRow, int64, bool, error) {
	r := *o.row
	return &r, o.generation, o.reserved, nil
}

const (
	row1  = "0123456789abcdef0123456789abcdef"
	cmdC  = "cmd_C000000000000001"
	cmdD  = "cmd_D000000000000002"
	alice = "sub-alice"
)

// crossedBy is a row the command crossed into cleanup at revision 7 (so it named 6), with an entry
// still crossed (its removal not yet answered).
func crossedBy(command string, revision int64, tries int64) *trust.LedgerRow {
	return &trust.LedgerRow{ID: row1, Network: "fixture", Iss: "iss", Sub: alice, Generation: 1, Revision: revision,
		State: trust.LedgerCleanupCrossed, Tries: tries, CleanupCommand: command, CleanupBy: trust.CleanupBySigned,
		Entries: []trust.LedgerEntry{{Kind: "fixture-session", Policy: trust.PolicyConfirmed, State: trust.EntryCleanupCrossed}}}
}

// byOrder is the same row crossed by an operator's order with that ID.
func byOrder(r *trust.LedgerRow) *trust.LedgerRow {
	r.CleanupBy = trust.CleanupByOrder
	return r
}

// orderTarget is an operator's order of that ID, for the revision it was ordered at.
func orderTarget(id string, revision int64) Target {
	t := target(id, revision, true)
	t.ByOrder = true
	return t
}

func target(command string, revision int64, cleanup bool) Target {
	return Target{Network: "fixture", Row: row1, Revision: revision, Iss: "iss", Sub: alice, Cleanup: cleanup, Command: command}
}

func code(err error) string {
	if te, ok := err.(*TargetError); ok {
		return te.Code
	}
	if err != nil {
		return "error"
	}
	return ""
}

// The command's own record, one revision on from the one it named, is the one exception to the
// targeting rule's revision, state, tries and reservation clauses: a cleanup command redelivered
// after a host database restore resumes its own crossing. Nothing else does.
func TestCheckTargetResumesOnlyTheCommandsOwnRecord(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		rows oneRow
		t    Target
		want string
	}{
		{"the same cleanup, its crossing at revision+1", oneRow{row: crossedBy(cmdC, 7, 1), generation: 1}, target(cmdC, 6, true), ""},
		{"the same cleanup at its third try, resumed (no try spent)", oneRow{row: crossedBy(cmdC, 7, 3), generation: 1}, target(cmdC, 6, true), ""},
		{"the same cleanup, the row reserved meanwhile", oneRow{row: crossedBy(cmdC, 7, 1), generation: 1, reserved: true}, target(cmdC, 6, true), ""},
		{"another command at revision+1", oneRow{row: crossedBy(cmdC, 7, 1), generation: 1}, target(cmdD, 6, true), RefusedRevision},
		{"the same command at revision+2 (the row moved on since)", oneRow{row: crossedBy(cmdC, 8, 1), generation: 1}, target(cmdC, 6, true), RefusedRevision},
		{"the same command's own revision, crossed already", oneRow{row: crossedBy(cmdC, 7, 1), generation: 1}, target(cmdC, 7, true), ""},
		{"no command named", oneRow{row: crossedBy(cmdC, 7, 1), generation: 1}, target("", 6, true), RefusedRevision},
		{"the same command, another person", oneRow{row: crossedBy(cmdC, 7, 1), generation: 1},
			Target{Network: "fixture", Row: row1, Revision: 6, Iss: "iss", Sub: "sub-bob", Cleanup: true, Command: cmdC}, RefusedOwner},
		{"the same command, another network", oneRow{row: crossedBy(cmdC, 7, 1), generation: 1},
			Target{Network: "whatsapp", Row: row1, Revision: 6, Iss: "iss", Sub: alice, Cleanup: true, Command: cmdC}, RefusedNetwork},
		{"the same command, an older generation", oneRow{row: crossedBy(cmdC, 7, 1), generation: 2}, target(cmdC, 6, true), RefusedGeneration},
		{"the same cleanup after its settling (cleaned)", oneRow{row: func() *trust.LedgerRow {
			r := crossedBy(cmdC, 8, 1)
			r.State, r.Entries[0].State = trust.LedgerCleaned, trust.EntryCleaned
			return r
		}(), generation: 1}, target(cmdC, 6, true), RefusedRevision},
		{"the same cleanup, settled at revision+1 (as never written)", oneRow{row: func() *trust.LedgerRow {
			r := crossedBy(cmdC, 7, 1)
			r.State, r.Entries[0].State = trust.LedgerCleaned, trust.EntryCleaned
			return r
		}(), generation: 1}, target(cmdC, 6, true), RefusedRevision},
		{"a manual-done redelivered after its record", oneRow{row: func() *trust.LedgerRow {
			r := crossedBy(cmdC, 7, 0)
			r.State, r.Entries[0].State = trust.LedgerManualDone, trust.EntryManualDone
			return r
		}(), generation: 1}, target(cmdC, 6, false), ""},
		{"another command's manual-done at revision+1", oneRow{row: func() *trust.LedgerRow {
			r := crossedBy(cmdC, 7, 0)
			r.State, r.Entries[0].State = trust.LedgerManualDone, trust.EntryManualDone
			return r
		}(), generation: 1}, target(cmdD, 6, false), RefusedRevision},
		{"a manual-done naming a cleanup's crossing", oneRow{row: crossedBy(cmdC, 7, 1), generation: 1}, target(cmdC, 6, false), RefusedRevision},
		{"a cleanup naming a manual-done's record", oneRow{row: func() *trust.LedgerRow {
			r := crossedBy(cmdC, 7, 0)
			r.State, r.Entries[0].State = trust.LedgerManualDone, trust.EntryManualDone
			return r
		}(), generation: 1}, target(cmdC, 6, true), RefusedRevision},
	}
	// The two IDs' domains overlap (an order's ID is a valid signed command's): a record is the
	// command's own only when its kind is the command's too (review repair).
	const orderID = "order-0123456789abcdef0123456789abcdef"
	cases = append(cases, []struct {
		name string
		rows oneRow
		t    Target
		want string
	}{
		{"a signed command posing as an order's crossing (its ID the order's)", oneRow{row: byOrder(crossedBy(orderID, 7, 3)), generation: 1}, target(orderID, 6, true), RefusedRevision},
		{"an order posing as a signed command's crossing (its ID the command's)", oneRow{row: crossedBy(cmdC, 7, 1), generation: 1}, orderTarget(cmdC, 6), RefusedRevision},
		{"a signed manual-done posing as an order's crossing", oneRow{row: byOrder(crossedBy(orderID, 7, 1)), generation: 1}, target(orderID, 6, false), RefusedRevision},
		{"the order's own retry", oneRow{row: byOrder(crossedBy(orderID, 7, 3)), generation: 1}, orderTarget(orderID, 6), ""},
		{"a record with no kind (from before it)", oneRow{row: func() *trust.LedgerRow { r := crossedBy(cmdC, 7, 1); r.CleanupBy = ""; return r }(), generation: 1}, target(cmdC, 6, true), RefusedRevision},
	}...)
	for _, c := range cases {
		_, err := CheckTarget(ctx, c.rows, c.t)
		if got := code(err); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
