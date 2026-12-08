package store

import (
	"context"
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
