package trust

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
)

func ledgerStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	if err := Init(dir, Marker{ID: markerA, Generation: 4}, zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func key(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type ledgerPerson struct{ iss, sub, user string }

var (
	alice = ledgerPerson{"https://home.example.test", "sub-alice", "alice"}
	bob   = ledgerPerson{"https://home.example.test", "sub-bob", "bob"}
)

func effect(p ledgerPerson, session string, cross *EntrySpec) LoginEffect {
	return LoginEffect{Iss: p.iss, Sub: p.sub, UserID: p.user, Network: "fixture", Session: session,
		CommandID: "cmd-" + session, Deadline: time.Now().Add(time.Minute).UnixMilli(), Cross: cross}
}

func sessionEntry(identity string) EntrySpec {
	return EntrySpec{Kind: "fixture-session", Step: "install", Policy: PolicyConfirmed, Identity: identity}
}

func code(err error) string { return LedgerCode(err) }

// cross is a person's cleanup crossing of a row at its revision as read, under command.
func cross(p ledgerPerson, r *LedgerRow, command string) CleanupCross {
	return CleanupCross{Network: r.Network, Row: r.ID, Revision: r.Revision, Command: command, Iss: p.iss, Sub: p.sub}
}

// undo4 takes a store back from schema 4 to 3 (the upgrade tests).
var undo4 = []string{`DROP TABLE trust_ledger_order`, `DROP INDEX trust_ledger_row_person_seq`,
	`ALTER TABLE trust_ledger_row DROP COLUMN cleanup_command`, `ALTER TABLE trust_ledger_row DROP COLUMN cleanup_by`, `ALTER TABLE trust_ledger_row DROP COLUMN pending_since`,
	`ALTER TABLE trust_ledger_entry DROP COLUMN cleanup_seq`}

func ok(t *testing.T) func(*LedgerRow, error) *LedgerRow {
	return func(r *LedgerRow, err error) *LedgerRow {
		t.Helper()
		if err != nil {
			t.Fatalf("ledger write: %v", err)
		}
		return r
	}
}

// install runs a login through steps 1 and 3 with one state-changing step, and returns its row.
func install(t *testing.T, s *Store, p ledgerPerson, session, loginID, origin, fp string) *LedgerRow {
	t.Helper()
	ctx := context.Background()
	ok(t)(s.RecordLoginEffect(ctx, effect(p, session, &EntrySpec{Kind: "fixture-session", Step: "fixture/login-step", Policy: PolicyConfirmed})))
	r := ok(t)(s.BeginInstall(ctx, Begin{LoginEffect: effect(p, session, nil), LoginID: loginID, Origin: origin, Session: sessionEntry(fp)}))
	return ok(t)(s.FinishInstall(ctx, "fixture", r.ID, loginID, r.Base))
}

func state(t *testing.T, s *Store, id string) *LedgerRow {
	t.Helper()
	r, err := s.LedgerRowByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A login is poisoned from its crossing record: settled failed only when nothing state-changing
// may have left, unknown otherwise, and refused at every later effect.
func TestLedgerLoginPoisoning(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	// A dial (no entry): the row opens; settled, it fails.
	r := ok(t)(s.RecordLoginEffect(ctx, effect(alice, "dial-only", nil)))
	if r.State != LedgerOpen || r.Generation != 4 || r.Crossed {
		t.Fatalf("a login's first effect: %+v", r)
	}
	r = ok(t)(s.SettleLogin(ctx, "fixture", "dial-only"))
	if r.State != LedgerFailed {
		t.Fatalf("a login that never crossed settled %s", r.State)
	}
	if _, err := s.RecordLoginEffect(ctx, effect(alice, "dial-only", nil)); code(err) != "state" {
		t.Fatalf("an effect of a failed login: %v", err)
	}
	// Two state-changing steps: both entries, the first step named, then unknown.
	two := &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: key("k1")}
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "two", two)))
	r = ok(t)(s.RecordLoginEffect(ctx, effect(alice, "two", &EntrySpec{Kind: "fixture-secret", Step: "fixture/login-secret", Policy: PolicyBestEffort})))
	if r.State != LedgerCrossed || len(r.Entries) != 2 || r.Step != "fixture/login-key" {
		t.Fatalf("two crossings: %+v", r)
	}
	r = ok(t)(s.SettleLogin(ctx, "fixture", "two"))
	if r.State != LedgerUnknown || !r.Pending() || r.Entries[0].State != EntryPending || r.Entries[1].State != EntryPending {
		t.Fatalf("a crossed login settled: %+v", r)
	}
	// Poisoned: no later effect, no install, and settling again changes nothing.
	if _, err := s.RecordLoginEffect(ctx, effect(alice, "two", nil)); code(err) != "state" {
		t.Fatalf("an effect after unknown: %v", err)
	}
	if _, err := s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "two", nil), LoginID: "acct", Origin: OriginMade, Session: sessionEntry(key("s"))}); code(err) != "state" {
		t.Fatalf("an install after unknown: %v", err)
	}
	if again := ok(t)(s.SettleLogin(ctx, "fixture", "two")); again.State != LedgerUnknown || again.Revision != r.Revision {
		t.Fatalf("settling again: %+v", again)
	}
	// Another person can't drive the session.
	if _, err := s.RecordLoginEffect(ctx, effect(bob, "two", nil)); code(err) != "owner" {
		t.Fatalf("another person's session: %v", err)
	}
	// A pasted session's entry never goes pending.
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "pasted", &EntrySpec{Kind: "fixture-cookie", Step: "fixture/login-cookies", Policy: PolicyNone})))
	if r = ok(t)(s.SettleLogin(ctx, "fixture", "pasted")); r.State != LedgerUnknown || r.Pending() {
		t.Fatalf("a pasted-only login: %+v", r)
	}
}

// The install commit: base, pointer and replacement.
func TestLedgerInstallAndReplacement(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	r1 := install(t, s, alice, "first", "acct", OriginMade, key("session-1"))
	p, installing, err := s.AccountPointer(ctx, "fixture", "acct")
	if err != nil || installing || p != (Pointer{Row: r1.ID, Revision: 1}) || r1.State != LedgerInstalled || r1.Base != (Pointer{}) {
		t.Fatalf("first install: %+v %+v %v %v", r1, p, installing, err)
	}
	// A reinstall with a new session supersedes the first (pending, to be cleaned).
	r2 := install(t, s, alice, "second", "acct", OriginMade, key("session-2"))
	if r2.Base != (Pointer{Row: r1.ID, Revision: 1}) {
		t.Fatalf("the reinstall's base: %+v", r2.Base)
	}
	if old := state(t, s, r1.ID); old.State != LedgerSuperseded || !old.Pending() {
		t.Fatalf("the replaced row: %+v", old)
	}
	// The same session reused: released.
	r3 := install(t, s, alice, "third", "acct", OriginMade, key("session-2"))
	if old := state(t, s, r2.ID); old.State != LedgerReleased || old.Pending() {
		t.Fatalf("the same session reused: %+v", old)
	}
	// A pasted session replaced: released, never cleaned.
	r4 := install(t, s, alice, "fourth", "acct2", OriginPasted, key("cookie-a"))
	install(t, s, alice, "fifth", "acct2", OriginMade, key("session-5"))
	if old := state(t, s, r4.ID); old.State != LedgerReleased {
		t.Fatalf("a pasted session replaced: %+v", old)
	}
	if p, _, _ = s.AccountPointer(ctx, "fixture", "acct"); p.Row != r3.ID || p.Revision != 3 {
		t.Fatalf("the pointer after three installs: %+v", p)
	}
}

// One install per account at a time, and a stale finalizer writes nothing.
func TestLedgerInstallingAndStaleFinalizers(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	r1 := install(t, s, alice, "first", "acct", OriginMade, key("s1"))
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "second", nil)))
	r2 := ok(t)(s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "second", nil), LoginID: "acct", Origin: OriginMade, Session: sessionEntry(key("s2"))}))
	if _, installing, _ := s.AccountPointer(ctx, "fixture", "acct"); !installing {
		t.Fatal("no freeze while installing")
	}
	// A second install of the account while one is installing is refused.
	if _, err := s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "third", nil), LoginID: "acct", Origin: OriginMade, Session: sessionEntry(key("s3"))}); code(err) != "installing" {
		t.Fatalf("a concurrent install: %v", err)
	}
	// Another network can't finish it, nor another login ID, nor another base.
	if _, err := s.FinishInstall(ctx, "other", r2.ID, "acct", r2.Base); code(err) != "owner" {
		t.Fatalf("another network: %v", err)
	}
	if _, err := s.FinishInstall(ctx, "fixture", r2.ID, "other", r2.Base); code(err) != "state" {
		t.Fatalf("another login: %v", err)
	}
	// The pointer moved meanwhile (the base's account lost): stale, nothing written.
	ok(t)(s.LoseAccount(ctx, "fixture", r1.ID))
	before := state(t, s, r2.ID)
	if _, err := s.FinishInstall(ctx, "fixture", r2.ID, "acct", r2.Base); code(err) != "stale" {
		t.Fatalf("a stale finalizer: %v", err)
	}
	if after := state(t, s, r2.ID); after.Revision != before.Revision || after.State != LedgerInstalling {
		t.Fatalf("a stale finalizer wrote: %+v", after)
	}
	if old := state(t, s, r1.ID); old.State != LedgerUnknown || !old.Pending() {
		t.Fatalf("a lost account's row: %+v", old)
	}
	// The stale row settles as an install that never committed: it never crossed, so failed.
	if r := ok(t)(s.AbortInstall(ctx, "fixture", r2.ID)); r.State != LedgerFailed || r.Pending() {
		t.Fatalf("an install that never crossed, aborted: %+v", r)
	}
	// One that crossed settles unknown.
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "crossed", &EntrySpec{Kind: "fixture-session", Step: "fixture/login-step", Policy: PolicyConfirmed})))
	r := ok(t)(s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "crossed", nil), LoginID: "acct", Origin: OriginMade, Session: sessionEntry(key("s4"))}))
	if r = ok(t)(s.AbortInstall(ctx, "fixture", r.ID)); r.State != LedgerUnknown || !r.Pending() {
		t.Fatalf("an install that crossed, aborted: %+v", r)
	}
	// A repeated finish of a landed install is answered as landed (its answer was lost).
	r5 := install(t, s, alice, "fifth", "acct3", OriginMade, key("s5"))
	if again := ok(t)(s.FinishInstall(ctx, "fixture", r5.ID, "acct3", r5.Base)); again.State != LedgerInstalled || again.Revision != r5.Revision {
		t.Fatalf("a repeated finish: %+v", again)
	}
}

// Install against cleanup: each side's crossing reads the other's rows holding its keys.
func TestLedgerInstallAgainstCleanup(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	shared := key("device-1")
	// A row that left a device and lost its answer goes unknown.
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "lost", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: shared})))
	lost := ok(t)(s.SettleLogin(ctx, "fixture", "lost"))
	before, _ := s.ReservationRevision(ctx, "fixture", shared)
	// Its cleanup crosses.
	crossed := ok(t)(s.CrossCleanup(ctx, cross(alice, lost, "cmd-clean-1")))
	if crossed.State != LedgerCleanupCrossed || crossed.Tries != 1 {
		t.Fatalf("a cleanup's crossing: %+v", crossed)
	}
	if after, _ := s.ReservationRevision(ctx, "fixture", shared); after <= before {
		t.Fatal("the crossing didn't raise the key's reservation record")
	}
	// Another command at the same revision crosses once; the same command again is answered as
	// it stands (its answer was lost).
	if _, err := s.CrossCleanup(ctx, cross(alice, lost, "cmd-clean-2")); code(err) != "revision" {
		t.Fatalf("a second crossing at the old revision: %v", err)
	}
	if again := ok(t)(s.CrossCleanup(ctx, cross(alice, lost, "cmd-clean-1"))); again.Revision != crossed.Revision || again.Tries != 1 {
		t.Fatalf("the same crossing again: %+v", again)
	}
	// An install holding the same key is refused while the removal may be in flight.
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "again", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: shared})))
	if _, err := s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "again", nil), LoginID: "acct", Origin: OriginMade, Session: sessionEntry(key("s"))}); code(err) != "reserved" {
		t.Fatalf("an install against a crossed cleanup: %v", err)
	}
	// Settled, the key is free: the install goes on.
	ok(t)(s.SettleCleanup(ctx, "fixture", lost.ID, "cmd-clean-1", CleanupBySigned, map[int]string{0: EntryCleaned}))
	r := ok(t)(s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "again", nil), LoginID: "acct", Origin: OriginMade, Session: sessionEntry(key("s"))}))
	// The other way: a cleanup holding a key an installing row holds is refused.
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "third", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: shared})))
	third := ok(t)(s.SettleLogin(ctx, "fixture", "third"))
	if _, err := s.CrossCleanup(ctx, cross(alice, third, "cmd-clean-3")); code(err) != "reserved" {
		t.Fatalf("a cleanup against an installing row: %v", err)
	}
	ok(t)(s.FinishInstall(ctx, "fixture", r.ID, "acct", r.Base))
	if _, err := s.CrossCleanup(ctx, cross(alice, third, "cmd-clean-3")); code(err) != "reserved" {
		t.Fatalf("a cleanup against an installed row: %v", err)
	}
	// An installed, installing, released or another state's row is never a cleanup's.
	if _, err := s.CrossCleanup(ctx, cross(alice, state(t, s, r.ID), "cmd-clean-4")); code(err) != "state" {
		t.Fatalf("a cleanup of an installed row: %v", err)
	}
}

// Adoption is effect-specific: only an entry of the same person and network whose kind and
// identity equal one the new row holds; the row's other entries keep their warnings.
func TestLedgerAdoption(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	k, sess := key("key-1"), key("session-1")
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "x", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: k})))
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "x", &EntrySpec{Kind: "fixture-secret", Step: "fixture/login-secret", Policy: PolicyBestEffort})))
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "x", &EntrySpec{Kind: "fixture-session", Step: "fixture/login-step", Policy: PolicyConfirmed, Identity: sess})))
	x := ok(t)(s.SettleLogin(ctx, "fixture", "x"))
	// A later install holding the same key adopts only that entry.
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "y", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: k})))
	y := ok(t)(s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "y", nil), LoginID: "acct", Origin: OriginMade, Session: sessionEntry(key("session-y"))}))
	x = state(t, s, x.ID)
	if x.State != LedgerUnknown || x.Entries[0].State != EntryReleased || x.Entries[1].State != EntryPending || x.Entries[2].State != EntryPending {
		t.Fatalf("adoption of one entry: %+v", x.Entries)
	}
	// The same identity under another kind is not adopted.
	ok(t)(s.FinishInstall(ctx, "fixture", y.ID, "acct", y.Base))
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "z", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: sess})))
	z := ok(t)(s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "z", nil), LoginID: "acct2", Origin: OriginMade, Session: sessionEntry(key("session-z"))}))
	if x = state(t, s, x.ID); x.Entries[2].State != EntryPending {
		t.Fatalf("another kind adopted: %+v", x.Entries)
	}
	ok(t)(s.AbortInstall(ctx, "fixture", z.ID))
	// An install holding the session itself adopts it; the secret (no identity) keeps its warning.
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "w", nil)))
	ok(t)(s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "w", nil), LoginID: "acct3", Origin: OriginMade, Session: sessionEntry(sess)}))
	if x = state(t, s, x.ID); x.State != LedgerUnknown || x.Entries[2].State != EntryReleased || x.Entries[1].State != EntryPending {
		t.Fatalf("the session adopted: %+v", x)
	}
	// Another person's pending row holding a key refuses the install outright.
	other := key("bobs-device")
	ok(t)(s.RecordLoginEffect(ctx, effect(bob, "b", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: other})))
	ok(t)(s.SettleLogin(ctx, "fixture", "b"))
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "a", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: other})))
	if _, err := s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "a", nil), LoginID: "acct4", Origin: OriginMade, Session: sessionEntry(key("sa"))}); code(err) != "reserved" {
		t.Fatalf("another person's pending key: %v", err)
	}
	// A row whose every entry is adopted is released.
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "solo", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: key("solo")})))
	solo := ok(t)(s.SettleLogin(ctx, "fixture", "solo"))
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "adopter", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: key("solo")})))
	ok(t)(s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "adopter", nil), LoginID: "acct5", Origin: OriginMade, Session: sessionEntry(key("sb"))}))
	if solo = state(t, s, solo.ID); solo.State != LedgerReleased || solo.Pending() {
		t.Fatalf("a row adopted whole: %+v", solo)
	}
}

// Cleanup's three tries, and manual-done.
func TestLedgerCleanupTriesAndManualDone(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	ok(t)(s.RecordLoginEffect(ctx, effect(alice, "x", &EntrySpec{Kind: "fixture-key", Step: "fixture/login-key", Policy: PolicyConfirmed, Identity: key("x")})))
	r := ok(t)(s.SettleLogin(ctx, "fixture", "x"))
	for i := 1; i <= MaxCleanupTries; i++ {
		r = ok(t)(s.CrossCleanup(ctx, cross(alice, r, fmt.Sprintf("cmd-try-%d", i))))
		if r.Tries != int64(i) {
			t.Fatalf("try %d: %+v", i, r)
		}
	}
	if _, err := s.CrossCleanup(ctx, cross(alice, r, "cmd-try-4")); code(err) != "tries" {
		t.Fatalf("a fourth try: %v", err)
	}
	if _, err := s.ManualDone(ctx, ManualReq{Network: "fixture", Row: r.ID, Revision: r.Revision - 1, Command: "cmd-done", Iss: alice.iss, Sub: alice.sub}); code(err) != "revision" {
		t.Fatalf("manual-done at a stale revision: %v", err)
	}
	r = ok(t)(s.ManualDone(ctx, ManualReq{Network: "fixture", Row: r.ID, Revision: r.Revision, Command: "cmd-done", Iss: alice.iss, Sub: alice.sub}))
	if r.State != LedgerManualDone || r.Pending() {
		t.Fatalf("manual-done: %+v", r)
	}
	// Disconnecting an installed account cleans its row and clears its pointer.
	inst := install(t, s, alice, "d", "acct", OriginMade, key("sd"))
	ok(t)(s.BeginDisconnect(ctx, "fixture", inst.ID, "acct", "cmd-disconnect"))
	if inst = ok(t)(s.SettleDisconnect(ctx, "fixture", inst.ID, LedgerCleaned)); inst.State != LedgerCleaned {
		t.Fatalf("disconnected: %+v", inst)
	}
	if p, _, _ := s.AccountPointer(ctx, "fixture", "acct"); p.Row != "" || p.Revision != 2 {
		t.Fatalf("the pointer after a disconnect: %+v", p)
	}
}

// A store made by 3a and 3c-1 (schema 1, no version table) with bindings, redeemed grants, audit
// rows, a fence and its marker opens at schema 2 with every row kept; the upgrade is one
// transaction, so one that fails part-way leaves the store as it was.
func TestLedgerUpgradeFromSchema1(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, StoreFile)
	old, err := dbutil.NewFromConfig("old", dbutil.Config{PoolConfig: dbutil.PoolConfig{Type: "sqlite3-fk-wal", URI: "file:" + path + "?_txlock=immediate", MaxOpenConns: 1}}, dbutil.ZeroLogger(zerolog.Nop()))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = execStatements(ctx, old, schema); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO trust_meta (id, store_id, generation, created_at) VALUES (1, '` + markerA + `', 2, 1)`,
		`INSERT INTO trust_binding VALUES ('i', 's', 'u', 'ik', 'sk', 1, 3, 1)`,
		`INSERT INTO trust_redeemed VALUES ('jti-1', 99)`,
		`INSERT INTO trust_audit (at, action, iss, sub, outcome) VALUES (1, 'bind', 'i', 's', 'bound')`,
		`INSERT INTO trust_fence VALUES ('fixture', 5)`,
	} {
		if _, err = old.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	// A failing upgrade: a view in the way of the ledger's entry table.
	if _, err = old.Exec(ctx, `CREATE VIEW trust_ledger_entry AS SELECT 1`); err != nil {
		t.Fatal(err)
	}
	_ = old.Close()
	if _, err = Open(dir, zerolog.Nop()); err == nil {
		t.Fatal("an upgrade that can't make its tables opened")
	}
	check, _ := dbutil.NewFromConfig("check", dbutil.Config{PoolConfig: dbutil.PoolConfig{Type: "sqlite3-fk-wal", URI: "file:" + path, MaxOpenConns: 1}}, dbutil.ZeroLogger(zerolog.Nop()))
	var n int
	if err = check.QueryRow(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name IN ('trust_ledger_row', 'trust_version')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a failed upgrade left %d of its tables (%v)", n, err)
	}
	if _, err = check.Exec(ctx, `DROP VIEW trust_ledger_entry`); err != nil {
		t.Fatal(err)
	}
	_ = check.Close()

	s, err := Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int64
	if err = s.db.QueryRow(ctx, `SELECT version FROM trust_version`).Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("the upgraded version: %d %v", version, err)
	}
	if b, err := s.binding(ctx, `user_id=$1`, "u"); err != nil || b.PinEpoch != 3 {
		t.Fatalf("the binding after the upgrade: %+v %v", b, err)
	}
	if fenced, err := s.Fenced(ctx, "fixture"); err != nil || !fenced {
		t.Fatal("the fence after the upgrade")
	}
	for table, want := range map[string]int{"trust_redeemed": 1, "trust_audit": 1, "trust_ledger_row": 0} {
		if err = s.db.QueryRow(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != want {
			t.Fatalf("%s after the upgrade: %d %v", table, n, err)
		}
	}
	// Rows are made under the store's generation, and a second open changes nothing.
	r := ok(t)(s.RecordLoginEffect(ctx, effect(alice, "x", nil)))
	if r.Generation != 2 {
		t.Fatalf("a row's generation: %d", r.Generation)
	}
	_ = s.Close()
	s2, err := Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if _, err = s2.LedgerRowByID(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
}

func TestLedgerRefusesBadRequests(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	bad := effect(alice, "x", &EntrySpec{Kind: "k", Step: "s", Policy: "sometimes"})
	if _, err := s.RecordLoginEffect(ctx, bad); !errors.Is(err, ErrLedgerBadRequest) {
		t.Fatalf("a bad policy: %v", err)
	}
	bad = effect(alice, "x", &EntrySpec{Kind: "k", Step: "s", Policy: PolicyConfirmed, Identity: "not-a-digest"})
	if _, err := s.RecordLoginEffect(ctx, bad); !errors.Is(err, ErrLedgerBadRequest) {
		t.Fatalf("a bad identity: %v", err)
	}
	if _, err := s.BeginInstall(ctx, Begin{LoginEffect: effect(alice, "x", nil), LoginID: "acct", Origin: OriginMade, Session: EntrySpec{Kind: "k", Step: "s", Policy: PolicyConfirmed}}); !errors.Is(err, ErrLedgerBadRequest) {
		t.Fatalf("an install with no fingerprint: %v", err)
	}
}

// A write retried after its answer was lost lands once: a crossing (by its effect's ID) adds its
// entry once, and step 1 again answers the row it made, unchanged.
func TestLedgerRetriedWritesLandOnce(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	cross := effect(alice, "x", &EntrySpec{Kind: "fixture-session", Step: "fixture/login-step", Policy: PolicyConfirmed})
	cross.Effect = "effect-1"
	first := ok(t)(s.RecordLoginEffect(ctx, cross))
	again := ok(t)(s.RecordLoginEffect(ctx, cross))
	if len(again.Entries) != 1 || again.Revision != first.Revision {
		t.Fatalf("a retried crossing: %+v", again)
	}
	other := cross
	other.Effect = "effect-2"
	if r := ok(t)(s.RecordLoginEffect(ctx, other)); len(r.Entries) != 2 {
		t.Fatalf("a second effect: %+v", r)
	}
	b := Begin{LoginEffect: effect(alice, "x", nil), LoginID: "acct", Origin: OriginMade, Session: sessionEntry(key("s"))}
	r1 := ok(t)(s.BeginInstall(ctx, b))
	r2 := ok(t)(s.BeginInstall(ctx, b))
	if r2.ID != r1.ID || r2.Revision != r1.Revision || r2.State != LedgerInstalling {
		t.Fatalf("a retried step 1: %+v", r2)
	}
	// Another fingerprint, or another person, is no retry.
	b2 := b
	b2.Session = sessionEntry(key("other"))
	if _, err := s.BeginInstall(ctx, b2); code(err) != "state" {
		t.Fatalf("step 1 again with another session: %v", err)
	}
	b3 := b
	b3.LoginEffect = effect(bob, "x", nil)
	if _, err := s.BeginInstall(ctx, b3); code(err) != "owner" {
		t.Fatalf("step 1 again by another person: %v", err)
	}
}

// The read-only open reads the ledger and refuses every write; with no store there, it opens none.
func TestLedgerReadOnlyOpen(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, Marker{ID: markerA, Generation: 1}, zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r := ok(t)(s.RecordLoginEffect(ctx, effect(alice, "x", nil)))
	_ = s.Close()
	ro, err := OpenReadOnly(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	rows, err := ro.LedgerRows(ctx, "fixture")
	if err != nil || len(rows) != 1 || rows[0].ID != r.ID {
		t.Fatalf("read-only rows: %v %v", rows, err)
	}
	if _, err = ro.RecordLoginEffect(ctx, effect(alice, "y", nil)); err == nil {
		t.Fatal("a write through the read-only store")
	}
	if _, err = OpenReadOnly(t.TempDir(), zerolog.Nop()); err == nil {
		t.Fatal("a read-only open of no store")
	}
}

// A disconnect's intent is durable before the provider is contacted: the row goes disconnecting
// under its command, the pointer clears (the account acts for no one), the account's state names
// the disconnect; it settles only from disconnecting, cleaned or absent on the provider's word,
// unknown (pending) otherwise; retries land once (recheck repair, P1).
func TestLedgerDisconnectIntent(t *testing.T) {
	s, ctx := ledgerStore(t), context.Background()
	r := install(t, s, alice, "a", "acct", OriginMade, key("s1"))
	if _, err := s.SettleDisconnect(ctx, "fixture", r.ID, LedgerCleaned); code(err) != "state" {
		t.Fatalf("a settling with no intent: %v", err)
	}
	if _, err := s.BeginDisconnect(ctx, "fixture", r.ID, "other", "cmd-1"); code(err) != "owner" {
		t.Fatalf("an intent for another account: %v", err)
	}
	d := ok(t)(s.BeginDisconnect(ctx, "fixture", r.ID, "acct", "cmd-1"))
	if d.State != LedgerDisconnecting || d.DisconnectCommand != "cmd-1" || !d.Pending() {
		t.Fatalf("the intent: %+v", d)
	}
	if again := ok(t)(s.BeginDisconnect(ctx, "fixture", r.ID, "acct", "cmd-1")); again.Revision != d.Revision {
		t.Fatalf("a retried intent: %+v", again)
	}
	if _, err := s.BeginDisconnect(ctx, "fixture", r.ID, "acct", "cmd-2"); code(err) != "state" {
		t.Fatalf("another disconnect's intent: %v", err)
	}
	acct, err := s.AccountState(ctx, "fixture", "acct")
	if err != nil || acct.Row != "" || acct.Disconnecting != r.ID || acct.DisconnectingCommand != "cmd-1" {
		t.Fatalf("the account while disconnecting: %+v %v", acct, err)
	}
	u := ok(t)(s.SettleDisconnect(ctx, "fixture", r.ID, LedgerUnknown))
	if u.State != LedgerUnknown || !u.Pending() {
		t.Fatalf("settled unknown: %+v", u)
	}
	if again := ok(t)(s.SettleDisconnect(ctx, "fixture", r.ID, LedgerUnknown)); again.Revision != u.Revision {
		t.Fatalf("a retried settling: %+v", again)
	}
	if acct, _ = s.AccountState(ctx, "fixture", "acct"); acct.Disconnecting != "" {
		t.Fatalf("the account once settled: %+v", acct)
	}
	r2 := install(t, s, alice, "b", "acct2", OriginMade, key("s2"))
	ok(t)(s.BeginDisconnect(ctx, "fixture", r2.ID, "acct2", "cmd-3"))
	if a := ok(t)(s.SettleDisconnect(ctx, "fixture", r2.ID, LedgerAbsent)); a.State != LedgerAbsent || a.Pending() {
		t.Fatalf("settled absent: %+v", a)
	}
}

// A store at schema 2 (3c-2a's first build: the ledger, no disconnect intent) with a ledger row
// upgrades to 3 in one transaction, the row kept and readable.
func TestLedgerUpgradeFromSchema2(t *testing.T) {
	dir := t.TempDir()
	if err := Init(dir, Marker{ID: markerA, Generation: 1}, zerolog.Nop()); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r := install(t, s, alice, "a", "acct", OriginMade, key("s"))
	// Back to schema 2: what 3 and 4 add dropped, the version set back.
	for _, q := range append(undo4, `ALTER TABLE trust_ledger_row DROP COLUMN disconnect_command`, `UPDATE trust_version SET version=2`) {
		if _, err = s.db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	s, err = Open(dir, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.LedgerRowByID(ctx, r.ID)
	if err != nil || got.State != LedgerInstalled || got.DisconnectCommand != "" {
		t.Fatalf("the row after the upgrade: %+v %v", got, err)
	}
	var version int64
	if err = s.db.QueryRow(ctx, `SELECT version FROM trust_version`).Scan(&version); err != nil || version != SchemaVersion {
		t.Fatalf("the version: %d %v", version, err)
	}
	ok(t)(s.BeginDisconnect(ctx, "fixture", r.ID, "acct", "cmd"))
}
