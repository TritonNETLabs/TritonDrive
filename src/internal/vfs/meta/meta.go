package meta

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/dbdriver"
)

// Errors, wrapped with detail. ErrNotExist and ErrExist also match the io/fs
// errors.
var (
	ErrNotExist = fmt.Errorf("meta: %w", fs.ErrNotExist)
	ErrExist    = fmt.Errorf("meta: %w", fs.ErrExist)
	// ErrQuota means a change would take a volume over its quota.
	ErrQuota = errors.New("meta: volume quota exceeded")
	// ErrNotDir means a directory was expected.
	ErrNotDir = errors.New("meta: not a directory")
	// ErrNotEmpty means a directory that must be empty is not.
	ErrNotEmpty = errors.New("meta: directory not empty")
	// ErrCycle means a rename would move a directory below itself.
	ErrCycle = errors.New("meta: cannot move a directory below itself")
	// ErrConflict means a content update was based on a stale version.
	ErrConflict = errors.New("meta: file changed concurrently")
	// ErrLocked means a snapshot is locked against deletion, and so is a
	// volume that has one.
	ErrLocked = errors.New("meta: snapshot is locked")
	// ErrNoAttr means an inode has no extended attribute of that name.
	ErrNoAttr = errors.New("meta: no such extended attribute")
	// ErrAttrSpace means an inode's extended attributes would take more
	// than XattrSpace.
	ErrAttrSpace = errors.New("meta: no room for the extended attribute")
	// ErrLinkDir means a second name was asked for a directory: a
	// directory has one name. It matches fs.ErrPermission, as link(2)'s
	// EPERM.
	ErrLinkDir = fmt.Errorf("meta: a directory has one name: %w", fs.ErrPermission)
)

// Kind is an inode's type.
type Kind int

const (
	Dir  Kind = 1
	File Kind = 2
	// Symlink is a symbolic link: its Target is stored, never followed by
	// the store.
	Symlink Kind = 3
)

// XattrSpace is how much room an inode's extended attributes may take:
// every name and value, plus one byte per attribute, as Linux lists names
// with a terminating NUL. It is Linux's own limit on one value and on a
// list of names.
const XattrSpace = 64 << 10

// XattrHow says what SetXattr may do.
type XattrHow int

const (
	// XattrAny creates the attribute or replaces its value.
	XattrAny XattrHow = iota
	// XattrCreate fails with ErrExist if the attribute exists.
	XattrCreate
	// XattrReplace fails with ErrNoAttr if it does not.
	XattrReplace
)

// Volume is one volume's record.
type Volume struct {
	ID      int64
	Name    string
	Profile string
	Quota   int64 // bytes; 0 = no quota
	Used    int64 // bytes of live file content; snapshots are not counted
	Root    int64 // the root directory's inode
	Created time.Time
	// Policy is the volume's snapshot schedule; new volumes get
	// DefaultPolicy.
	Policy Policy
	// Key names a private volume's own key, which wraps its files' keys
	// in place of the master key (ADR-0045); empty for other volumes.
	Key string
	// Description is a note for administrators about what the volume
	// holds; empty for none.
	Description string
	// FastSaves: a save on the volume returns once it is on the node's
	// disk, not in the clouds (ADR-0067).
	FastSaves bool
}

// Policy is a volume's snapshot schedule: how many automatic snapshots to
// keep per hour, day, ISO week and month, newest first, and how long every
// snapshot is locked against deletion. A snapshot is taken at the finest
// period with a count; all zero turns the schedule off.
type Policy struct {
	Hourly, Daily, Weekly, Monthly int
	LockDays                       int
}

// DefaultPolicy is the schedule a new volume starts with: about two months
// of history, unlocked.
var DefaultPolicy = Policy{Hourly: 24, Daily: 14, Weekly: 8}

// Snapshot is a read-only state of one volume (ADR-0021). Snapshots work by
// generations: each volume has a current generation; a snapshot freezes it
// and the volume moves to the next. The first change to an entry after a
// snapshot keeps the entry's previous record, and its blocks, in the
// history, for as long as a snapshot needs it.
type Snapshot struct {
	ID     int64
	Volume int64
	Gen    int64 // the generation it froze
	// Name is a label; "" if none.
	Name string
	// Auto marks a snapshot the schedule took, and may delete.
	Auto    bool
	Created time.Time
	// LockedUntil: before this time nothing deletes the snapshot, nor its
	// volume. Zero if not locked.
	LockedUntil time.Time
}

// View is a volume as one of its snapshots saw it.
type View struct{ Volume, Gen int64 }

// View returns the snapshot's view of its volume.
func (s Snapshot) View() View { return View{Volume: s.Volume, Gen: s.Gen} }

// Live is the volume as it is now: a view that sees every live entry and
// none that is gone, for copies in a volume (ADR-0062).
func Live(volume int64) View { return View{Volume: volume, Gen: math.MaxInt64} }

// Version names one stored version of a file's content: an inode's live
// one, or one kept for snapshots (ADR-0021), for re-wrapping file keys under
// another master key (ADR-0044), or a private volume's new key (ADR-0045).
type Version struct {
	Inode  int64
	Volume int64
	// Kept is a version kept for snapshots; Born is the generation it was
	// born in. Both are zero for the live version.
	Kept bool
	Born int64
}

// Name is one name of an inode: an entry of a directory. A directory has
// one name, a volume's root none, a file or link one or more (hard links,
// ADR-0025).
type Name struct {
	Parent int64
	Name   string
}

// MaxDepth bounds a walk from an inode up to its volume's root, so a
// damaged tree cannot loop: no path has more names.
const MaxDepth = 4096

// Inode is one directory, file or symbolic link. Parent and Name are the
// name it was found by -- Lookup's, a listing's -- or, from Get, its first
// name in (parent, name) order; the root has none.
type Inode struct {
	ID, Volume, Parent int64
	Name               string
	// Links is how many names the inode has: 0 for a volume's root, 1 for
	// a directory.
	Links int
	Kind  Kind
	Mode  uint32
	// Size is a file's length in bytes, or a symbolic link's target's.
	Size         int64
	MTime, CTime time.Time
	// Content is the file's encoded Layer 2 metadata; nil for directories,
	// links, and files that have never been committed.
	Content []byte
	// Target is a symbolic link's target; "" for other kinds.
	Target string
	// Xattrs are the inode's extended attributes by name; nil if none.
	Xattrs map[string][]byte
	// Owner and Group are the user and group ids the inode belongs to; 0
	// for none (ADR-0026).
	Owner, Group int64
	// ACLID names the inode's ACL, whose encoding ACL returns; 0 for none.
	// An ACL's id never names another, so its encoding can be kept.
	ACLID int64
}

// New is an inode to create.
type New struct {
	Kind Kind
	Mode uint32
	// Target is a symbolic link's target.
	Target string
	// Owner, Group and ACL (encoded; nil for none) are the inode's from
	// the start, so nobody sees it without them.
	Owner, Group int64
	ACL          []byte
}

// BlocksOf decodes a file's content into the blocks it references. The store
// keeps content opaque; the VFS supplies the decoder.
type BlocksOf func(content []byte) ([]blockstore.BlockID, error)

// Change is one transactional update to the namespace and block references.
// Everything that decides which blocks lose a reference is read inside the
// transaction, so a change never races a concurrent commit into leaking or
// double-releasing a block.
type Change struct {
	Volume int64
	// Content publishes a new file version: the volume's usage moves by the
	// size difference, checked against the quota when it grows.
	Content *ContentUpdate
	// Unlink removes each listed name, and a directory's everything below
	// it. An inode goes with its last name, releasing a file's blocks and
	// usage; one that keeps a name elsewhere stays. Delete does the same
	// for each listed inode's every name. With RequireEmpty, a listed
	// directory that has entries fails the change with ErrNotEmpty.
	Unlink       []Name
	Delete       []int64
	RequireEmpty bool
	// Rename moves one name of an inode, after Unlink and Delete, so a
	// rename replaces an entry it removes.
	Rename *RenameUpdate
	// Restore copies entries of a snapshot back into the volume, after
	// Unlink and Delete, so a restore can replace what it removes.
	Restore *RestoreUpdate
	// DropVolume removes the volume with all its inodes, its snapshots and
	// their blocks. It fails with ErrLocked while a snapshot is locked.
	DropVolume bool
	// Added blocks gain a reference and lose their pin. Removed blocks lose
	// a reference; at zero they move to the released list.
	Added, Removed []blockstore.BlockID
}

// RestoreUpdate copies entries of a snapshot, each with everything below it,
// into a directory of the volume. The copies are new inodes (ids are never
// reused) whose files reference the same blocks, so nothing is re-encrypted
// or uploaded; they keep their modes, modification times, link targets and
// extended attributes, and count towards the quota once each. Names of one
// inode among the entries copied are names of one copy: hard links stay
// hard links.
type RestoreUpdate struct {
	From View
	// Sources are names in the snapshot.
	Sources []Name
	// Into is the directory of the volume the copies go in.
	Into int64
	// Name, if set, names the copy of a single source; otherwise each copy
	// keeps its source's name.
	Name string
	// As, if set, makes the copies belong to someone, as entries they made
	// there would: otherwise each keeps its source's owner, group and ACL.
	// From may then be Live: a copy in the volume (ADR-0062), which fails
	// with ErrCycle if Into is a source or below one.
	As *Ownership
	// Drop names extended attributes the copies don't keep.
	Drop []string
}

// Ownership is what copies get in place of their sources' owners and
// permissions: Owner as their owner, their new directory's group, and the
// ACL Inherit gives them from their new directory's.
type Ownership struct {
	Owner int64
	// Inherit returns the encoded ACL a new entry gets, a directory or
	// not, owned by owner and group, in a directory whose encoded ACL is
	// parent (nil for none).
	Inherit func(parent []byte, dir bool, owner, group int64) ([]byte, error)
}

// ContentUpdate is a new file version. Old is the content the caller based
// it on; if the stored content differs the change fails with ErrConflict, so
// an update never silently overwrites one it did not see.
type ContentUpdate struct {
	Inode   int64
	Old     []byte
	Size    int64
	Content []byte
	MTime   time.Time
}

// RenameUpdate moves the name OldParent/OldName of an inode to
// NewParent/NewName. With OldName empty, the inode must have one name, and
// that one moves.
type RenameUpdate struct {
	Inode, NewParent int64
	NewName          string
	OldParent        int64
	OldName          string
}

// Counts summarises block bookkeeping, for status pages and tests.
type Counts struct {
	Referenced, Pinned, Released int64
}

// Store is the namespace. Implementations are safe for concurrent use: reads
// run in parallel with each other and with writes, and each change is one
// atomic transaction. Every method fails after Close.
type Store interface {
	// CreateVolume creates a volume and its root directory; ErrExist if
	// the name is taken. key names a private volume's own key (ADR-0045);
	// empty for others.
	CreateVolume(ctx context.Context, name, profile string, quota int64, key string) (Volume, error)
	// Volume and VolumeByID find a volume; ErrNotExist if there is none.
	Volume(ctx context.Context, name string) (Volume, error)
	VolumeByID(ctx context.Context, id int64) (Volume, error)
	// Volumes lists every volume by name.
	Volumes(ctx context.Context) ([]Volume, error)
	// SetQuota changes a volume's quota (0 removes it). A quota below
	// current usage is allowed: it stops further growth.
	SetQuota(ctx context.Context, id int64, quota int64) error
	// SetPolicy changes a volume's snapshot schedule. Snapshots already
	// taken keep their locks.
	SetPolicy(ctx context.Context, id int64, p Policy) error
	// SetDescription changes a volume's description ("" removes it).
	SetDescription(ctx context.Context, id int64, text string) error
	// SetFastSaves turns a volume's faster saves on or off (ADR-0067).
	SetFastSaves(ctx context.Context, id int64, on bool) error
	// SetVolumeKey names the key a volume's new file keys are wrapped by:
	// a private volume's new key, or empty for the master key (ADR-0045).
	SetVolumeKey(ctx context.Context, id int64, key string) error
	// SetProfile changes the durability profile a volume's new blocks are
	// stored under (ADR-0052). Blocks stored already keep theirs until
	// they move.
	SetProfile(ctx context.Context, id int64, profile string) error
	// RenameVolume gives a volume another name; ErrExist if it is taken.
	RenameVolume(ctx context.Context, id int64, name string) error

	// Get returns an inode by id.
	Get(ctx context.Context, id int64) (Inode, error)
	// Lookup returns the entry of directory parent called name.
	Lookup(ctx context.Context, parent int64, name string) (Inode, error)
	// LookupFold returns the entry of directory parent whose name is name
	// but for the case of ASCII letters -- the first by name if several
	// are -- with its name as stored; ErrNotExist if none is. Samba asks it
	// for each name an SMB client opens or creates that is not there as
	// typed (ADR-0033).
	LookupFold(ctx context.Context, parent int64, name string) (Inode, error)
	// Children lists a directory's entries by name.
	Children(ctx context.Context, parent int64) ([]Inode, error)
	// VolumeFiles returns every file of a volume that has content.
	VolumeFiles(ctx context.Context, volume int64) ([]Inode, error)

	// TakeSnapshot freezes the volume's current generation. It is one small
	// transaction whatever the volume's size.
	TakeSnapshot(ctx context.Context, volume int64, name string, auto bool, lockedUntil time.Time) (Snapshot, error)
	// Snapshots lists a volume's snapshots, oldest first.
	Snapshots(ctx context.Context, volume int64) ([]Snapshot, error)
	// SnapshotByID finds a snapshot; ErrNotExist if there is none.
	SnapshotByID(ctx context.Context, id int64) (Snapshot, error)
	// DeleteSnapshot removes a snapshot and the history no other snapshot
	// needs, releasing blocks nothing else references. ErrLocked before
	// the snapshot's lock runs out.
	DeleteSnapshot(ctx context.Context, id int64) error
	// GetAt, LookupAt and ChildrenAt read a snapshot's view; inodes have
	// the ids they had then.
	GetAt(ctx context.Context, at View, id int64) (Inode, error)
	LookupAt(ctx context.Context, at View, parent int64, name string) (Inode, error)
	ChildrenAt(ctx context.Context, at View, parent int64) ([]Inode, error)
	// HistoryFiles returns the files with content that only snapshots of
	// the volume still hold: earlier versions, and deleted files.
	HistoryFiles(ctx context.Context, volume int64) ([]Inode, error)
	// Contents calls fn with every version of every file that has content,
	// in every volume -- the live ones and those kept for snapshots -- all
	// from one consistent read. fn must not call the store.
	Contents(ctx context.Context, fn func(v Version, content []byte) error) error
	// ReplaceContent puts content in place of old in version v, changing
	// nothing else -- no new version, no times, no usage -- for a file key
	// re-wrapped under another master key (ADR-0044). ErrConflict if v's
	// content is no longer old, or if content names other blocks than old
	// does; ErrNotExist if v is gone.
	ReplaceContent(ctx context.Context, v Version, old, content []byte) error
	// Create adds an empty inode under the directory parent, touching the
	// parent's times; ErrExist if the name is taken, ErrNotDir or
	// ErrNotExist if parent is not a directory of the volume. Inode ids are
	// never reused, even after the inode is deleted and the store reopened:
	// clients keep them in file handles.
	Create(ctx context.Context, volume, parent int64, name string, kind Kind, mode uint32) (Inode, error)
	// Symlink adds a symbolic link to target under the directory parent,
	// as Create adds an inode; its size is the target's length.
	Symlink(ctx context.Context, volume, parent int64, name, target string) (Inode, error)
	// CreateNew adds an inode as Create and Symlink do, with an owner, a
	// group and an ACL.
	CreateNew(ctx context.Context, volume, parent int64, name string, n New) (Inode, error)
	// SetOwner changes an inode's owner and group, and its change time.
	SetOwner(ctx context.Context, id, owner, group int64) error
	// SetACL replaces an inode's ACL (encoded; nil removes it), and touches
	// its change time; it returns the inode as it is now.
	SetACL(ctx context.Context, id int64, acl []byte) (Inode, error)
	// ACL returns the encoding of the ACL with an id; ErrNotExist if no
	// inode, live or kept for a snapshot, has it.
	ACL(ctx context.Context, id int64) ([]byte, error)
	// Link gives inode id another name, under the directory parent of the
	// same volume (a hard link), touching the parent's times and the
	// inode's change time. ErrExist if the name is taken, ErrLinkDir for a
	// directory.
	Link(ctx context.Context, volume, id, parent int64, name string) (Inode, error)
	// Names lists an inode's names in (parent, name) order; none for a
	// volume's root. NamesAt lists those a snapshot saw.
	Names(ctx context.Context, id int64) ([]Name, error)
	NamesAt(ctx context.Context, at View, id int64) ([]Name, error)
	// NamesUp reads, in one go, the way up from each of an inode's names to
	// its volume's root, for finding its paths: a list for each name, in
	// (parent, name) order, of that name, then the name of the directory it
	// is in, and so on up to a name in a directory without one. A list
	// stops after MaxDepth names. volume is the volume of the names. An
	// inode without names -- a volume's root, one whose last name went, one
	// that does not exist -- has none.
	NamesUp(ctx context.Context, id int64) (volume int64, up [][]Name, err error)
	// SetAttr changes an inode's mode and modification time.
	SetAttr(ctx context.Context, id int64, mode uint32, mtime time.Time) error
	// SetXattr sets one extended attribute of an inode, as how allows, and
	// touches its change time. It fails with ErrAttrSpace, changing
	// nothing, if the inode's attributes would take more than XattrSpace.
	// Like every change, it keeps the record a snapshot can see.
	SetXattr(ctx context.Context, id int64, name string, value []byte, how XattrHow) error
	// RemoveXattr removes one extended attribute of an inode; ErrNoAttr if
	// it has none of that name.
	RemoveXattr(ctx context.Context, id int64, name string) error

	// Apply performs a change in one transaction. Nothing changes on error.
	Apply(ctx context.Context, c Change) error

	// Pin records that a block is about to be stored, so reconciliation
	// leaves it alone until expires; a pin is never shortened.
	Pin(ctx context.Context, id blockstore.BlockID, expires time.Time) error
	// Discard gives up blocks stored for a commit that will never publish
	// them: unreferenced ones move to the released list.
	Discard(ctx context.Context, ids []blockstore.BlockID) error
	// ExpirePins removes pins that ran out before now, and returns how many.
	ExpirePins(ctx context.Context, now time.Time) (int64, error)
	// Known reports whether a block is referenced, pinned or released:
	// anything reconciliation must not delete.
	Known(ctx context.Context, id blockstore.BlockID) (bool, error)
	// Refs returns a block's reference count (0 if none).
	Refs(ctx context.Context, id blockstore.BlockID) (int64, error)
	// Released returns up to limit blocks released before cutoff, oldest
	// first.
	Released(ctx context.Context, cutoff time.Time, limit int) ([]blockstore.BlockID, error)
	// Forget removes a deleted block from the released list.
	Forget(ctx context.Context, id blockstore.BlockID) error
	// Counts returns how many blocks are in each state.
	Counts(ctx context.Context) (Counts, error)

	// SnapshotTo writes a consistent copy of the whole namespace to path, in
	// the portable snapshot format: a SQLite database with sqlitemeta's
	// schema. path must not exist.
	SnapshotTo(ctx context.Context, path string) error
	// Close releases the store.
	Close() error
}

// Options are what every driver needs besides a location.
type Options struct {
	// BlocksOf decodes file content into block ids. Required.
	BlocksOf BlocksOf
	// Now replaces time.Now, for tests.
	Now func() time.Time
}

// Driver opens namespace stores of one kind, and manages their locations.
type Driver struct {
	dbdriver.Lifecycle
	Open func(ctx context.Context, location string, opts Options) (Store, error)
}

var drivers = dbdriver.NewRegistry[Driver]("namespace")

// Register adds a namespace driver.
func Register(name string, d Driver) { drivers.Register(name, d) }

// DriverNamed returns a registered driver; "" is dbdriver.Default.
func DriverNamed(name string) (Driver, error) { return drivers.Get(name) }

// Open opens the namespace at location with the named driver.
func Open(ctx context.Context, driver, location string, opts Options) (Store, error) {
	if opts.BlocksOf == nil {
		return nil, errors.New("meta: no content decoder")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	d, err := drivers.Get(driver)
	if err != nil {
		return nil, fmt.Errorf("meta: %w", err)
	}
	return d.Open(ctx, location, opts)
}
