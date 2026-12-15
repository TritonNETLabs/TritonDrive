// Package sqlitesystem is the SQLite driver of the system store (package
// systemstore), registered as "sqlite". Views run on the database's
// parallel readers; updates are transactions on its single writer. Its
// database file is also the portable snapshot format every system store
// driver exports and merges.
package sqlitesystem

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/server/systemstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/sqlitedb"
)

func init() {
	systemstore.Register("sqlite", systemstore.Driver{Open: func(ctx context.Context, path string) (systemstore.Store, error) {
		return Open(ctx, path)
	}})
}

// migrations is the system database's schema history. Append only once a
// release has shipped.
var migrations = []string{
	`CREATE TABLE settings (key TEXT PRIMARY KEY, value BLOB NOT NULL) WITHOUT ROWID;
	CREATE TABLE users (
		id      INTEGER PRIMARY KEY,
		name    TEXT    NOT NULL UNIQUE,
		hash    BLOB    NOT NULL,
		admin   INTEGER NOT NULL,
		created INTEGER NOT NULL
	);
	CREATE TABLE sessions (
		token   BLOB    PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		expires INTEGER NOT NULL
	) WITHOUT ROWID;
	CREATE TABLE accounts (
		id       INTEGER PRIMARY KEY,
		name     TEXT    NOT NULL UNIQUE,
		provider TEXT    NOT NULL,
		domain   TEXT    NOT NULL UNIQUE,
		settings BLOB    NOT NULL,
		quota    INTEGER NOT NULL DEFAULT 0,
		in_pool  INTEGER NOT NULL DEFAULT 0,
		draining INTEGER NOT NULL DEFAULT 0,
		created  INTEGER NOT NULL,
		total    INTEGER NOT NULL DEFAULT 0,
		used     INTEGER NOT NULL DEFAULT 0,
		checked  INTEGER NOT NULL DEFAULT 0,
		error    TEXT    NOT NULL DEFAULT ''
	);
	CREATE TABLE pool (
		id      INTEGER PRIMARY KEY CHECK (id = 1),
		name    TEXT    NOT NULL,
		pool_id TEXT    NOT NULL,
		created INTEGER NOT NULL
	);
	CREATE TABLE shares (
		id      INTEGER PRIMARY KEY,
		name    TEXT    NOT NULL UNIQUE,
		volume  TEXT    NOT NULL,
		path    TEXT    NOT NULL,
		created INTEGER NOT NULL
	);
	CREATE TABLE share_access (
		share_id INTEGER NOT NULL REFERENCES shares(id) ON DELETE CASCADE,
		user_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		writable INTEGER NOT NULL,
		PRIMARY KEY (share_id, user_id)
	) WITHOUT ROWID;
	CREATE TABLE oauth_states (
		state   TEXT    PRIMARY KEY,
		user_id INTEGER NOT NULL,
		name    TEXT    NOT NULL,
		quota   INTEGER NOT NULL,
		expires INTEGER NOT NULL
	) WITHOUT ROWID;`,

	// 2: sign-in through an OpenID Connect provider (ADR-0015). Users
	// linked to the provider carry its issuer and subject; their hash is
	// the share password, empty until they make one. Sessions record how
	// they were made and when the person last proved who they are.
	`ALTER TABLE users ADD COLUMN issuer TEXT;
	ALTER TABLE users ADD COLUMN subject TEXT;
	CREATE UNIQUE INDEX users_identity ON users (issuer, subject) WHERE issuer IS NOT NULL;
	ALTER TABLE sessions ADD COLUMN kind TEXT NOT NULL DEFAULT 'password';
	ALTER TABLE sessions ADD COLUMN authed INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE sso_states (
		state     TEXT    PRIMARY KEY,
		nonce     TEXT    NOT NULL,
		verifier  TEXT    NOT NULL,
		reauth    INTEGER NOT NULL,
		return_to TEXT    NOT NULL,
		created   INTEGER NOT NULL,
		expires   INTEGER NOT NULL
	) WITHOUT ROWID;
	CREATE TABLE login_links (
		token   BLOB    PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		expires INTEGER NOT NULL
	) WITHOUT ROWID;`,

	// 3: SMB and NFS shares (ADR-0020). A user's SMB password is kept as a
	// sealed NT hash, with the Unix user id Samba acts as for them; NFS
	// access to a share is by client network.
	`ALTER TABLE users ADD COLUMN smb BLOB;
	ALTER TABLE users ADD COLUMN smb_uid INTEGER;
	CREATE UNIQUE INDEX users_smb_uid ON users (smb_uid) WHERE smb_uid IS NOT NULL;
	CREATE TABLE share_nfs (
		share_id INTEGER NOT NULL REFERENCES shares(id) ON DELETE CASCADE,
		network  TEXT    NOT NULL,
		writable INTEGER NOT NULL,
		PRIMARY KEY (share_id, network)
	) WITHOUT ROWID;`,

	// 4: owners and ACLs (ADR-0026). Every user has a user id, not only
	// those with an SMB password; groups have group ids and members; NFS
	// clients act as a user, or as nobody.
	`ALTER TABLE users RENAME COLUMN smb_uid TO uid;
	DROP INDEX users_smb_uid;
	CREATE UNIQUE INDEX users_uid ON users (uid) WHERE uid IS NOT NULL;
	CREATE TABLE user_groups (
		id      INTEGER PRIMARY KEY,
		name    TEXT    NOT NULL UNIQUE,
		gid     INTEGER NOT NULL UNIQUE,
		created INTEGER NOT NULL
	);
	CREATE TABLE group_members (
		group_id INTEGER NOT NULL REFERENCES user_groups(id) ON DELETE CASCADE,
		user_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		PRIMARY KEY (group_id, user_id)
	) WITHOUT ROWID;
	CREATE INDEX group_members_by_user ON group_members (user_id, group_id);
	ALTER TABLE share_nfs ADD COLUMN user_id INTEGER REFERENCES users(id) ON DELETE SET NULL;`,

	// 5: shares whose SMB clients may not cache files (ADR-0028).
	`ALTER TABLE shares ADD COLUMN smb_no_caching INTEGER NOT NULL DEFAULT 0;`,

	// 6: locks kept across restarts (ADR-0030).
	`CREATE TABLE locks (
		protocol TEXT NOT NULL,
		key      TEXT NOT NULL,
		data     BLOB NOT NULL,
		PRIMARY KEY (protocol, key)
	) WITHOUT ROWID;`,

	// 7: users' S3 access keys (ADR-0032), secrets sealed.
	`CREATE TABLE s3_keys (
		access_key TEXT    PRIMARY KEY,
		user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name       TEXT    NOT NULL,
		secret     BLOB    NOT NULL,
		created    INTEGER NOT NULL,
		last_used  INTEGER NOT NULL DEFAULT 0
	) WITHOUT ROWID;
	CREATE UNIQUE INDEX s3_keys_by_user ON s3_keys (user_id, name);`,

	// 8: accounts' daily limits, automatic rebalancing and daily traffic
	// (ADR-0037). Google Drive accounts take Google's limits.
	`ALTER TABLE accounts ADD COLUMN daily_upload INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE accounts ADD COLUMN daily_download INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE accounts ADD COLUMN auto_rebalance INTEGER NOT NULL DEFAULT 0;
	UPDATE accounts SET daily_upload = 805306368000, daily_download = 10995116277760 WHERE provider = 'gdrive'; -- 750 GiB, 10 TiB
	CREATE TABLE account_traffic (
		account      TEXT    NOT NULL,
		day          TEXT    NOT NULL,
		bytes_up     INTEGER NOT NULL DEFAULT 0,
		bytes_down   INTEGER NOT NULL DEFAULT 0,
		upkeep_up    INTEGER NOT NULL DEFAULT 0,
		upkeep_down  INTEGER NOT NULL DEFAULT 0,
		data_up      INTEGER NOT NULL DEFAULT 0,
		data_up_ns   INTEGER NOT NULL DEFAULT 0,
		data_down    INTEGER NOT NULL DEFAULT 0,
		data_down_ns INTEGER NOT NULL DEFAULT 0,
		requests     INTEGER NOT NULL DEFAULT 0,
		errors       INTEGER NOT NULL DEFAULT 0,
		throttled    INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (account, day)
	) WITHOUT ROWID;
	CREATE INDEX account_traffic_by_day ON account_traffic (day);`,

	// 9: signing an account in again (ADR-0042).
	`ALTER TABLE oauth_states ADD COLUMN again INTEGER NOT NULL DEFAULT 0;`,

	// 10: private volumes (ADR-0045): users' key pairs, and each private
	// volume's key sealed for each of its holders.
	`ALTER TABLE users ADD COLUMN key BLOB;
	CREATE TABLE volume_keys (
		volume  TEXT    NOT NULL,
		key     TEXT    NOT NULL,
		holder  TEXT    NOT NULL,
		public  BLOB    NOT NULL,
		sealed  BLOB    NOT NULL,
		created INTEGER NOT NULL,
		PRIMARY KEY (volume, key, holder)
	) WITHOUT ROWID;`,

	// 11: service accounts, and NFS clients that wait while a volume is
	// locked (ADR-0046).
	`ALTER TABLE users ADD COLUMN service INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE shares ADD COLUMN nfs_wait INTEGER NOT NULL DEFAULT 0;`,

	// 12: sign-ins of OneDrive accounts as well as Google Drive's
	// (ADR-0053).
	`ALTER TABLE oauth_states ADD COLUMN provider TEXT NOT NULL DEFAULT 'gdrive';`,

	// 13: disks served over NVMe/TCP (ADR-0056), with the machines that
	// may use each.
	`CREATE TABLE disks (
		id      INTEGER PRIMARY KEY,
		name    TEXT    NOT NULL UNIQUE,
		volume  TEXT    NOT NULL,
		uuid    TEXT    NOT NULL UNIQUE,
		size    INTEGER NOT NULL,
		created INTEGER NOT NULL
	);
	CREATE TABLE disk_machines (
		disk_id INTEGER NOT NULL REFERENCES disks(id) ON DELETE CASCADE,
		host    TEXT    NOT NULL,
		network TEXT    NOT NULL,
		PRIMARY KEY (disk_id, host, network)
	) WITHOUT ROWID;`,

	// 14: sign-in protection (ADR-0057): when and where each session was
	// made and used, and the places each user signed in from.
	`ALTER TABLE sessions ADD COLUMN created INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE sessions ADD COLUMN used INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE sessions ADD COLUMN address TEXT NOT NULL DEFAULT '';
	ALTER TABLE sessions ADD COLUMN agent TEXT NOT NULL DEFAULT '';
	CREATE TABLE sign_in_places (
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		place   TEXT    NOT NULL,
		last    INTEGER NOT NULL,
		PRIMARY KEY (user_id, place)
	) WITHOUT ROWID;`,

	// 15: a second sign-in step (ADR-0058): the sealed secret of each
	// user's authenticator app and the last code's time step, their
	// recovery codes, and app passwords for WebDAV and SFTP.
	`ALTER TABLE users ADD COLUMN second BLOB;
	ALTER TABLE users ADD COLUMN second_step INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE recovery_codes (
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		hash    BLOB    NOT NULL,
		used    INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (user_id, hash)
	) WITHOUT ROWID;
	CREATE TABLE app_passwords (
		id      INTEGER PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name    TEXT    NOT NULL,
		hash    BLOB    NOT NULL UNIQUE,
		created INTEGER NOT NULL,
		used    INTEGER NOT NULL DEFAULT 0,
		address TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX app_passwords_user ON app_passwords (user_id);`,

	// 16: the audit log (ADR-0059): who changed what, and when.
	`CREATE TABLE audit (
		id       INTEGER PRIMARY KEY,
		time     INTEGER NOT NULL,
		by_name  TEXT    NOT NULL DEFAULT '',
		address  TEXT    NOT NULL DEFAULT '',
		protocol TEXT    NOT NULL DEFAULT '',
		agent    TEXT    NOT NULL DEFAULT '',
		area     TEXT    NOT NULL,
		action   TEXT    NOT NULL,
		text     TEXT    NOT NULL,
		about    TEXT    NOT NULL DEFAULT '',
		changes  TEXT    NOT NULL DEFAULT ''
	);
	CREATE INDEX audit_time ON audit (time);
	CREATE INDEX audit_by ON audit (by_name, id);
	CREATE INDEX audit_about ON audit (about, id);`,

	// 17: public links (ADR-0061), their codes sealed and found by hash,
	// and the shares whose users may make them.
	`ALTER TABLE shares ADD COLUMN links INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE links (
		id        INTEGER PRIMARY KEY,
		hash      BLOB    NOT NULL UNIQUE,
		code      BLOB    NOT NULL,
		user_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		share_id  INTEGER REFERENCES shares(id) ON DELETE CASCADE,
		volume    TEXT    NOT NULL,
		pool      TEXT    NOT NULL,
		inode     INTEGER NOT NULL,
		name      TEXT    NOT NULL,
		dir       INTEGER NOT NULL,
		password  BLOB,
		expires   INTEGER NOT NULL DEFAULT 0,
		created   INTEGER NOT NULL,
		downloads INTEGER NOT NULL DEFAULT 0,
		used      INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX links_user ON links (user_id);`,

	// 18: buckets made over S3 (ADR-0072): a share's maker, its bucket
	// tags and CORS rules, and the users who may make buckets.
	`ALTER TABLE shares ADD COLUMN maker_id INTEGER REFERENCES users(id) ON DELETE SET NULL;
	ALTER TABLE shares ADD COLUMN tags BLOB;
	ALTER TABLE shares ADD COLUMN cors BLOB;
	ALTER TABLE users ADD COLUMN buckets INTEGER NOT NULL DEFAULT 0;`,

	// 19: bucket versioning (ADR-0073): "Enabled", "Suspended", or "" if
	// never turned on.
	`ALTER TABLE shares ADD COLUMN versioning TEXT NOT NULL DEFAULT '';`,

	// 20: bucket Object Lock (ADR-0074): its configuration, as the S3
	// gateway encodes it; NULL if never turned on.
	`ALTER TABLE shares ADD COLUMN object_lock BLOB;`,

	// 21: bucket lifecycle rules (ADR-0075), encoded by the S3 gateway;
	// NULL if it has none.
	`ALTER TABLE shares ADD COLUMN lifecycle BLOB;`,

	// 22: bucket policies (ADR-0076), with who set them, encoded by the
	// server; NULL if it has none.
	`ALTER TABLE shares ADD COLUMN policy BLOB;`,
}

// Store is the SQLite system store.
type Store struct {
	db *sqlitedb.DB
}

var _ systemstore.Store = (*Store)(nil)

// Open opens or creates the database at path.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := sqlitedb.Open(path)
	if err != nil {
		return nil, err
	}
	if err := sqlitedb.Migrate(ctx, db, migrations); err != nil {
		db.Close()
		return nil, err
	}
	// Every request checks its session, and share sign-ins look users and
	// grants up: prepare those once (ADR-0016).
	// NFS, SMB and S3 requests look up their grants, users and keys the
	// same way.
	if err := db.Prepare(ctx, true, sessionQuery, userByNameQuery, grantsQuery, nfsGrantsQuery, userByUIDQuery, groupsOfQuery, s3KeyQuery); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// View implements systemstore.Store.
func (s *Store) View(ctx context.Context, fn func(systemstore.Tx) error) error {
	return s.db.Read(ctx, func(tx *sql.Tx) error { return fn(&txn{ctx: ctx, tx: tx, db: s.db, readOnly: true}) })
}

// Update implements systemstore.Store.
func (s *Store) Update(ctx context.Context, fn func(systemstore.Tx) error) error {
	return s.db.Write(ctx, func(tx *sql.Tx) error { return fn(&txn{ctx: ctx, tx: tx, db: s.db}) })
}

// Export implements systemstore.Store.
func (s *Store) Export(ctx context.Context, path string) error {
	if err := s.db.SnapshotTo(ctx, path); err != nil {
		return fmt.Errorf("systemstore: %w", err)
	}
	return nil
}

// MergedTables are the tables Merge takes from a snapshot: the ones whose
// changes a pool's journal keeps with the pool (ADR-0066).
var MergedTables = []string{
	"users", "user_groups", "group_members", "shares", "share_access", "share_nfs",
	"volume_keys", "disks", "disk_machines", "settings",
}

// Merge implements systemstore.Store. The snapshot is attached to the
// writer connection, which is the only one, so the transaction sees it.
func (s *Store) Merge(ctx context.Context, path string) (users, shares int, err error) {
	w := s.db.Writer()
	if _, err := w.ExecContext(ctx, `ATTACH DATABASE ? AS imported`, path); err != nil {
		return 0, 0, err
	}
	defer w.ExecContext(context.WithoutCancel(ctx), `DETACH DATABASE imported`)
	err = s.db.Write(ctx, func(tx *sql.Tx) error {
		// Snapshots from before schema 2 have no identity provider links.
		var version int
		if err := tx.QueryRowContext(ctx, `PRAGMA imported.user_version`).Scan(&version); err != nil {
			return err
		}
		copyUsers := `INSERT OR IGNORE INTO users (name, hash, admin, created) SELECT name, hash, admin, created FROM imported.users`
		if version >= 2 {
			copyUsers = `INSERT OR IGNORE INTO users (name, hash, admin, created, issuer, subject) SELECT name, hash, admin, created, issuer, subject FROM imported.users`
		}
		if version >= 4 {
			// The pool's files are owned by the imported users' ids
			// (ADR-0026), and this node has no files yet: the imported ids
			// win. A user here with the same name takes theirs; one holding
			// an imported id gives it up and is given a new one.
			if _, err := tx.ExecContext(ctx, `UPDATE users SET uid = NULL WHERE uid IN (SELECT uid FROM imported.users WHERE uid IS NOT NULL)
				AND name NOT IN (SELECT name FROM imported.users i WHERE i.uid = users.uid)`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE users SET uid = (SELECT i.uid FROM imported.users i WHERE i.name = users.name)
				WHERE name IN (SELECT name FROM imported.users WHERE uid IS NOT NULL)`); err != nil {
				return err
			}
			copyUsers = `INSERT OR IGNORE INTO users (name, hash, admin, created, issuer, subject, uid) SELECT name, hash, admin, created, issuer, subject, uid FROM imported.users`
		}
		if version >= 10 {
			copyUsers = `INSERT OR IGNORE INTO users (name, hash, admin, created, issuer, subject, uid, key) SELECT name, hash, admin, created, issuer, subject, uid, key FROM imported.users`
		}
		if version >= 11 {
			copyUsers = `INSERT OR IGNORE INTO users (name, hash, admin, created, issuer, subject, uid, key, service)
				SELECT name, hash, admin, created, issuer, subject, uid, key, service FROM imported.users`
		}
		if version >= 18 {
			copyUsers = `INSERT OR IGNORE INTO users (name, hash, admin, created, issuer, subject, uid, key, service, buckets)
				SELECT name, hash, admin, created, issuer, subject, uid, key, service, buckets FROM imported.users`
		}
		res, err := tx.ExecContext(ctx, copyUsers)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		users = int(n)
		copyShares := `INSERT OR IGNORE INTO shares (name, volume, path, created) SELECT name, volume, path, created FROM imported.shares`
		if version >= 5 {
			copyShares = `INSERT OR IGNORE INTO shares (name, volume, path, created, smb_no_caching)
				SELECT name, volume, path, created, smb_no_caching FROM imported.shares`
		}
		if version >= 11 {
			copyShares = `INSERT OR IGNORE INTO shares (name, volume, path, created, smb_no_caching, nfs_wait)
				SELECT name, volume, path, created, smb_no_caching, nfs_wait FROM imported.shares`
		}
		if version >= 17 {
			copyShares = `INSERT OR IGNORE INTO shares (name, volume, path, created, smb_no_caching, nfs_wait, links)
				SELECT name, volume, path, created, smb_no_caching, nfs_wait, links FROM imported.shares`
		}
		if version >= 18 {
			// The maker by name: their id here is not theirs there.
			copyShares = `INSERT OR IGNORE INTO shares (name, volume, path, created, smb_no_caching, nfs_wait, links, maker_id, tags, cors)
				SELECT os.name, os.volume, os.path, os.created, os.smb_no_caching, os.nfs_wait, os.links,
					(SELECT u.id FROM imported.users ou JOIN users u ON u.name = ou.name WHERE ou.id = os.maker_id), os.tags, os.cors
				FROM imported.shares os`
		}
		if version >= 19 {
			copyShares = `INSERT OR IGNORE INTO shares (name, volume, path, created, smb_no_caching, nfs_wait, links, maker_id, tags, cors, versioning)
				SELECT os.name, os.volume, os.path, os.created, os.smb_no_caching, os.nfs_wait, os.links,
					(SELECT u.id FROM imported.users ou JOIN users u ON u.name = ou.name WHERE ou.id = os.maker_id), os.tags, os.cors, os.versioning
				FROM imported.shares os`
		}
		if version >= 20 {
			copyShares = `INSERT OR IGNORE INTO shares (name, volume, path, created, smb_no_caching, nfs_wait, links, maker_id, tags, cors, versioning, object_lock)
				SELECT os.name, os.volume, os.path, os.created, os.smb_no_caching, os.nfs_wait, os.links,
					(SELECT u.id FROM imported.users ou JOIN users u ON u.name = ou.name WHERE ou.id = os.maker_id), os.tags, os.cors, os.versioning, os.object_lock
				FROM imported.shares os`
		}
		if version >= 21 {
			copyShares = `INSERT OR IGNORE INTO shares (name, volume, path, created, smb_no_caching, nfs_wait, links, maker_id, tags, cors, versioning, object_lock, lifecycle)
				SELECT os.name, os.volume, os.path, os.created, os.smb_no_caching, os.nfs_wait, os.links,
					(SELECT u.id FROM imported.users ou JOIN users u ON u.name = ou.name WHERE ou.id = os.maker_id), os.tags, os.cors, os.versioning, os.object_lock,
					os.lifecycle
				FROM imported.shares os`
		}
		if version >= 22 {
			copyShares = `INSERT OR IGNORE INTO shares (name, volume, path, created, smb_no_caching, nfs_wait, links, maker_id, tags, cors, versioning, object_lock, lifecycle, policy)
				SELECT os.name, os.volume, os.path, os.created, os.smb_no_caching, os.nfs_wait, os.links,
					(SELECT u.id FROM imported.users ou JOIN users u ON u.name = ou.name WHERE ou.id = os.maker_id), os.tags, os.cors, os.versioning, os.object_lock,
					os.lifecycle, os.policy
				FROM imported.shares os`
		}
		res, err = tx.ExecContext(ctx, copyShares)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		shares = int(n)
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO share_access (share_id, user_id, writable)
			SELECT s.id, u.id, a.writable FROM imported.share_access a
			JOIN imported.shares os ON os.id = a.share_id JOIN imported.users ou ON ou.id = a.user_id
			JOIN shares s ON s.name = os.name JOIN users u ON u.name = ou.name`); err != nil {
			return err
		}
		// SMB passwords, S3 keys and public links (ADR-0061) stay behind:
		// making new ones takes a click. So do second sign-in steps and app passwords (ADR-0058):
		// the secrets are sealed with the other node's key.
		if version >= 4 {
			// Groups as users: a group here holding an imported id gives it
			// up, marked for a new one by a negative id.
			if _, err := tx.ExecContext(ctx, `UPDATE user_groups SET gid = -gid WHERE gid IN (SELECT gid FROM imported.user_groups)
				AND name NOT IN (SELECT name FROM imported.user_groups i WHERE i.gid = user_groups.gid)`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE user_groups SET gid = (SELECT i.gid FROM imported.user_groups i WHERE i.name = user_groups.name)
				WHERE name IN (SELECT name FROM imported.user_groups)`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO user_groups (name, gid, created) SELECT name, gid, created FROM imported.user_groups`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO group_members (group_id, user_id)
				SELECT g.id, u.id FROM imported.group_members m
				JOIN imported.user_groups og ON og.id = m.group_id JOIN imported.users ou ON ou.id = m.user_id
				JOIN user_groups g ON g.name = og.name JOIN users u ON u.name = ou.name`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO share_nfs (share_id, network, writable, user_id)
				SELECT s.id, n.network, n.writable, u.id FROM imported.share_nfs n
				JOIN imported.shares os ON os.id = n.share_id JOIN shares s ON s.name = os.name
				LEFT JOIN imported.users ou ON ou.id = n.user_id LEFT JOIN users u ON u.name = ou.name`); err != nil {
				return err
			}
		} else if version >= 3 {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO share_nfs (share_id, network, writable)
				SELECT s.id, n.network, n.writable FROM imported.share_nfs n
				JOIN imported.shares os ON os.id = n.share_id JOIN shares s ON s.name = os.name`); err != nil {
				return err
			}
		}
		if version >= 10 {
			// Users' key pairs and the private volumes' keys sealed for
			// them, and for the pool's recovery keys and passphrases,
			// whose slots the import adopts (ADR-0045). A user kept from
			// here keeps their own key pair: copies sealed for the
			// imported one do not open with it.
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO volume_keys (volume, key, holder, public, sealed, created)
				SELECT volume, key, holder, public, sealed, created FROM imported.volume_keys`); err != nil {
				return err
			}
		}
		if version >= 13 {
			// Disks are kept in the pool's volumes, so their records come
			// with it (ADR-0056).
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO disks (name, volume, uuid, size, created)
				SELECT name, volume, uuid, size, created FROM imported.disks`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO disk_machines (disk_id, host, network)
				SELECT d.id, m.host, m.network FROM imported.disk_machines m
				JOIN imported.disks od ON od.id = m.disk_id JOIN disks d ON d.name = od.name AND d.uuid = od.uuid`); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO settings (key, value) SELECT key, value FROM imported.settings`)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	return users, shares, nil
}

// Close implements systemstore.Store.
func (s *Store) Close() error { return s.db.Close() }

// ---- Transactions ---------------------------------------------------------------

type txn struct {
	ctx      context.Context
	tx       *sql.Tx
	db       *sqlitedb.DB
	readOnly bool
}

func ns(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func fromNS(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

func isUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func notFound(err error, format string, args ...any) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", systemstore.ErrNotFound, fmt.Sprintf(format, args...))
	}
	return err
}

// mustAffect turns "no row changed" into ErrNotFound.
func mustAffect(res sql.Result, err error, format string, args ...any) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: %s", systemstore.ErrNotFound, fmt.Sprintf(format, args...))
	}
	return nil
}

func (t *txn) exec(query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(t.ctx, query, args...)
}

// row and rows use the statement prepared ahead for query, if there is one.
func (t *txn) row(query string, args ...any) *sql.Row {
	if st := t.db.Stmt(t.ctx, t.tx, t.readOnly, query); st != nil {
		return st.QueryRowContext(t.ctx, args...)
	}
	return t.tx.QueryRowContext(t.ctx, query, args...)
}

func (t *txn) rows(query string, args ...any) (*sql.Rows, error) {
	if st := t.db.Stmt(t.ctx, t.tx, t.readOnly, query); st != nil {
		return st.QueryContext(t.ctx, args...)
	}
	return t.tx.QueryContext(t.ctx, query, args...)
}

// Hot read queries, prepared when the store opens.
const (
	sessionQuery    = `SELECT ` + userCols + `, s.user_id, s.expires, s.kind, s.authed, s.created, s.used, s.address, s.agent FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token = ?`
	userByNameQuery = `SELECT ` + userCols + ` FROM users u WHERE u.name = ?`
	grantsQuery     = `SELECT s.id, s.name, s.volume, s.path, a.writable, s.created, s.links, s.versioning, s.object_lock FROM shares s
		JOIN share_access a ON a.share_id = s.id JOIN users u ON u.id = a.user_id WHERE u.name = ? ORDER BY s.name`
	nfsGrantsQuery = `SELECT s.id, s.name, s.volume, s.path, n.network, n.writable, COALESCE(u.name, ''), s.nfs_wait FROM shares s
		JOIN share_nfs n ON n.share_id = s.id LEFT JOIN users u ON u.id = n.user_id ORDER BY s.name, n.network`
	userByUIDQuery = `SELECT ` + userCols + ` FROM users u WHERE u.uid = ?`
	groupsOfQuery  = `SELECT g.id, g.name, g.gid, g.created FROM user_groups g
		JOIN group_members m ON m.group_id = g.id JOIN users u ON u.id = m.user_id WHERE u.name = ? ORDER BY g.name`
	s3KeyCols  = `k.access_key, k.user_id, u.name, k.name, k.secret, k.created, k.last_used`
	s3KeyQuery = `SELECT ` + s3KeyCols + ` FROM s3_keys k JOIN users u ON u.id = k.user_id WHERE k.access_key = ?`
)

// ---- Settings ---------------------------------------------------------------------

func (t *txn) Setting(key string) ([]byte, bool, error) {
	var v []byte
	err := t.row(`SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	return v, err == nil, err
}

func (t *txn) DeleteSetting(key string) error {
	_, err := t.exec(`DELETE FROM settings WHERE key = ?`, key)
	return err
}

func (t *txn) SetSetting(key string, value []byte) error {
	_, err := t.exec(`INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// ---- Locks -------------------------------------------------------------------------

func (t *txn) Locks(protocol string) (map[string][]byte, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT key, data FROM locks WHERE protocol = ?`, protocol)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var k string
		var d []byte
		if err := rows.Scan(&k, &d); err != nil {
			return nil, err
		}
		out[k] = d
	}
	return out, rows.Err()
}

func (t *txn) PutLock(protocol, key string, data []byte) error {
	if data == nil {
		_, err := t.exec(`DELETE FROM locks WHERE protocol = ? AND key = ?`, protocol, key)
		return err
	}
	_, err := t.exec(`INSERT INTO locks (protocol, key, data) VALUES (?, ?, ?) ON CONFLICT (protocol, key) DO UPDATE SET data = excluded.data`,
		protocol, key, data)
	return err
}

// ---- Users ------------------------------------------------------------------------

const userCols = `u.id, u.name, u.hash, u.admin, u.created, COALESCE(u.issuer, ''), COALESCE(u.subject, ''), u.smb, COALESCE(u.uid, 0), u.key, u.service,
	u.second, u.second_step, u.buckets`

type scanner interface{ Scan(...any) error }

func scanUser(sc scanner, extra ...any) (systemstore.User, error) {
	var u systemstore.User
	var created int64
	err := sc.Scan(append([]any{&u.ID, &u.Name, &u.Hash, &u.Admin, &created, &u.Issuer, &u.Subject, &u.SMB, &u.UID, &u.Key, &u.Service,
		&u.Second, &u.SecondStep, &u.Buckets}, extra...)...)
	u.Created = fromNS(created)
	return u, err
}

func (t *txn) Users() ([]systemstore.User, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT `+userCols+` FROM users u ORDER BY u.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (t *txn) UserByName(name string) (systemstore.User, error) {
	u, err := scanUser(t.row(userByNameQuery, name))
	return u, notFound(err, "user %s", name)
}

func (t *txn) UserByID(id int64) (systemstore.User, error) {
	u, err := scanUser(t.row(`SELECT `+userCols+` FROM users u WHERE u.id = ?`, id))
	return u, notFound(err, "user %d", id)
}

func (t *txn) UserByIdentity(issuer, subject string) (systemstore.User, error) {
	u, err := scanUser(t.row(`SELECT `+userCols+` FROM users u WHERE u.issuer = ? AND u.subject = ?`, issuer, subject))
	return u, notFound(err, "identity %s", subject)
}

func (t *txn) CountUsers() (int, error) {
	var n int
	err := t.row(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (t *txn) CountAdmins() (int, error) {
	var n int
	err := t.row(`SELECT COUNT(*) FROM users WHERE admin = 1`).Scan(&n)
	return n, err
}

func (t *txn) CreateUser(u systemstore.User) (int64, error) {
	var issuer, subject any
	if u.Issuer != "" {
		issuer, subject = u.Issuer, u.Subject
	}
	hash := u.Hash
	if hash == nil {
		hash = []byte{}
	}
	var uid any
	if u.UID != 0 {
		uid = u.UID
	}
	var key any
	if len(u.Key) > 0 {
		key = u.Key
	}
	res, err := t.exec(`INSERT INTO users (name, hash, admin, created, issuer, subject, uid, key, service) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		u.Name, hash, u.Admin, ns(u.Created), issuer, subject, uid, key, u.Service)
	if isUnique(err) {
		return 0, fmt.Errorf("%w: user %s", systemstore.ErrExists, u.Name)
	}
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (t *txn) SetUserHash(id int64, hash []byte) error {
	if hash == nil {
		hash = []byte{}
	}
	res, err := t.exec(`UPDATE users SET hash = ? WHERE id = ?`, hash, id)
	return mustAffect(res, err, "user %d", id)
}

func (t *txn) SetUserKey(id int64, key []byte) error {
	var k any
	if len(key) > 0 {
		k = key
	}
	res, err := t.exec(`UPDATE users SET key = ? WHERE id = ?`, k, id)
	return mustAffect(res, err, "user %d", id)
}

func (t *txn) SetUserSMB(id int64, sealed []byte) error {
	var hash any
	if len(sealed) > 0 {
		hash = sealed
	}
	res, err := t.exec(`UPDATE users SET smb = ? WHERE id = ?`, hash, id)
	return mustAffect(res, err, "user %d", id)
}

func (t *txn) SetUserUID(id, uid int64) error {
	var u any
	if uid != 0 {
		u = uid
	}
	res, err := t.exec(`UPDATE users SET uid = ? WHERE id = ?`, u, id)
	if isUnique(err) {
		return fmt.Errorf("%w: user id %d", systemstore.ErrExists, uid)
	}
	return mustAffect(res, err, "user %d", id)
}

func (t *txn) UserByUID(uid int64) (systemstore.User, error) {
	u, err := scanUser(t.row(userByUIDQuery, uid))
	return u, notFound(err, "user id %d", uid)
}

// ---- Groups -----------------------------------------------------------------------

func (t *txn) Groups() ([]systemstore.Group, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT g.id, g.name, g.gid, g.created, COALESCE(u.name, '') FROM user_groups g
		LEFT JOIN group_members m ON m.group_id = g.id LEFT JOIN users u ON u.id = m.user_id ORDER BY g.name, u.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.Group
	for rows.Next() {
		var g systemstore.Group
		var created int64
		var member string
		if err := rows.Scan(&g.ID, &g.Name, &g.GID, &created, &member); err != nil {
			return nil, err
		}
		if n := len(out); n == 0 || out[n-1].ID != g.ID {
			g.Created, g.Members = fromNS(created), []string{}
			out = append(out, g)
		}
		if member != "" {
			last := &out[len(out)-1]
			last.Members = append(last.Members, member)
		}
	}
	return out, rows.Err()
}

func (t *txn) group(where string, arg any) (systemstore.Group, error) {
	var g systemstore.Group
	var created int64
	if err := t.row(`SELECT id, name, gid, created FROM user_groups WHERE `+where, arg).Scan(&g.ID, &g.Name, &g.GID, &created); err != nil {
		return g, err
	}
	g.Created, g.Members = fromNS(created), []string{}
	rows, err := t.rows(`SELECT u.name FROM group_members m JOIN users u ON u.id = m.user_id WHERE m.group_id = ? ORDER BY u.name`, g.ID)
	if err != nil {
		return g, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return g, err
		}
		g.Members = append(g.Members, name)
	}
	return g, rows.Err()
}

func (t *txn) Group(name string) (systemstore.Group, error) {
	g, err := t.group(`name = ?`, name)
	return g, notFound(err, "group %s", name)
}

func (t *txn) GroupByGID(gid int64) (systemstore.Group, error) {
	g, err := t.group(`gid = ?`, gid)
	return g, notFound(err, "group id %d", gid)
}

func (t *txn) setMembers(groupID int64, members []string) error {
	if _, err := t.exec(`DELETE FROM group_members WHERE group_id = ?`, groupID); err != nil {
		return err
	}
	for _, m := range members {
		res, err := t.exec(`INSERT OR IGNORE INTO group_members (group_id, user_id) SELECT ?, id FROM users WHERE name = ?`, groupID, m)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var one int
			if err := t.row(`SELECT 1 FROM users WHERE name = ?`, m).Scan(&one); err != nil {
				return notFound(err, "user %s", m)
			}
		}
	}
	return nil
}

func (t *txn) CreateGroup(g systemstore.Group) (int64, error) {
	res, err := t.exec(`INSERT INTO user_groups (name, gid, created) VALUES (?, ?, ?)`, g.Name, g.GID, ns(g.Created))
	if isUnique(err) {
		return 0, fmt.Errorf("%w: group %s or group id %d", systemstore.ErrExists, g.Name, g.GID)
	}
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, t.setMembers(id, g.Members)
}

func (t *txn) SetGroupMembers(name string, members []string) error {
	var id int64
	if err := t.row(`SELECT id FROM user_groups WHERE name = ?`, name).Scan(&id); err != nil {
		return notFound(err, "group %s", name)
	}
	return t.setMembers(id, members)
}

func (t *txn) DeleteGroup(name string) error {
	res, err := t.exec(`DELETE FROM user_groups WHERE name = ?`, name)
	return mustAffect(res, err, "group %s", name)
}

func (t *txn) GroupsOf(user string) ([]systemstore.Group, error) {
	rows, err := t.rows(groupsOfQuery, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.Group
	for rows.Next() {
		var g systemstore.Group
		var created int64
		if err := rows.Scan(&g.ID, &g.Name, &g.GID, &created); err != nil {
			return nil, err
		}
		g.Created = fromNS(created)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (t *txn) SetUserAdmin(id int64, admin bool) error {
	res, err := t.exec(`UPDATE users SET admin = ? WHERE id = ?`, admin, id)
	return mustAffect(res, err, "user %d", id)
}

func (t *txn) SetUserBuckets(id int64, on bool) error {
	res, err := t.exec(`UPDATE users SET buckets = ? WHERE id = ?`, on, id)
	return mustAffect(res, err, "user %d", id)
}

func (t *txn) DeleteUser(id int64) error {
	res, err := t.exec(`DELETE FROM users WHERE id = ?`, id)
	return mustAffect(res, err, "user %d", id)
}

// ---- S3 keys ----------------------------------------------------------------------

func scanS3Key(sc scanner) (systemstore.S3Key, error) {
	var k systemstore.S3Key
	var created, used int64
	err := sc.Scan(&k.AccessKey, &k.UserID, &k.User, &k.Name, &k.Secret, &created, &used)
	k.Created, k.LastUsed = fromNS(created), fromNS(used)
	return k, err
}

func (t *txn) S3Keys(userID int64) ([]systemstore.S3Key, error) {
	q := `SELECT ` + s3KeyCols + ` FROM s3_keys k JOIN users u ON u.id = k.user_id`
	args := []any{}
	if userID != 0 {
		q += ` WHERE k.user_id = ?`
		args = append(args, userID)
	}
	rows, err := t.tx.QueryContext(t.ctx, q+` ORDER BY k.created, k.name, k.access_key`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.S3Key
	for rows.Next() {
		k, err := scanS3Key(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (t *txn) S3Key(accessKey string) (systemstore.S3Key, error) {
	k, err := scanS3Key(t.row(s3KeyQuery, accessKey))
	return k, notFound(err, "S3 key %s", accessKey)
}

func (t *txn) CreateS3Key(k systemstore.S3Key) error {
	_, err := t.exec(`INSERT INTO s3_keys (access_key, user_id, name, secret, created) VALUES (?, ?, ?, ?, ?)`,
		k.AccessKey, k.UserID, k.Name, k.Secret, ns(k.Created))
	if isUnique(err) {
		return fmt.Errorf("%w: S3 key %s", systemstore.ErrExists, k.Name)
	}
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY") {
		return fmt.Errorf("%w: user %d", systemstore.ErrNotFound, k.UserID)
	}
	return err
}

func (t *txn) TouchS3Key(accessKey string, used time.Time) error {
	res, err := t.exec(`UPDATE s3_keys SET last_used = ? WHERE access_key = ?`, ns(used), accessKey)
	return mustAffect(res, err, "S3 key %s", accessKey)
}

func (t *txn) SetS3KeySecret(accessKey string, sealed []byte) error {
	res, err := t.exec(`UPDATE s3_keys SET secret = ? WHERE access_key = ?`, sealed, accessKey)
	return mustAffect(res, err, "S3 key %s", accessKey)
}

func (t *txn) DeleteS3Key(accessKey string) error {
	res, err := t.exec(`DELETE FROM s3_keys WHERE access_key = ?`, accessKey)
	return mustAffect(res, err, "S3 key %s", accessKey)
}

// ---- Public links (ADR-0061) ------------------------------------------------------

const linkCols = `l.id, l.hash, l.code, l.user_id, u.name, COALESCE(l.share_id, 0), COALESCE(s.name, ''), l.volume, l.pool,
	l.inode, l.name, l.dir, COALESCE(l.password, x''), l.expires, l.created, l.downloads, l.used
	FROM links l JOIN users u ON u.id = l.user_id LEFT JOIN shares s ON s.id = l.share_id`

func scanLink(sc scanner) (systemstore.Link, error) {
	var l systemstore.Link
	var expires, created, used int64
	err := sc.Scan(&l.ID, &l.Hash, &l.Code, &l.UserID, &l.User, &l.ShareID, &l.Share, &l.Volume, &l.Pool,
		&l.Inode, &l.Name, &l.Dir, &l.Password, &expires, &created, &l.Downloads, &used)
	l.Expires, l.Created, l.Used = fromNS(expires), fromNS(created), fromNS(used)
	return l, err
}

func (t *txn) Links(userID int64) ([]systemstore.Link, error) {
	q := `SELECT ` + linkCols
	args := []any{}
	if userID != 0 {
		q += ` WHERE l.user_id = ?`
		args = append(args, userID)
	}
	rows, err := t.tx.QueryContext(t.ctx, q+` ORDER BY l.created, l.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.Link
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (t *txn) Link(id int64) (systemstore.Link, error) {
	l, err := scanLink(t.row(`SELECT `+linkCols+` WHERE l.id = ?`, id))
	return l, notFound(err, "link %d", id)
}

func (t *txn) LinkByHash(hash []byte) (systemstore.Link, error) {
	l, err := scanLink(t.row(`SELECT `+linkCols+` WHERE l.hash = ?`, hash))
	return l, notFound(err, "link")
}

func (t *txn) CreateLink(l systemstore.Link) (int64, error) {
	var share any
	if l.ShareID != 0 {
		share = l.ShareID
	}
	var password any
	if len(l.Password) > 0 {
		password = l.Password
	}
	res, err := t.exec(`INSERT INTO links (hash, code, user_id, share_id, volume, pool, inode, name, dir, password, expires, created)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		l.Hash, l.Code, l.UserID, share, l.Volume, l.Pool, l.Inode, l.Name, l.Dir, password, ns(l.Expires), ns(l.Created))
	if isUnique(err) {
		return 0, fmt.Errorf("%w: link", systemstore.ErrExists)
	}
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY") {
		return 0, fmt.Errorf("%w: user %d or share %d", systemstore.ErrNotFound, l.UserID, l.ShareID)
	}
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (t *txn) SetLink(id int64, password []byte, expires time.Time) error {
	var pw any
	if len(password) > 0 {
		pw = password
	}
	res, err := t.exec(`UPDATE links SET password = ?, expires = ? WHERE id = ?`, pw, ns(expires), id)
	return mustAffect(res, err, "link %d", id)
}

func (t *txn) UseLink(id int64, used time.Time, downloads int64) error {
	res, err := t.exec(`UPDATE links SET used = MAX(used, ?), downloads = downloads + ? WHERE id = ?`, ns(used), downloads, id)
	return mustAffect(res, err, "link %d", id)
}

func (t *txn) SetLinkCode(id int64, sealed []byte) error {
	res, err := t.exec(`UPDATE links SET code = ? WHERE id = ?`, sealed, id)
	return mustAffect(res, err, "link %d", id)
}

func (t *txn) DeleteLink(id int64) error {
	res, err := t.exec(`DELETE FROM links WHERE id = ?`, id)
	return mustAffect(res, err, "link %d", id)
}

// ---- Private volumes' keys (ADR-0045) --------------------------------------------

func (t *txn) VolumeKeys(volume string) ([]systemstore.VolumeKey, error) {
	q := `SELECT volume, key, holder, public, sealed, created FROM volume_keys`
	args := []any{}
	if volume != "" {
		q += ` WHERE volume = ?`
		args = append(args, volume)
	}
	rows, err := t.tx.QueryContext(t.ctx, q+` ORDER BY volume, key, holder`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.VolumeKey
	for rows.Next() {
		var k systemstore.VolumeKey
		var created int64
		if err := rows.Scan(&k.Volume, &k.Key, &k.Holder, &k.Public, &k.Sealed, &created); err != nil {
			return nil, err
		}
		k.Created = fromNS(created)
		out = append(out, k)
	}
	return out, rows.Err()
}

func (t *txn) PutVolumeKey(k systemstore.VolumeKey) error {
	if k.Volume == "" || k.Key == "" || k.Holder == "" || len(k.Public) == 0 || len(k.Sealed) == 0 {
		return fmt.Errorf("sqlitesystem: incomplete volume key %s/%s/%s", k.Volume, k.Key, k.Holder)
	}
	_, err := t.exec(`INSERT OR REPLACE INTO volume_keys (volume, key, holder, public, sealed, created) VALUES (?, ?, ?, ?, ?, ?)`,
		k.Volume, k.Key, k.Holder, k.Public, k.Sealed, ns(k.Created))
	return err
}

func (t *txn) DeleteVolumeKeys(volume, key, holder string) error {
	_, err := t.exec(`DELETE FROM volume_keys WHERE volume = ? AND (? = '' OR key = ?) AND (? = '' OR holder = ?)`,
		volume, key, key, holder, holder)
	return err
}

// ---- Sessions ---------------------------------------------------------------------

func (t *txn) CreateSession(s systemstore.Session) error {
	_, err := t.exec(`INSERT INTO sessions (token, user_id, expires, kind, authed, created, used, address, agent) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.TokenHash, s.UserID, ns(s.Expires), s.Kind, ns(s.Authed), ns(s.Created), ns(s.Used), s.Address, s.Agent)
	if isUnique(err) {
		return fmt.Errorf("%w: session", systemstore.ErrExists)
	}
	return err
}

func (t *txn) Session(tokenHash []byte) (systemstore.Session, systemstore.User, error) {
	s := systemstore.Session{TokenHash: tokenHash}
	var expires, authed, created, used int64
	u, err := scanUser(t.row(sessionQuery, tokenHash), &s.UserID, &expires, &s.Kind, &authed, &created, &used, &s.Address, &s.Agent)
	if err != nil {
		return systemstore.Session{}, systemstore.User{}, notFound(err, "session")
	}
	s.Expires, s.Authed, s.Created, s.Used = fromNS(expires), fromNS(authed), fromNS(created), fromNS(used)
	return s, u, nil
}

func (t *txn) SetSessionExpiry(tokenHash []byte, expires time.Time) error {
	res, err := t.exec(`UPDATE sessions SET expires = ? WHERE token = ?`, ns(expires), tokenHash)
	return mustAffect(res, err, "session")
}

func (t *txn) TouchSession(tokenHash []byte, used time.Time, address string) error {
	res, err := t.exec(`UPDATE sessions SET used = ?, address = ? WHERE token = ?`, ns(used), address, tokenHash)
	return mustAffect(res, err, "session")
}

func (t *txn) Sessions(userID int64) ([]systemstore.Session, error) {
	rows, err := t.rows(`SELECT token, expires, kind, authed, created, used, address, agent FROM sessions WHERE user_id = ?
		ORDER BY used DESC, created DESC, token`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.Session
	for rows.Next() {
		s := systemstore.Session{UserID: userID}
		var expires, authed, created, used int64
		if err := rows.Scan(&s.TokenHash, &expires, &s.Kind, &authed, &created, &used, &s.Address, &s.Agent); err != nil {
			return nil, err
		}
		s.Expires, s.Authed, s.Created, s.Used = fromNS(expires), fromNS(authed), fromNS(created), fromNS(used)
		out = append(out, s)
	}
	return out, rows.Err()
}

func (t *txn) DeleteSession(tokenHash []byte) error {
	_, err := t.exec(`DELETE FROM sessions WHERE token = ?`, tokenHash)
	return err
}

func (t *txn) DeleteSessions(f systemstore.SessionFilter) error {
	var where []string
	var args []any
	if f.UserID != 0 {
		where, args = append(where, "user_id = ?"), append(args, f.UserID)
	}
	if f.Kind != "" {
		where, args = append(where, "kind = ?"), append(args, f.Kind)
	}
	if !f.ExpiredBefore.IsZero() {
		where, args = append(where, "expires < ?"), append(args, ns(f.ExpiredBefore))
	}
	if len(where) == 0 {
		return errors.New("systemstore: refusing to delete every session")
	}
	_, err := t.exec(`DELETE FROM sessions WHERE `+strings.Join(where, " AND "), args...)
	return err
}

// ---- Sign-in places ---------------------------------------------------------------

func (t *txn) KnowsPlace(userID int64, places []string, since time.Time) (bool, error) {
	if len(places) == 0 {
		return false, nil
	}
	args := []any{userID, ns(since)}
	for _, p := range places {
		args = append(args, p)
	}
	var n int
	err := t.row(`SELECT COUNT(*) FROM sign_in_places WHERE user_id = ? AND last >= ? AND place IN (?`+strings.Repeat(", ?", len(places)-1)+`)`,
		args...).Scan(&n)
	return n > 0, err
}

func (t *txn) AddPlaces(userID int64, places []string, at, forget time.Time) error {
	for _, p := range places {
		if _, err := t.exec(`INSERT INTO sign_in_places (user_id, place, last) VALUES (?, ?, ?)
			ON CONFLICT (user_id, place) DO UPDATE SET last = MAX(last, excluded.last)`, userID, p, ns(at)); err != nil {
			return err
		}
	}
	_, err := t.exec(`DELETE FROM sign_in_places WHERE user_id = ? AND last < ?`, userID, ns(forget))
	return err
}

// ---- A second sign-in step and app passwords (ADR-0058) ---------------------------

func (t *txn) SetUserSecond(id int64, sealed []byte) error {
	var s any
	if len(sealed) > 0 {
		s = sealed
	}
	res, err := t.exec(`UPDATE users SET second = ?, second_step = 0 WHERE id = ?`, s, id)
	return mustAffect(res, err, "user %d", id)
}

func (t *txn) UseSecondStep(id, step int64) (bool, error) {
	res, err := t.exec(`UPDATE users SET second_step = ? WHERE id = ? AND second_step < ?`, step, id, step)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (t *txn) SetRecoveryCodes(userID int64, hashes [][]byte) error {
	if _, err := t.exec(`DELETE FROM recovery_codes WHERE user_id = ?`, userID); err != nil {
		return err
	}
	for _, h := range hashes {
		if _, err := t.exec(`INSERT INTO recovery_codes (user_id, hash) VALUES (?, ?)`, userID, h); err != nil {
			return err
		}
	}
	return nil
}

func (t *txn) UseRecoveryCode(userID int64, hash []byte, at time.Time) (bool, error) {
	res, err := t.exec(`UPDATE recovery_codes SET used = ? WHERE user_id = ? AND hash = ? AND used = 0`, max(ns(at), 1), userID, hash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (t *txn) RecoveryCodesLeft(userID int64) (int, error) {
	var n int
	err := t.row(`SELECT COUNT(*) FROM recovery_codes WHERE user_id = ? AND used = 0`, userID).Scan(&n)
	return n, err
}

const appPasswordCols = `id, user_id, name, hash, created, used, address`

func scanAppPassword(sc scanner) (systemstore.AppPassword, error) {
	var p systemstore.AppPassword
	var created, used int64
	err := sc.Scan(&p.ID, &p.UserID, &p.Name, &p.Hash, &created, &used, &p.Address)
	p.Created, p.Used = fromNS(created), fromNS(used)
	return p, err
}

func (t *txn) CreateAppPassword(p systemstore.AppPassword) (int64, error) {
	res, err := t.exec(`INSERT INTO app_passwords (user_id, name, hash, created) VALUES (?, ?, ?, ?)`, p.UserID, p.Name, p.Hash, ns(p.Created))
	if isUnique(err) {
		return 0, fmt.Errorf("%w: app password", systemstore.ErrExists)
	}
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (t *txn) AppPasswords(userID int64) ([]systemstore.AppPassword, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT `+appPasswordCols+` FROM app_passwords WHERE user_id = ? ORDER BY created DESC, id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.AppPassword
	for rows.Next() {
		p, err := scanAppPassword(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (t *txn) AppPasswordByHash(userID int64, hash []byte) (systemstore.AppPassword, error) {
	p, err := scanAppPassword(t.row(`SELECT `+appPasswordCols+` FROM app_passwords WHERE user_id = ? AND hash = ?`, userID, hash))
	return p, notFound(err, "app password")
}

func (t *txn) TouchAppPassword(id int64, used time.Time, address string) error {
	res, err := t.exec(`UPDATE app_passwords SET used = ?, address = ? WHERE id = ?`, ns(used), address, id)
	return mustAffect(res, err, "app password %d", id)
}

func (t *txn) DeleteAppPassword(userID, id int64) error {
	res, err := t.exec(`DELETE FROM app_passwords WHERE user_id = ? AND id = ?`, userID, id)
	return mustAffect(res, err, "app password %d", id)
}

// ---- Accounts ---------------------------------------------------------------------

const accountCols = `name, provider, domain, settings, quota, in_pool, draining, created, total, used, checked, error,
	daily_upload, daily_download, auto_rebalance`

func scanAccount(sc scanner) (systemstore.Account, error) {
	var a systemstore.Account
	var created, checked int64
	err := sc.Scan(&a.Name, &a.Provider, &a.Domain, &a.Settings, &a.Quota, &a.InPool, &a.Draining, &created, &a.Total, &a.Used, &checked, &a.Error,
		&a.DailyUpload, &a.DailyDownload, &a.AutoRebalance)
	a.Created, a.Checked = fromNS(created), fromNS(checked)
	return a, err
}

func (t *txn) Accounts(f systemstore.AccountFilter) ([]systemstore.Account, error) {
	var where []string
	var args []any
	if f.InPool {
		where = append(where, "in_pool = 1")
	}
	if f.NotDraining {
		where = append(where, "draining = 0")
	}
	if f.Except != "" {
		where, args = append(where, "name <> ?"), append(args, f.Except)
	}
	q := `SELECT ` + accountCols + ` FROM accounts`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	rows, err := t.tx.QueryContext(t.ctx, q+` ORDER BY name`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (t *txn) Account(name string) (systemstore.Account, error) {
	a, err := scanAccount(t.row(`SELECT `+accountCols+` FROM accounts WHERE name = ?`, name))
	return a, notFound(err, "account %s", name)
}

func (t *txn) AccountNamedOrAt(name, domain string) (systemstore.Account, error) {
	a, err := scanAccount(t.row(`SELECT `+accountCols+` FROM accounts WHERE name = ? OR domain = ? ORDER BY name = ? DESC LIMIT 1`, name, domain, name))
	return a, notFound(err, "account %s", name)
}

func (t *txn) CreateAccount(a systemstore.Account) error {
	_, err := t.exec(`INSERT INTO accounts (`+accountCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.Name, a.Provider, a.Domain, a.Settings, a.Quota, a.InPool, a.Draining, ns(a.Created), a.Total, a.Used, ns(a.Checked), a.Error,
		a.DailyUpload, a.DailyDownload, a.AutoRebalance)
	if isUnique(err) {
		return fmt.Errorf("%w: account %s", systemstore.ErrExists, a.Name)
	}
	return err
}

func (t *txn) RecordAccountUsage(name string, checked time.Time, total, used int64) error {
	res, err := t.exec(`UPDATE accounts SET checked = ?, error = '', total = ?, used = ? WHERE name = ?`, ns(checked), total, used, name)
	return mustAffect(res, err, "account %s", name)
}

func (t *txn) RecordAccountError(name string, checked time.Time, msg string) error {
	res, err := t.exec(`UPDATE accounts SET checked = ?, error = ? WHERE name = ?`, ns(checked), msg, name)
	return mustAffect(res, err, "account %s", name)
}

func (t *txn) SetAccountQuota(name string, quota int64) error {
	res, err := t.exec(`UPDATE accounts SET quota = ? WHERE name = ?`, quota, name)
	return mustAffect(res, err, "account %s", name)
}

func (t *txn) SetAccountSettings(name string, settings []byte) error {
	res, err := t.exec(`UPDATE accounts SET settings = ? WHERE name = ?`, settings, name)
	return mustAffect(res, err, "account %s", name)
}

func (t *txn) SetAccountPool(name string, inPool, draining bool) error {
	res, err := t.exec(`UPDATE accounts SET in_pool = ?, draining = ? WHERE name = ?`, inPool, draining, name)
	return mustAffect(res, err, "account %s", name)
}

func (t *txn) SetAccountDailyLimits(name string, upload, download int64) error {
	res, err := t.exec(`UPDATE accounts SET daily_upload = ?, daily_download = ? WHERE name = ?`, upload, download, name)
	return mustAffect(res, err, "account %s", name)
}

func (t *txn) SetAccountAutoRebalance(name string, on bool) error {
	res, err := t.exec(`UPDATE accounts SET auto_rebalance = ? WHERE name = ?`, on, name)
	return mustAffect(res, err, "account %s", name)
}

func (t *txn) DeleteAccount(name string) error {
	res, err := t.exec(`DELETE FROM accounts WHERE name = ?`, name)
	if err := mustAffect(res, err, "account %s", name); err != nil {
		return err
	}
	_, err = t.exec(`DELETE FROM account_traffic WHERE account = ?`, name)
	return err
}

// ---- Traffic ----------------------------------------------------------------------

const trafficCols = `bytes_up, bytes_down, upkeep_up, upkeep_down, data_up, data_up_ns, data_down, data_down_ns, requests, errors, throttled`

func trafficArgs(tr systemstore.Traffic) []any {
	return []any{tr.BytesUp, tr.BytesDown, tr.UpkeepUp, tr.UpkeepDown, tr.DataUp, tr.DataUpNs, tr.DataDown, tr.DataDownNs,
		tr.Requests, tr.Errors, tr.Throttled}
}

func trafficDest(tr *systemstore.Traffic) []any {
	return []any{&tr.BytesUp, &tr.BytesDown, &tr.UpkeepUp, &tr.UpkeepDown, &tr.DataUp, &tr.DataUpNs, &tr.DataDown, &tr.DataDownNs,
		&tr.Requests, &tr.Errors, &tr.Throttled}
}

func (t *txn) AddTraffic(account, day string, tr systemstore.Traffic) error {
	var set []string
	for _, c := range strings.Split(trafficCols, ", ") {
		set = append(set, c+" = "+c+" + excluded."+c)
	}
	_, err := t.exec(`INSERT INTO account_traffic (account, day, `+trafficCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (account, day) DO UPDATE SET `+strings.Join(set, ", "),
		append([]any{account, day}, trafficArgs(tr)...)...)
	return err
}

func (t *txn) TrafficOf(account, first, last string) ([]systemstore.TrafficDay, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT day, `+trafficCols+` FROM account_traffic
		WHERE account = ? AND day >= ? AND day <= ? ORDER BY day`, account, first, last)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.TrafficDay
	for rows.Next() {
		var d systemstore.TrafficDay
		if err := rows.Scan(append([]any{&d.Day}, trafficDest(&d.Traffic)...)...); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (t *txn) TrafficOn(day string) (map[string]systemstore.Traffic, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT account, `+trafficCols+` FROM account_traffic WHERE day = ?`, day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]systemstore.Traffic{}
	for rows.Next() {
		var account string
		var tr systemstore.Traffic
		if err := rows.Scan(append([]any{&account}, trafficDest(&tr)...)...); err != nil {
			return nil, err
		}
		out[account] = tr
	}
	return out, rows.Err()
}

// ---- Pool -------------------------------------------------------------------------

func (t *txn) Pool() (systemstore.Pool, bool, error) {
	var p systemstore.Pool
	var created int64
	err := t.row(`SELECT name, pool_id, created FROM pool WHERE id = 1`).Scan(&p.Name, &p.PoolID, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, nil
	}
	p.Created = fromNS(created)
	return p, err == nil, err
}

func (t *txn) CreatePool(p systemstore.Pool) error {
	_, err := t.exec(`INSERT INTO pool (id, name, pool_id, created) VALUES (1, ?, ?, ?)`, p.Name, p.PoolID, ns(p.Created))
	if err != nil && strings.Contains(err.Error(), "constraint failed") {
		return fmt.Errorf("%w: a pool", systemstore.ErrExists)
	}
	return err
}

func (t *txn) RenamePool(name string) error {
	res, err := t.exec(`UPDATE pool SET name = ? WHERE id = 1`, name)
	return mustAffect(res, err, "pool")
}

func (t *txn) DeletePool() error {
	_, err := t.exec(`DELETE FROM pool`)
	return err
}

// ---- Shares -----------------------------------------------------------------------

func (t *txn) Shares() ([]systemstore.Share, error) {
	rows, err := t.tx.QueryContext(t.ctx, `SELECT s.id, s.name, s.volume, s.path, s.created, s.smb_no_caching, s.nfs_wait, s.links,
		COALESCE(u.name, ''), s.tags, s.cors, s.versioning, s.object_lock, s.lifecycle, s.policy FROM shares s LEFT JOIN users u ON u.id = s.maker_id ORDER BY s.name`)
	if err != nil {
		return nil, err
	}
	var out []systemstore.Share
	for rows.Next() {
		var sh systemstore.Share
		var created int64
		if err := rows.Scan(&sh.ID, &sh.Name, &sh.Volume, &sh.Path, &created, &sh.SMBNoCaching, &sh.NFSWait, &sh.Links,
			&sh.Maker, &sh.Tags, &sh.CORS, &sh.Versioning, &sh.ObjectLock, &sh.Lifecycle, &sh.Policy); err != nil {
			rows.Close()
			return nil, err
		}
		sh.Created = fromNS(created)
		sh.Access, sh.NFS = []systemstore.Access{}, []systemstore.NFSAccess{}
		out = append(out, sh)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		acc, err := t.tx.QueryContext(t.ctx, `SELECT u.name, a.writable FROM share_access a JOIN users u ON u.id = a.user_id WHERE a.share_id = ? ORDER BY u.name`, out[i].ID)
		if err != nil {
			return nil, err
		}
		for acc.Next() {
			var a systemstore.Access
			if err := acc.Scan(&a.User, &a.Writable); err != nil {
				acc.Close()
				return nil, err
			}
			out[i].Access = append(out[i].Access, a)
		}
		acc.Close()
		if err := acc.Err(); err != nil {
			return nil, err
		}
		nfs, err := t.tx.QueryContext(t.ctx, `SELECT n.network, n.writable, COALESCE(u.name, '') FROM share_nfs n LEFT JOIN users u ON u.id = n.user_id
			WHERE n.share_id = ? ORDER BY n.network`, out[i].ID)
		if err != nil {
			return nil, err
		}
		for nfs.Next() {
			var n systemstore.NFSAccess
			if err := nfs.Scan(&n.Network, &n.Writable, &n.User); err != nil {
				nfs.Close()
				return nil, err
			}
			out[i].NFS = append(out[i].NFS, n)
		}
		nfs.Close()
		if err := nfs.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (t *txn) setNFS(shareID int64, nfs []systemstore.NFSAccess) error {
	if _, err := t.exec(`DELETE FROM share_nfs WHERE share_id = ?`, shareID); err != nil {
		return err
	}
	for _, n := range nfs {
		var user any
		if n.User != "" {
			var id int64
			if err := t.row(`SELECT id FROM users WHERE name = ?`, n.User).Scan(&id); err != nil {
				return notFound(err, "user %s", n.User)
			}
			user = id
		}
		if _, err := t.exec(`INSERT INTO share_nfs (share_id, network, writable, user_id) VALUES (?, ?, ?, ?)`, shareID, n.Network, n.Writable, user); err != nil {
			if isUnique(err) {
				return fmt.Errorf("%w: network %s is listed twice", systemstore.ErrExists, n.Network)
			}
			return err
		}
	}
	return nil
}

func (t *txn) setAccess(shareID int64, access []systemstore.Access) error {
	if _, err := t.exec(`DELETE FROM share_access WHERE share_id = ?`, shareID); err != nil {
		return err
	}
	for _, a := range access {
		res, err := t.exec(`INSERT INTO share_access (share_id, user_id, writable) SELECT ?, id, ? FROM users WHERE name = ?`,
			shareID, a.Writable, a.User)
		if err := mustAffect(res, err, "user %s", a.User); err != nil {
			return err
		}
	}
	return nil
}

func (t *txn) CreateShare(sh systemstore.Share) (int64, error) {
	var maker any
	if sh.Maker != "" {
		var id int64
		if err := t.row(`SELECT id FROM users WHERE name = ?`, sh.Maker).Scan(&id); err != nil {
			return 0, notFound(err, "user %s", sh.Maker)
		}
		maker = id
	}
	res, err := t.exec(`INSERT INTO shares (name, volume, path, created, smb_no_caching, nfs_wait, links, maker_id, tags, cors, versioning, object_lock, lifecycle, policy)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sh.Name, sh.Volume, sh.Path, ns(sh.Created), sh.SMBNoCaching, sh.NFSWait, sh.Links, maker, blobOrNull(sh.Tags), blobOrNull(sh.CORS), sh.Versioning,
		blobOrNull(sh.ObjectLock), blobOrNull(sh.Lifecycle), blobOrNull(sh.Policy))
	if isUnique(err) {
		return 0, fmt.Errorf("%w: share %s", systemstore.ErrExists, sh.Name)
	}
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	if err := t.setAccess(id, sh.Access); err != nil {
		return 0, err
	}
	return id, t.setNFS(id, sh.NFS)
}

func (t *txn) UpdateShare(sh systemstore.Share) error {
	var id int64
	if err := t.row(`SELECT id FROM shares WHERE name = ?`, sh.Name).Scan(&id); err != nil {
		return notFound(err, "share %s", sh.Name)
	}
	if _, err := t.exec(`UPDATE shares SET volume = ?, path = ?, smb_no_caching = ?, nfs_wait = ?, links = ? WHERE id = ?`,
		sh.Volume, sh.Path, sh.SMBNoCaching, sh.NFSWait, sh.Links, id); err != nil {
		return err
	}
	if err := t.setAccess(id, sh.Access); err != nil {
		return err
	}
	return t.setNFS(id, sh.NFS)
}

func (t *txn) SetShareTags(name string, tags []byte) error {
	res, err := t.exec(`UPDATE shares SET tags = ? WHERE name = ?`, blobOrNull(tags), name)
	return mustAffect(res, err, "share %s", name)
}

func (t *txn) SetShareCORS(name string, cors []byte) error {
	res, err := t.exec(`UPDATE shares SET cors = ? WHERE name = ?`, blobOrNull(cors), name)
	return mustAffect(res, err, "share %s", name)
}

func (t *txn) SetShareVersioning(name, status string) error {
	res, err := t.exec(`UPDATE shares SET versioning = ? WHERE name = ?`, status, name)
	return mustAffect(res, err, "share %s", name)
}

func (t *txn) SetShareObjectLock(name string, config []byte) error {
	res, err := t.exec(`UPDATE shares SET object_lock = ? WHERE name = ?`, blobOrNull(config), name)
	return mustAffect(res, err, "share %s", name)
}

func (t *txn) SetShareLifecycle(name string, rules []byte) error {
	res, err := t.exec(`UPDATE shares SET lifecycle = ? WHERE name = ?`, blobOrNull(rules), name)
	return mustAffect(res, err, "share %s", name)
}

func (t *txn) SetSharePolicy(name string, policy []byte) error {
	res, err := t.exec(`UPDATE shares SET policy = ? WHERE name = ?`, blobOrNull(policy), name)
	return mustAffect(res, err, "share %s", name)
}

// blobOrNull stores an empty value as NULL, so it reads back as nil.
func blobOrNull(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func (t *txn) DeleteShare(name string) error {
	res, err := t.exec(`DELETE FROM shares WHERE name = ?`, name)
	return mustAffect(res, err, "share %s", name)
}

func (t *txn) CountSharesOn(volume string) (int, error) {
	var n int
	err := t.row(`SELECT COUNT(*) FROM shares WHERE volume = ?`, volume).Scan(&n)
	return n, err
}

func (t *txn) Disks() ([]systemstore.Disk, error) {
	rows, err := t.rows(`SELECT id, name, volume, uuid, size, created FROM disks ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []systemstore.Disk
	byID := map[int64]int{}
	for rows.Next() {
		var d systemstore.Disk
		var created int64
		if err := rows.Scan(&d.ID, &d.Name, &d.Volume, &d.UUID, &d.Size, &created); err != nil {
			rows.Close()
			return nil, err
		}
		d.Created = fromNS(created)
		d.Machines = []systemstore.DiskMachine{}
		byID[d.ID] = len(out)
		out = append(out, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	ms, err := t.rows(`SELECT disk_id, host, network FROM disk_machines ORDER BY disk_id, host, network`)
	if err != nil {
		return nil, err
	}
	defer ms.Close()
	for ms.Next() {
		var id int64
		var m systemstore.DiskMachine
		if err := ms.Scan(&id, &m.Host, &m.Network); err != nil {
			return nil, err
		}
		if i, ok := byID[id]; ok {
			out[i].Machines = append(out[i].Machines, m)
		}
	}
	return out, ms.Err()
}

func (t *txn) setMachines(diskID int64, ms []systemstore.DiskMachine) error {
	if _, err := t.exec(`DELETE FROM disk_machines WHERE disk_id = ?`, diskID); err != nil {
		return err
	}
	for _, m := range ms {
		if _, err := t.exec(`INSERT INTO disk_machines (disk_id, host, network) VALUES (?, ?, ?)`, diskID, m.Host, m.Network); err != nil {
			if isUnique(err) {
				return fmt.Errorf("%w: machine %s at %s is listed twice", systemstore.ErrExists, m.Host, m.Network)
			}
			return err
		}
	}
	return nil
}

func (t *txn) CreateDisk(d systemstore.Disk) (int64, error) {
	res, err := t.exec(`INSERT INTO disks (name, volume, uuid, size, created) VALUES (?, ?, ?, ?, ?)`,
		d.Name, d.Volume, d.UUID, d.Size, ns(d.Created))
	if isUnique(err) {
		return 0, fmt.Errorf("%w: disk %s", systemstore.ErrExists, d.Name)
	}
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, t.setMachines(id, d.Machines)
}

func (t *txn) UpdateDisk(d systemstore.Disk) error {
	var id int64
	if err := t.row(`SELECT id FROM disks WHERE name = ?`, d.Name).Scan(&id); err != nil {
		return notFound(err, "disk %s", d.Name)
	}
	if _, err := t.exec(`UPDATE disks SET volume = ? WHERE id = ?`, d.Volume, id); err != nil {
		return err
	}
	return t.setMachines(id, d.Machines)
}

func (t *txn) DeleteDisk(name string) error {
	res, err := t.exec(`DELETE FROM disks WHERE name = ?`, name)
	return mustAffect(res, err, "disk %s", name)
}

func (t *txn) CountDisksOn(volume string) (int, error) {
	var n int
	err := t.row(`SELECT COUNT(*) FROM disks WHERE volume = ?`, volume).Scan(&n)
	return n, err
}

func (t *txn) GrantsFor(user string) ([]systemstore.Grant, error) {
	rows, err := t.rows(grantsQuery, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.Grant
	for rows.Next() {
		var g systemstore.Grant
		var created int64
		if err := rows.Scan(&g.ID, &g.Share, &g.Volume, &g.Path, &g.Writable, &created, &g.Links, &g.Versioning, &g.ObjectLock); err != nil {
			return nil, err
		}
		g.Created = fromNS(created)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (t *txn) NFSGrants() ([]systemstore.NFSGrant, error) {
	rows, err := t.rows(nfsGrantsQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.NFSGrant
	for rows.Next() {
		var g systemstore.NFSGrant
		if err := rows.Scan(&g.ID, &g.Share, &g.Volume, &g.Path, &g.Network, &g.Writable, &g.User, &g.Wait); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ---- Short-lived states -------------------------------------------------------------

func (t *txn) PutOAuthState(st systemstore.OAuthState, now time.Time) error {
	if _, err := t.exec(`DELETE FROM oauth_states WHERE expires < ?`, ns(now)); err != nil {
		return err
	}
	provider := st.Provider
	if provider == "" {
		provider = "gdrive"
	}
	_, err := t.exec(`INSERT INTO oauth_states (state, user_id, name, quota, expires, again, provider) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		st.State, st.UserID, st.Name, st.Quota, ns(st.Expires), st.Again, provider)
	return err
}

func (t *txn) TakeOAuthState(state string) (systemstore.OAuthState, error) {
	st := systemstore.OAuthState{State: state}
	var expires int64
	err := t.row(`SELECT o.user_id, COALESCE(u.name, ''), o.name, o.quota, o.expires, o.again, o.provider FROM oauth_states o LEFT JOIN users u ON u.id = o.user_id WHERE o.state = ?`,
		state).Scan(&st.UserID, &st.Owner, &st.Name, &st.Quota, &expires, &st.Again, &st.Provider)
	if err != nil {
		return systemstore.OAuthState{}, notFound(err, "sign-in state")
	}
	st.Expires = fromNS(expires)
	_, err = t.exec(`DELETE FROM oauth_states WHERE state = ?`, state)
	return st, err
}

func (t *txn) PutSSOState(st systemstore.SSOState, now time.Time) error {
	if _, err := t.exec(`DELETE FROM sso_states WHERE expires < ?`, ns(now)); err != nil {
		return err
	}
	_, err := t.exec(`INSERT INTO sso_states (state, nonce, verifier, reauth, return_to, created, expires) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		st.State, st.Nonce, st.Verifier, st.Reauth, st.ReturnTo, ns(st.Created), ns(st.Expires))
	return err
}

func (t *txn) TakeSSOState(state string) (systemstore.SSOState, error) {
	st := systemstore.SSOState{State: state}
	var created, expires int64
	err := t.row(`DELETE FROM sso_states WHERE state = ? RETURNING nonce, verifier, reauth, return_to, created, expires`, state).
		Scan(&st.Nonce, &st.Verifier, &st.Reauth, &st.ReturnTo, &created, &expires)
	if err != nil {
		return systemstore.SSOState{}, notFound(err, "sign-in state")
	}
	st.Created, st.Expires = fromNS(created), fromNS(expires)
	return st, nil
}

func (t *txn) PutLoginLink(l systemstore.LoginLink, now time.Time) error {
	if _, err := t.exec(`DELETE FROM login_links WHERE expires < ?`, ns(now)); err != nil {
		return err
	}
	_, err := t.exec(`INSERT INTO login_links (token, user_id, expires) VALUES (?, ?, ?)`, l.TokenHash, l.UserID, ns(l.Expires))
	return err
}

func (t *txn) TakeLoginLink(tokenHash []byte) (systemstore.LoginLink, error) {
	l := systemstore.LoginLink{TokenHash: tokenHash}
	var expires int64
	err := t.row(`DELETE FROM login_links WHERE token = ? RETURNING user_id, expires`, tokenHash).Scan(&l.UserID, &expires)
	if err != nil {
		return systemstore.LoginLink{}, notFound(err, "login link")
	}
	l.Expires = fromNS(expires)
	return l, nil
}

// ---- The audit log ----------------------------------------------------------------

const auditCols = `id, time, by_name, address, protocol, agent, area, action, text, about, changes`

func (t *txn) AddAudit(e systemstore.AuditEntry) (int64, error) {
	res, err := t.exec(`INSERT INTO audit (time, by_name, address, protocol, agent, area, action, text, about, changes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ns(e.Time), e.By, e.Address, e.Protocol, e.Agent, e.Area, e.Action, e.Text, e.About, e.Changes)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (t *txn) Audit(f systemstore.AuditFilter) ([]systemstore.AuditEntry, error) {
	var where []string
	var args []any
	add := func(cond string, a ...any) { where, args = append(where, cond), append(args, a...) }
	if f.By != "" {
		add(`by_name = ?`, f.By)
	}
	if f.Area != "" {
		add(`area = ?`, f.Area)
	}
	if f.Mine != "" {
		add(`(by_name = ? OR about = ?)`, f.Mine, f.Mine)
	}
	if f.Search != "" {
		add(`instr(lower(text || char(10) || by_name || char(10) || about || char(10) || address || char(10) || changes), lower(?)) > 0`, f.Search)
	}
	if !f.Since.IsZero() {
		add(`time >= ?`, ns(f.Since))
	}
	if !f.Until.IsZero() {
		add(`time < ?`, ns(f.Until))
	}
	if f.Before > 0 {
		add(`id < ?`, f.Before)
	}
	q := `SELECT ` + auditCols + ` FROM audit`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, ` AND `)
	}
	q += ` ORDER BY id DESC`
	if f.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := t.rows(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []systemstore.AuditEntry
	for rows.Next() {
		var e systemstore.AuditEntry
		var at int64
		if err := rows.Scan(&e.ID, &at, &e.By, &e.Address, &e.Protocol, &e.Agent, &e.Area, &e.Action, &e.Text, &e.About, &e.Changes); err != nil {
			return nil, err
		}
		e.Time = fromNS(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (t *txn) DeleteAuditBefore(before time.Time) (int64, error) {
	res, err := t.exec(`DELETE FROM audit WHERE time < ?`, ns(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
