// Package store holds the bridge host's own tables, next to bridgev2's in the same
// database: the event journal, the command queue, outgoing send state, the opaque ID map,
// the recipient key cache and room membership.
//
// Nothing here holds plaintext content. Journal payloads are protocol events whose content
// fields are sealed envelopes. A queued command's payload is sealed to the bridge key and is
// deleted once the command has run, and a kept avatar reference is sealed to it too.
// Everything else is IDs, statuses and public keys.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/id"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ids"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/protocol"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/seal"
)

var upgrades = dbutil.BuildUpgradeTable().
	WithRaw(0, 1, 0, "Initial Trioditis tables", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		seqColumn := "seq INTEGER PRIMARY KEY AUTOINCREMENT"
		if db.Dialect == dbutil.Postgres {
			seqColumn = "seq BIGINT PRIMARY KEY GENERATED ALWAYS AS IDENTITY"
		}
		statements := []string{
			`CREATE TABLE trioditis_journal (` + seqColumn + `, payload TEXT NOT NULL, created_at BIGINT NOT NULL)`,
			`CREATE TABLE trioditis_journal_state (id INTEGER PRIMARY KEY, acked_through BIGINT NOT NULL)`,
			`INSERT INTO trioditis_journal_state (id, acked_through) VALUES (1, 0)`,
			`CREATE TABLE trioditis_command (command_id TEXT PRIMARY KEY, received_at BIGINT NOT NULL)`,
			`CREATE TABLE trioditis_outgoing (
				user_id           TEXT   NOT NULL,
				login_id          TEXT   NOT NULL,
				client_message_id TEXT   NOT NULL,
				event_id          TEXT   NOT NULL,
				status            TEXT   NOT NULL,
				error             TEXT   NOT NULL DEFAULT '',
				updated_at        BIGINT NOT NULL,
				PRIMARY KEY (user_id, client_message_id)
			)`,
			`CREATE INDEX trioditis_outgoing_event_idx ON trioditis_outgoing (event_id)`,
			`CREATE TABLE trioditis_id (opaque TEXT PRIMARY KEY, kind TEXT NOT NULL, value TEXT NOT NULL)`,
			`CREATE TABLE trioditis_recipient_keys (user_id TEXT PRIMARY KEY, payload TEXT NOT NULL, fetched_at BIGINT NOT NULL)`,
			`CREATE TABLE trioditis_member (room_id TEXT NOT NULL, mxid TEXT NOT NULL, PRIMARY KEY (room_id, mxid))`,
			`CREATE INDEX trioditis_member_mxid_idx ON trioditis_member (mxid)`,
			`CREATE TABLE trioditis_reaction (event_id TEXT PRIMARY KEY, target_event_id TEXT NOT NULL, reaction_key TEXT NOT NULL)`,
		}
		return execAll(ctx, db, statements)
	}).
	WithRaw(1, 2, 0, "Gap-free journal, durable command queue, dedicated ID key", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		statements := []string{
			// Sequence numbers are allocated in the appending transaction, from this counter,
			// so a rolled-back append leaves no gap. (A database sequence keeps values a
			// rollback discarded, and the gateway would wait for them forever.)
			`ALTER TABLE trioditis_journal_state ADD COLUMN next_seq BIGINT NOT NULL DEFAULT 1`,
			`UPDATE trioditis_journal_state SET next_seq=COALESCE((SELECT MAX(seq) FROM trioditis_journal), 0) + 1`,
			`ALTER TABLE trioditis_journal_state ADD COLUMN next_command BIGINT NOT NULL DEFAULT 1`,
			// A command is stored, payload included, before it is acknowledged. Existing rows
			// were run already.
			`ALTER TABLE trioditis_command ADD COLUMN queue_order BIGINT NOT NULL DEFAULT 0`,
			`ALTER TABLE trioditis_command ADD COLUMN state TEXT NOT NULL DEFAULT 'done'`,
			`ALTER TABLE trioditis_command ADD COLUMN payload TEXT NOT NULL DEFAULT ''`,
			`CREATE INDEX trioditis_command_state_idx ON trioditis_command (state, queue_order)`,
			`CREATE TABLE trioditis_secret (name TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		}
		if db.Dialect == dbutil.Postgres {
			statements = append(statements, `ALTER TABLE trioditis_journal ALTER COLUMN seq DROP IDENTITY`)
		}
		if err := execAll(ctx, db, statements); err != nil {
			return err
		}
		return migratePortalValues(ctx, db)
	}).
	WithRaw(2, 3, 0, "Durable login sessions", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// A login in progress lives in memory; this row says one was promised, so a restart can
		// tell the person it ended instead of leaving it waiting forever.
		return execAll(ctx, db, []string{
			`CREATE TABLE trioditis_login_session (id TEXT PRIMARY KEY, user_id TEXT NOT NULL, started_at BIGINT NOT NULL)`,
		})
	}).
	WithRaw(3, 4, 0, "Who gave each reaction", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// bridgev2 can overwrite its own record of a reaction before it takes the reaction away
		// (one reaction per person, as on WhatsApp), so the index keeps who gave it, filled in
		// now from bridgev2's records for the reactions indexed before.
		if err := execAll(ctx, db, []string{
			`ALTER TABLE trioditis_reaction ADD COLUMN sender TEXT NOT NULL DEFAULT ''`,
		}); err != nil {
			return err
		}
		return backfillReactionSenders(ctx, db)
	}).
	WithRaw(4, 5, 0, "Kept avatar references", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// An avatar's upload lives minutes, its sealed copy far longer: the copy's reference,
		// sealed to the bridge key, is what lets a later metadata change attach it again.
		return execAll(ctx, db, []string{
			`CREATE TABLE trioditis_avatar_ref (owner_user_id TEXT NOT NULL, avatar_uri TEXT NOT NULL, sealed TEXT NOT NULL, PRIMARY KEY (owner_user_id, avatar_uri))`,
		})
	}).
	WithRaw(5, 6, 0, "Messages being bridged", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// A message a network will send again if it isn't acknowledged, from its first part
		// until bridgev2 says how handling it ended: one left at start-up was cut off, and its
		// parts are forgotten so the redelivery bridges them all (connector, RecoverInflight).
		return execAll(ctx, db, []string{
			`CREATE TABLE trioditis_inflight (receiver TEXT NOT NULL, message_id TEXT NOT NULL, PRIMARY KEY (receiver, message_id))`,
		})
	}).
	WithRaw(6, 7, 0, "Cancelled logins' accounts waiting to be logged out", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// An account a cancelled login connected, kept while another login of the person's
		// could be the one they meant, until that settles (connector, settleDiscarded). Kept
		// here so a restart in between doesn't leave it connected.
		return execAll(ctx, db, []string{
			`CREATE TABLE trioditis_discarded (session_id TEXT PRIMARY KEY, user_id TEXT NOT NULL, login_id TEXT NOT NULL)`,
		})
	}).
	WithRaw(7, 8, 0, "Which login session connected each account", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// The account's current activation: the login session that last connected it, and for
		// whom, until it is logged out. A cancelled login's account is logged out only while it is
		// still that login's (connector, settleDiscarded), across restarts too.
		return execAll(ctx, db, []string{
			`CREATE TABLE trioditis_activation (login_id TEXT PRIMARY KEY, session_id TEXT NOT NULL, user_id TEXT NOT NULL)`,
		})
	}).
	WithRaw(8, 9, 0, "Drop the cancelled-login cleanup tables", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// A cancelled login's account is no longer logged out on the host's own say: it is kept,
		// reported afterCancel, and the person decides. Nothing reads these any more.
		return execAll(ctx, db, []string{
			`DROP TABLE trioditis_discarded`,
			`DROP TABLE trioditis_activation`,
		})
	}).
	WithRaw(9, 10, 0, "The collage each chat last sent", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// Opaque ghost IDs only, so a collage is sent again only when the choice changes.
		return execAll(ctx, db, []string{
			`CREATE TABLE trioditis_collage (room_id TEXT PRIMARY KEY, ghosts TEXT NOT NULL)`,
		})
	}).
	WithRaw(10, 11, 0, "Kept avatar copies", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// The bridge host's own copy of each avatar, so a person who meets a contact long after
		// the contact's picture was uploaded still gets it (media.Store.Keep). Its reference is
		// sealed to the bridge key, like a kept avatar reference.
		// And which contacts each person was sent with which avatar (ghost Matrix IDs, as
		// trioditis_member keeps them): a person's copy of an avatar is one per content URI,
		// but a person's aliases on a network (WhatsApp's phone number and LID) share one.
		return execAll(ctx, db, []string{
			`CREATE TABLE trioditis_avatar_kept (avatar_uri TEXT PRIMARY KEY, sealed TEXT NOT NULL)`,
			`CREATE TABLE trioditis_avatar_sent (owner_user_id TEXT NOT NULL, mxid TEXT NOT NULL, avatar_uri TEXT NOT NULL, PRIMARY KEY (owner_user_id, mxid, avatar_uri))`,
		})
	}).
	WithRaw(11, 12, 0, "Signed commands and chat incarnations", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// Core mode (ADR 0016 of the v2 repository, phase 3 slice 3b): each command ID is reserved
		// with its command's digest, so a reuse with other contents is told apart from a repeat;
		// each Core grant a command was admitted with is redeemed once, in the transaction that
		// stores the command; and each chat has incarnations, the current one retired when the
		// chat is deleted. All three are kept for good (a command ID or grant forgotten could be
		// used again), and none holds content.
		return execAll(ctx, db, []string{
			`ALTER TABLE trioditis_command ADD COLUMN digest TEXT NOT NULL DEFAULT ''`,
			`CREATE TABLE trioditis_grant (jti TEXT PRIMARY KEY, command_id TEXT NOT NULL, exp BIGINT NOT NULL)`,
			`CREATE TABLE trioditis_incarnation (portal_id TEXT NOT NULL, incarnation BIGINT NOT NULL, retired BOOLEAN NOT NULL, PRIMARY KEY (portal_id, incarnation))`,
		})
	}).
	WithRaw(12, 13, 0, "Send attempts and crossing records", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// The effect gate (ADR 0016 of the v2 repository, phase 3 slice 3c; gap 4): a send's
		// sendId is upstream's clientMessageId; each attempt is the command that runs it, and its
		// crossing record is set, durably, before its first effect leaves for the provider. A
		// send that never crossed may run again under its sendId; one that crossed never does.
		return execAll(ctx, db, []string{
			`ALTER TABLE trioditis_outgoing ADD COLUMN command_id TEXT NOT NULL DEFAULT ''`,
			`ALTER TABLE trioditis_outgoing ADD COLUMN crossed BOOLEAN NOT NULL DEFAULT FALSE`,
		})
	}).
	WithRaw(13, 14, 0, "Sends from before attempts are possibly crossed", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// A send recorded before attempts existed (no command_id) was marked submitted before
		// its hand-off to bridgev2, so one still submitted, unknown or sent may have reached the
		// provider: it is possibly crossed, never settled as never crossed, and its sendId is
		// never taken again (3c review repair). A failed one keeps its meaning; it isn't taken
		// again either (LegacyAttempt).
		return execAll(ctx, db, []string{
			`UPDATE trioditis_outgoing SET crossed=TRUE WHERE command_id='' AND status IN ('submitted', 'unknown', 'sent')`,
		})
	}).
	WithRaw(14, 15, 0, "Which sends predate attempts and may have run", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// No command_id alone doesn't say a send predates attempts: the 3c code at schemas 13 and
		// 14 also wrote rows without one (3c review repair). What does say a send never ran is
		// its shape: a failed row with no event ID is only ever written by the worker's report of
		// a send it never recorded (reportUnrun), before 3c and since, so it never reached the
		// provider and stays free to send again under its sendId. Every other row with no
		// command is marked legacy: it may have run, and its sendId is never taken again. From
		// here every writer names its command.
		return execAll(ctx, db, []string{
			`ALTER TABLE trioditis_outgoing ADD COLUMN legacy BOOLEAN NOT NULL DEFAULT FALSE`,
			`UPDATE trioditis_outgoing SET legacy=TRUE WHERE command_id='' AND NOT (status='failed' AND event_id='' AND crossed=FALSE)`,
		})
	}).
	WithRaw(15, 16, 0, "The provider-state ledger's host rows and cleanup material", dbutil.TxnModeOn, func(ctx context.Context, db *dbutil.Database) error {
		// An install is one commit across two stores (ADR 0016 of the v2 repository, phase 3 slice
		// 3c-2): each account's row here names its row in the trust service's ledger, written in
		// the transaction that writes bridgev2's user_login. Accounts from before have none: on a
		// network whose installs pass the ledger they are stale, deleted locally by the reconciler.
		// A ledger row's secret cleanup material (a key it registered, a session it holds) stays
		// in this database, sealed to the bridge key, keyed by the row's ID.
		return execAll(ctx, db, []string{
			`CREATE TABLE trioditis_login_ledger (
				bridge_id  TEXT   NOT NULL,
				login_id   TEXT   NOT NULL,
				kind       TEXT   NOT NULL,
				ledger_row TEXT   NOT NULL,
				generation BIGINT NOT NULL,
				PRIMARY KEY (bridge_id, login_id, kind)
			)`,
			`CREATE TABLE trioditis_ledger_material (
				ledger_row TEXT   NOT NULL,
				kind       TEXT   NOT NULL,
				sealed     TEXT   NOT NULL,
				created_at BIGINT NOT NULL,
				PRIMARY KEY (ledger_row, kind)
			)`,
		})
	}).
	Finish()

// InflightMessage names a message by its login and network message ID, as bridgev2 keeps it.
type InflightMessage struct{ Receiver, MessageID string }

// PutInflight records that a message's parts are being bridged.
func (s *Store) PutInflight(ctx context.Context, m InflightMessage) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO trioditis_inflight (receiver, message_id) VALUES ($1, $2) ON CONFLICT (receiver, message_id) DO NOTHING`, m.Receiver, m.MessageID)
	return err
}

// DeleteInflight records that a message's handling ended.
func (s *Store) DeleteInflight(ctx context.Context, m InflightMessage) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM trioditis_inflight WHERE receiver=$1 AND message_id=$2`, m.Receiver, m.MessageID)
	return err
}

// IsInflight reports whether a message's parts are being bridged.
func (s *Store) IsInflight(ctx context.Context, m InflightMessage) (bool, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM trioditis_inflight WHERE receiver=$1 AND message_id=$2`, m.Receiver, m.MessageID).Scan(&n)
	return n > 0, err
}

// Inflight lists the messages whose handling hadn't ended when the host last stopped.
func (s *Store) Inflight(ctx context.Context) ([]InflightMessage, error) {
	rows, err := s.DB.Query(ctx, `SELECT receiver, message_id FROM trioditis_inflight`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InflightMessage
	for rows.Next() {
		var m InflightMessage
		if err = rows.Scan(&m.Receiver, &m.MessageID); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ReactorKey is how the reaction index keeps who gave a reaction, from bridgev2's record of
// it: `self` for the person (their Matrix user), `ghost:` and the network's ID for anyone
// else, or empty if the record says neither.
func ReactorKey(senderMXID, senderID string) string {
	if ghost, ok := ids.ParseGhostMXID(id.UserID(senderMXID)); ok {
		return "ghost:" + string(ghost)
	} else if _, ok = ids.ParseUserMXID(id.UserID(senderMXID)); ok {
		return "self"
	} else if senderID != "" {
		return "ghost:" + senderID
	}
	return ""
}

// BackfillReactionSenders is the 3→4 upgrade's backfill, for a test that makes its rows look
// older to check it against bridgev2's own tables.
func (s *Store) BackfillReactionSenders(ctx context.Context) error {
	return backfillReactionSenders(ctx, s.DB)
}

// bridgeReactionsExist is whether the `reaction` the backfill joins exists. On PostgreSQL it
// is looked up as the join will be, through search_path, rather than in every schema.
func bridgeReactionsExist(ctx context.Context, db *dbutil.Database) (bool, error) {
	if db.Dialect != dbutil.Postgres {
		return db.TableExists(ctx, "reaction")
	}
	var exists bool
	err := db.QueryRow(ctx, `SELECT to_regclass('reaction') IS NOT NULL`).Scan(&exists)
	return exists, err
}

// backfillReactionSenders fills in who gave each indexed reaction bridgev2 still has a record
// of. A new install has no bridgev2 tables yet, and nothing to fill in.
func backfillReactionSenders(ctx context.Context, db *dbutil.Database) error {
	if exists, err := bridgeReactionsExist(ctx, db); err != nil || !exists {
		return err
	}
	rows, err := db.Query(ctx, `SELECT t.event_id, r.sender_mxid, r.sender_id
		FROM trioditis_reaction t JOIN reaction r ON r.mxid = t.event_id WHERE t.sender = ''`)
	if err != nil {
		return err
	}
	type found struct{ eventID, sender string }
	var all []found
	for rows.Next() {
		var eventID, senderMXID, senderID string
		if err = rows.Scan(&eventID, &senderMXID, &senderID); err != nil {
			_ = rows.Close()
			return err
		}
		if sender := ReactorKey(senderMXID, senderID); sender != "" {
			all = append(all, found{eventID, sender})
		}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, f := range all {
		if _, err = db.Exec(ctx, `UPDATE trioditis_reaction SET sender=$2 WHERE event_id=$1`, f.eventID, f.sender); err != nil {
			return err
		}
	}
	return nil
}

func execAll(ctx context.Context, db *dbutil.Database, statements []string) error {
	for _, statement := range statements {
		if _, err := db.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// migratePortalValues replaces stored portal values (the portal key, with a NUL that
// PostgreSQL's TEXT refuses) with the portal's room ID. The opaque IDs don't change.
func migratePortalValues(ctx context.Context, db *dbutil.Database) error {
	rows, err := db.Query(ctx, `SELECT opaque, value FROM trioditis_id WHERE kind=$1`, ids.KindPortal)
	if err != nil {
		return err
	}
	type pair struct{ opaque, value string }
	var pending []pair
	for rows.Next() {
		var p pair
		if err = rows.Scan(&p.opaque, &p.value); err != nil {
			_ = rows.Close()
			return err
		}
		if strings.Contains(p.value, "\x00") {
			pending = append(pending, p)
		}
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, p := range pending {
		roomID := string(ids.RoomID(ids.ParsePortalValue(p.value)))
		if _, err = db.Exec(ctx, `UPDATE trioditis_id SET value=$1 WHERE opaque=$2`, roomID, p.opaque); err != nil {
			return err
		}
	}
	return nil
}

// Store is the bridge host's own tables.
type Store struct {
	DB *dbutil.Database
	// writeLock lets one of the bridge host's own write transactions run at a time. They all
	// take the journal counter, and some also insert ID and membership rows; serializing them
	// in the process means two can't take those locks in opposite orders and deadlock on
	// PostgreSQL. (SQLite serializes write transactions anyway.)
	writeLock sync.Mutex
}

// New makes the store a child of the bridge's database, with its own version table.
func New(db *dbutil.Database, log dbutil.DatabaseLogger) *Store {
	return &Store{DB: db.Child("trioditis_version", upgrades, log)}
}

// Upgrade creates or migrates the tables.
func (s *Store) Upgrade(ctx context.Context) error {
	return s.DB.Upgrade(ctx)
}

// Txn runs fn in one transaction. Store calls inside it join the transaction, so a state
// change and the journal events reporting it commit together or not at all.
func (s *Store) Txn(ctx context.Context, fn func(ctx context.Context) error) error {
	// A call inside a transaction (ours, or bridgev2's that called into the connector) joins
	// it: taking the lock again would wait on ourselves, or on a transaction that is waiting
	// for this call to return.
	if _, inside := s.DB.Execable(ctx).(dbutil.Transaction); inside {
		return s.DB.DoTxn(ctx, nil, fn)
	}
	s.writeLock.Lock()
	defer s.writeLock.Unlock()
	return s.DB.DoTxn(ctx, nil, fn)
}

// lockCounters reads the journal state row, locking it on PostgreSQL so concurrent
// transactions take sequence numbers one at a time. (SQLite transactions are already
// serialized: the database is opened with _txlock=immediate.)
func (s *Store) lockCounters(ctx context.Context, column string) (int64, error) {
	query := `SELECT ` + column + ` FROM trioditis_journal_state WHERE id=1`
	if s.DB.Dialect == dbutil.Postgres {
		query += ` FOR UPDATE`
	}
	var value int64
	err := s.DB.QueryRow(ctx, query).Scan(&value)
	return value, err
}

// Append writes events to the journal in one transaction and sets their sequence numbers.
// The caller must only pass events whose content is already sealed.
func (s *Store) Append(ctx context.Context, events ...*protocol.Event) error {
	if len(events) == 0 {
		return nil
	}
	// An event the backend would refuse (a field missing, over a size limit) is never
	// journaled: it could only be quarantined, and one too large could hold up the journal.
	for _, evt := range events {
		if err := evt.Validate(); err != nil {
			return fmt.Errorf("refusing to journal an invalid event: %w", err)
		}
	}
	err := s.Txn(ctx, func(ctx context.Context) error {
		next, err := s.lockCounters(ctx, "next_seq")
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		for i, evt := range events {
			evt.Seq = 0
			payload, err := json.Marshal(evt)
			if err != nil {
				return err
			}
			if _, err = s.DB.Exec(ctx,
				`INSERT INTO trioditis_journal (seq, payload, created_at) VALUES ($1, $2, $3)`,
				next+int64(i), string(payload), now,
			); err != nil {
				return err
			}
		}
		_, err = s.DB.Exec(ctx, `UPDATE trioditis_journal_state SET next_seq=$1 WHERE id=1`, next+int64(len(events)))
		if err == nil {
			for i, evt := range events {
				evt.Seq = next + int64(i)
			}
		}
		return err
	})
	if err != nil {
		for _, evt := range events {
			evt.Seq = 0
		}
		return fmt.Errorf("failed to append to journal: %w", err)
	}
	return nil
}

// After returns up to limit journal events with a sequence number above seq, in order.
func (s *Store) After(ctx context.Context, seq int64, limit int) ([]*protocol.Event, error) {
	rows, err := s.DB.Query(ctx, `SELECT seq, payload FROM trioditis_journal WHERE seq > $1 ORDER BY seq LIMIT $2`, seq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []*protocol.Event
	for rows.Next() {
		var rowSeq int64
		var payload string
		if err = rows.Scan(&rowSeq, &payload); err != nil {
			return nil, err
		}
		var evt protocol.Event
		if err = json.Unmarshal([]byte(payload), &evt); err != nil {
			return nil, fmt.Errorf("journal row %d is corrupt: %w", rowSeq, err)
		}
		evt.Seq = rowSeq
		events = append(events, &evt)
	}
	return events, rows.Err()
}

// AckedThrough is the highest sequence number the gateway has committed.
func (s *Store) AckedThrough(ctx context.Context) (int64, error) {
	var acked int64
	err := s.DB.QueryRow(ctx, `SELECT acked_through FROM trioditis_journal_state WHERE id=1`).Scan(&acked)
	return acked, err
}

// SetAckedThrough records the gateway's acknowledgement, and in the same transaction scrubs
// login codes from what it acknowledged, so the two can't diverge.
func (s *Store) SetAckedThrough(ctx context.Context, seq int64) error {
	return s.Txn(ctx, func(ctx context.Context) error {
		if _, err := s.DB.Exec(ctx, `UPDATE trioditis_journal_state SET acked_through=$1 WHERE id=1`, seq); err != nil {
			return err
		}
		return s.ScrubLoginDisplays(ctx, seq)
	})
}

// LastSeq is the highest sequence number in the journal, or 0.
func (s *Store) LastSeq(ctx context.Context) (int64, error) {
	var seq sql.NullInt64
	err := s.DB.QueryRow(ctx, `SELECT MAX(seq) FROM trioditis_journal`).Scan(&seq)
	return seq.Int64, err
}

// ScrubLoginDisplays removes what a login step showed (a QR code or pairing code, which
// is enough to link a device while it is valid) from journal events the gateway has
// acknowledged. Nothing needs it after that.
func (s *Store) ScrubLoginDisplays(ctx context.Context, throughSeq int64) error {
	rows, err := s.DB.Query(ctx,
		`SELECT seq, payload FROM trioditis_journal WHERE seq <= $1 AND payload LIKE $2`,
		throughSeq, `%"display":{%"data":%`,
	)
	if err != nil {
		return err
	}
	type update struct {
		seq     int64
		payload string
	}
	var updates []update
	for rows.Next() {
		var u update
		if err = rows.Scan(&u.seq, &u.payload); err != nil {
			_ = rows.Close()
			return err
		}
		var evt protocol.Event
		if json.Unmarshal([]byte(u.payload), &evt) != nil || evt.Step == nil || evt.Step.Display == nil || evt.Step.Display.Data == "" {
			continue
		}
		evt.Step.Display.Data = ""
		data, err := json.Marshal(&evt)
		if err != nil {
			continue
		}
		u.payload = string(data)
		updates = append(updates, u)
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, u := range updates {
		if _, err = s.DB.Exec(ctx, `UPDATE trioditis_journal SET payload=$1 WHERE seq=$2`, u.payload, u.seq); err != nil {
			return err
		}
	}
	return nil
}

// PutLoginSession records that a login is in progress.
func (s *Store) PutLoginSession(ctx context.Context, id, userID string) error {
	_, err := s.DB.Exec(ctx,
		`INSERT INTO trioditis_login_session (id, user_id, started_at) VALUES ($1, $2, $3) ON CONFLICT (id) DO NOTHING`,
		id, userID, time.Now().UnixMilli())
	return err
}

// DeleteLoginSession records that a login ended. It reports whether it was in progress.
func (s *Store) DeleteLoginSession(ctx context.Context, id string) (bool, error) {
	res, err := s.DB.Exec(ctx, `DELETE FROM trioditis_login_session WHERE id=$1`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// HasLoginSession reports whether a login is recorded as in progress.
func (s *Store) HasLoginSession(ctx context.Context, id string) (bool, error) {
	var exists bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trioditis_login_session WHERE id=$1)`, id).Scan(&exists)
	return exists, err
}

// LoginSession is a login that was in progress.
type LoginSession struct {
	ID     string
	UserID string
}

// LoginSessions lists logins in progress.
func (s *Store) LoginSessions(ctx context.Context) ([]LoginSession, error) {
	rows, err := s.DB.Query(ctx, `SELECT id, user_id FROM trioditis_login_session`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LoginSession
	for rows.Next() {
		var ls LoginSession
		if err = rows.Scan(&ls.ID, &ls.UserID); err != nil {
			return nil, err
		}
		out = append(out, ls)
	}
	return out, rows.Err()
}

// Command states.
const (
	CommandQueued  = "queued"  // stored and acknowledged, not started
	CommandStarted = "started" // being run; a restart doesn't run it again
	CommandDone    = "done"    // run, or settled; the payload is gone
)

// HasCommand reports whether a command ID was stored before.
func (s *Store) HasCommand(ctx context.Context, commandID string) (bool, error) {
	var exists bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM trioditis_command WHERE command_id=$1)`, commandID).Scan(&exists)
	return exists, err
}

// QueuedCommand is a command waiting to run.
type QueuedCommand struct {
	Order   int64
	Command *protocol.Command
}

// EnqueueCommand stores a command, payload included, for the worker to run. It returns
// false if the command ID was seen before, in which case nothing is stored: the command is
// already queued or has run.
func (s *Store) EnqueueCommand(ctx context.Context, cmd *protocol.Command) (bool, error) {
	payload, err := json.Marshal(cmd)
	if err != nil {
		return false, err
	}
	var inserted bool
	err = s.Txn(ctx, func(ctx context.Context) error {
		order, err := s.lockCounters(ctx, "next_command")
		if err != nil {
			return err
		}
		res, err := s.DB.Exec(ctx,
			`INSERT INTO trioditis_command (command_id, received_at, queue_order, state, payload) VALUES ($1, $2, $3, $4, $5)
			 ON CONFLICT (command_id) DO NOTHING`,
			cmd.CommandID, time.Now().UnixMilli(), order, CommandQueued, string(payload),
		)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		inserted = true
		_, err = s.DB.Exec(ctx, `UPDATE trioditis_journal_state SET next_command=$1 WHERE id=1`, order+1)
		return err
	})
	return inserted, err
}

// Admission outcomes of a signed command (AdmitSigned).
type Admitted int

const (
	// AdmitStored: stored now, for the worker to run.
	AdmitStored Admitted = iota
	// AdmitRepeat: the same command ID with the same digest was stored before; nothing changes.
	AdmitRepeat
	// AdmitConflict: the command ID was stored before with another digest.
	AdmitConflict
	// AdmitReplay: the grant was redeemed before, by another command.
	AdmitReplay
)

// CommandDigest is the digest a command ID was stored with: "" for a command stored before
// commands were signed, ErrNotFound for one never stored.
func (s *Store) CommandDigest(ctx context.Context, commandID string) (string, error) {
	var digest string
	err := s.DB.QueryRow(ctx, `SELECT digest FROM trioditis_command WHERE command_id=$1`, commandID).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return digest, err
}

// AdmitSigned stores a verified signed command, payload included, in one transaction that
// reserves its command ID with its digest and, unless its grant is ambient (one grant covers
// many typing and read commands, each with an ID of its own), redeems the grant's jti. A command
// ID seen before is a repeat when the digest is the same (nothing is stored again) and a conflict
// otherwise; a jti redeemed before is a replay. Nothing is written for any of those.
func (s *Store) AdmitSigned(ctx context.Context, cmd *protocol.Command, digest, jti string, exp int64, ambient bool) (Admitted, error) {
	payload, err := json.Marshal(cmd)
	if err != nil {
		return 0, err
	}
	outcome := AdmitStored
	err = s.Txn(ctx, func(ctx context.Context) error {
		existing, err := s.CommandDigest(ctx, cmd.CommandID)
		if err == nil {
			outcome = AdmitConflict
			if existing == digest {
				outcome = AdmitRepeat
			}
			return nil
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		if !ambient {
			res, err := s.DB.Exec(ctx, `INSERT INTO trioditis_grant (jti, command_id, exp) VALUES ($1, $2, $3) ON CONFLICT (jti) DO NOTHING`,
				jti, cmd.CommandID, exp)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				outcome = AdmitReplay
				return nil
			}
		}
		order, err := s.lockCounters(ctx, "next_command")
		if err != nil {
			return err
		}
		if _, err = s.DB.Exec(ctx,
			`INSERT INTO trioditis_command (command_id, received_at, queue_order, state, payload, digest) VALUES ($1, $2, $3, $4, $5, $6)`,
			cmd.CommandID, time.Now().UnixMilli(), order, CommandQueued, string(payload), digest,
		); err != nil {
			return err
		}
		_, err = s.DB.Exec(ctx, `UPDATE trioditis_journal_state SET next_command=$1 WHERE id=1`, order+1)
		return err
	})
	return outcome, err
}

// Incarnation is a chat's current incarnation and whether it is retired (the chat deleted); 0
// for a chat that has none yet.
func (s *Store) Incarnation(ctx context.Context, portalID string) (int64, bool, error) {
	var n int64
	var retired bool
	err := s.DB.QueryRow(ctx,
		`SELECT incarnation, retired FROM trioditis_incarnation WHERE portal_id=$1 ORDER BY incarnation DESC LIMIT 1`, portalID,
	).Scan(&n, &retired)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return n, retired, err
}

// LiveIncarnation is a chat's current incarnation, made when it has none or its last one was
// retired (the chat made again after a deletion): one past every incarnation it ever had.
func (s *Store) LiveIncarnation(ctx context.Context, portalID string) (int64, error) {
	var current int64
	err := s.Txn(ctx, func(ctx context.Context) error {
		n, retired, err := s.Incarnation(ctx, portalID)
		if err != nil {
			return err
		}
		if n != 0 && !retired {
			current = n
			return nil
		}
		current = n + 1
		_, err = s.DB.Exec(ctx, `INSERT INTO trioditis_incarnation (portal_id, incarnation, retired) VALUES ($1, $2, false)`, portalID, current)
		return err
	})
	return current, err
}

// RetireIncarnation retires a chat's current incarnation (it was deleted), returning it; a chat
// with none gets one, retired at once, so its next is never the first.
func (s *Store) RetireIncarnation(ctx context.Context, portalID string) (int64, error) {
	var current int64
	err := s.Txn(ctx, func(ctx context.Context) error {
		n, retired, err := s.Incarnation(ctx, portalID)
		if err != nil {
			return err
		}
		if n != 0 && retired {
			current = n
			return nil
		}
		if n == 0 {
			current = 1
			_, err = s.DB.Exec(ctx, `INSERT INTO trioditis_incarnation (portal_id, incarnation, retired) VALUES ($1, 1, true)`, portalID)
			return err
		}
		current = n
		_, err = s.DB.Exec(ctx, `UPDATE trioditis_incarnation SET retired=true WHERE portal_id=$1 AND incarnation=$2`, portalID, n)
		return err
	})
	return current, err
}

func (s *Store) commandsIn(ctx context.Context, state string) ([]*QueuedCommand, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT queue_order, payload FROM trioditis_command WHERE state=$1 ORDER BY queue_order`, state)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*QueuedCommand
	for rows.Next() {
		var qc QueuedCommand
		var payload string
		if err = rows.Scan(&qc.Order, &payload); err != nil {
			return nil, err
		}
		qc.Command = &protocol.Command{}
		if err = json.Unmarshal([]byte(payload), qc.Command); err != nil {
			return nil, fmt.Errorf("queued command %d is corrupt: %w", qc.Order, err)
		}
		out = append(out, &qc)
	}
	return out, rows.Err()
}

// QueuedCommands lists commands waiting to run, in the order they arrived.
func (s *Store) QueuedCommands(ctx context.Context) ([]*QueuedCommand, error) {
	return s.commandsIn(ctx, CommandQueued)
}

// StartedCommands lists commands that were being run when the process stopped.
func (s *Store) StartedCommands(ctx context.Context) ([]*QueuedCommand, error) {
	return s.commandsIn(ctx, CommandStarted)
}

// SetCommandState moves a command on. Finishing it deletes its payload: whatever it carried
// (a message or login input, sealed to the bridge key) isn't kept once used. A started
// command keeps its payload, in case a restart puts it back in the queue.
func (s *Store) SetCommandState(ctx context.Context, commandID, state string) error {
	query := `UPDATE trioditis_command SET state=$2 WHERE command_id=$1`
	if state == CommandDone {
		query = `UPDATE trioditis_command SET state=$2, payload='' WHERE command_id=$1`
	}
	_, err := s.DB.Exec(ctx, query, commandID, state)
	return err
}

// Outgoing is the state of a send from Trioditis.
// LegacyAttempt says a send was recorded before attempts existed and may have run (the upgrade
// to schema 15 marks it): whatever its crossing record says, it is never settled as never
// crossed and its sendId is never taken again.
func (o *Outgoing) LegacyAttempt() bool { return o.Legacy }

type Outgoing struct {
	UserID          string
	LoginID         string
	ClientMessageID string
	EventID         string
	Status          string
	Error           string
	// CommandID is the command running this attempt at the send (core mode); Crossed says its
	// crossing record is set: something of it may have reached the provider.
	CommandID string
	Crossed   bool
	// Legacy marks a send recorded before attempts existed that may have run (LegacyAttempt).
	Legacy bool
}

var ErrNotFound = errors.New("store: not found")

const outgoingColumns = `user_id, login_id, client_message_id, event_id, status, error, command_id, crossed`

const outgoingSelect = outgoingColumns + `, legacy`

func scanOutgoing(row interface{ Scan(...any) error }) (*Outgoing, error) {
	var out Outgoing
	err := row.Scan(&out.UserID, &out.LoginID, &out.ClientMessageID, &out.EventID, &out.Status, &out.Error, &out.CommandID, &out.Crossed, &out.Legacy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &out, err
}

// GetOutgoing looks a send up by its client message ID.
func (s *Store) GetOutgoing(ctx context.Context, userID, clientMessageID string) (*Outgoing, error) {
	return scanOutgoing(s.DB.QueryRow(ctx,
		`SELECT `+outgoingSelect+` FROM trioditis_outgoing WHERE user_id=$1 AND client_message_id=$2`, userID, clientMessageID))
}

// InsertOutgoing records a new send. It returns false if one with the same client
// message ID exists.
func (s *Store) InsertOutgoing(ctx context.Context, out *Outgoing) (bool, error) {
	res, err := s.DB.Exec(ctx,
		`INSERT INTO trioditis_outgoing (`+outgoingColumns+`, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		 ON CONFLICT (user_id, client_message_id) DO NOTHING`,
		out.UserID, out.LoginID, out.ClientMessageID, out.EventID, out.Status, out.Error, out.CommandID, out.Crossed, time.Now().UnixMilli(),
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetOutgoingStatus updates a send's status for one attempt (its command): an attempt that
// another command has since taken the send from changes nothing, and false says so.
func (s *Store) SetOutgoingStatus(ctx context.Context, userID, clientMessageID, commandID, status, errMsg string) (bool, error) {
	res, err := s.DB.Exec(ctx,
		`UPDATE trioditis_outgoing SET status=$3, error=$4, updated_at=$5 WHERE user_id=$1 AND client_message_id=$2 AND command_id=$6`,
		userID, clientMessageID, status, errMsg, time.Now().UnixMilli(), commandID,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ErrAttempt is a send attempt the store refused: another command holds its sendId, or it
// crossed, or it was settled meanwhile.
var ErrAttempt = errors.New("store: the send attempt isn't this command's to take")

// RetakeOutgoing makes a new attempt at a send that never crossed and was settled as failed:
// the row is the new command's, submitted again. It refuses (ErrAttempt) a send that crossed,
// one still in flight, or one another command took first.
func (s *Store) RetakeOutgoing(ctx context.Context, userID, clientMessageID, commandID, loginID, eventID string) error {
	res, err := s.DB.Exec(ctx,
		`UPDATE trioditis_outgoing SET status=$3, error='', command_id=$4, login_id=$5, event_id=$6, updated_at=$7
		 WHERE user_id=$1 AND client_message_id=$2 AND status=$8 AND crossed=FALSE AND command_id<>$4 AND legacy=FALSE`,
		userID, clientMessageID, protocol.StatusSubmitted, commandID, loginID, eventID, time.Now().UnixMilli(), protocol.StatusFailed)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrAttempt
	}
	return nil
}

// TakeFailed makes an attempt that failed before it took the send (refused at its last check,
// past its deadline) the send's, failed: its terminal outcome is then durable as its own, so a
// restart never runs it again, and a later attempt may still take the send. Only from an earlier
// attempt that failed and never crossed.
func (s *Store) TakeFailed(ctx context.Context, userID, clientMessageID, commandID, errMsg string) error {
	res, err := s.DB.Exec(ctx,
		`UPDATE trioditis_outgoing SET error=$3, command_id=$4, updated_at=$5
		 WHERE user_id=$1 AND client_message_id=$2 AND status=$6 AND crossed=FALSE AND command_id<>$4 AND legacy=FALSE`,
		userID, clientMessageID, errMsg, commandID, time.Now().UnixMilli(), protocol.StatusFailed)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrAttempt
	}
	return nil
}

// AdoptUnknown makes an attempt that may have gone out (a restored queue's, whose earlier
// attempt failed and never crossed in the backup) the send's: unknown and possibly crossed, so
// its sendId is never taken again.
func (s *Store) AdoptUnknown(ctx context.Context, userID, clientMessageID, commandID string) error {
	res, err := s.DB.Exec(ctx,
		`UPDATE trioditis_outgoing SET status=$3, error='', command_id=$4, crossed=TRUE, updated_at=$5
		 WHERE user_id=$1 AND client_message_id=$2 AND status=$6 AND crossed=FALSE AND command_id<>$4 AND legacy=FALSE`,
		userID, clientMessageID, protocol.StatusUnknown, commandID, time.Now().UnixMilli(), protocol.StatusFailed)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrAttempt
	}
	return nil
}

// Cross sets a send attempt's crossing record: only for the command that holds it, while it
// is submitted. Committed before it returns.
func (s *Store) Cross(ctx context.Context, userID, clientMessageID, commandID string) error {
	res, err := s.DB.Exec(ctx,
		`UPDATE trioditis_outgoing SET crossed=TRUE, updated_at=$4
		 WHERE user_id=$1 AND client_message_id=$2 AND command_id=$3 AND status=$5`,
		userID, clientMessageID, commandID, time.Now().UnixMilli(), protocol.StatusSubmitted)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrAttempt
	}
	return nil
}

// CrossedBy says whether a send's crossing record is set by this attempt (its command).
func (s *Store) CrossedBy(ctx context.Context, userID, clientMessageID, commandID string) (bool, error) {
	var crossed bool
	err := s.DB.QueryRow(ctx, `SELECT crossed FROM trioditis_outgoing WHERE user_id=$1 AND client_message_id=$2 AND command_id=$3`,
		userID, clientMessageID, commandID).Scan(&crossed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return crossed, err
}

// SettleUncrossed sets a submitted attempt's status (its command's) only if it never crossed: a send that may
// have reached the provider is never settled as if it hadn't. It returns false when the record
// says it crossed (or it isn't submitted).
func (s *Store) SettleUncrossed(ctx context.Context, userID, clientMessageID, commandID, status, errMsg string) (bool, error) {
	res, err := s.DB.Exec(ctx,
		`UPDATE trioditis_outgoing SET status=$3, error=$4, updated_at=$5
		 WHERE user_id=$1 AND client_message_id=$2 AND command_id=$7 AND legacy=FALSE AND status=$6 AND crossed=FALSE`,
		userID, clientMessageID, status, errMsg, time.Now().UnixMilli(), protocol.StatusSubmitted, commandID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// OutgoingInFlight lists sends whose outcome wasn't recorded, such as those interrupted by
// a restart. A send's status and the event reporting it commit together, so `submitted` is
// the only state a send can be left in.
func (s *Store) OutgoingInFlight(ctx context.Context) ([]*Outgoing, error) {
	rows, err := s.DB.Query(ctx, `SELECT `+outgoingSelect+` FROM trioditis_outgoing WHERE status=$1`, protocol.StatusSubmitted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Outgoing
	for rows.Next() {
		o, err := scanOutgoing(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// PutID records what an opaque ID stands for. Values never contain NUL.
func (s *Store) PutID(ctx context.Context, opaque, kind, value string) error {
	_, err := s.DB.Exec(ctx,
		`INSERT INTO trioditis_id (opaque, kind, value) VALUES ($1, $2, $3) ON CONFLICT (opaque) DO NOTHING`,
		opaque, kind, value,
	)
	return err
}

// LookupID returns what an opaque ID stands for.
func (s *Store) LookupID(ctx context.Context, opaque, kind string) (string, error) {
	var value string
	err := s.DB.QueryRow(ctx, `SELECT value FROM trioditis_id WHERE opaque=$1 AND kind=$2`, opaque, kind).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return value, err
}

const opaqueIDKeyName = "opaque_id_key"

// IDKey is the key opaque IDs are hashed with, created once per database and kept: the
// IDs must never change, whatever happens to the bridge key. A database that already has
// IDs keeps the key they were made with (legacy, derived from the bridge key by the first
// bridge hosts).
func (s *Store) IDKey(ctx context.Context, legacy []byte) ([]byte, error) {
	var key []byte
	err := s.Txn(ctx, func(ctx context.Context) error {
		var stored string
		err := s.DB.QueryRow(ctx, `SELECT value FROM trioditis_secret WHERE name=$1`, opaqueIDKeyName).Scan(&stored)
		if err == nil {
			key, err = base64.RawURLEncoding.DecodeString(stored)
			return err
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var existing int
		if err = s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM trioditis_id`).Scan(&existing); err != nil {
			return err
		}
		if existing > 0 {
			key = append([]byte(nil), legacy...)
		} else {
			key = make([]byte, 32)
			if _, err = rand.Read(key); err != nil {
				return err
			}
		}
		_, err = s.DB.Exec(ctx, `INSERT INTO trioditis_secret (name, value) VALUES ($1, $2)`,
			opaqueIDKeyName, base64.RawURLEncoding.EncodeToString(key))
		return err
	})
	return key, err
}

// GetRecipientKeys returns the cached public keys for a user.
func (s *Store) GetRecipientKeys(ctx context.Context, userID string) (*protocol.RecipientKeys, time.Time, error) {
	var payload string
	var fetchedAt int64
	err := s.DB.QueryRow(ctx, `SELECT payload, fetched_at FROM trioditis_recipient_keys WHERE user_id=$1`, userID).Scan(&payload, &fetchedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, time.Time{}, ErrNotFound
	} else if err != nil {
		return nil, time.Time{}, err
	}
	var keys protocol.RecipientKeys
	if err = json.Unmarshal([]byte(payload), &keys); err != nil {
		return nil, time.Time{}, err
	}
	return &keys, time.UnixMilli(fetchedAt), nil
}

// PutRecipientKeys caches a user's public keys. They aren't secret; caching them lets the
// bridge host keep sealing while the gateway is unreachable.
func (s *Store) PutRecipientKeys(ctx context.Context, userID string, keys *protocol.RecipientKeys) error {
	payload, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx,
		`INSERT INTO trioditis_recipient_keys (user_id, payload, fetched_at) VALUES ($1, $2, $3)
		 ON CONFLICT (user_id) DO UPDATE SET payload=excluded.payload, fetched_at=excluded.fetched_at`,
		userID, string(payload), time.Now().UnixMilli(),
	)
	return err
}

// AddMember records that a Matrix-shaped user is in a room. It returns true if they
// weren't before.
func (s *Store) AddMember(ctx context.Context, roomID, mxid string) (bool, error) {
	res, err := s.DB.Exec(ctx,
		`INSERT INTO trioditis_member (room_id, mxid) VALUES ($1, $2) ON CONFLICT (room_id, mxid) DO NOTHING`, roomID, mxid)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RemoveMember records that a user left a room.
func (s *Store) RemoveMember(ctx context.Context, roomID, mxid string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM trioditis_member WHERE room_id=$1 AND mxid=$2`, roomID, mxid)
	return err
}

// IsMember reports whether mxid is in roomID.
func (s *Store) IsMember(ctx context.Context, roomID, mxid string) (bool, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM trioditis_member WHERE room_id=$1 AND mxid=$2`, roomID, mxid).Scan(&n)
	return n > 0, err
}

// Members lists a room's members.
func (s *Store) Members(ctx context.Context, roomID string) ([]string, error) {
	return s.strings(ctx, `SELECT mxid FROM trioditis_member WHERE room_id=$1`, roomID)
}

// RoomsOf lists the rooms a user is in.
func (s *Store) RoomsOf(ctx context.Context, mxid string) ([]string, error) {
	return s.strings(ctx, `SELECT room_id FROM trioditis_member WHERE mxid=$1`, mxid)
}

func (s *Store) strings(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err = rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

// PutReaction records a reaction event's target and key, so its removal can be reported
// with them. Reaction keys are metadata, not sealed content, per the protocol.
func (s *Store) PutReaction(ctx context.Context, eventID, targetEventID, key, sender string) error {
	_, err := s.DB.Exec(ctx,
		`INSERT INTO trioditis_reaction (event_id, target_event_id, reaction_key, sender) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (event_id) DO UPDATE SET target_event_id=excluded.target_event_id, reaction_key=excluded.reaction_key, sender=excluded.sender`,
		eventID, targetEventID, key, sender,
	)
	return err
}

// ReactionSender is who gave an indexed reaction, as PutReaction was told: empty if it was
// indexed before senders were kept.
func (s *Store) ReactionSender(ctx context.Context, eventID string) (string, error) {
	var sender string
	err := s.DB.QueryRow(ctx, `SELECT sender FROM trioditis_reaction WHERE event_id=$1`, eventID).Scan(&sender)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return sender, err
}

// GetReaction returns a reaction's target and key.
func (s *Store) GetReaction(ctx context.Context, eventID string) (target, key string, err error) {
	err = s.DB.QueryRow(ctx, `SELECT target_event_id, reaction_key FROM trioditis_reaction WHERE event_id=$1`, eventID).Scan(&target, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return
}

// DeleteReaction forgets a removed reaction.
func (s *Store) DeleteReaction(ctx context.Context, eventID string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM trioditis_reaction WHERE event_id=$1`, eventID)
	return err
}

// PutAvatarRef keeps the sealed reference to an owner's copy of an avatar. The first one
// stays: an avatar's content URI names one upload, whose copy for an owner never changes.
func (s *Store) PutAvatarRef(ctx context.Context, ownerUserID, avatarURI string, sealed *seal.Envelope) error {
	payload, err := json.Marshal(sealed)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx,
		`INSERT INTO trioditis_avatar_ref (owner_user_id, avatar_uri, sealed) VALUES ($1, $2, $3) ON CONFLICT (owner_user_id, avatar_uri) DO NOTHING`,
		ownerUserID, avatarURI, string(payload))
	return err
}

// AvatarRef is the sealed reference PutAvatarRef kept, or ErrNotFound.
func (s *Store) AvatarRef(ctx context.Context, ownerUserID, avatarURI string) (*seal.Envelope, error) {
	return s.envelope(ctx, `SELECT sealed FROM trioditis_avatar_ref WHERE owner_user_id=$1 AND avatar_uri=$2`, ownerUserID, avatarURI)
}

// AvatarRefOwners lists the people whose copy of an avatar has a kept reference.
func (s *Store) AvatarRefOwners(ctx context.Context, avatarURI string) ([]string, error) {
	return s.strings(ctx, `SELECT owner_user_id FROM trioditis_avatar_ref WHERE avatar_uri=$1`, avatarURI)
}

// PutKeptAvatar keeps the sealed reference to the bridge host's own copy of an avatar. The
// first one stays, as with PutAvatarRef.
func (s *Store) PutKeptAvatar(ctx context.Context, avatarURI string, sealed *seal.Envelope) error {
	payload, err := json.Marshal(sealed)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx,
		`INSERT INTO trioditis_avatar_kept (avatar_uri, sealed) VALUES ($1, $2) ON CONFLICT (avatar_uri) DO NOTHING`,
		avatarURI, string(payload))
	return err
}

// ReplaceKeptAvatar keeps the sealed reference to the bridge host's own copy of an avatar in
// place of one that can't be used.
func (s *Store) ReplaceKeptAvatar(ctx context.Context, avatarURI string, sealed *seal.Envelope) error {
	payload, err := json.Marshal(sealed)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx,
		`INSERT INTO trioditis_avatar_kept (avatar_uri, sealed) VALUES ($1, $2) ON CONFLICT (avatar_uri) DO UPDATE SET sealed=excluded.sealed`,
		avatarURI, string(payload))
	return err
}

// DeleteKeptAvatar forgets the bridge host's copy of an avatar, one that can't be used.
func (s *Store) DeleteKeptAvatar(ctx context.Context, avatarURI string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM trioditis_avatar_kept WHERE avatar_uri=$1`, avatarURI)
	return err
}

// KeptAvatar is the sealed reference PutKeptAvatar kept, or ErrNotFound.
func (s *Store) KeptAvatar(ctx context.Context, avatarURI string) (*seal.Envelope, error) {
	return s.envelope(ctx, `SELECT sealed FROM trioditis_avatar_kept WHERE avatar_uri=$1`, avatarURI)
}

// PutAvatarSent records that a person was sent a contact (mxid) with an avatar.
func (s *Store) PutAvatarSent(ctx context.Context, ownerUserID, mxid, avatarURI string) error {
	_, err := s.DB.Exec(ctx,
		`INSERT INTO trioditis_avatar_sent (owner_user_id, mxid, avatar_uri) VALUES ($1, $2, $3) ON CONFLICT (owner_user_id, mxid, avatar_uri) DO NOTHING`,
		ownerUserID, mxid, avatarURI)
	return err
}

// AvatarSent reports whether a person was sent a contact (mxid) with an avatar.
func (s *Store) AvatarSent(ctx context.Context, ownerUserID, mxid, avatarURI string) (bool, error) {
	var n int
	err := s.DB.QueryRow(ctx, `SELECT COUNT(*) FROM trioditis_avatar_sent WHERE owner_user_id=$1 AND mxid=$2 AND avatar_uri=$3`, ownerUserID, mxid, avatarURI).Scan(&n)
	return n > 0, err
}

// ContactRooms lists the rooms that record whose profiles each person has been sent.
func (s *Store) ContactRooms(ctx context.Context) ([]string, error) {
	return s.strings(ctx, `SELECT DISTINCT room_id FROM trioditis_member WHERE room_id LIKE 'contacts:%'`)
}

func (s *Store) envelope(ctx context.Context, query string, args ...any) (*seal.Envelope, error) {
	var payload string
	err := s.DB.QueryRow(ctx, query, args...).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	var env seal.Envelope
	if err = json.Unmarshal([]byte(payload), &env); err != nil {
		return nil, err
	}
	return &env, nil
}

// Collage is the collage last sent for a room (opaque ghost IDs, comma-separated), and whether
// one was.
func (s *Store) Collage(ctx context.Context, roomID string) (string, bool, error) {
	var ghosts string
	err := s.DB.QueryRow(ctx, `SELECT ghosts FROM trioditis_collage WHERE room_id=$1`, roomID).Scan(&ghosts)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return ghosts, err == nil, err
}

// SetCollage records the collage sent for a room.
func (s *Store) SetCollage(ctx context.Context, roomID, ghosts string) error {
	_, err := s.DB.Exec(ctx,
		`INSERT INTO trioditis_collage (room_id, ghosts) VALUES ($1, $2) ON CONFLICT (room_id) DO UPDATE SET ghosts=excluded.ghosts`,
		roomID, ghosts)
	return err
}

// ErrLedgerBase is an install whose base is no longer the account's: its host row names another
// ledger row (or none, or one where the base was none). The install lost a race and writes
// nothing.
var ErrLedgerBase = errors.New("store: the account's ledger row isn't the install's base")

// LedgerKindAccount is an account's host ledger row.
const LedgerKindAccount = "account"

// LedgerRow is the ledger row an account's host row names, or ErrNotFound.
func (s *Store) LedgerRow(ctx context.Context, bridgeID, loginID, kind string) (string, error) {
	var row string
	err := s.DB.QueryRow(ctx, `SELECT ledger_row FROM trioditis_login_ledger WHERE bridge_id=$1 AND login_id=$2 AND kind=$3`,
		bridgeID, loginID, kind).Scan(&row)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return row, err
}

// CommitLedgerRow is the host's half of an install's step 2, inside the transaction that writes
// user_login: only if the account's host row still names base (or there is none and base is ""),
// it names row. It locks the account's row on PostgreSQL (SQLite transactions are serialized).
func (s *Store) CommitLedgerRow(ctx context.Context, bridgeID, loginID, kind, row, base string, generation int64) error {
	if _, inside := s.DB.Execable(ctx).(dbutil.Transaction); !inside {
		return errors.New("store: an install's host row is written only inside its transaction")
	}
	query := `SELECT ledger_row FROM trioditis_login_ledger WHERE bridge_id=$1 AND login_id=$2 AND kind=$3`
	if s.DB.Dialect == dbutil.Postgres {
		query += ` FOR UPDATE`
	}
	var current string
	err := s.DB.QueryRow(ctx, query, bridgeID, loginID, kind).Scan(&current)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if base != "" {
			return ErrLedgerBase
		}
		_, err = s.DB.Exec(ctx, `INSERT INTO trioditis_login_ledger (bridge_id, login_id, kind, ledger_row, generation) VALUES ($1, $2, $3, $4, $5)`,
			bridgeID, loginID, kind, row, generation)
		return err
	case err != nil:
		return err
	case current != base:
		return ErrLedgerBase
	}
	_, err = s.DB.Exec(ctx, `UPDATE trioditis_login_ledger SET ledger_row=$4, generation=$5 WHERE bridge_id=$1 AND login_id=$2 AND kind=$3 AND ledger_row=$6`,
		bridgeID, loginID, kind, row, generation, base)
	return err
}

// DeleteLedgerRow deletes an account's host row, only while it names row.
func (s *Store) DeleteLedgerRow(ctx context.Context, bridgeID, loginID, kind, row string) error {
	_, err := s.DB.Exec(ctx, `DELETE FROM trioditis_login_ledger WHERE bridge_id=$1 AND login_id=$2 AND kind=$3 AND ledger_row=$4`,
		bridgeID, loginID, kind, row)
	return err
}

// HostLedgerRow is one account's host row.
type HostLedgerRow struct {
	LoginID    string
	Kind       string
	LedgerRow  string
	Generation int64
}

// LedgerRows lists a bridge's host rows.
func (s *Store) LedgerRows(ctx context.Context, bridgeID string) ([]HostLedgerRow, error) {
	rows, err := s.DB.Query(ctx, `SELECT login_id, kind, ledger_row, generation FROM trioditis_login_ledger WHERE bridge_id=$1 ORDER BY login_id, kind`, bridgeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HostLedgerRow
	for rows.Next() {
		var r HostLedgerRow
		if err = rows.Scan(&r.LoginID, &r.Kind, &r.LedgerRow, &r.Generation); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PutLedgerMaterial keeps a ledger row's cleanup material (sealed to the bridge key) under kind,
// replacing what that row kept under it.
func (s *Store) PutLedgerMaterial(ctx context.Context, row, kind string, sealed *seal.Envelope) error {
	data, err := json.Marshal(sealed)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO trioditis_ledger_material (ledger_row, kind, sealed, created_at) VALUES ($1, $2, $3, $4)
		ON CONFLICT (ledger_row, kind) DO UPDATE SET sealed=excluded.sealed`, row, kind, string(data), time.Now().UnixMilli())
	return err
}

// LedgerMaterialKinds lists the kinds of material a ledger row keeps.
func (s *Store) LedgerMaterialKinds(ctx context.Context, row string) ([]string, error) {
	return s.strings(ctx, `SELECT kind FROM trioditis_ledger_material WHERE ledger_row=$1 ORDER BY kind`, row)
}

// LedgerMaterial is a ledger row's material of kind, or ErrNotFound.
func (s *Store) LedgerMaterial(ctx context.Context, row, kind string) (*seal.Envelope, error) {
	return s.envelope(ctx, `SELECT sealed FROM trioditis_ledger_material WHERE ledger_row=$1 AND kind=$2`, row, kind)
}

// Retryable is a transaction that failed only because another got in its way, and may land if
// run again from fresh reads: PostgreSQL's serialization_failure (40001) or deadlock_detected
// (40P01), or a busy SQLite.
func Retryable(err error) bool {
	var coded interface{ SQLState() string }
	if errors.As(err, &coded) {
		switch coded.SQLState() {
		case "40001", "40P01":
			return true
		}
	}
	return err != nil && (strings.Contains(err.Error(), "database is locked") || strings.Contains(err.Error(), "SQLITE_BUSY"))
}
