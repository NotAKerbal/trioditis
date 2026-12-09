package trust

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// unknownRow is a login of p that crossed one entry per spec and then settled unknown.
func unknownRow(t *testing.T, s *Store, p ledgerPerson, session string, specs ...EntrySpec) *LedgerRow {
	t.Helper()
	ctx := context.Background()
	for _, e := range specs {
		ok(t)(s.RecordLoginEffect(ctx, effect(p, session, &e)))
	}
	return ok(t)(s.SettleLogin(ctx, "fixture", session))
}

func keyEntry(identity string) EntrySpec {
	return EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: identity}
}

// The store's half of the targeting rule: a cleanup's crossing (and manual-done) takes only the
// person's own row, on the network named, in the current generation, at the named revision, in an
// eligible state; refused otherwise, and never by the fingerprint reservation's other side.
func TestCleanupTargetingInTheStore(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	r := unknownRow(t, s, alice, "a", keyEntry(key("a")))
	refused := map[string]struct {
		c    CleanupCross
		code string
	}{
		"another person's row":  {CleanupCross{Network: "fixture", Row: r.ID, Revision: r.Revision, Command: "c1", Iss: bob.iss, Sub: bob.sub}, "owner"},
		"another issuer":        {CleanupCross{Network: "fixture", Row: r.ID, Revision: r.Revision, Command: "c1", Iss: "https://other.test", Sub: alice.sub}, "owner"},
		"another network":       {CleanupCross{Network: "whatsapp", Row: r.ID, Revision: r.Revision, Command: "c1", Iss: alice.iss, Sub: alice.sub}, "owner"},
		"a stale revision":      {CleanupCross{Network: "fixture", Row: r.ID, Revision: r.Revision - 1, Command: "c1", Iss: alice.iss, Sub: alice.sub}, "revision"},
		"a revision from later": {CleanupCross{Network: "fixture", Row: r.ID, Revision: r.Revision + 5, Command: "c1", Iss: alice.iss, Sub: alice.sub}, "revision"},
		"an order it isn't":     {CleanupCross{Network: "fixture", Row: r.ID, Revision: r.Revision, Command: "c1", Iss: alice.iss, Sub: alice.sub, Order: "c1"}, "order"},
	}
	for name, c := range refused {
		if _, err := s.CrossCleanup(ctx, c.c); code(err) != c.code {
			t.Fatalf("%s: %v (want %s)", name, err, c.code)
		}
	}
	if _, err := s.ManualDone(ctx, ManualReq{Network: "fixture", Row: r.ID, Revision: r.Revision, Command: "m", Iss: bob.iss, Sub: bob.sub}); code(err) != "owner" {
		t.Fatalf("manual-done of another person's row: %v", err)
	}
	if got := state(t, s, r.ID); got.Revision != r.Revision || got.Tries != 0 {
		t.Fatalf("a refused crossing changed the row: %+v", got)
	}
	// Installing, installed, released and settled rows are no cleanup's.
	inst := install(t, s, alice, "i", "acct", OriginMade, key("si"))
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "j", &EntrySpec{Kind: "fixture-session", Step: "fixture/login-step", Policy: PolicyConfirmed})))
	installing := ok(t)(s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "j", nil), LoginID: "acct2", Origin: OriginMade, Session: sessionEntry(key("sj"))}))
	pasted := install(t, s, alice, "p1", "acct3", OriginPasted, key("cookie"))
	install(t, s, alice, "p2", "acct3", OriginPasted, key("cookie2"))
	released := state(t, s, pasted.ID)
	cleaned := unknownRow(t, s, alice, "c", keyEntry(key("c")))
	cleaned = ok(t)(s.CrossCleanup(ctx, cross(alice, cleaned, "cx")))
	cleaned = ok(t)(s.SettleCleanup(ctx, "fixture", cleaned.ID, "cx", CleanupBySigned, map[int]string{0: EntryCleaned}))
	for name, row := range map[string]*LedgerRow{"installed": inst, "installing": installing, "released": released, "cleaned": cleaned} {
		if row.State != map[string]string{"installed": LedgerInstalled, "installing": LedgerInstalling, "released": LedgerReleased, "cleaned": LedgerCleaned}[name] {
			t.Fatalf("%s row is %s", name, row.State)
		}
		if _, err := s.CrossCleanup(ctx, cross(alice, row, "c2")); code(err) != "state" {
			t.Fatalf("a cleanup of a %s row: %v", name, err)
		}
		if _, err := s.ManualDone(ctx, ManualReq{Network: "fixture", Row: row.ID, Revision: row.Revision, Command: "m2", Iss: alice.iss, Sub: alice.sub}); code(err) != "state" {
			t.Fatalf("manual-done of a %s row: %v", name, err)
		}
	}
	// A superseded row whose fingerprint is planted equal to the account's installed row's (written
	// into the store: an install of the same fingerprint would have adopted it).
	first := install(t, s, alice, "f1", "acct4", OriginMade, key("first"))
	second := install(t, s, alice, "f2", "acct4", OriginMade, key("second"))
	if _, err := s.db.Exec(ctx, `UPDATE trust_ledger_entry SET identity=$2 WHERE row_id=$1`, first.ID, key("second")); err != nil {
		t.Fatal(err)
	}
	sup := state(t, s, first.ID)
	if sup.State != LedgerSuperseded || second.State != LedgerInstalled {
		t.Fatalf("the first install wasn't superseded: %s", sup.State)
	}
	if _, err := s.CrossCleanup(ctx, cross(alice, sup, "c3")); code(err) != "reserved" {
		t.Fatalf("a cleanup of a superseded row whose fingerprint an installed row holds: %v", err)
	}
	// A row from an older generation.
	old := unknownRow(t, s, alice, "old", keyEntry(key("old")))
	if _, err := s.db.Exec(ctx, `UPDATE trust_meta SET generation=generation+1`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CrossCleanup(ctx, cross(alice, old, "c4")); code(err) != "generation" {
		t.Fatalf("a row of an older generation: %v", err)
	}
	if _, err := s.ManualDone(ctx, ManualReq{Network: "fixture", Row: old.ID, Revision: old.Revision, Command: "m4", Iss: alice.iss, Sub: alice.sub}); code(err) != "generation" {
		t.Fatalf("manual-done of a row of an older generation: %v", err)
	}
}

// Two concurrent cleanups of one row cross once.
func TestCleanupCrossesOnce(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	r := unknownRow(t, s, alice, "a", keyEntry(key("a")))
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.CrossCleanup(ctx, cross(alice, r, fmt.Sprintf("cmd-%d", i))); err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			} else if code(err) != "revision" {
				t.Errorf("a losing crossing: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := state(t, s, r.ID); won != 1 || got.Tries != 1 {
		t.Fatalf("%d crossings won, %d tries", won, got.Tries)
	}
}

// Each entry settles by its own policy and the provider's word, for the cleanup that crossed the
// row last; a manual entry waits for manual-done, which a cleanup can't stand in for.
func TestCleanupSettlesByEntry(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	r := unknownRow(t, s, alice, "a",
		keyEntry(key("k")),
		EntrySpec{Kind: "fixture-secret", Step: "fixture/login-secret", Policy: PolicyBestEffort, Identity: key("sec")},
		EntrySpec{Kind: "fixture-pin", Step: "fixture/login-pin", Policy: PolicyManual})
	if r.PendingSince == 0 {
		t.Fatal("an unknown row has no pending-since")
	}
	c1 := ok(t)(s.CrossCleanup(ctx, cross(alice, r, "cmd-1")))
	if c1.Entries[0].State != EntryCleanupCrossed || c1.Entries[1].State != EntryCleanupCrossed || c1.Entries[2].State != EntryPending {
		t.Fatalf("what crossed: %+v", c1.Entries)
	}
	// Another command's word on this crossing is refused.
	if _, err := s.SettleCleanup(ctx, "fixture", r.ID, "cmd-other", CleanupBySigned, map[int]string{0: EntryCleaned}); code(err) != "stale" {
		t.Fatalf("another command's settling: %v", err)
	}
	// The key confirmed removed; the secret's answer lost (it stays crossed).
	c1 = ok(t)(s.SettleCleanup(ctx, "fixture", r.ID, "cmd-1", CleanupBySigned, map[int]string{0: EntryCleaned}))
	if c1.State != LedgerCleanupCrossed || c1.Entries[0].State != EntryCleaned || c1.Entries[1].State != EntryCleanupCrossed {
		t.Fatalf("after the first cleanup: %+v", c1)
	}
	// Settling again with the same word changes nothing (no revision raised).
	if again := ok(t)(s.SettleCleanup(ctx, "fixture", r.ID, "cmd-1", CleanupBySigned, map[int]string{0: EntryCleaned})); again.Revision != c1.Revision {
		t.Fatalf("a repeated settling raised the revision: %+v", again)
	}
	// A retry: the secret checked absent; the PIN guess still the person's.
	c2 := ok(t)(s.CrossCleanup(ctx, cross(alice, c1, "cmd-2")))
	if c2.Tries != 2 {
		t.Fatalf("the retry's tries: %d", c2.Tries)
	}
	// The first command can't settle the second's crossing.
	if _, err := s.SettleCleanup(ctx, "fixture", r.ID, "cmd-1", CleanupBySigned, map[int]string{1: EntryAbsent}); code(err) != "stale" {
		t.Fatalf("an earlier command settling a later crossing: %v", err)
	}
	c2 = ok(t)(s.SettleCleanup(ctx, "fixture", r.ID, "cmd-2", CleanupBySigned, map[int]string{1: EntryAbsent}))
	if c2.State != LedgerCleanupCrossed || !c2.Pending() || c2.Entries[2].State != EntryPending {
		t.Fatalf("after the second cleanup: %+v", c2)
	}
	// Nothing left a cleanup can do: refused as manual, costing no try.
	if _, err := s.CrossCleanup(ctx, cross(alice, c2, "cmd-3")); code(err) != "manual" {
		t.Fatalf("a cleanup of a manual-only row: %v", err)
	}
	if got := state(t, s, r.ID); got.Tries != 2 || got.Revision != c2.Revision {
		t.Fatalf("a manual refusal changed the row: %+v", got)
	}
	done := ok(t)(s.ManualDone(ctx, ManualReq{Network: "fixture", Row: r.ID, Revision: c2.Revision, Command: "cmd-done", Iss: alice.iss, Sub: alice.sub}))
	if done.State != LedgerManualDone || done.Pending() || done.PendingSince != 0 || done.CleanupCommand != "cmd-done" {
		t.Fatalf("manual-done: %+v", done)
	}
	if again := ok(t)(s.ManualDone(ctx, ManualReq{Network: "fixture", Row: r.ID, Revision: c2.Revision, Command: "cmd-done", Iss: alice.iss, Sub: alice.sub})); again.Revision != done.Revision {
		t.Fatalf("manual-done again: %+v", again)
	}
	// A row whose entries are all confirmed removed is cleaned; all absent, absent.
	for want, outcome := range map[string]string{LedgerCleaned: EntryCleaned, LedgerAbsent: EntryAbsent} {
		x := unknownRow(t, s, alice, "x-"+want, keyEntry(key("x-"+want)))
		ok(t)(s.CrossCleanup(ctx, cross(alice, x, "cmd-x-"+want)))
		if x = ok(t)(s.SettleCleanup(ctx, "fixture", x.ID, "cmd-x-"+want, CleanupBySigned, map[int]string{0: outcome})); x.State != want || x.Pending() {
			t.Fatalf("all %s: %+v", outcome, x)
		}
		if again := ok(t)(s.SettleCleanup(ctx, "fixture", x.ID, "cmd-x-"+want, CleanupBySigned, map[int]string{0: outcome})); again.Revision != x.Revision {
			t.Fatal("settling a settled row again raised its revision")
		}
	}
	// An entry index that isn't the row's, and an outcome that isn't the provider's word.
	y := unknownRow(t, s, alice, "y", keyEntry(key("y")))
	ok(t)(s.CrossCleanup(ctx, cross(alice, y, "cmd-y")))
	if _, err := s.SettleCleanup(ctx, "fixture", y.ID, "cmd-y", CleanupBySigned, map[int]string{3: EntryCleaned}); code(err) != "bad_request" {
		t.Fatalf("an index past the row's entries: %v", err)
	}
	if _, err := s.SettleCleanup(ctx, "fixture", y.ID, "cmd-y", CleanupBySigned, map[int]string{0: EntryManualDone}); code(err) != "bad_request" {
		t.Fatalf("manual-done as a cleanup's outcome: %v", err)
	}
}

// The operator's cleanup order: the targeting rule with the person it names, audited, taken once
// by the crossing it names, within its time.
func TestCleanupOrders(t *testing.T) {
	f := newFixture(t, true)
	s, ctx := f.svc.Store, context.Background()
	a, b := newPerson("person-a", "user-a"), newPerson("person-b", "user-b")
	for _, p := range []person{a, b} {
		if status, out := f.bind(p); status != 200 {
			t.Fatalf("bind: %d %v", status, out)
		}
	}
	pa := ledgerPerson{iss, a.sub, a.keys.UserID}
	r := unknownRow(t, s, pa, "a", keyEntry(key("a")))
	now := time.Now()
	if _, err := s.OrderCleanup(ctx, iss, "user-b", r.ID, now); code(err) != "owner" {
		t.Fatalf("an order naming the wrong person: %v", err)
	}
	if _, err := s.OrderCleanup(ctx, iss, "user-nobody", r.ID, now); err == nil {
		t.Fatal("an order for an unbound person")
	}
	o, err := s.OrderCleanup(ctx, iss, "user-a", r.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	var audited []string
	rows, _ := s.db.Query(ctx, `SELECT sub, outcome FROM trust_audit WHERE action='bridge-cleanup' ORDER BY seq`)
	for rows.Next() {
		var sub, outcome string
		_ = rows.Scan(&sub, &outcome)
		audited = append(audited, sub+":"+outcome)
	}
	rows.Close()
	if !slices.Equal(audited, []string{"person-b:refused:owner", ":refused:unbound", "person-a:ordered"}) {
		t.Fatalf("the audit: %v", audited)
	}
	listed, _ := s.Orders(ctx, "fixture", now)
	if len(listed) != 1 || listed[0].ID != o.ID || listed[0].Row != r.ID {
		t.Fatalf("the orders listed: %+v", listed)
	}
	c := CleanupCross{Network: "fixture", Row: r.ID, Revision: o.Revision, Command: o.ID, Iss: o.Iss, Sub: o.Sub, Order: o.ID}
	if _, err = s.CrossCleanup(ctx, CleanupCross{Network: "fixture", Row: r.ID, Revision: o.Revision, Command: o.ID, Iss: b.keys.UserID, Sub: b.sub, Order: o.ID}); code(err) != "owner" {
		t.Fatalf("an order's crossing for another person: %v", err)
	}
	ok(t)(s.CrossCleanup(ctx, c))
	if listed, _ = s.Orders(ctx, "fixture", now); len(listed) != 0 {
		t.Fatalf("a taken order still listed: %+v", listed)
	}
	// An expired order is never listed or taken.
	r2 := unknownRow(t, s, pa, "b", keyEntry(key("b")))
	o2, err := s.OrderCleanup(ctx, iss, "user-a", r2.ID, now.Add(-OrderTTL-time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if listed, _ = s.Orders(ctx, "fixture", now); len(listed) != 0 {
		t.Fatalf("an expired order listed: %+v", listed)
	}
	if _, err = s.CrossCleanup(ctx, CleanupCross{Network: "fixture", Row: r2.ID, Revision: o2.Revision, Command: o2.ID, Iss: o2.Iss, Sub: o2.Sub, Order: o2.ID}); code(err) != "order" {
		t.Fatalf("an expired order taken: %v", err)
	}
}

// The upgrade from schema 3, with mixed rows: pending rows count from their last change, nothing
// else changes; a failed upgrade leaves the store as it was.
func TestLedgerUpgradeFromSchema3(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, Marker{ID: markerA, Generation: 1}, zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	installed := install(t, s, alice, "i", "acct", OriginMade, key("s"))
	unknown := unknownRow(t, s, alice, "u", keyEntry(key("u")))
	failed := ok(t)(s.SettleLogin(ctx, "fixture", ok(t)(s.RecordLoginEffect(ctx, effect(alice, "f", nil))).LoginSession))
	crossed := unknownRow(t, s, alice, "c", keyEntry(key("c")))
	crossed = ok(t)(s.CrossCleanup(ctx, cross(alice, crossed, "cmd-c")))
	// Back to schema 3.
	for _, q := range append(undo4, `UPDATE trust_version SET version=3`) {
		if _, err = s.db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	// A failing upgrade: a view in the way of the orders' table.
	if _, err = s.db.Exec(ctx, `CREATE VIEW trust_ledger_order AS SELECT 1`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, err = Open(dir, zerolog.Nop()); err == nil {
		t.Fatal("an upgrade that can't make its table opened")
	}
	ro, err := OpenReadOnly(dir, zerolog.Nop())
	if err == nil {
		_ = ro.Close()
		t.Fatal("a store left at schema 3 opened read-only as this build's")
	}
	check, err := dbutil.NewFromConfig("check", dbutil.Config{PoolConfig: dbutil.PoolConfig{Type: "sqlite3-fk-wal",
		URI: "file:" + filepath.Join(dir, StoreFile), MaxOpenConns: 1}}, dbutil.ZeroLogger(zerolog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err = check.QueryRow(ctx, `SELECT COUNT(*) FROM pragma_table_info('trust_ledger_row') WHERE name IN ('cleanup_command', 'pending_since')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a failed upgrade left %d of its columns (%v)", n, err)
	}
	if _, err = check.Exec(ctx, `DROP VIEW trust_ledger_order`); err != nil {
		t.Fatal(err)
	}
	_ = check.Close()
	s, err = Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int64
	if err = s.db.QueryRow(ctx, `SELECT version FROM trust_version`).Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("the version: %d %v", version, err)
	}
	for _, want := range []*LedgerRow{installed, unknown, failed, crossed} {
		got := state(t, s, want.ID)
		if got.State != want.State || got.Revision != want.Revision || len(got.Entries) != len(want.Entries) {
			t.Fatalf("a row changed in the upgrade: %+v, was %+v", got, want)
		}
		if (got.PendingSince != 0) != got.Pending() || (got.Pending() && got.PendingSince != got.UpdatedAt) {
			t.Fatalf("pending-since after the upgrade: %+v", got)
		}
		if got.CleanupCommand != "" {
			t.Fatalf("a cleanup command after the upgrade: %+v", got)
		}
	}
	// The crossing made before the upgrade has no command on record: a settling under any command
	// is refused (stale), and the row stays crossed for its next try or the person.
	if _, err = s.SettleCleanup(ctx, "fixture", crossed.ID, "cmd-c", CleanupBySigned, map[int]string{0: EntryCleaned}); code(err) != "stale" {
		t.Fatalf("settling a crossing from before the upgrade: %v", err)
	}
	ok(t)(s.CrossCleanup(ctx, cross(alice, state(t, s, crossed.ID), "cmd-c2")))
	// A second open changes nothing.
	_ = s.Close()
	s, err = Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	if got := state(t, s, unknown.ID); got.Revision != unknown.Revision {
		t.Fatal("a second open changed a row")
	}
}

// A device registered after install is its own row and pointer beside the account's: it never
// freezes the account, and a later device supersedes it.
func TestLedgerDeviceRows(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	acct := install(t, s, alice, "a", "acct", OriginMade, key("session"))
	dev := func(session, id string) *LedgerRow {
		e := effect(alice, session, &EntrySpec{Kind: "fixture-device", Step: "fixture/device-register", Policy: PolicyConfirmed, Identity: key(id)})
		e.Kind = RowKindDevice
		ok(t)(s.RecordLoginEffect(ctx, e))
		b := Begin{LoginEffect: effect(alice, session, nil), LoginID: "acct", Origin: OriginMade,
			Session: EntrySpec{Kind: "fixture-device", Step: "install", Policy: PolicyConfirmed, Identity: key(id)}}
		b.Kind = RowKindDevice
		r := ok(t)(s.BeginInstall(ctx, b))
		if len(r.Entries) != 1 || r.Kind != RowKindDevice {
			t.Fatalf("the device's row: %+v", r)
		}
		if p, installing, _ := s.AccountPointer(ctx, "fixture", "acct"); installing || p.Row != acct.ID {
			t.Fatal("a device's install froze its account")
		}
		return ok(t)(s.FinishInstall(ctx, "fixture", r.ID, "acct", r.Base))
	}
	d1 := dev("a", "dev-1") // the account's own login session, a row of its own kind
	if p, _ := s.DevicePointer(ctx, "fixture", "acct"); p.Row != d1.ID {
		t.Fatalf("the device pointer: %+v", p)
	}
	if p, _, _ := s.AccountPointer(ctx, "fixture", "acct"); p.Row != acct.ID {
		t.Fatal("a device moved the account's pointer")
	}
	d2 := dev("b", "dev-2")
	if got := state(t, s, d1.ID); got.State != LedgerSuperseded || !got.Pending() {
		t.Fatalf("the earlier device: %+v", got)
	}
	_ = d2
	// A device registration whose answer was lost settles unknown, pending.
	e := effect(alice, "c", &EntrySpec{Kind: "fixture-device", Step: "fixture/device-register", Policy: PolicyConfirmed, Identity: key("dev-3")})
	e.Kind = RowKindDevice
	ok(t)(s.RecordLoginEffect(ctx, e))
	if r := ok(t)(s.SettleKind(ctx, "fixture", RowKindDevice, "c")); r.State != LedgerUnknown || !r.Pending() {
		t.Fatalf("a lost registration: %+v", r)
	}
}

// signedOf reads a signed body from an answer member.
func signedOf(t *testing.T, v any) trustproto.Signed {
	t.Helper()
	raw, _ := json.Marshal(v)
	var s trustproto.Signed
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// The receipt's ledger summary and its pages: full counts and 16 rows within 16 KiB with 100
// pending rows; pages walking every row made before the snapshot exactly once while rows settle
// and new ones are made; an expired token, another person's and a cursor from another snapshot
// refused.
func TestReceiptLedgerSummaryAndPages(t *testing.T) {
	f := newFixture(t, true)
	s, ctx := f.svc.Store, context.Background()
	a := newPerson("person-a", "user-a")
	if status, out := f.bind(a); status != 200 {
		t.Fatalf("bind: %d %v", status, out)
	}
	pa := ledgerPerson{iss, a.sub, a.keys.UserID}
	pb := ledgerPerson{iss, "person-b", "user-b"}
	var made []*LedgerRow
	for i := range 100 {
		// Rows with several entries, so a listed row is near its bound.
		made = append(made, unknownRow(t, s, pa, fmt.Sprintf("s%03d", i), keyEntry(key(fmt.Sprint("k", i))),
			EntrySpec{Kind: "fixture-secret", Step: "fixture/login-secret", Policy: PolicyBestEffort},
			EntrySpec{Kind: "fixture-pin", Step: "fixture/login-pin", Policy: PolicyManual},
			EntrySpec{Kind: "fixture-session", Step: "fixture/login-step", Policy: PolicyConfirmed}))
	}
	unknownRow(t, s, pb, "other", keyEntry(key("other"))) // another person's: never in a's
	pub := f.bsk.Public().(ed25519.PublicKey)
	receipt := func() (string, trustproto.LedgerSummary, int) {
		n := nonce()
		status, out := f.post(map[string]any{"type": "receipt", "nonce": n, "grant": f.grant(a.sub, "receipt", trustproto.ReceiptContext(n), nil)})
		if status != 200 {
			t.Fatalf("receipt: %d %v", status, out)
		}
		raw, _ := json.Marshal(out)
		signed := signedOf(t, out["ledger"])
		if !trustproto.VerifyBody(pub, trustproto.LedgerSummaryDomain, n, signed) {
			t.Fatal("the summary's signature")
		}
		if trustproto.VerifyBody(pub, trustproto.LedgerPageDomain, n, signed) || trustproto.VerifyBody(pub, trustproto.LedgerSummaryDomain, nonce(), signed) {
			t.Fatal("the summary verified under another domain or nonce")
		}
		var sum trustproto.LedgerSummary
		if err := json.Unmarshal([]byte(signed.Body), &sum); err != nil {
			t.Fatal(err)
		}
		return n, sum, len(raw) + 1
	}
	n, sum, size := receipt()
	if size > trustproto.MaxAnswer {
		t.Fatalf("the receipt's answer is %d bytes", size)
	}
	if sum.Pending != 100 || len(sum.Counts) != 1 || sum.Counts[0].N != 100 || sum.Counts[0].State != LedgerUnknown || len(sum.Rows) != 16 ||
		sum.Sub != a.sub || sum.Nonce != n || len(sum.TrustLoss) != 0 {
		t.Fatalf("the summary: pending %d, counts %+v, %d rows", sum.Pending, sum.Counts, len(sum.Rows))
	}
	for i, r := range sum.Rows {
		raw, _ := json.Marshal(r)
		if r.ID != made[i].ID || len(raw) > trustproto.MaxSummaryRow || len(r.Entries) == 0 {
			t.Fatalf("listed row %d: %s", i, raw)
		}
	}
	page := func(n, token, sub string, cursor *trustproto.PageCursor) (int, trustproto.LedgerPage) {
		body := map[string]any{"type": "page", "nonce": n, "token": token, "sub": sub}
		if cursor != nil {
			body["cursor"] = cursor
		}
		status, out := f.post(body)
		if status != 200 {
			return status, trustproto.LedgerPage{}
		}
		raw, _ := json.Marshal(out)
		if len(raw)+1 > trustproto.MaxAnswer {
			t.Fatalf("a page of %d bytes", len(raw)+1)
		}
		signed := signedOf(t, out["page"])
		if !trustproto.VerifyBody(pub, trustproto.LedgerPageDomain, n, signed) {
			t.Fatal("a page's signature")
		}
		var p trustproto.LedgerPage
		_ = json.Unmarshal([]byte(signed.Body), &p)
		return status, p
	}
	// Walk every page while rows settle and new ones are made between pages.
	seen := map[string]int{}
	var cursor *trustproto.PageCursor
	settledMid := map[string]bool{}
	for pages := 0; ; pages++ {
		status, p := page(n, sum.Token, a.sub, cursor)
		if status != 200 || p.Snapshot != sum.Snapshot || len(p.Rows) > trustproto.PageRows {
			t.Fatalf("page %d: %d %+v", pages, status, p)
		}
		for _, r := range p.Rows {
			seen[r.ID]++
		}
		// Between pages: a row ahead settles (manual-done), and a new row is made.
		for _, r := range made {
			if seen[r.ID] == 0 && !settledMid[r.ID] {
				cur := state(t, s, r.ID)
				ok(t)(s.ManualDone(ctx, ManualReq{Network: "fixture", Row: r.ID, Revision: cur.Revision, Command: "done-" + r.ID, Iss: pa.iss, Sub: pa.sub}))
				settledMid[r.ID] = true
				break
			}
		}
		unknownRow(t, s, pa, fmt.Sprintf("late-%d", pages), keyEntry(key(fmt.Sprint("late", pages))))
		if p.Next == nil {
			break
		}
		cursor = p.Next
	}
	for _, r := range made {
		want := 1
		if settledMid[r.ID] {
			want = 0
		}
		if seen[r.ID] != want {
			t.Fatalf("row %s listed %d times (settled mid-walk: %v)", r.ID, seen[r.ID], settledMid[r.ID])
		}
	}
	if len(seen) != 100-len(settledMid) {
		t.Fatalf("the walk listed %d rows; %d settled", len(seen), len(settledMid))
	}
	// Refused: another person's token, a token for another nonce, an expired one, a cursor from
	// another snapshot, past the snapshot, or naming another row at its sequence.
	if status, _ := page(n, sum.Token, "person-b", nil); status != 403 {
		t.Fatalf("another person's token: %d", status)
	}
	if status, _ := page(nonce(), sum.Token, a.sub, nil); status != 403 {
		t.Fatalf("a token for another nonce: %d", status)
	}
	n2, sum2, _ := receipt()
	if status, _ := page(n2, sum2.Token, a.sub, &trustproto.PageCursor{Snapshot: sum.Snapshot, Seq: made[3].Seq, ID: made[3].ID}); status != 403 {
		t.Fatalf("a cursor from another snapshot: %d", status)
	}
	if status, _ := page(n2, sum2.Token, a.sub, &trustproto.PageCursor{Snapshot: sum2.Snapshot, Seq: made[3].Seq, ID: made[4].ID}); status != 403 {
		t.Fatalf("a cursor naming another row: %d", status)
	}
	if status, _ := page(n2, sum2.Token, a.sub, &trustproto.PageCursor{Snapshot: sum2.Snapshot, Seq: sum2.Snapshot + 1, ID: made[4].ID}); status != 403 {
		t.Fatalf("a cursor past the snapshot: %d", status)
	}
	if status, _ := page(n2, sum2.Token, a.sub, &trustproto.PageCursor{Snapshot: sum2.Snapshot, Seq: made[3].Seq, ID: made[3].ID}); status != 200 {
		t.Fatalf("a good cursor: %d", status)
	}
	f.now = f.now.Add((trustproto.PageTokenTTL + 1) * time.Second)
	if status, _ := page(n2, sum2.Token, a.sub, nil); status != 403 {
		t.Fatalf("an expired token: %d", status)
	}
	// A page request may carry nothing of a bind's or a receipt's.
	status, _ := f.post(map[string]any{"type": "page", "nonce": n2, "token": sum2.Token, "sub": a.sub, "grant": "x"})
	if status != 400 {
		t.Fatalf("a page with a grant: %d", status)
	}
}

// Install against cleanup, in the store: an install's three steps and a cleanup's three (its
// admission's read, its crossing, its removal and settling) in every interleaving (twenty orders),
// each again with the store closed and opened again between every two steps (the trust service
// restarted), on an X-style key entry and on a planted equal fingerprint. After each: the fake
// provider never removed a key an installing or installed row held when the removal arrived;
// either the cleanup crossed first and the install was refused, or step 1 came first and the
// cleanup was refused, or the pending row was adopted and released; and no row is left pending
// without a legal cleanup.
func TestInstallAgainstCleanupInterleavings(t *testing.T) {
	orders := interleavings(3, 3)
	if len(orders) != 20 {
		t.Fatalf("%d orders", len(orders))
	}
	for _, shape := range []string{"key", "fingerprint"} {
		for _, restart := range []bool{false, true} {
			for _, order := range orders {
				name := fmt.Sprintf("%s/restart=%v/%v", shape, restart, order)
				t.Run(name, func(t *testing.T) { runInterleaving(t, shape, restart, order) })
			}
		}
	}
}

// interleavings lists every order of a steps of one side (0) and b of the other (1).
func interleavings(a, b int) [][]int {
	if a == 0 && b == 0 {
		return [][]int{{}}
	}
	var out [][]int
	if a > 0 {
		for _, rest := range interleavings(a-1, b) {
			out = append(out, append([]int{0}, rest...))
		}
	}
	if b > 0 {
		for _, rest := range interleavings(a, b-1) {
			out = append(out, append([]int{1}, rest...))
		}
	}
	return out
}

func runInterleaving(t *testing.T, shape string, restart bool, order []int) {
	dir := t.TempDir()
	if err := Init(dir, Marker{ID: markerA, Generation: 1}, zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	shared := key("shared-" + shape)
	// The provider: what is live there.
	live := map[string]bool{shared: true}
	var pending *LedgerRow
	var newSession EntrySpec
	switch shape {
	case "key":
		// A row whose key registration's answer was lost; then a recovery login unlocks that key.
		pending = unknownRow(t, s, alice, "lost", keyEntry(shared))
		ok(t)(s.RecordLoginEffect(ctx, effect(alice, "recovery", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: shared})))
		newSession = sessionEntry(key("new-session"))
		live[key("new-session")] = true
	case "fingerprint":
		// A superseded row whose stored fingerprint is planted equal to the next install's.
		first := install(t, s, alice, "first", "acct", OriginMade, shared)
		install(t, s, alice, "second", "acct", OriginMade, key("second"))
		pending = state(t, s, first.ID)
		ok(t)(s.RecordLoginEffect(ctx, effect(alice, "recovery", &EntrySpec{Kind: "fixture-session", Step: "fixture/login-step", Policy: PolicyConfirmed})))
		newSession = sessionEntry(shared)
	}
	var (
		inst          *LedgerRow
		installErr    error
		admitted      *LedgerRow
		admitErr      error
		crossed       *LedgerRow
		crossErr      error
		removedWhile  bool
		installSteps  = 0
		cleanupSteps  = 0
		installFailed = false
	)
	holdsLive := func(k string) bool {
		rows, _ := s.holders(ctx, "fixture", pending.ID, []string{k})
		for _, h := range rows {
			if h.State == LedgerInstalling || h.State == LedgerInstalled {
				return true
			}
		}
		return false
	}
	for _, side := range order {
		if restart {
			_ = s.Close()
			if s, err = Open(dir, zerolog.Nop()); err != nil {
				t.Fatal(err)
			}
		}
		if side == 0 {
			installSteps++
			if installFailed {
				continue
			}
			switch installSteps {
			case 1:
				inst, installErr = s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "recovery", nil), LoginID: "acct", Origin: OriginMade, Session: newSession})
				installFailed = installErr != nil
				if installFailed {
					ok(t)(s.SettleLogin(ctx, "fixture", "recovery"))
				}
			case 2:
				// The host's transaction: nothing in the trust store.
			case 3:
				if _, err := s.FinishInstall(ctx, "fixture", inst.ID, "acct", inst.Base); err != nil {
					t.Fatalf("step 3: %v", err)
				}
			}
			continue
		}
		cleanupSteps++
		switch cleanupSteps {
		case 1:
			// Admission: the targeting rule's read, uncached.
			admitted, admitErr = s.LedgerRowByID(ctx, pending.ID)
			if admitErr == nil && !cleanupEligible(admitted) {
				admitErr = ErrLedgerState
			}
		case 2:
			if admitErr == nil {
				crossed, crossErr = s.CrossCleanup(ctx, cross(alice, admitted, "cmd-cleanup"))
			}
		case 3:
			if admitErr == nil && crossErr == nil {
				// The removal reaches the provider.
				if holdsLive(shared) {
					removedWhile = true
				}
				delete(live, shared)
				ok(t)(s.SettleCleanup(ctx, "fixture", crossed.ID, "cmd-cleanup", CleanupBySigned, map[int]string{0: EntryCleaned}))
			}
		}
	}
	if removedWhile {
		t.Fatal("a removal reached the provider while an installing or installed row held its key")
	}
	cleanupCrossed := admitErr == nil && crossErr == nil
	adopted := state(t, s, pending.ID).State == LedgerReleased
	switch {
	case cleanupCrossed && installErr == nil:
		t.Fatalf("both the cleanup and the install went ahead (install %+v)", inst)
	case cleanupCrossed && code(installErr) != "reserved":
		t.Fatalf("the cleanup crossed and the install was refused for %v", installErr)
	case !cleanupCrossed && installErr != nil:
		t.Fatalf("the cleanup didn't cross (%v / %v) and the install was refused (%v)", admitErr, crossErr, installErr)
	case !cleanupCrossed && !adopted && code(crossErr) != "reserved" && code(admitErr) != "state":
		t.Fatalf("the cleanup refused for %v / %v, the row %s", admitErr, crossErr, state(t, s, pending.ID).State)
	}
	// Nothing settled while what it named is live and unheld, nothing pending without a legal
	// cleanup: the pending row is cleaned (its key removed), released (adopted: held by the
	// install), or still pending and cleanable now that the install has settled.
	final := state(t, s, pending.ID)
	switch final.State {
	case LedgerCleaned:
		if live[shared] {
			t.Fatal("cleaned while the key is still live")
		}
	case LedgerReleased:
		if !holdsLive(shared) {
			t.Fatal("released while nothing holds the key")
		}
	default:
		if !final.Pending() || holdsLive(shared) {
			t.Fatalf("left %s, pending %v, the key held %v", final.State, final.Pending(), holdsLive(shared))
		}
	}
}

// A crossing record names its command's kind as well as its ID: an operator's order and a signed
// command whose IDs are equal (the two domains overlap) are never each other's retry, in the
// crossing, the settling or manual-done (review repair).
func TestCleanupRecordsAreTypedByKind(t *testing.T) {
	f := newFixture(t, true)
	s, ctx := f.svc.Store, context.Background()
	a := newPerson("person-a", "user-a")
	if status, out := f.bind(a); status != 200 {
		t.Fatalf("bind: %d %v", status, out)
	}
	pa := ledgerPerson{iss, a.sub, a.keys.UserID}
	r := unknownRow(t, s, pa, "o", keyEntry(key("o")))
	o, err := s.OrderCleanupFor(ctx, iss, a.sub, r.ID, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	asOrder := CleanupCross{Network: "fixture", Row: r.ID, Revision: o.Revision, Command: o.ID, Iss: iss, Sub: a.sub, Order: o.ID}
	crossed := ok(t)(s.CrossCleanup(ctx, asOrder))
	if crossed.CleanupBy != CleanupByOrder || crossed.CleanupCommand != o.ID {
		t.Fatalf("the order's crossing: %+v", crossed)
	}
	// A signed command carrying the order's ID, at the revision the order named: not its retry.
	asSigned := asOrder
	asSigned.Order = ""
	if _, err := s.CrossCleanup(ctx, asSigned); code(err) != "revision" {
		t.Fatalf("a signed command posing as the order's retry: %v", err)
	}
	if _, err := s.SettleCleanup(ctx, "fixture", r.ID, o.ID, CleanupBySigned, map[int]string{0: EntryCleaned}); code(err) != "stale" {
		t.Fatalf("a signed command settling the order's crossing: %v", err)
	}
	// The order's own retry is answered as it stands (no try spent).
	if again := ok(t)(s.CrossCleanup(ctx, asOrder)); again.Revision != crossed.Revision || again.Tries != 1 {
		t.Fatalf("the order's retry: %+v", again)
	}
	settled := ok(t)(s.SettleCleanup(ctx, "fixture", r.ID, o.ID, CleanupByOrder, map[int]string{0: EntryCleaned}))
	if settled.State != LedgerCleaned {
		t.Fatalf("the order's settling: %+v", settled)
	}

	// The other way: a signed command's crossing, and an "order" with its ID.
	r2 := unknownRow(t, s, pa, "s", keyEntry(key("s")))
	signed := cross(pa, r2, "order-0123456789abcdef0123456789abcdef")
	c2 := ok(t)(s.CrossCleanup(ctx, signed))
	if c2.CleanupBy != CleanupBySigned {
		t.Fatalf("a signed crossing's kind: %+v", c2)
	}
	posing := signed
	posing.Order = signed.Command
	if _, err := s.CrossCleanup(ctx, posing); code(err) != "revision" {
		t.Fatalf("an order posing as the signed command's retry: %v", err)
	}
	if _, err := s.SettleCleanup(ctx, "fixture", r2.ID, signed.Command, CleanupByOrder, map[int]string{0: EntryCleaned}); code(err) != "stale" {
		t.Fatalf("an order settling a signed crossing: %v", err)
	}
	if again := ok(t)(s.CrossCleanup(ctx, signed)); again.Revision != c2.Revision || again.Tries != 1 {
		t.Fatalf("the signed command's own retry: %+v", again)
	}
	// manual-done is a signed command's only, and so is its record.
	done := ok(t)(s.ManualDone(ctx, ManualReq{Network: "fixture", Row: r2.ID, Revision: c2.Revision, Command: "cmd-done-0000000001", Iss: iss, Sub: a.sub}))
	if done.CleanupBy != CleanupBySigned {
		t.Fatalf("manual-done's kind: %+v", done)
	}
}
