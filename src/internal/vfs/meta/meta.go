package meta

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/TritonNET/TritonDrive/src/internal/blockstore"
	"github.com/TritonNET/TritonDrive/src/internal/dbdriver"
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
)

// Kind is an inode's type.
type Kind int

const (
	Dir  Kind = 1
	File Kind = 2
)

// Volume is one volume's record.
type Volume struct {
	ID      int64
	Name    string
	Profile string
	Quota   int64 // bytes; 0 = no quota
	Used    int64 // bytes of file content
	Root    int64 // the root directory's inode
	Created time.Time
}

// Inode is one directory or file.
type Inode struct {
	ID, Volume, Parent int64
	Name               string
	Kind               Kind
	Mode               uint32
	Size               int64
	MTime, CTime       time.Time
	// Content is the file's encoded Layer 2 metadata; nil for directories
	// and for files that have never been committed.
	Content []byte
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
	// Delete removes each listed inode with everything below it, releasing
	// every file's blocks and their usage. With RequireEmpty, a listed
	// directory that has entries fails the change with ErrNotEmpty.
	Delete       []int64
	RequireEmpty bool
	// Rename moves an inode, after Delete, so a rename replaces an entry it
	// deletes.
	Rename *RenameUpdate
	// DropVolume removes the volume with all its inodes and their blocks.
	DropVolume bool
	// Added blocks gain a reference and lose their pin. Removed blocks lose
	// a reference; at zero they move to the released list.
	Added, Removed []blockstore.BlockID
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

// RenameUpdate moves an inode.
type RenameUpdate struct {
	Inode, NewParent int64
	NewName          string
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
	// the name is taken.
	CreateVolume(ctx context.Context, name, profile string, quota int64) (Volume, error)
	// Volume and VolumeByID find a volume; ErrNotExist if there is none.
	Volume(ctx context.Context, name string) (Volume, error)
	VolumeByID(ctx context.Context, id int64) (Volume, error)
	// Volumes lists every volume by name.
	Volumes(ctx context.Context) ([]Volume, error)
	// SetQuota changes a volume's quota (0 removes it). A quota below
	// current usage is allowed: it stops further growth.
	SetQuota(ctx context.Context, id int64, quota int64) error

	// Get returns an inode by id.
	Get(ctx context.Context, id int64) (Inode, error)
	// Lookup returns the entry of directory parent called name.
	Lookup(ctx context.Context, parent int64, name string) (Inode, error)
	// Children lists a directory's entries by name.
	Children(ctx context.Context, parent int64) ([]Inode, error)
	// VolumeFiles returns every file of a volume that has content.
	VolumeFiles(ctx context.Context, volume int64) ([]Inode, error)
	// Create adds an empty inode under the directory parent, touching the
	// parent's times; ErrExist if the name is taken, ErrNotDir or
	// ErrNotExist if parent is not a directory of the volume. Inode ids are
	// never reused, even after the inode is deleted and the store reopened:
	// clients keep them in file handles.
	Create(ctx context.Context, volume, parent int64, name string, kind Kind, mode uint32) (Inode, error)
	// SetAttr changes an inode's mode and modification time.
	SetAttr(ctx context.Context, id int64, mode uint32, mtime time.Time) error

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
