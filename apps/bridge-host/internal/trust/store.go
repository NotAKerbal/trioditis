package trust

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	_ "go.mau.fi/util/dbutil/litestream" // registers the sqlite3-fk-wal driver

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustproto"
)

// StoreFile is the binding store's database in the trust storage (an external volume project.sh
// makes, outside the project's label, which no backup lists: gap 2).
const StoreFile = "trust.db"

// Store is the binding store: the bindings, the store's own marker (its ID and generation), the
// grants redeemed, and an audit of every bind.
type Store struct {
	db   *dbutil.Database
	lock sync.Mutex
}

// Binding is one person's pin: (iss, sub) to their user ID and keys, and the pin epoch.
type Binding struct {
	Iss string
	Sub string
	trustproto.Keys
	PinEpoch int64
}

// Errors a bind or a receipt is refused with.
var (
	ErrReplayed   = errors.New("trust: the grant was used already")
	ErrUnbound    = errors.New("trust: no binding")
	ErrKeysDiffer = errors.New("trust: bound to other keys")
	ErrUserTaken  = errors.New("trust: the user ID is bound to another person")
	ErrSubBound   = errors.New("trust: the person is bound to another user ID")
	ErrFirstBind  = errors.New("trust: first binds are refused while the store doesn't match the trust marker")
	ErrNoMarker   = errors.New("trust: no trust marker, so nothing binds")
	ErrExists     = errors.New("trust: the trust storage already holds a store")
)

const schema = `
CREATE TABLE IF NOT EXISTS trust_binding (
	iss        TEXT   NOT NULL,
	sub        TEXT   NOT NULL,
	user_id    TEXT   NOT NULL UNIQUE,
	ik         TEXT   NOT NULL,
	sk         TEXT   NOT NULL,
	kv         BIGINT NOT NULL,
	pin_epoch  BIGINT NOT NULL,
	created_at BIGINT NOT NULL,
	PRIMARY KEY (iss, sub)
);
CREATE TABLE IF NOT EXISTS trust_redeemed (jti TEXT PRIMARY KEY, exp BIGINT NOT NULL);
CREATE TABLE IF NOT EXISTS trust_audit (
	seq     INTEGER PRIMARY KEY AUTOINCREMENT,
	at      BIGINT NOT NULL,
	action  TEXT   NOT NULL,
	iss     TEXT   NOT NULL,
	sub     TEXT   NOT NULL,
	outcome TEXT   NOT NULL
);
CREATE TABLE IF NOT EXISTS trust_fence (scope TEXT PRIMARY KEY, since BIGINT NOT NULL);
CREATE TABLE IF NOT EXISTS trust_meta (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	store_id   TEXT    NOT NULL,
	generation BIGINT  NOT NULL,
	created_at BIGINT  NOT NULL
);`

func open(path string, log zerolog.Logger) (*Store, error) {
	db, err := dbutil.NewFromConfig("trioditis-bridge-trust", dbutil.Config{PoolConfig: dbutil.PoolConfig{
		Type: "sqlite3-fk-wal", URI: "file:" + path + "?_txlock=immediate", MaxOpenConns: 2, MaxIdleConns: 1,
	}}, dbutil.ZeroLogger(log))
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	if err = s.upgrade(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// SchemaVersion is the store's schema: 1 is 3a's and 3c-1's (bindings, grants, audit, fence,
// marker), 2 adds the provider-state ledger (3c-2), 3 a disconnect's durable intent, 4 a
// cleanup's crossing command, when a row became pending, and the operator's cleanup orders (3c-2b).
const SchemaVersion = 4

// upgrade makes or upgrades the schema in one transaction: a store of an earlier version (3a's
// and 3c-1's had no version table, and read as 1) gains what it lacks, and a crash part-way
// leaves it as it was.
func (s *Store) upgrade(ctx context.Context) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.db.DoTxn(ctx, nil, func(ctx context.Context) error {
		if err := execStatements(ctx, s.db, schema); err != nil {
			return err
		}
		if _, err := s.db.Exec(ctx, `CREATE TABLE IF NOT EXISTS trust_version (id INTEGER PRIMARY KEY CHECK (id = 1), version BIGINT NOT NULL)`); err != nil {
			return err
		}
		version := int64(1)
		err := s.db.QueryRow(ctx, `SELECT version FROM trust_version WHERE id=1`).Scan(&version)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if version > SchemaVersion {
			return fmt.Errorf("trust: the store's schema is version %d, newer than this build's %d", version, SchemaVersion)
		}
		if version == SchemaVersion {
			return nil
		}
		if version < 2 {
			if err = execStatements(ctx, s.db, ledgerSchema); err != nil {
				return err
			}
		}
		if version < 3 {
			if _, err = s.db.Exec(ctx, `ALTER TABLE trust_ledger_row ADD COLUMN disconnect_command TEXT NOT NULL DEFAULT ''`); err != nil {
				return err
			}
		}
		if version < 4 {
			if err = execStatements(ctx, s.db, schema4); err != nil {
				return err
			}
		}
		_, err = s.db.Exec(ctx, `INSERT INTO trust_version (id, version) VALUES (1, $1) ON CONFLICT (id) DO UPDATE SET version=excluded.version`, SchemaVersion)
		return err
	})
}

// OpenReadOnly opens the store in dir to read it (the operator's and the checks' listings): no
// upgrade runs and nothing is written; a store whose schema isn't this build's is refused.
func OpenReadOnly(dir string, log zerolog.Logger) (*Store, error) {
	path := filepath.Join(dir, StoreFile)
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := dbutil.NewFromConfig("trioditis-bridge-trust-read", dbutil.Config{PoolConfig: dbutil.PoolConfig{
		Type: "sqlite3-fk-wal", URI: "file:" + path + "?mode=ro", MaxOpenConns: 1, MaxIdleConns: 1,
	}}, dbutil.ZeroLogger(log))
	if err != nil {
		return nil, err
	}
	var version int64
	if err = db.QueryRow(context.Background(), `SELECT version FROM trust_version WHERE id=1`).Scan(&version); err != nil || version != SchemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf("trust: the store's schema isn't this build's (%d)", version)
	}
	return &Store{db: db}, nil
}

func execStatements(ctx context.Context, db *dbutil.Database, statements string) error {
	for _, statement := range strings.Split(statements, ";") {
		if strings.TrimSpace(statement) == "" {
			continue
		}
		if _, err := db.Exec(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

// Open opens the store in dir. Storage with no store in it gets a blank one, which holds no
// marker of its own, so it binds no one for the first time (gap 15: an empty store looks like a
// new deployment; it never is one here).
func Open(dir string, log zerolog.Logger) (*Store, error) {
	return open(filepath.Join(dir, StoreFile), log)
}

// Init makes the store of a genuinely new install, in empty trust storage, with the marker
// `project.sh trust-init` minted (its ID and generation): the one way a store gets a marker in
// this slice (trust recovery's is 3d's). Refused where a store already is.
func Init(dir string, m Marker, log zerolog.Logger) error {
	if !markerID.MatchString(m.ID) || m.Generation < 1 {
		return errors.New("trust: not a marker")
	}
	path := filepath.Join(dir, StoreFile)
	if entries, err := os.ReadDir(dir); err != nil {
		return err
	} else if len(entries) > 0 {
		return ErrExists
	}
	s, err := open(path, log)
	if err != nil {
		return err
	}
	defer s.Close()
	_, err = s.db.Exec(context.Background(),
		`INSERT INTO trust_meta (id, store_id, generation, created_at) VALUES (1, $1, $2, $3)`,
		m.ID, m.Generation, time.Now().UnixMilli())
	return err
}

func (s *Store) Close() error { return s.db.Close() }

// meta is the store's own marker, nil while it is blank.
func (s *Store) meta(ctx context.Context) (*Marker, error) {
	var m Marker
	err := s.db.QueryRow(ctx, `SELECT store_id, generation FROM trust_meta WHERE id=1`).Scan(&m.ID, &m.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &m, err
}

// firstBindAllowed: a marker in the settings, and the store's own the same ID and generation.
// With no marker nothing binds; a blank store, another store or one of another generation binds
// no one for the first time (recovery is 3d's).
func firstBindAllowed(marker, stored *Marker) error {
	if marker == nil {
		return ErrNoMarker
	}
	if stored == nil || stored.ID != marker.ID || stored.Generation != marker.Generation {
		return ErrFirstBind
	}
	return nil
}

func (s *Store) txn(ctx context.Context, fn func(ctx context.Context) error) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	return s.db.DoTxn(ctx, nil, fn)
}

func (s *Store) redeem(ctx context.Context, g *Grant) error {
	res, err := s.db.Exec(ctx, `INSERT INTO trust_redeemed (jti, exp) VALUES ($1, $2) ON CONFLICT (jti) DO NOTHING`, g.Jti, g.Exp)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrReplayed
	}
	return nil
}

func (s *Store) audit(ctx context.Context, action, iss, sub, outcome string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO trust_audit (at, action, iss, sub, outcome) VALUES ($1, $2, $3, $4, $5)`,
		time.Now().UnixMilli(), action, iss, sub, outcome)
	return err
}

func (s *Store) binding(ctx context.Context, where string, args ...any) (*Binding, error) {
	var b Binding
	err := s.db.QueryRow(ctx, `SELECT iss, sub, user_id, ik, sk, kv, pin_epoch FROM trust_binding WHERE `+where, args...).
		Scan(&b.Iss, &b.Sub, &b.UserID, &b.IK, &b.SK, &b.KV, &b.PinEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnbound
	}
	return &b, err
}

// Bind redeems the grant and writes the binding in one transaction: the grant counts only if the
// binding is made (or is already exactly this one). One userId per sub and one sub per userId;
// a binding is never changed here (rotation and replacement are 3d's). Every outcome is audited
// apart from the transaction, so a refusal leaves its row too.
func (s *Store) Bind(ctx context.Context, iss string, g *Grant, k trustproto.Keys, marker *Marker) (*Binding, error) {
	var out *Binding
	err := s.txn(ctx, func(ctx context.Context) error {
		if err := s.redeem(ctx, g); err != nil {
			return err
		}
		existing, err := s.binding(ctx, `iss=$1 AND sub=$2`, iss, g.Sub)
		if err == nil {
			if existing.UserID != k.UserID {
				return ErrSubBound
			}
			if existing.Keys != k {
				return ErrKeysDiffer
			}
			out = existing
			return nil
		} else if !errors.Is(err, ErrUnbound) {
			return err
		}
		if _, err = s.binding(ctx, `user_id=$1`, k.UserID); err == nil {
			return ErrUserTaken
		} else if !errors.Is(err, ErrUnbound) {
			return err
		}
		stored, err := s.meta(ctx)
		if err != nil {
			return err
		}
		if err = firstBindAllowed(marker, stored); err != nil {
			return err
		}
		out = &Binding{Iss: iss, Sub: g.Sub, Keys: k, PinEpoch: 1}
		_, err = s.db.Exec(ctx, `INSERT INTO trust_binding (iss, sub, user_id, ik, sk, kv, pin_epoch, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, iss, g.Sub, k.UserID, k.IK, k.SK, k.KV, out.PinEpoch, time.Now().UnixMilli())
		return err
	})
	outcome := "bound"
	if err != nil {
		outcome = outcomeOf(err)
	}
	if auditErr := s.audit(ctx, "bind", iss, g.Sub, outcome); auditErr != nil && err == nil {
		// A binding with no audit row isn't one this service reports: the bind fails, and a retry
		// with a new grant finds the binding made and is audited then.
		return nil, fmt.Errorf("trust: auditing the bind: %w", auditErr)
	}
	return out, err
}

// Receipt redeems a receipt grant and reads the person's binding, in one transaction.
func (s *Store) Receipt(ctx context.Context, iss string, g *Grant) (*Binding, error) {
	var out *Binding
	err := s.txn(ctx, func(ctx context.Context) error {
		if err := s.redeem(ctx, g); err != nil {
			return err
		}
		var err error
		out, err = s.binding(ctx, `iss=$1 AND sub=$2`, iss, g.Sub)
		return err
	})
	return out, err
}

// ForUser is the binding of the person with this Messages user ID at this issuer, for a host.
func (s *Store) ForUser(ctx context.Context, iss, userID string) (*Binding, error) {
	return s.binding(ctx, `iss=$1 AND user_id=$2`, iss, userID)
}

// Prune drops redeemed grants long past their expiry (they can't verify any more).
func (s *Store) Prune(ctx context.Context, now time.Time) error {
	s.lock.Lock()
	defer s.lock.Unlock()
	_, err := s.db.Exec(ctx, `DELETE FROM trust_redeemed WHERE exp < $1`, now.Unix()-GrantTTL-Skew)
	return err
}

func outcomeOf(err error) string {
	switch {
	case errors.Is(err, ErrReplayed):
		return "replayed"
	case errors.Is(err, ErrKeysDiffer):
		return "keys_differ"
	case errors.Is(err, ErrUserTaken):
		return "user_taken"
	case errors.Is(err, ErrSubBound):
		return "sub_bound"
	case errors.Is(err, ErrFirstBind):
		return "first_bind_refused"
	case errors.Is(err, ErrNoMarker):
		return "no_marker"
	default:
		return "failed"
	}
}
