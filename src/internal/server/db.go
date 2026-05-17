package server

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
}
