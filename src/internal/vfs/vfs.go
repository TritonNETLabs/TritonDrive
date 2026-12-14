// Package vfs is Layer 3a: volumes, directories and files on top of Layer 2.
// Specification: docs/architecture/layer3.md.
//
// Every protocol adapter and the web application code against this package,
// which is what keeps the adapters thin: paths, directories, sizes, times,
// quotas, copy-on-write and block lifetime all live here, and the adapters
// only translate. Nothing here touches a backend: content goes through the
// Layer 2 engine, and block bookkeeping through the metadata store.
//
// # Writes
//
// Blocks below are immutable, so a write is copy-on-write. A File handle
// buffers the blocks it touches -- loading a block's committed content first
// when a write covers only part of it -- and commits them on Sync, Close, or
// when too many are buffered: under the file's lock it re-reads the latest
// committed version, applies its blocks with Layer 2 (whole blocks, so
// nothing is re-read), and publishes the new version, its block references
// and the volume's usage in one metadata transaction. A 32 KiB client write
// therefore costs a memory copy, not a block's re-encryption.
//
// With a write log (Options.WriteLog, ADR-0054), a write to part of a block
// within the file is kept as a patch, the block not loaded, and a sync of
// patches alone appends them, sealed with the file's key, to the log
// (writelog) rather than commit: an append, and an fsync syncs arriving
// together share. The file's logged writes are kept per file (logged.go),
// read by every handle over the latest version, and merged into its blocks
// in one commit when it is quiet, before anything needs them there, and at
// start after a crash.
//
// Concurrent handles on one file commit whole blocks; the last commit of a
// block wins. Clients that must not overwrite each other lock: every
// protocol's locks live here, and bind the other protocols (locks.go,
// ADR-0028).
//
// # Block lifetime (ADR-0009)
//
// Layer 2 calls back before storing each block, and the block is pinned
// then; the commit replaces pins with references. A block whose last
// reference goes away is released and deleted only after DeleteGrace, so the
// last metadata snapshot -- which may still reference it -- stays restorable.
// Reconcile deletes pool blocks that are neither referenced, pinned nor
// released: the leftovers of a crash, or of an import from an older snapshot.
package vfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto/keys"
	"github.com/TritonNETLabs/TritonDrive/src/internal/keylock"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
	_ "github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta/sqlitemeta" // the default namespace driver
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/writelog"
)

// Errors. Path operations return *fs.PathError wrapping these or the io/fs
// sentinels (fs.ErrNotExist, fs.ErrExist, fs.ErrInvalid, fs.ErrPermission,
// fs.ErrClosed), so os.IsNotExist and errors.Is both work.
var (
	ErrNotDir   = errors.New("not a directory")
	ErrIsDir    = errors.New("is a directory")
	ErrNotEmpty = errors.New("directory not empty")
	// ErrNoSpace means the volume's quota or the pool is full.
	ErrNoSpace = errors.New("no space left")
	// ErrReadOnly means a change was asked of a snapshot. It matches
	// fs.ErrPermission.
	ErrReadOnly = fmt.Errorf("snapshots are read-only: %w", fs.ErrPermission)
	// ErrLocked means a snapshot, or a volume that has one, is locked
	// against deletion.
	ErrLocked = errors.New("snapshot is locked")
	// ErrSymlink means a file was expected and a symbolic link found. Path
	// operations never follow links by themselves; Volume.Resolve does.
	ErrSymlink = errors.New("is a symbolic link")
	// ErrLoop means resolving a path met more than MaxLinks links.
	ErrLoop = errors.New("too many levels of symbolic links")
	// ErrLinkOutside means a symbolic link is absolute, or leads above the
	// folder it was resolved in, so it is not followed. It matches
	// fs.ErrNotExist: to whoever follows it, it leads nowhere.
	ErrLinkOutside = fmt.Errorf("symbolic link leads outside: %w", fs.ErrNotExist)
	// ErrNoAttr means an entry has no extended attribute of that name.
	ErrNoAttr = errors.New("no such extended attribute")
	// ErrAttrSpace means an entry's extended attributes would take more
	// than XattrSpace.
	ErrAttrSpace = errors.New("no room for the extended attribute")
	// ErrAttrNotSupported means an extended attribute outside the user.
	// namespace: only those are stored.
	ErrAttrNotSupported = errors.New("extended attribute namespace not supported")
	// ErrLockConflict means another protocol's client holds a lock that
	// refuses the read, write, rename, delete or lock (ADR-0028). It
	// matches fs.ErrPermission.
	ErrLockConflict = fmt.Errorf("locked by another client: %w", fs.ErrPermission)
)

// Options configures a filesystem.
type Options struct {
	// MetaPath is where the namespace lives, in its driver's terms (a file
	// path for SQLite). Required.
	MetaPath string

	// MetaDriver names the namespace driver (package meta); default
	// "sqlite".
	MetaDriver string

	// WrapMeta, if set, wraps the namespace store when it opens; the
	// daemon times database operations this way.
	WrapMeta func(meta.Store) meta.Store

	// Blocks is Layer 1. Required.
	Blocks blockstore.BlockStore

	// Keys holds the KEKs. Required.
	Keys *keys.Ring

	// Crypto tunes Layer 2 (frame and block size, key cache). Its Store,
	// Keys and BeforePut are set by Open.
	Crypto crypto.Options

	// Profiles, if set, are the durability profiles volumes may use.
	Profiles []string

	// FreeSpace, if set, reports how many more bytes the pool can take
	// under a profile, -1 for no limit. Volume free space is the smaller of
	// it and the quota's remainder.
	FreeSpace func(ctx context.Context, profile string) (int64, error)

	// PinTTL is how long a block stored for a commit stays protected before
	// the commit publishes it. It must exceed the longest commit. Default 1h.
	PinTTL time.Duration

	// DeleteGrace is how long a released block is kept before deletion. It
	// must exceed the metadata snapshot interval. Default 1h.
	DeleteGrace time.Duration

	// MaxDirtyBlocks is how much a handle buffers before it commits, in
	// the engine's small blocks: a file of bigger ones buffers as many
	// bytes, in fewer blocks, at least one (ADR-0071). Default 8 (32 MiB:
	// 8 blocks of 4 MiB, 2 of 16 MiB).
	MaxDirtyBlocks int

	// WriteLog, if set, logs small synced writes rather than re-encrypt
	// their blocks at once (ADR-0054). Set it only with a cache: like the
	// blocks a sync leaves waiting on the cache, logged writes are on this
	// node's disk alone until merged and stored.
	WriteLog *LogOptions

	// TimeZone is where the snapshot schedule's hours, days, weeks and
	// months begin, and the time restored copies are named after. Default
	// time.Local.
	TimeZone *time.Location

	// SaveWait is how long a save waits for the clouds before it fails
	// with ErrNotSaved (ADR-0067). Default 30 s.
	SaveWait time.Duration

	// Now replaces time.Now, for tests.
	Now func() time.Time
}

// FS is the filesystem: the set of volumes on one pool. It is safe for
// concurrent use.
type FS struct {
	opts   Options
	meta   meta.Store
	blocks blockstore.BlockStore
	engine *crypto.Engine
	locks  keylock.Map[int64] // per-inode commit locks
	acls   aclCache
	// keyGate is held shared by a commit from wrapping its file key to
	// publishing it, and whole by SwitchKey (ADR-0044), SwitchVolumeKey
	// and LockVolume (ADR-0045).
	keyGate sync.RWMutex
	private privateKeys
	changes volumeChanges // names and profiles changed while open (ADR-0052)
	thumbs  chan struct{} // slots for making thumbnails (ADR-0062)

	filelocks lockTable // clients' locks, by inode (ADR-0028)
	feed      feed      // who hears of changes
	guards    guards    // who hears of them first (ADR-0043)
	writes    writeCounters
	saves     saveStats // how long saves waited, by volume (ADR-0067)

	// The write log (ADR-0054); wlog nil without one.
	wlog                            *writelog.Log
	logOpts                         LogOptions
	nodes                           nodeTable
	logCount                        logCounters
	mergeKick, mergeStop, mergeDone chan struct{}
}

// blocksOf decodes a file's stored content into its blocks.
func blocksOf(content []byte) ([]blockstore.BlockID, error) {
	var m crypto.FileMeta
	if err := m.UnmarshalBinary(content); err != nil {
		return nil, err
	}
	return m.BlockIDs(), nil
}

// Open opens the filesystem, creating its database if needed.
func Open(ctx context.Context, opts Options) (*FS, error) {
	if opts.MetaPath == "" || opts.Blocks == nil || opts.Keys == nil {
		return nil, errors.New("vfs: MetaPath, Blocks and Keys are required")
	}
	if opts.PinTTL <= 0 {
		opts.PinTTL = time.Hour
	}
	if opts.DeleteGrace <= 0 {
		opts.DeleteGrace = time.Hour
	}
	if opts.MaxDirtyBlocks <= 0 {
		opts.MaxDirtyBlocks = 8
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.TimeZone == nil {
		opts.TimeZone = time.Local
	}
	if opts.SaveWait <= 0 {
		opts.SaveWait = defaultSaveWait
	}
	f := &FS{opts: opts, blocks: opts.Blocks, thumbs: make(chan struct{}, thumbSlots)}
	f.filelocks.now = opts.Now
	tuning := opts.Crypto
	tuning.Store, tuning.Keys, tuning.BeforePut = opts.Blocks, opts.Keys, f.pin
	if tuning.Now == nil {
		tuning.Now = opts.Now
	}
	engine, err := crypto.New(tuning)
	if err != nil {
		return nil, fmt.Errorf("vfs: %w", err)
	}
	m, err := meta.Open(ctx, opts.MetaDriver, opts.MetaPath, meta.Options{BlocksOf: blocksOf, Now: opts.Now})
	if err != nil {
		return nil, fmt.Errorf("vfs: %w", err)
	}
	if opts.WrapMeta != nil {
		m = opts.WrapMeta(m)
	}
	f.engine, f.meta = engine, m
	if err := f.loadPrivate(ctx); err != nil {
		m.Close()
		return nil, fmt.Errorf("vfs: %w", err)
	}
	if opts.WriteLog != nil {
		if err := f.openLog(ctx); err != nil {
			m.Close()
			return nil, fmt.Errorf("vfs: %w", err)
		}
	}
	return f, nil
}

// Close closes the database. Open handles must be closed first. Logged
// writes are merged first (ADR-0054). Private volumes' keys leave the ring
// (ADR-0045).
func (f *FS) Close() error {
	f.closeLog()
	f.private.mu.Lock()
	for _, ids := range f.private.held {
		for _, id := range ids {
			f.opts.Keys.Remove(id)
		}
	}
	clear(f.private.held)
	f.private.mu.Unlock()
	return f.meta.Close()
}

func (f *FS) pin(ctx context.Context, id blockstore.BlockID) error {
	return f.meta.Pin(ctx, id, f.opts.Now().Add(f.opts.PinTTL))
}

// mapErr turns metadata and storage errors into the package's errors.
func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrLinkOutside):
		return ErrLinkOutside
	case errors.Is(err, fs.ErrNotExist):
		return fs.ErrNotExist
	case errors.Is(err, fs.ErrExist):
		return fs.ErrExist
	case errors.Is(err, meta.ErrNotDir):
		return ErrNotDir
	case errors.Is(err, meta.ErrNotEmpty):
		return ErrNotEmpty
	case errors.Is(err, meta.ErrCycle):
		return fs.ErrInvalid
	case errors.Is(err, meta.ErrQuota), errors.Is(err, blockstore.ErrNoSpace):
		return fmt.Errorf("%w: %v", ErrNoSpace, err)
	case errors.Is(err, meta.ErrLocked):
		return fmt.Errorf("%w: %v", ErrLocked, err)
	case errors.Is(err, meta.ErrNoAttr):
		return ErrNoAttr
	case errors.Is(err, meta.ErrAttrSpace):
		return ErrAttrSpace
	}
	return err
}

// ---- Volumes -------------------------------------------------------------------

var volumeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidVolumeName reports whether name is acceptable for a volume: 1-64
// letters, digits, dots, hyphens and underscores, starting with a letter or
// digit.
func ValidVolumeName(name string) bool { return volumeName.MatchString(name) }

// VolumeInfo describes a volume.
type VolumeInfo struct {
	Name    string
	Profile string
	Quota   int64 // bytes; 0 = none
	Used    int64 // bytes of file content
	// Free is how many more bytes can be written: the smaller of the
	// quota's remainder and the pool's free space for the profile. -1 means
	// no limit is known.
	Free    int64
	Created time.Time
	// Policy is the snapshot schedule.
	Policy Policy
	// Private: the volume's files' keys are wrapped by its own key
	// (ADR-0045). Locked: that key is not held, so its files can be neither
	// read nor changed.
	Private, Locked bool
	// Description is a note for administrators; empty for none.
	Description string
	// FastSaves: a save returns once on the node's disk, not once in the
	// clouds (ADR-0067). Saves is how long saves waited for the clouds.
	FastSaves bool
	Saves     SaveWaits
}

func (f *FS) info(ctx context.Context, v meta.Volume) VolumeInfo {
	free := int64(-1)
	if v.Quota > 0 {
		free = max(0, v.Quota-v.Used)
	}
	if f.opts.FreeSpace != nil {
		if pool, err := f.opts.FreeSpace(ctx, v.Profile); err == nil && pool >= 0 && (free < 0 || pool < free) {
			free = pool
		}
	}
	locked := f.unlocked(v.ID) != nil
	return VolumeInfo{Name: v.Name, Profile: v.Profile, Quota: v.Quota, Used: v.Used, Free: free, Created: v.Created, Policy: v.Policy,
		Private: f.keyOf(v.ID) != "", Locked: locked, Description: v.Description,
		FastSaves: f.changes.fastSaves(v), Saves: f.saves.of(v.ID)}
}

// CreateVolume creates a volume. A quota of 0 means none.
func (f *FS) CreateVolume(ctx context.Context, name, profile string, quota int64) (VolumeInfo, error) {
	if err := f.checkNewVolume(name, profile, quota); err != nil {
		return VolumeInfo{}, err
	}
	v, err := f.meta.CreateVolume(ctx, name, profile, quota, "")
	if err != nil {
		return VolumeInfo{}, fmt.Errorf("vfs: create volume %s: %w", name, mapErr(err))
	}
	return f.info(ctx, v), nil
}

// checkNewVolume checks a new volume's name, profile and quota.
func (f *FS) checkNewVolume(name, profile string, quota int64) error {
	if !ValidVolumeName(name) {
		return fmt.Errorf("vfs: invalid volume name %q: %w", name, fs.ErrInvalid)
	}
	if quota < 0 {
		return fmt.Errorf("vfs: negative quota: %w", fs.ErrInvalid)
	}
	if profile == "" || (f.opts.Profiles != nil && !slices.Contains(f.opts.Profiles, profile)) {
		return fmt.Errorf("vfs: unknown durability profile %q: %w", profile, fs.ErrInvalid)
	}
	return nil
}

// Volumes lists every volume by name.
func (f *FS) Volumes(ctx context.Context) ([]VolumeInfo, error) {
	vs, err := f.meta.Volumes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]VolumeInfo, len(vs))
	for i, v := range vs {
		out[i] = f.info(ctx, v)
	}
	return out, nil
}

// Volume returns a volume to work in.
func (f *FS) Volume(ctx context.Context, name string) (*Volume, error) {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	return &Volume{fs: f, rec: v}, nil
}

// SetQuota changes a volume's quota; 0 removes it. A quota below current
// usage is allowed and stops further growth.
func (f *FS) SetQuota(ctx context.Context, name string, quota int64) error {
	if quota < 0 {
		return fmt.Errorf("vfs: negative quota: %w", fs.ErrInvalid)
	}
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	return f.meta.SetQuota(ctx, v.ID, quota)
}

// SetDescription changes a volume's description; "" removes it. It is a
// note, not part of the files, so a locked private volume takes it too.
func (f *FS) SetDescription(ctx context.Context, name, text string) error {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	return f.meta.SetDescription(ctx, v.ID, text)
}

// DeleteVolume removes a volume and everything in it, snapshots included.
// Its blocks are released, and deleted after the grace period. It fails
// with ErrLocked while a snapshot of the volume is locked.
func (f *FS) DeleteVolume(ctx context.Context, name string) error {
	v, err := f.meta.Volume(ctx, name)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", name, mapErr(err))
	}
	done, err := f.guardAll(ctx)
	if err != nil {
		return fmt.Errorf("vfs: delete volume %s: %w", name, err)
	}
	defer done()
	if err := f.meta.Apply(ctx, meta.Change{Volume: v.ID, DropVolume: true}); err != nil {
		return fmt.Errorf("vfs: delete volume %s: %w", name, mapErr(err))
	}
	f.forgetVolume(v)
	return nil
}

// ---- Maintenance -----------------------------------------------------------------

// Purge deletes released blocks whose grace period has passed, and returns
// how many it deleted. A block that fails to delete stays listed for the
// next run.
func (f *FS) Purge(ctx context.Context) (int, error) {
	cutoff := f.opts.Now().Add(-f.opts.DeleteGrace)
	n := 0
	for {
		ids, err := f.meta.Released(ctx, cutoff, 256)
		if err != nil || len(ids) == 0 {
			return n, err
		}
		for _, id := range ids {
			if err := f.blocks.Delete(ctx, id); err != nil {
				return n, fmt.Errorf("vfs: purge %s: %w", id, err)
			}
			if err := f.meta.Forget(ctx, id); err != nil {
				return n, err
			}
			n++
		}
	}
}

// ReconcileReport is what Reconcile did.
type ReconcileReport struct {
	Checked     int   // pool blocks examined
	Deleted     int   // unknown blocks deleted
	PinsExpired int64 // pins dropped because they ran out
}

// BlockLister pages through every block id in the pool, such as
// stack.Stack.ListBlocks.
type BlockLister func(ctx context.Context, after blockstore.BlockID, limit int) ([]blockstore.BlockID, error)

// Reconcile deletes pool blocks the namespace does not know: not referenced,
// not pinned by a commit in progress, and not released. Run it after an
// import, when the restored namespace may be older than the pool's blocks,
// and occasionally to collect blocks a crash left behind.
func (f *FS) Reconcile(ctx context.Context, list BlockLister) (ReconcileReport, error) {
	var r ReconcileReport
	var err error
	if r.PinsExpired, err = f.meta.ExpirePins(ctx, f.opts.Now()); err != nil {
		return r, err
	}
	var after blockstore.BlockID
	for {
		ids, err := list(ctx, after, 1000)
		if err != nil {
			return r, fmt.Errorf("vfs: reconcile: %w", err)
		}
		if len(ids) == 0 {
			return r, nil
		}
		for _, id := range ids {
			r.Checked++
			known, err := f.meta.Known(ctx, id)
			if err != nil {
				return r, err
			}
			if !known {
				if err := f.blocks.Delete(ctx, id); err != nil {
					return r, fmt.Errorf("vfs: reconcile %s: %w", id, err)
				}
				r.Deleted++
			}
		}
		after = ids[len(ids)-1]
	}
}

// SnapshotTo writes a consistent copy of the namespace database to path,
// which must not exist, for a pool metadata snapshot.
func (f *FS) SnapshotTo(ctx context.Context, path string) error {
	return f.meta.SnapshotTo(ctx, path)
}

// BlockCounts reports block bookkeeping: referenced, pinned and released.
func (f *FS) BlockCounts(ctx context.Context) (meta.Counts, error) { return f.meta.Counts(ctx) }

// Stats reports Layer 2's counters.
func (f *FS) Stats() crypto.Stats { return f.engine.Stats() }
