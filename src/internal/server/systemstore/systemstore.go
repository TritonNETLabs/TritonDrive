// Package systemstore is the control plane's record store: users, sessions,
// cloud accounts, the pool record, shares and their access lists, settings,
// and short-lived sign-in states (ADR-0016).
//
// It is an interface with drivers chosen by name. SQLite (package
// sqlitesystem) is built in and the default; another database is a new
// driver that passes the conformance suite in package systemtest.
//
// Work is done in units: View runs a function in a read transaction (a
// consistent snapshot; views run in parallel with each other and with
// updates), Update in a write transaction (all or nothing; updates are
// serialised). The rules -- the last administrator, who may sign in --
// stay in package server; the store only keeps records.
package systemstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/dbdriver"
)

// Errors, wrapped with detail.
var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
)

// User is a person who signs in.
type User struct {
	ID      int64
	Name    string
	Hash    []byte // password hash; empty when the user has none
	Admin   bool
	Created time.Time
	// Issuer and Subject link the user to an identity provider; empty when
	// not linked.
	Issuer, Subject string
	// SMB is the sealed NT hash of the user's SMB password; empty when they
	// have none.
	SMB []byte
	// UID is the user's numeric id: the owner of the files they make, in
	// ACL entries, and the Unix user Samba acts as for them (ADR-0026).
	// Never given to anyone else; 0 until one is given.
	UID int64
	// Key is the user's key pair for private volumes, as the server
	// encodes it: its public half, and how their password makes the private
	// half (ADR-0045). Empty until they have a password.
	Key []byte
	// Service marks a service account (ADR-0046): no password, and no
	// sign-in anywhere; its token opens the private volumes it holds.
	Service bool
	// Second is the sealed secret of the user's authenticator app: their
	// second sign-in step (ADR-0058). Empty when they have none.
	Second []byte
	// SecondStep is the time step of the last code taken, so a code works
	// once.
	SecondStep int64
	// Buckets lets the user make buckets over S3 (ADR-0072).
	Buckets bool
}

// AppPassword is a password a user made for one app or device (ADR-0058).
// WebDAV and SFTP take it as theirs. Only its hash is kept.
type AppPassword struct {
	ID      int64
	UserID  int64
	Name    string
	Hash    []byte
	Created time.Time
	Used    time.Time // zero if never used
	Address string    // where it was last used from
}

// VolumeKey is a private volume's key sealed for one holder (ADR-0045).
type VolumeKey struct {
	Volume string
	// Key names the volume's key; a volume changing keys has copies of
	// both.
	Key string
	// Holder is who may open it: "user:" and a user's name, or "slot:" and
	// one of this node's recovery key or passphrase slots.
	Holder string
	// Public is the holder's public key it is sealed for.
	Public  []byte
	Sealed  []byte
	Created time.Time
}

// Group is a set of users that ACL entries can name (ADR-0026).
type Group struct {
	ID   int64
	Name string
	// GID is the group's numeric id, in ACL entries and as the Unix group
	// Samba sees; never given to another group.
	GID     int64
	Members []string // user names, sorted; nil from GroupsOf
	Created time.Time
}

// Session is a signed-in browser.
type Session struct {
	TokenHash []byte
	UserID    int64
	Expires   time.Time
	Kind      string    // how it was made: password, sso, link
	Authed    time.Time // when the person last proved who they are; zero if unknown
	// Created and Used are when it was made and last used, Address where
	// from last, and Agent the browser's User-Agent (ADR-0057). Sessions
	// from before have zero times and empty strings.
	Created, Used time.Time
	Address       string
	Agent         string
}

// SessionFilter selects sessions; every set field must match.
type SessionFilter struct {
	UserID        int64
	Kind          string
	ExpiredBefore time.Time
}

// Account is a registered cloud storage account.
type Account struct {
	Name, Provider, Domain string
	Settings               []byte // sealed by the caller
	Quota                  int64
	InPool, Draining       bool
	Created                time.Time
	Total, Used            int64
	Checked                time.Time // zero if never checked
	Error                  string
	// DailyUpload and DailyDownload are the provider's daily transfer
	// limits (0 = none); AutoRebalance lets automatic rebalancing move
	// data to and from the account (ADR-0037).
	DailyUpload, DailyDownload int64
	AutoRebalance              bool
}

// Traffic is one account's traffic on one UTC day (ADR-0037).
type Traffic struct {
	BytesUp, BytesDown          int64
	UpkeepUp, UpkeepDown        int64 // the part TritonDrive moved on its own
	DataUp, DataUpNs            int64 // data requests and their time, for speed
	DataDown, DataDownNs        int64
	Requests, Errors, Throttled int64
}

// TrafficDay is an account's Traffic on Day, a UTC date (YYYY-MM-DD).
type TrafficDay struct {
	Day string
	Traffic
}

// AccountFilter selects accounts; the zero value selects all.
type AccountFilter struct {
	InPool      bool   // only pool members
	NotDraining bool   // only accounts not being drained
	Except      string // leave out this account
}

// Pool is the record of the node's storage pool.
type Pool struct {
	Name, PoolID string
	Created      time.Time
}

// Share exposes a folder of a volume.
type Share struct {
	ID                 int64
	Name, Volume, Path string
	Created            time.Time
	Access             []Access    // by user name
	NFS                []NFSAccess // by network
	// SMBNoCaching keeps SMB clients from caching the share's files, for
	// files edited over other protocols too (ADR-0028).
	SMBNoCaching bool
	// NFSWait has NFS clients wait while the share's volume is locked,
	// rather than be refused (ADR-0046).
	NFSWait bool
	// Links lets the share's users make public links in it (ADR-0061).
	Links bool
	// Maker is the user who made the share as an S3 bucket, if anyone did
	// (ADR-0072); "" for one made by an administrator, or whose maker is
	// gone.
	Maker string
	// Tags are the bucket's tags, encoded by the caller; CORS its CORS
	// rules as S3 clients sent them. Nil when it has none (ADR-0072).
	Tags, CORS []byte
	// Versioning is the bucket's versioning (ADR-0073): "Enabled",
	// "Suspended", or "" if it was never turned on.
	Versioning string
	// ObjectLock is the bucket's Object Lock configuration, encoded by the
	// caller; nil if it was never turned on (ADR-0074).
	ObjectLock []byte
	// Lifecycle is the bucket's lifecycle rules, encoded by the caller; nil
	// if it has none (ADR-0075).
	Lifecycle []byte
	// Policy is the bucket's policy, with who set it, encoded by the
	// caller; nil if it has none (ADR-0076).
	Policy []byte
}

// Access is one user's access to a share.
type Access struct {
	User     string
	Writable bool
}

// NFSAccess lets NFS clients in a network use a share. NFS has no user
// sign-in, so access is by client address, and the clients act as one
// user, whatever user ids they send (ADR-0026).
type NFSAccess struct {
	Network  string // a CIDR prefix, such as 192.168.1.0/24
	Writable bool
	// User is who the clients act as: the owner of what they make, and
	// whom ACLs are checked for; "" for nobody, whom only entries for
	// everyone let in.
	User string
}

// Disk is a disk served over NVMe/TCP (ADR-0056): a fixed number of bytes
// kept in a volume, which a machine uses as a disk of its own.
type Disk struct {
	ID           int64
	Name, Volume string
	// UUID names the disk's pieces in its volume and is part of its NQN:
	// 32 lower-case hex digits with dashes.
	UUID     string
	Size     int64 // in bytes, a whole number of 4096-byte sectors
	Created  time.Time
	Machines []DiskMachine // by host, then network
}

// DiskMachine lets machines use a disk: those with the host NQN, at an
// address in the network. NVMe/TCP has no sign-in, so this is all that
// keeps other machines out.
type DiskMachine struct {
	Host    string // the machine's host NQN; "" for any
	Network string // a CIDR prefix, such as 192.168.1.20/32
}

// Grant is a share as one of its users may use it.
type Grant struct {
	ID                  int64 // the share's id
	Share, Volume, Path string
	Writable            bool
	Created             time.Time
	Links               bool   // the share's Links
	Versioning          string // the share's Versioning
	ObjectLock          []byte // the share's ObjectLock
}

// NFSGrant is one network's access to a share.
type NFSGrant struct {
	ID                           int64 // the share's id
	Share, Volume, Path, Network string
	Writable                     bool
	User                         string // who the clients act as; "" for nobody
	Wait                         bool   // the share's NFSWait
}

// OAuthState is a Google sign-in in progress, started by an administrator.
type OAuthState struct {
	State   string
	UserID  int64
	Owner   string // the user's name, filled in on Take
	Name    string // the account to register, or to sign in again
	Quota   int64
	Expires time.Time
	// Again: Name is an account already registered, signing in again for
	// new credentials (ADR-0042).
	Again bool
	// Provider is the kind of account signing in: gdrive or onedrive
	// (ADR-0053).
	Provider string
}

// SSOState is a sign-in at the identity provider in progress.
type SSOState struct {
	State, Nonce, Verifier string
	Reauth                 bool
	ReturnTo               string
	Created, Expires       time.Time
}

// S3Key is one of a user's S3 access keys (ADR-0032): an access key id,
// which is public, and its secret, which S3 clients sign requests with and
// the server needs whole to check them.
type S3Key struct {
	AccessKey string // the access key id
	UserID    int64
	User      string // the user's name, filled in on reads
	Name      string // what the user called it: the tool or machine
	Secret    []byte // sealed by the caller
	Created   time.Time
	LastUsed  time.Time // zero if never used
}

// Link is a public link (ADR-0061): an entry of a volume that anyone with
// its address may see, read-only, as the user who made it.
type Link struct {
	ID int64
	// Hash is the SHA-256 of the code in the link's address, to find it
	// by; Code is the code itself, sealed by the caller.
	Hash, Code []byte
	UserID     int64
	User       string // the maker's name, filled in on reads
	// ShareID is the share the link was made in; 0 for one an
	// administrator made on a volume.
	ShareID int64
	Share   string // the share's name, filled in on reads
	Volume  string
	Pool    string // the pool's id: a link opens only in its own pool
	Inode   int64
	Name    string // the entry's name when the link was made
	Dir     bool
	// Password is a bcrypt hash; empty for a link without one.
	Password  []byte
	Expires   time.Time // zero for never
	Created   time.Time
	Downloads int64
	Used      time.Time // zero if never opened
}

// LoginLink is a one-time sign-in link.
type LoginLink struct {
	TokenHash []byte
	UserID    int64
	Expires   time.Time
}

// AuditEntry is one change in the audit log (ADR-0059).
type AuditEntry struct {
	ID   int64
	Time time.Time
	// By is who made the change: a user's or a service account's name;
	// "" for TritonDrive itself and the command line.
	By string
	// Address, Protocol and Agent say where from: "web", "cli" and so on;
	// all "" for TritonDrive's own work.
	Address  string
	Protocol string
	Agent    string
	Area     string // sign-ins, users, shares, volumes, disks, storage, security, alerts
	Action   string // a code for scripts, such as share.add
	Text     string // a plain sentence
	About    string // the user it is about, if any
	Changes  string // what changed, as JSON; "" for nothing more
}

// AuditFilter picks audit entries. Zero fields pick every entry.
type AuditFilter struct {
	By   string
	Area string
	// Mine picks entries made by or about this user.
	Mine string
	// Search picks entries with this text, in any case, in the sentence,
	// who, whom, the address or the changes.
	Search string
	// Since (inclusive) and Until (exclusive) bound the time.
	Since, Until time.Time
	// Before picks entries older than this id: the next page.
	Before int64
	// Limit caps how many are returned; 0 returns all.
	Limit int
}

// Tx is one unit of work. Methods of a View that change something fail.
// Lookups of something missing return an error wrapping ErrNotFound;
// creating something that clashes with an existing record, ErrExists.
type Tx interface {
	// Settings.
	Setting(key string) ([]byte, bool, error)
	SetSetting(key string, value []byte) error
	// DeleteSetting removes a setting; a missing one is fine.
	DeleteSetting(key string) error

	// Users.
	Users() ([]User, error) // by name
	UserByName(name string) (User, error)
	UserByID(id int64) (User, error)
	UserByIdentity(issuer, subject string) (User, error)
	CountUsers() (int, error)
	CountAdmins() (int, error)
	// CreateUser adds a user, with u.UID unless it is 0, and returns its
	// id; ErrExists if the name, the identity or the user id is taken.
	CreateUser(u User) (int64, error)
	SetUserHash(id int64, hash []byte) error
	SetUserAdmin(id int64, admin bool) error
	// SetUserBuckets says whether a user may make buckets over S3
	// (ADR-0072).
	SetUserBuckets(id int64, on bool) error
	// SetUserSMB sets a user's sealed SMB hash; nil removes it.
	SetUserSMB(id int64, sealed []byte) error
	// SetUserKey sets a user's key pair for private volumes (ADR-0045).
	SetUserKey(id int64, key []byte) error
	// SetUserUID gives a user a user id; ErrExists if another user has it.
	SetUserUID(id, uid int64) error
	// UserByUID returns the user with a user id.
	UserByUID(uid int64) (User, error)
	// DeleteUser removes a user with their sessions, share access, group
	// memberships, login links, S3 keys, recovery codes and app passwords;
	// NFS access acting as them acts as nobody.
	DeleteUser(id int64) error

	// Private volumes' keys, sealed for their holders (ADR-0045).
	// VolumeKeys lists a volume's, by key and holder; "" lists every
	// volume's, by volume first.
	VolumeKeys(volume string) ([]VolumeKey, error)
	// PutVolumeKey adds a copy, or replaces the one for the same volume,
	// key and holder.
	PutVolumeKey(k VolumeKey) error
	// DeleteVolumeKeys removes a volume's copies of key for holder; ""
	// for key or holder matches every one.
	DeleteVolumeKeys(volume, key, holder string) error

	// S3 access keys (ADR-0032).
	// S3Keys lists a user's keys, oldest first; userID 0 lists everyone's.
	S3Keys(userID int64) ([]S3Key, error)
	// S3Key returns a key by its access key id.
	S3Key(accessKey string) (S3Key, error)
	// CreateS3Key adds a key; ErrExists if the access key id is taken or
	// the user has a key of that name.
	CreateS3Key(k S3Key) error
	// TouchS3Key records when a key was last used.
	TouchS3Key(accessKey string, used time.Time) error
	// SetS3KeySecret replaces a key's sealed secret: the same secret,
	// sealed again under another master key (ADR-0044).
	SetS3KeySecret(accessKey string, sealed []byte) error
	DeleteS3Key(accessKey string) error

	// Public links (ADR-0061).
	// Links lists a user's links, oldest first; userID 0 lists everyone's.
	Links(userID int64) ([]Link, error)
	Link(id int64) (Link, error)
	// LinkByHash finds a link by the hash of its code.
	LinkByHash(hash []byte) (Link, error)
	// CreateLink adds a link and returns its id; ErrNotFound if its user
	// or share is gone.
	CreateLink(l Link) (int64, error)
	// SetLink changes a link's password and expiry.
	SetLink(id int64, password []byte, expires time.Time) error
	// UseLink records that a link was opened, and adds downloads.
	UseLink(id int64, used time.Time, downloads int64) error
	// SetLinkCode replaces a link's sealed code: the same code, sealed
	// again under another master key (ADR-0044).
	SetLinkCode(id int64, sealed []byte) error
	DeleteLink(id int64) error

	// Groups.
	Groups() ([]Group, error) // by name, with members
	Group(name string) (Group, error)
	GroupByGID(gid int64) (Group, error)
	// CreateGroup adds a group with its members and returns its id;
	// ErrExists if the name or the group id is taken, ErrNotFound if a
	// member is not a user.
	CreateGroup(g Group) (int64, error)
	// SetGroupMembers replaces a group's members.
	SetGroupMembers(name string, members []string) error
	DeleteGroup(name string) error
	// GroupsOf lists the groups a user is in, by name, without members.
	GroupsOf(user string) ([]Group, error)

	// Sessions.
	CreateSession(s Session) error
	// Session returns a session with its user.
	Session(tokenHash []byte) (Session, User, error)
	SetSessionExpiry(tokenHash []byte, expires time.Time) error
	// TouchSession records a session's use: when, and from where.
	TouchSession(tokenHash []byte, used time.Time, address string) error
	// Sessions lists a user's sessions, expired ones too, the latest used
	// first.
	Sessions(userID int64) ([]Session, error)
	DeleteSession(tokenHash []byte) error
	DeleteSessions(f SessionFilter) error

	// Places a user signed in from (ADR-0057): addresses and browsers, as
	// the server names them. KnowsPlace says whether they signed in from
	// one of places since then; AddPlaces records places at a time, and
	// forgets theirs last used before forget.
	KnowsPlace(userID int64, places []string, since time.Time) (bool, error)
	AddPlaces(userID int64, places []string, at, forget time.Time) error

	// A second sign-in step (ADR-0058). SetUserSecond sets a user's sealed
	// secret, nil removing it, and starts its time steps again;
	// UseSecondStep takes a code's time step: false if one as late was
	// taken already.
	SetUserSecond(id int64, sealed []byte) error
	UseSecondStep(id, step int64) (bool, error)
	// SetRecoveryCodes replaces a user's recovery codes, by hash; nil
	// removes them. UseRecoveryCode takes one once: false if it isn't
	// theirs or was used. RecoveryCodesLeft counts those not used.
	SetRecoveryCodes(userID int64, hashes [][]byte) error
	UseRecoveryCode(userID int64, hash []byte, at time.Time) (bool, error)
	RecoveryCodesLeft(userID int64) (int, error)

	// App passwords (ADR-0058), each a user's. AppPasswords lists a
	// user's, the newest first; AppPasswordByHash finds one of theirs;
	// TouchAppPassword records a use: when, and from where.
	CreateAppPassword(p AppPassword) (int64, error)
	AppPasswords(userID int64) ([]AppPassword, error)
	AppPasswordByHash(userID int64, hash []byte) (AppPassword, error)
	TouchAppPassword(id int64, used time.Time, address string) error
	// DeleteAppPassword removes one of a user's; ErrNotFound if it isn't
	// theirs.
	DeleteAppPassword(userID, id int64) error

	// Accounts.
	Accounts(f AccountFilter) ([]Account, error) // by name
	Account(name string) (Account, error)
	// AccountNamedOrAt returns an account with the name or the domain.
	AccountNamedOrAt(name, domain string) (Account, error)
	CreateAccount(a Account) error
	RecordAccountUsage(name string, checked time.Time, total, used int64) error
	RecordAccountError(name string, checked time.Time, msg string) error
	SetAccountQuota(name string, quota int64) error
	// SetAccountSettings replaces an account's sealed settings: new
	// credentials for the same storage (ADR-0042).
	SetAccountSettings(name string, settings []byte) error
	SetAccountPool(name string, inPool, draining bool) error
	SetAccountDailyLimits(name string, upload, download int64) error
	SetAccountAutoRebalance(name string, on bool) error
	// DeleteAccount removes an account with its traffic.
	DeleteAccount(name string) error

	// Accounts' daily traffic (ADR-0037).
	// AddTraffic adds t to what is kept for account on day.
	AddTraffic(account, day string, t Traffic) error
	// TrafficOf returns account's traffic on the days from first to last
	// (inclusive, YYYY-MM-DD), oldest first; days without any are left out.
	TrafficOf(account, first, last string) ([]TrafficDay, error)
	// TrafficOn returns every account's traffic on day, by account.
	TrafficOn(day string) (map[string]Traffic, error)

	// The pool record (there is at most one).
	Pool() (Pool, bool, error)
	CreatePool(p Pool) error
	// RenamePool changes the pool record's name; ErrNotFound without one.
	RenamePool(name string) error
	DeletePool() error

	// Shares.
	Shares() ([]Share, error) // by name, access by user name, NFS access by network
	// CreateShare adds a share, with its maker, tags, CORS rules,
	// versioning and Object Lock; ErrNotFound if its maker is not a user.
	CreateShare(sh Share) (int64, error)
	// UpdateShare changes a share's volume, folder and access lists. Its
	// maker, tags, CORS rules, versioning and Object Lock stay.
	UpdateShare(sh Share) error
	// SetShareTags and SetShareCORS replace a share's bucket tags or CORS
	// rules; nil removes them (ADR-0072).
	SetShareTags(name string, tags []byte) error
	SetShareCORS(name string, cors []byte) error
	// SetShareVersioning sets a share's bucket versioning (ADR-0073).
	SetShareVersioning(name, status string) error
	// SetShareObjectLock sets a share's bucket Object Lock configuration
	// (ADR-0074).
	SetShareObjectLock(name string, config []byte) error
	// SetShareLifecycle sets a share's bucket lifecycle rules; nil removes
	// them (ADR-0075).
	SetShareLifecycle(name string, rules []byte) error
	// SetSharePolicy sets a share's bucket policy; nil removes it
	// (ADR-0076).
	SetSharePolicy(name string, policy []byte) error
	DeleteShare(name string) error
	CountSharesOn(volume string) (int, error)
	// GrantsFor lists the shares a user may access, by name.
	GrantsFor(user string) ([]Grant, error)
	// NFSGrants lists every network's access to every share, by share
	// name and network.
	NFSGrants() ([]NFSGrant, error)

	// Disks served over NVMe/TCP (ADR-0056).
	Disks() ([]Disk, error) // by name, machines by host then network
	// CreateDisk adds a disk and returns its id; ErrExists if the name or
	// the UUID is taken, or a machine is listed twice.
	CreateDisk(d Disk) (int64, error)
	// UpdateDisk changes a disk's volume and machines.
	UpdateDisk(d Disk) error
	DeleteDisk(name string) error
	CountDisksOn(volume string) (int, error)

	// Locks protocols keep across restarts (ADR-0030), each a protocol's
	// own record under a key of its own. PutLock replaces one; nil data
	// deletes it. They stay on this node: an export carries them, but a
	// merge leaves them out.
	Locks(protocol string) (map[string][]byte, error)
	PutLock(protocol, key string, data []byte) error

	// Short-lived states. Put removes expired ones; Take returns one and
	// removes it, whatever its expiry.
	PutOAuthState(st OAuthState, now time.Time) error
	TakeOAuthState(state string) (OAuthState, error)
	PutSSOState(st SSOState, now time.Time) error
	TakeSSOState(state string) (SSOState, error)
	PutLoginLink(l LoginLink, now time.Time) error
	TakeLoginLink(tokenHash []byte) (LoginLink, error)

	// The audit log (ADR-0059). AddAudit appends an entry and returns its
	// id; Audit lists entries, the newest first; DeleteAuditBefore removes
	// those older than t and says how many. Entries stay on this node: an
	// export carries them, but a merge leaves them out.
	AddAudit(e AuditEntry) (int64, error)
	Audit(f AuditFilter) ([]AuditEntry, error)
	DeleteAuditBefore(t time.Time) (int64, error)
}

// Store is the system store. It is safe for concurrent use.
type Store interface {
	// View runs fn in a read transaction.
	View(ctx context.Context, fn func(Tx) error) error
	// Update runs fn in a write transaction, committing if it returns nil.
	Update(ctx context.Context, fn func(Tx) error) error
	// Export writes a consistent copy of every record to path, which must
	// not exist, in the portable snapshot format: a SQLite database with
	// sqlitesystem's schema.
	Export(ctx context.Context, path string) error
	// Merge copies users (with their identity links, user ids and key
	// pairs), groups, shares, share access, private volumes' keys and
	// settings from an exported snapshot --
	// possibly from an older schema -- keeping records that already exist
	// here. The imported user and group ids win: a user or group here with
	// the same name takes the imported id, and one holding an imported id
	// under another name loses it (a user's becomes 0, a group's negative)
	// for the caller to give it a new one. It returns how many users and
	// shares were added.
	Merge(ctx context.Context, path string) (users, shares int, err error)
	// Close releases the store.
	Close() error
}

// Driver opens system stores of one kind.
type Driver struct {
	Open func(ctx context.Context, location string) (Store, error)
}

var drivers = dbdriver.NewRegistry[Driver]("system")

// Register adds a system store driver.
func Register(name string, d Driver) { drivers.Register(name, d) }

// Open opens the system store at location with the named driver; "" is
// dbdriver.Default.
func Open(ctx context.Context, driver, location string) (Store, error) {
	d, err := drivers.Get(driver)
	if err != nil {
		return nil, fmt.Errorf("systemstore: %w", err)
	}
	return d.Open(ctx, location)
}
