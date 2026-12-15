// Package adapter holds Layer 3b: protocol front ends that serve file shares.
//
// Every adapter translates one wire protocol into vfs.Volume calls and does
// nothing else. No adapter owns state, consistency rules or storage policy;
// that all belongs to the VFS beneath them. Who may see which share is the
// control plane's business, asked through Directory on every request, so a
// changed password or access list applies at once.
//
// Most of the work is done by existing libraries:
//
//	webdav   golang.org/x/net/webdav   implement webdav.FileSystem
//	sftp     pkg/sftp + x/crypto/ssh   implement its request handlers
//	httpapi  -- ours --                the web application's JSON API
//	nfs      a fork of willscott/go-nfs  NFSv3 straight onto the VFS
//	fuse     hanwen/go-fuse             the shares as a local filesystem
//	smb      Samba                      serving the FUSE mount
//	s3       versitygw (embedded)       its storage backend and account lookup
//	nvme     -- ours --                 disks over NVMe/TCP
//
// NFS and SMB are ADR-0020; S3 is ADR-0032; NVMe/TCP is ADR-0056.
package adapter

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"path"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// ErrDenied is returned by Directory.Authenticate for bad credentials.
var ErrDenied = errors.New("adapter: access denied")

// Grant is one share a user may access.
type Grant struct {
	// ID identifies the share; a share deleted and made again under the
	// same name gets a new one. NFS file handles carry it.
	ID int64
	// Share is the share's name: the first path element clients see.
	Share string
	// Volume and Root are the folder the share exposes.
	Volume *vfs.Volume
	Root   string
	// Writable is false for read-only access.
	Writable bool
	// Links says whether the share's users may make public links in it
	// (ADR-0061).
	Links bool
	// Versioning is the share's S3 versioning (ADR-0073): "Enabled",
	// "Suspended", or "" if it was never turned on.
	Versioning string
	// ObjectLock is the share's S3 Object Lock configuration, as the S3
	// gateway encodes it; nil if it was never turned on (ADR-0074).
	ObjectLock []byte
	// Actor is who uses the share: the user, with their groups, whom ACLs
	// are checked for and who owns what they make (ADR-0026). NFS clients
	// act as the user their network's access names, or nobody.
	Actor vfs.Actor
}

// Context returns ctx acting as the grant's actor, for the volume's
// operations.
func (g Grant) Context(ctx context.Context) context.Context { return vfs.WithActor(ctx, g.Actor) }

// Through returns a copy of grants as used through a protocol: its locks
// bind other protocols, and theirs it (ADR-0028).
func Through(gs []Grant, protocol string) []Grant {
	out := make([]Grant, len(gs))
	for i, g := range gs {
		g.Actor.Protocol = protocol
		out[i] = g
	}
	return out
}

// Path maps a path inside the share to a path in the volume. However many
// ".." elements p holds, the result stays inside Root.
func (g Grant) Path(p string) string { return path.Join("/", g.Root, path.Clean("/"+p)) }

// IsRoot reports whether p names the share's root folder.
func (g Grant) IsRoot(p string) bool { return path.Clean("/"+p) == "/" }

// Directory is what adapters ask about users and shares.
type Directory interface {
	// Authenticate checks a share user's password, returning ErrDenied if
	// it is wrong or the user does not exist.
	Authenticate(ctx context.Context, user, password string) error
	// Grants lists the shares the user may access.
	Grants(ctx context.Context, user string) ([]Grant, error)
}

// HostDirectory is what the NFS adapter asks: NFS has no user sign-in, so
// access is by client address.
type HostDirectory interface {
	// HostGrants lists the shares a client address may access over NFS.
	HostGrants(ctx context.Context, addr netip.Addr) ([]Grant, error)
}

// DiskDirectory is what the NVMe adapter asks (ADR-0056). NVMe/TCP has
// no sign-in here, so disks are reached by machine: its NVMe host name
// (host NQN) and its address, as NFS shares are by address.
type DiskDirectory interface {
	// HostDisks lists the disks a machine may use.
	HostDisks(ctx context.Context, host string, addr netip.Addr) ([]Disk, error)
	// Changed is closed when disks, or who may use them, change.
	Changed() <-chan struct{}
}

// Disk is a disk a machine may use (ADR-0056).
type Disk struct {
	// ID is the disk's lasting id.
	ID   int64
	Name string
	// NQN is the disk's NVMe name: its subsystem's.
	NQN string
	// UUID is the disk's lasting identity: its namespace's NGUID and
	// UUID, and its key in the volume's disk area (vfs.Volume.OpenDisk).
	UUID [16]byte
	Size int64
	// Volume holds the disk; it may be locked.
	Volume *vfs.Volume
}

// Key is the disk's key in its volume's disk area: its UUID.
func (d Disk) Key() string {
	u := d.UUID
	return fmt.Sprintf("%x-%x-%x-%x-%x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

// DiskConnection is a machine using a disk.
type DiskConnection struct {
	DiskID int64
	Disk   string
	Host   string // the machine's host NQN
	Addr   netip.Addr
	Since  time.Time
	Queues int // I/O queues connected
}

// S3Directory is what the S3 adapter asks (ADR-0032). S3 clients sign
// requests with a secret the server must hold whole, so they use access
// keys of their own, not passwords.
type S3Directory interface {
	Directory
	// S3Key returns the user an access key acts as and its secret;
	// ErrDenied if there is no such key.
	S3Key(ctx context.Context, accessKey string) (user, secret string, err error)

	// Buckets made over S3 (ADR-0072). user is the caller.

	// MakeBucket makes the share a new bucket is: a new folder named name
	// in the place set for new buckets, read-write for user alone; with
	// lock, with Object Lock and versioning on (ADR-0074). ErrDenied if
	// user may not make buckets, ErrNoBucketPlace if no place is set,
	// ErrBucketExists if a share has the name, ErrFolderExists if the
	// folder is there already.
	MakeBucket(ctx context.Context, user, name string, lock bool) error
	// DeleteBucket deletes the share a bucket is, and its folder when no
	// other share needs it, once the folder is empty: ErrDenied unless
	// user made it or is an administrator, ErrBucketNotEmpty.
	DeleteBucket(ctx context.Context, user, name string) error
	// Bucket returns a share's bucket settings, and whether user may
	// change them.
	Bucket(ctx context.Context, user, name string) (Bucket, error)
	// SetBucketTags and SetBucketCORS replace a bucket's tags or CORS
	// rules; nil removes them. ErrDenied unless user made it or is an
	// administrator.
	SetBucketTags(ctx context.Context, user, name string, tags map[string]string) error
	SetBucketCORS(ctx context.Context, user, name string, cors []byte) error
	// SetBucketVersioning turns a bucket's versioning on ("Enabled") or
	// suspends it ("Suspended") (ADR-0073). ErrDenied unless user made it
	// or is an administrator; ErrObjectLockOn to suspend it with Object
	// Lock on.
	SetBucketVersioning(ctx context.Context, user, name, status string) error
	// SetBucketObjectLock sets a bucket's Object Lock configuration, as
	// the S3 gateway encodes it (ADR-0074): it is never turned off again.
	// ErrDenied unless user made it or is an administrator; ErrVersioningOff
	// unless the bucket keeps versions.
	SetBucketObjectLock(ctx context.Context, user, name string, config []byte) error
	// SetBucketLifecycle replaces a bucket's lifecycle rules, as the S3
	// adapter encodes them; nil removes them (ADR-0075). ErrDenied unless
	// user made it or is an administrator.
	SetBucketLifecycle(ctx context.Context, user, name string, rules []byte) error
	// Lifecycles returns every bucket with lifecycle rules, for the server
	// to apply them: each with a grant acting as the System actor. A bucket
	// whose volume can't be opened is left out.
	Lifecycles(ctx context.Context) ([]Lifecycle, error)
	// LifecycleRan tells what a bucket's lifecycle rules did, for the
	// audit log; nothing is recorded if they did nothing.
	LifecycleRan(ctx context.Context, name string, did LifecycleReport)
	// BucketCORS returns a bucket's CORS rules for anyone, since browsers
	// ask for them before they sign; nil if it has none or there is no
	// such bucket.
	BucketCORS(ctx context.Context, name string) ([]byte, error)

	// Bucket policies (ADR-0076).

	// SetBucketPolicy replaces a bucket's policy, as an S3 client sent it;
	// nil removes it. public says it lets anyone read the bucket without a
	// key: user's rights are what those reads get. ErrDenied unless user
	// made it or is an administrator; ErrPublicOff for a public policy
	// while public buckets are off.
	SetBucketPolicy(ctx context.Context, user, name string, policy []byte, public bool) error
	// BucketPolicy returns a bucket's policy for anyone, since the gateway
	// checks it before it knows who may use the bucket; nil if it has none
	// or there is no such bucket.
	BucketPolicy(ctx context.Context, name string) ([]byte, error)
	// PublicReader returns the user whose rights reads of a public bucket
	// without a key get: who set its policy. ErrDenied while public
	// buckets are off, or if its policy isn't public.
	PublicReader(ctx context.Context, name string) (string, error)
	// UserExists says whether there is a user of the name, for the users
	// policies name.
	UserExists(ctx context.Context, name string) (bool, error)
}

// Bucket is a share's settings as an S3 bucket (ADR-0072).
type Bucket struct {
	Tags map[string]string
	// CORS is the bucket's CORS rules, as an S3 client sent them.
	CORS []byte
	// Versioning is "Enabled", "Suspended", or "" if never turned on
	// (ADR-0073).
	Versioning string
	// ObjectLock is the Object Lock configuration, as the S3 gateway
	// encodes it; nil if never turned on (ADR-0074).
	ObjectLock []byte
	// Lifecycle is the bucket's lifecycle rules, as the S3 adapter encodes
	// them; nil if it has none (ADR-0075).
	Lifecycle []byte
	// Manage says whether the caller may change the settings and delete
	// the bucket: its maker and administrators may.
	Manage bool
}

// Lifecycle is a bucket's lifecycle rules, with a grant to apply them as
// the System actor (ADR-0075).
type Lifecycle struct {
	Grant Grant
	Rules []byte
}

// LifecycleReport is what a bucket's lifecycle rules did in one pass.
type LifecycleReport struct {
	// Expired is how many objects were deleted, or replaced by a delete
	// marker in a bucket that keeps versions.
	Expired int
	// Versions is how many earlier versions were deleted, and Markers how
	// many delete markers.
	Versions, Markers int
	// Uploads is how many unfinished multipart uploads were cleared.
	Uploads int
}

// Any reports whether the rules did anything.
func (r LifecycleReport) Any() bool { return r != LifecycleReport{} }

// Errors of buckets made over S3 (ADR-0072).
var (
	ErrNoBucketPlace  = errors.New("adapter: no volume is chosen for new buckets")
	ErrBucketExists   = errors.New("adapter: a share has that name")
	ErrFolderExists   = errors.New("adapter: a folder of that name is there already")
	ErrBucketNotEmpty = errors.New("adapter: the bucket is not empty")
	// Object Lock needs versioning on, and keeps it on (ADR-0074).
	ErrVersioningOff = errors.New("adapter: the bucket doesn't keep versions")
	ErrObjectLockOn  = errors.New("adapter: the bucket has Object Lock, so its versioning stays on")
	// ErrPublicOff refuses a policy that would let anyone read a bucket
	// without a key while public buckets are off (ADR-0076).
	ErrPublicOff = errors.New("adapter: public buckets are off")
)

// SnapshotDir is the hidden directory at the top of each share, over every
// protocol, that holds the snapshots of the share's volume (ADR-0021,
// ADR-0029): one read-only directory per snapshot, named
// @GMT-YYYY.MM.DD-HH.MM.SS in UTC, which Samba's shadow_copy2 shows as
// Windows' Previous Versions (snapshots.go).
const SnapshotDir = ".tritondrive-snapshots"

// SMBUser is a user with an SMB password, as Samba needs them.
type SMBUser struct {
	Name string
	UID  int64  // the Unix user id Samba acts as for them
	NT   []byte // the NT hash of their SMB password
}

// SMBGroup is a group as Samba needs it: the Unix group its members' SMB
// sessions are in, so Samba's own checks of ACLs see it (ADR-0026).
type SMBGroup struct {
	Name    string
	GID     int64
	Members []string // user names
}

// SMBDirectory is what the SMB adapter asks.
type SMBDirectory interface {
	Directory
	// SMBUsers lists the users who have an SMB password.
	SMBUsers(ctx context.Context) ([]SMBUser, error)
	// SMBGroups lists every group.
	SMBGroups(ctx context.Context) ([]SMBGroup, error)
	// SMBUser returns the user Samba acts as with a Unix user id; ErrDenied
	// if there is none, or they no longer have an SMB password.
	SMBUser(ctx context.Context, uid int64) (string, error)
	// ShareGrant returns a share by name, read-only, whoever may use it:
	// Samba resolves a share's path as root before it acts as the user.
	ShareGrant(ctx context.Context, share string) (Grant, error)
	// ShareUsers lists every share by name, with the users who may use
	// each and whether they may write, so Samba can turn everyone else
	// away before asking.
	ShareUsers(ctx context.Context) (map[string]map[string]bool, error)
	// UncachedShares lists the shares, by name, whose files SMB clients
	// may not cache: files edited over other protocols too (ADR-0028).
	UncachedShares(ctx context.Context) (map[string]bool, error)
	// Changed returns a channel that is closed at the next change to
	// users, groups, shares or SMB passwords.
	Changed() <-chan struct{}
}

// Find returns the grant for a share.
func Find(grants []Grant, share string) (Grant, bool) {
	for _, g := range grants {
		if g.Share == share {
			return g, true
		}
	}
	return Grant{}, false
}
