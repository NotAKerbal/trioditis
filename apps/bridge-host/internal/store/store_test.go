package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"go.mau.fi/util/dbutil"
	_ "go.mau.fi/util/dbutil/litestream"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ids"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"maunium.net/go/mautrix/bridgev2/networkid"
)

func openStore(t *testing.T) *Store {
	t.Helper()
	uri := "file:" + filepath.Join(t.TempDir(), "test.db") + "?_txlock=immediate"
	db, err := dbutil.NewFromConfig("test", dbutil.Config{PoolConfig: dbutil.PoolConfig{Type: "sqlite3-fk-wal", URI: uri, MaxOpenConns: 1}}, dbutil.NoopLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s := New(db, dbutil.NoopLogger)
	if err = s.Upgrade(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

// Portal values stored before room IDs were (a portal key with a NUL, which PostgreSQL's
// TEXT refuses) become the portal's room ID; the opaque ID stays.
func TestMigratesPortalValues(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	key := networkid.PortalKey{ID: "123@s.whatsapp.net", Receiver: "login"}
	if err := s.PutID(ctx, "p_old", ids.KindPortal, ids.PortalValue(key)); err != nil {
		t.Fatal(err)
	}
	if err := migratePortalValues(ctx, s.DB); err != nil {
		t.Fatal(err)
	}
	value, err := s.LookupID(ctx, "p_old", ids.KindPortal)
	if err != nil {
		t.Fatal(err)
	}
	if value != string(ids.RoomID(key)) {
		t.Fatalf("portal value %q, want the room ID", value)
	}
}

// Sequence numbers come from the appending transaction, so a failed append leaves no gap.
func TestJournalHasNoGaps(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	typing := func() *protocol.Event {
		on, timeout := true, int64(1000)
		return &protocol.Event{Type: protocol.EventTyping, UserID: "alice", LoginID: "l", PortalID: "p", Sender: &protocol.SelfSender, Typing: &on, TimeoutMS: &timeout}
	}
	if err := s.Append(ctx, typing()); err != nil {
		t.Fatal(err)
	}
	failed := s.Txn(ctx, func(ctx context.Context) error {
		if err := s.Append(ctx, typing()); err != nil {
			return err
		}
		return context.Canceled // roll the append back
	})
	if failed == nil {
		t.Fatal("expected the transaction to fail")
	}
	batch := []*protocol.Event{typing(), typing()}
	if err := s.Append(ctx, batch...); err != nil {
		t.Fatal(err)
	}
	events, err := s.After(ctx, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	for i, evt := range events {
		if evt.Seq != int64(i+1) {
			t.Fatalf("journal has a gap: %d at position %d", evt.Seq, i)
		}
	}
	if len(events) != 3 {
		t.Fatalf("expected 3 events, got %d", len(events))
	}
}

func TestIDKeyIsKept(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	first, err := s.IDKey(ctx, []byte("legacy"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.IDKey(ctx, []byte("other legacy"))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) || string(first) == "legacy" {
		t.Fatal("a new database must get its own ID key, and keep it")
	}
}

// Recording an acknowledgement scrubs login codes from what it acknowledged in the same
// transaction, so the two can't diverge.
func TestAcknowledgementScrubsLoginCodes(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	step := &protocol.Event{Type: protocol.EventLoginStep, UserID: "alice", LoginSessionID: "s1", At: 1,
		Step: &protocol.LoginStep{StepID: "qr", Type: protocol.StepDisplayAndWait, Display: &protocol.LoginDisplay{Type: "qr", Data: "2@secret-pairing-data"}}}
	later := &protocol.Event{Type: protocol.EventLoginStep, UserID: "alice", LoginSessionID: "s2", At: 1,
		Step: &protocol.LoginStep{StepID: "qr2", Type: protocol.StepDisplayAndWait, Display: &protocol.LoginDisplay{Type: "qr", Data: "2@not-acked-yet"}}}
	if err := s.Append(ctx, step, later); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAckedThrough(ctx, step.Seq); err != nil {
		t.Fatal(err)
	}
	events, err := s.After(ctx, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if events[0].Step.Display.Data != "" || events[1].Step.Display.Data == "" {
		t.Fatalf("expected only the acknowledged step scrubbed, got %q and %q", events[0].Step.Display.Data, events[1].Step.Display.Data)
	}
}

// A transaction opened inside another joins it instead of waiting on the write lock its
// caller holds.
func TestNestedTransactionsJoin(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	err := s.Txn(ctx, func(ctx context.Context) error {
		return s.Append(ctx, &protocol.Event{Type: protocol.EventLoginState, UserID: "alice", LoginID: "l", State: "CONNECTED", At: 1})
	})
	if err != nil {
		t.Fatal(err)
	}
	if last, _ := s.LastSeq(ctx); last != 1 {
		t.Fatalf("expected one event, got %d", last)
	}
}

// Reactions indexed before senders were kept get theirs from bridgev2's records when the
// store is upgraded, so a reaction bridgev2 later replaces is still known to be theirs.
func TestBackfillsReactionSenders(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	// The columns of bridgev2's reaction table the backfill reads.
	if _, err := s.DB.Exec(ctx, `CREATE TABLE reaction (mxid TEXT NOT NULL, sender_mxid TEXT NOT NULL, sender_id TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct{ eventID, senderMXID, senderID string }{
		{"$mine", string(ids.UserMXID("alice")), "alice-on-the-network"},
		{"$theirs", string(ids.GhostMXID("bob")), "bob"},
		{"$puppeted", "@someone:elsewhere", "carol"},
	} {
		if err := s.PutReaction(ctx, r.eventID, "$target", "👍", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `INSERT INTO reaction (mxid, sender_mxid, sender_id) VALUES ($1, $2, $3)`, r.eventID, r.senderMXID, r.senderID); err != nil {
			t.Fatal(err)
		}
	}
	// One bridgev2 no longer has keeps its empty sender.
	if err := s.PutReaction(ctx, "$gone", "$target", "👍", ""); err != nil {
		t.Fatal(err)
	}
	if err := backfillReactionSenders(ctx, s.DB); err != nil {
		t.Fatal(err)
	}
	for eventID, want := range map[string]string{"$mine": "self", "$theirs": "ghost:bob", "$puppeted": "ghost:carol", "$gone": ""} {
		if got, err := s.ReactionSender(ctx, eventID); err != nil || got != want {
			t.Errorf("%s: sender %q (%v), want %q", eventID, got, err, want)
		}
	}
}

// A new install has no bridgev2 tables when the store is first upgraded.
func TestBackfillWithoutBridgeTables(t *testing.T) {
	s := openStore(t)
	if err := backfillReactionSenders(context.Background(), s.DB); err != nil {
		t.Fatal(err)
	}
}

// Every status write names its attempt (3c review repair): once another command has taken a
// send, an earlier attempt's outcome, settle or crossing changes nothing.
func TestSendStatusWritesAreAttemptSpecific(t *testing.T) {
	s := openStore(t)
	ctx := context.Background()
	if ok, err := s.InsertOutgoing(ctx, &Outgoing{UserID: "u", LoginID: "l", ClientMessageID: "s", EventID: "$a", Status: protocol.StatusSubmitted, CommandID: "A"}); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := s.SettleUncrossed(ctx, "u", "s", "A", protocol.StatusFailed, protocol.ErrNotConnected); err != nil || !ok {
		t.Fatal("A's settle", ok, err)
	}
	if err := s.RetakeOutgoing(ctx, "u", "s", "B", "l", "$b"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.SetOutgoingStatus(ctx, "u", "s", "A", protocol.StatusUnknown, protocol.ErrInternal); ok {
		t.Fatal("A's late outcome changed B's row")
	}
	if ok, _ := s.SettleUncrossed(ctx, "u", "s", "A", protocol.StatusFailed, protocol.ErrInternal); ok {
		t.Fatal("A's settle changed B's row")
	}
	if err := s.Cross(ctx, "u", "s", "A"); err == nil {
		t.Fatal("A crossed B's row")
	}
	if crossed, _ := s.CrossedBy(ctx, "u", "s", "A"); crossed {
		t.Fatal("A reads crossed")
	}
	if err := s.Cross(ctx, "u", "s", "B"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.SetOutgoingStatus(ctx, "u", "s", "B", protocol.StatusSent, ""); err != nil || !ok {
		t.Fatal("B's outcome", ok, err)
	}
	out, _ := s.GetOutgoing(ctx, "u", "s")
	if out.CommandID != "B" || out.Status != protocol.StatusSent || !out.Crossed || out.EventID != "$b" {
		t.Fatalf("%+v", out)
	}
}

// Sends recorded before attempts existed (schema 12) keep their meaning through the upgrade, and
// none can be taken again or settled as never crossed (3c review repair): one submitted before
// its hand-off may have reached the provider.
func TestSendsFromBeforeAttemptsArePossiblyCrossed(t *testing.T) {
	ctx := context.Background()
	uri := "file:" + filepath.Join(t.TempDir(), "test.db") + "?_txlock=immediate"
	db, err := dbutil.NewFromConfig("test", dbutil.Config{PoolConfig: dbutil.PoolConfig{Type: "sqlite3-fk-wal", URI: uri, MaxOpenConns: 1}}, dbutil.NoopLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	old := db.Child("trioditis_version", upgrades[:12], dbutil.NoopLogger)
	if err = old.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	for _, row := range [][2]string{{"submitted", "s-sub"}, {"unknown", "s-unk"}, {"sent", "s-sent"}, {"failed", "s-fail"}} {
		if _, err = old.Exec(ctx, `INSERT INTO trioditis_outgoing (user_id, login_id, client_message_id, event_id, status, error, updated_at)
			VALUES ('u', 'l', $1, '$e', $2, '', 1)`, row[1], row[0]); err != nil {
			t.Fatal(err)
		}
	}
	s := New(db, dbutil.NoopLogger)
	if err = s.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		status  string
		crossed bool
	}{"s-sub": {"submitted", true}, "s-unk": {"unknown", true}, "s-sent": {"sent", true}, "s-fail": {"failed", false}}
	for id, w := range want {
		out, err := s.GetOutgoing(ctx, "u", id)
		if err != nil || out.Status != w.status || out.Crossed != w.crossed || !out.LegacyAttempt() {
			t.Fatalf("%s after the upgrade: %+v %v", id, out, err)
		}
		if ok, _ := s.SettleUncrossed(ctx, "u", id, "", "failed", "internal"); ok {
			t.Fatalf("%s settled as never crossed", id)
		}
		if err := s.RetakeOutgoing(ctx, "u", id, "B", "l", "$b"); err == nil {
			t.Fatalf("%s taken again", id)
		}
	}
}

// A database the 3c code already used at schema 13 holds rows with no command of two kinds: true
// pre-3c rows, and rows the 3c code wrote without one (the worker's report of a send it never
// recorded). The upgrade to 15 tells them apart by the only sound mark, a never-ran row's shape
// (failed, no event ID, not crossed): those stay free to send again; every other row with no
// command is legacy (3c review repair).
func TestAMixedSchema13UpgradeKeepsNeverRanRowsRetryable(t *testing.T) {
	ctx := context.Background()
	uri := "file:" + filepath.Join(t.TempDir(), "test.db") + "?_txlock=immediate"
	db, err := dbutil.NewFromConfig("test", dbutil.Config{PoolConfig: dbutil.PoolConfig{Type: "sqlite3-fk-wal", URI: uri, MaxOpenConns: 1}}, dbutil.NoopLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	v13 := db.Child("trioditis_version", upgrades[:13], dbutil.NoopLogger)
	if err = v13.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	rows := []struct{ id, status, eventID, command string }{
		{"pre-submitted", "submitted", "$e1", ""},
		{"pre-unknown", "unknown", "$e2", ""},
		{"pre-sent", "sent", "$e3", ""},
		{"pre-failed-handed", "failed", "$e4", ""},   // failed after its hand-off: may have run
		{"never-ran", "failed", "", ""},              // the worker's report, before 3c or since
		{"attempt-failed", "failed", "$e5", "cmd-a"}, // a 3c attempt, failed, never crossed
	}
	for _, r := range rows {
		if _, err = v13.Exec(ctx, `INSERT INTO trioditis_outgoing (user_id, login_id, client_message_id, event_id, status, error, updated_at, command_id, crossed)
			VALUES ('u', 'l', $1, $2, $3, '', 1, $4, FALSE)`, r.id, r.eventID, r.status, r.command); err != nil {
			t.Fatal(err)
		}
	}
	s := New(db, dbutil.NoopLogger)
	if err = s.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		legacy, crossed, retakable bool
	}{
		"pre-submitted":     {true, true, false},
		"pre-unknown":       {true, true, false},
		"pre-sent":          {true, true, false},
		"pre-failed-handed": {true, false, false},
		"never-ran":         {false, false, true},
		"attempt-failed":    {false, false, true},
	}
	for id, w := range want {
		out, err := s.GetOutgoing(ctx, "u", id)
		if err != nil || out.Legacy != w.legacy || out.Crossed != w.crossed {
			t.Fatalf("%s: %+v %v", id, out, err)
		}
		err = s.RetakeOutgoing(ctx, "u", id, "cmd-b", "l", "$b")
		if (err == nil) != w.retakable {
			t.Fatalf("%s: retake %v, want retakable %v", id, err, w.retakable)
		}
	}
}

// A schema-15 database with mixed rows (sends of every kind, a login session, a command, an ID)
// upgrades to 16 with every row kept and the ledger's tables empty; the upgrade is one
// transaction, so one that fails part-way leaves the database at 15.
func TestAMixedSchema15UpgradeAddsTheLedgerTables(t *testing.T) {
	ctx := context.Background()
	uri := "file:" + filepath.Join(t.TempDir(), "test.db") + "?_txlock=immediate"
	db, err := dbutil.NewFromConfig("test", dbutil.Config{PoolConfig: dbutil.PoolConfig{Type: "sqlite3-fk-wal", URI: uri, MaxOpenConns: 1}}, dbutil.NoopLogger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	v15 := db.Child("trioditis_version", upgrades[:15], dbutil.NoopLogger)
	if err = v15.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO trioditis_outgoing (user_id, login_id, client_message_id, event_id, status, error, updated_at, command_id, crossed, legacy)
			VALUES ('u', 'l', 'legacy-sent', '$e1', 'sent', '', 1, '', TRUE, TRUE)`,
		`INSERT INTO trioditis_outgoing (user_id, login_id, client_message_id, event_id, status, error, updated_at, command_id, crossed, legacy)
			VALUES ('u', 'l', 'attempt-failed', '$e2', 'failed', 'expired', 1, 'cmd-a', FALSE, FALSE)`,
		`INSERT INTO trioditis_login_session (id, user_id, started_at) VALUES ('session-1', 'u', 1)`,
		`INSERT INTO trioditis_command (command_id, received_at, queue_order, state, payload, digest) VALUES ('cmd-a', 1, 1, 'done', '', 'd')`,
		`INSERT INTO trioditis_id (opaque, kind, value) VALUES ('o', 'login', 'raw')`,
	} {
		if _, err = v15.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	// A table in the way of the upgrade's second statement: it fails, and nothing of it lands.
	if _, err = v15.Exec(ctx, `CREATE TABLE trioditis_ledger_material (x TEXT)`); err != nil {
		t.Fatal(err)
	}
	s := New(db, dbutil.NoopLogger)
	if err = s.Upgrade(ctx); err == nil {
		t.Fatal("an upgrade whose table is in the way succeeded")
	}
	var n int
	if err = s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name='trioditis_login_ledger'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a failed upgrade left its first table (%d, %v)", n, err)
	}
	if _, err = s.DB.Exec(ctx, `DROP TABLE trioditis_ledger_material`); err != nil {
		t.Fatal(err)
	}
	if err = s.Upgrade(ctx); err != nil {
		t.Fatal(err)
	}
	for id, legacy := range map[string]bool{"legacy-sent": true, "attempt-failed": false} {
		out, err := s.GetOutgoing(ctx, "u", id)
		if err != nil || out.Legacy != legacy {
			t.Fatalf("%s after the upgrade: %+v %v", id, out, err)
		}
	}
	if has, err := s.HasLoginSession(ctx, "session-1"); err != nil || !has {
		t.Fatal("the login session after the upgrade")
	}
	if v, err := s.LookupID(ctx, "o", "login"); err != nil || v != "raw" {
		t.Fatal("the ID after the upgrade")
	}
	if rows, err := s.LedgerRows(ctx, "fixture"); err != nil || len(rows) != 0 {
		t.Fatalf("host ledger rows after the upgrade: %v %v", rows, err)
	}
}

// An install's host row is written only inside its transaction, and only while the account's
// host row still names the install's base.
func TestLedgerRowCommitComparesTheBase(t *testing.T) {
	s, ctx := openStore(t), context.Background()
	if err := s.CommitLedgerRow(ctx, "fixture", "acct", LedgerKindAccount, "r1", "", 1); err == nil {
		t.Fatal("a host row written outside a transaction")
	}
	commit := func(row, base string) error {
		return s.Txn(ctx, func(ctx context.Context) error {
			return s.CommitLedgerRow(ctx, "fixture", "acct", LedgerKindAccount, row, base, 1)
		})
	}
	if err := commit("r1", "r0"); !errors.Is(err, ErrLedgerBase) {
		t.Fatalf("a first install with a base: %v", err)
	}
	if err := commit("r1", ""); err != nil {
		t.Fatal(err)
	}
	if err := commit("r2", ""); !errors.Is(err, ErrLedgerBase) {
		t.Fatalf("a second first install: %v", err)
	}
	if err := commit("r2", "r9"); !errors.Is(err, ErrLedgerBase) {
		t.Fatalf("an install with a stale base: %v", err)
	}
	if err := commit("r2", "r1"); err != nil {
		t.Fatal(err)
	}
	if row, err := s.LedgerRow(ctx, "fixture", "acct", LedgerKindAccount); err != nil || row != "r2" {
		t.Fatalf("the host row: %s %v", row, err)
	}
	// A failed transaction leaves the host row as it was.
	_ = s.Txn(ctx, func(ctx context.Context) error {
		if err := s.CommitLedgerRow(ctx, "fixture", "acct", LedgerKindAccount, "r3", "r2", 1); err != nil {
			return err
		}
		return errors.New("user_login's write failed")
	})
	if row, _ := s.LedgerRow(ctx, "fixture", "acct", LedgerKindAccount); row != "r2" {
		t.Fatalf("a rolled-back install changed the host row: %s", row)
	}
	// Deleting compares the row too.
	if err := s.DeleteLedgerRow(ctx, "fixture", "acct", LedgerKindAccount, "r1"); err != nil {
		t.Fatal(err)
	}
	if row, _ := s.LedgerRow(ctx, "fixture", "acct", LedgerKindAccount); row != "r2" {
		t.Fatal("a delete naming an old row removed the current one")
	}
}
