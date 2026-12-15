package vfs

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/TritonNETLabs/TritonDrive/src/internal/blockstore"
	"github.com/TritonNETLabs/TritonDrive/src/internal/crypto"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Volume snapshots (ADR-0021). A snapshot is a read-only state of a whole
// volume: taking one is a single small transaction whatever the volume's
// size, and it costs space only as files it saw change or go. Snapshots
// hold committed data: writes a handle still buffers are not in them.

// Snapshot describes one snapshot of a volume.
type Snapshot struct {
	ID int64
	// Name is a label; "" if none.
	Name string
	// Auto marks a snapshot the schedule took and may delete.
	Auto    bool
	Created time.Time
	// LockedUntil: before this time the snapshot cannot be deleted, nor
	// its volume. Zero if not locked.
	LockedUntil time.Time
}

// Policy is a volume's snapshot schedule.
type Policy = meta.Policy

// DefaultPolicy is the schedule new volumes start with.
var DefaultPolicy = meta.DefaultPolicy

// Policy limits.
const (
	maxKeep     = 10000
	maxLockDays = 3650
	maxSnapName = 100
)

func snapshotOf(s meta.Snapshot) Snapshot {
	return Snapshot{ID: s.ID, Name: s.Name, Auto: s.Auto, Created: s.Created, LockedUntil: s.LockedUntil}
}

func validPolicy(p Policy) error {
	for _, n := range []int{p.Hourly, p.Daily, p.Weekly, p.Monthly} {
		if n < 0 || n > maxKeep {
			return fmt.Errorf("vfs: snapshot counts are 0-%d: %w", maxKeep, fs.ErrInvalid)
		}
	}
	if p.LockDays < 0 || p.LockDays > maxLockDays {
		return fmt.Errorf("vfs: snapshot locks are 0-%d days: %w", maxLockDays, fs.ErrInvalid)
	}
	return nil
}

// SetPolicy changes a volume's snapshot schedule. Snapshots already taken
// keep their locks, so lowering LockDays unlocks nothing.
func (f *FS) SetPolicy(ctx context.Context, volume string, p Policy) error {
	if err := validPolicy(p); err != nil {
		return err
	}
	v, err := f.meta.Volume(ctx, volume)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", volume, mapErr(err))
	}
	return mapErr(f.meta.SetPolicy(ctx, v.ID, p))
}

// TakeSnapshot takes a snapshot of a volume now, kept until deleted. It is
// locked for the volume's LockDays.
func (f *FS) TakeSnapshot(ctx context.Context, volume, name string) (Snapshot, error) {
	if len(name) > maxSnapName || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return Snapshot{}, fmt.Errorf("vfs: snapshot names are up to %d printable characters: %w", maxSnapName, fs.ErrInvalid)
	}
	v, err := f.meta.Volume(ctx, volume)
	if err != nil {
		return Snapshot{}, fmt.Errorf("vfs: volume %s: %w", volume, mapErr(err))
	}
	return f.take(ctx, v, name, false)
}

func (f *FS) take(ctx context.Context, v meta.Volume, name string, auto bool) (Snapshot, error) {
	// A snapshot holds what was synced: logged writes go into blocks first
	// (ADR-0054).
	if err := f.settle(ctx, v.ID); err != nil {
		return Snapshot{}, fmt.Errorf("vfs: snapshot of %s: %w", v.Name, err)
	}
	var until time.Time
	if d := v.Policy.LockDays; d > 0 {
		until = f.opts.Now().Add(time.Duration(d) * 24 * time.Hour)
	}
	s, err := f.meta.TakeSnapshot(ctx, v.ID, name, auto, until)
	if err != nil {
		return Snapshot{}, fmt.Errorf("vfs: snapshot of %s: %w", v.Name, mapErr(err))
	}
	return snapshotOf(s), nil
}

// Snapshots lists a volume's snapshots, newest first.
func (f *FS) Snapshots(ctx context.Context, volume string) ([]Snapshot, error) {
	v, err := f.meta.Volume(ctx, volume)
	if err != nil {
		return nil, fmt.Errorf("vfs: volume %s: %w", volume, mapErr(err))
	}
	return f.snapshots(ctx, v.ID)
}

func (f *FS) snapshots(ctx context.Context, volume int64) ([]Snapshot, error) {
	ss, err := f.meta.Snapshots(ctx, volume)
	if err != nil {
		return nil, err
	}
	out := make([]Snapshot, len(ss))
	for i, s := range ss {
		out[len(ss)-1-i] = snapshotOf(s)
	}
	return out, nil
}

// DeleteSnapshot deletes one of a volume's snapshots. Data only it kept is
// released, and deleted after the grace period. It fails with ErrLocked
// before the snapshot's lock runs out.
func (f *FS) DeleteSnapshot(ctx context.Context, volume string, id int64) error {
	v, err := f.meta.Volume(ctx, volume)
	if err != nil {
		return fmt.Errorf("vfs: volume %s: %w", volume, mapErr(err))
	}
	s, err := f.meta.SnapshotByID(ctx, id)
	if err == nil && s.Volume != v.ID {
		err = fs.ErrNotExist
	}
	if err == nil {
		err = f.meta.DeleteSnapshot(ctx, id)
	}
	if err != nil {
		return fmt.Errorf("vfs: snapshot %d of %s: %w", id, volume, mapErr(err))
	}
	return nil
}

// SnapshotSpace returns how many bytes of file content only the volume's
// snapshots hold: earlier versions of changed files, and deleted files.
// Deleting every snapshot would free about this much (times the profile's
// overhead). It reads every file record of the volume, so status pages
// should not call it on every refresh.
func (f *FS) SnapshotSpace(ctx context.Context, volume string) (int64, error) {
	v, err := f.meta.Volume(ctx, volume)
	if err != nil {
		return 0, fmt.Errorf("vfs: volume %s: %w", volume, mapErr(err))
	}
	live, err := f.meta.VolumeFiles(ctx, v.ID)
	if err != nil {
		return 0, err
	}
	held := map[blockstore.BlockID]bool{}
	for _, n := range live {
		ids, err := blocksOf(n.Content)
		if err != nil {
			return 0, err
		}
		for _, id := range ids {
			held[id] = true
		}
	}
	hist, err := f.meta.HistoryFiles(ctx, v.ID)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, n := range hist {
		var m crypto.FileMeta
		if err := m.UnmarshalBinary(n.Content); err != nil {
			return 0, fmt.Errorf("vfs: inode %d: %w", n.ID, err)
		}
		bs := m.BlockPlainSize()
		for i, b := range m.Blocks {
			if b.IsHole() || held[b.ID] {
				continue
			}
			held[b.ID] = true
			total += min(bs, m.Size-int64(i)*bs)
		}
	}
	return total, nil
}

// Snapshots lists the volume's snapshots, newest first.
func (v *Volume) Snapshots(ctx context.Context) ([]Snapshot, error) {
	return v.fs.snapshots(ctx, v.rec.ID)
}

// Snapshot returns a snapshot's read-only view of the volume.
func (v *Volume) Snapshot(ctx context.Context, id int64) (*Volume, error) {
	s, err := v.fs.meta.SnapshotByID(ctx, id)
	if err == nil && s.Volume != v.rec.ID {
		err = fs.ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("vfs: snapshot %d of %s: %w", id, v.Name(), mapErr(err))
	}
	at := s.View()
	return &Volume{fs: v.fs, rec: v.rec, at: &at, snap: snapshotOf(s), wait: v.wait}, nil
}

// beforeRestore names the snapshot a replacing restore takes first.
const beforeRestore = "Before restore"

// Restore brings back the file or directory at p, everything below it
// included, from one of the volume's snapshots, and returns where it put
// it. Nothing is copied or uploaded: the restored files reference the
// snapshot's blocks. They are new files (new ids), with the modes and
// modification times they had, without the retentions and legal holds
// they had (ADR-0074), and count towards the quota. A file kept by one is
// not replaced, nor a folder or volume holding one.
//
// With replace, the entry at p -- if there is one -- is replaced, in one
// transaction, after an automatic snapshot of how things were, so the
// restore can itself be undone; restoring "/" this way puts the whole
// volume back as it was. Otherwise the copy goes beside p, named after the
// snapshot's time.
func (v *Volume) Restore(ctx context.Context, snapshot int64, p string, replace bool) (string, error) {
	c, err := clean(p)
	if err == nil {
		err = v.writable()
	}
	if err == nil && !ActorOf(ctx).System {
		err = fs.ErrPermission // administrators restore, from the web application
	}
	if err != nil {
		return "", pathErr("restore", p, err)
	}
	snap, err := v.Snapshot(ctx, snapshot)
	if err != nil {
		return "", pathErr("restore", c, err)
	}
	src, err := snap.lookup(ctx, c)
	if err != nil {
		return "", pathErr("restore", c, err)
	}
	if replace {
		rec, err := v.fs.meta.VolumeByID(ctx, v.rec.ID)
		if err != nil {
			return "", pathErr("restore", c, err)
		}
		if _, err := v.fs.take(ctx, rec, beforeRestore, true); err != nil {
			return "", pathErr("restore", c, err)
		}
		return c, pathErr("restore", c, v.replace(ctx, snap, src, c))
	}

	dir, name := path.Dir(c), path.Base(c)
	if c == "/" {
		name = ""
	}
	if err := v.MkdirAll(ctx, dir, 0o755); err != nil {
		return "", err
	}
	parent, err := v.lookup(ctx, dir)
	if err != nil {
		return "", pathErr("restore", c, err)
	}
	for i := 1; ; i++ {
		copyName := restoredName(name, src.Kind == meta.Dir, snap.snap.Created.In(v.fs.opts.TimeZone), i)
		err := v.fs.guarded(ctx, func() error {
			return v.fs.meta.Apply(ctx, meta.Change{Volume: v.rec.ID, Restore: &meta.RestoreUpdate{
				From: *snap.at, Sources: []meta.Name{nameOf(src)}, Into: parent.ID, Name: copyName, Drop: retentionDropped}})
		}, parent.ID)
		if errors.Is(err, fs.ErrExist) && i < 100 {
			continue
		}
		if err == nil {
			v.fs.tell(ctx, Change{Dir: parent.ID, Name: copyName})
		}
		return path.Join(dir, copyName), pathErr("restore", c, err)
	}
}

// replace puts the snapshot's entry src back at c, in one transaction.
func (v *Volume) replace(ctx context.Context, snap *Volume, src meta.Inode, c string) error {
	ch := meta.Change{Volume: v.rec.ID, Restore: &meta.RestoreUpdate{From: *snap.at, Drop: retentionDropped}}
	var told []Change
	if c == "/" {
		root := meta.Inode{ID: v.rec.Root, Kind: meta.Dir}
		if err := v.mayRetire(ctx, root); err != nil {
			return err
		}
		if err := v.mayRemove(ctx, root, c); err != nil {
			return err
		}
		live, err := v.children(ctx, v.rec.Root)
		if err != nil {
			return err
		}
		ids := []int64{v.rec.Root}
		for _, n := range live {
			ch.Unlink = append(ch.Unlink, nameOf(n))
			told = append(told, unlinked(n))
			ids = append(ids, n.ID)
		}
		then, err := snap.children(ctx, src.ID)
		if err != nil {
			return err
		}
		for _, n := range then {
			ch.Restore.Sources = append(ch.Restore.Sources, nameOf(n))
			told = append(told, Change{Dir: v.rec.Root, Name: n.Name})
		}
		ch.Restore.Into = v.rec.Root
		if err := v.fs.guarded(ctx, func() error { return v.fs.meta.Apply(ctx, ch) }, ids...); err != nil {
			return err
		}
		v.fs.tell(ctx, told...)
		return nil
	}
	dir := path.Dir(c)
	if err := v.MkdirAll(ctx, dir, 0o755); err != nil {
		return err
	}
	parent, err := v.lookup(ctx, dir)
	if err != nil {
		return err
	}
	ch.Restore.Sources, ch.Restore.Into, ch.Restore.Name = []meta.Name{nameOf(src)}, parent.ID, path.Base(c)
	ids := []int64{parent.ID}
	cur, err := v.fs.meta.Lookup(ctx, parent.ID, path.Base(c))
	switch {
	case err == nil:
		if err := v.mayRetire(ctx, cur); err != nil {
			return err
		}
		if err := v.mayRemove(ctx, cur, c); err != nil {
			return err
		}
		ch.Unlink = []meta.Name{nameOf(cur)}
		told = append(told, unlinked(cur))
		ids = append(ids, cur.ID)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	if err := v.fs.guarded(ctx, func() error { return v.fs.meta.Apply(ctx, ch) }, ids...); err != nil {
		return err
	}
	v.fs.tell(ctx, append(told, Change{Dir: parent.ID, Name: path.Base(c)})...)
	return nil
}

// restoredName names a restored copy after the snapshot's time, keeping a
// file's extension so it still opens with the same program:
// "report (restored 2026-11-27 10.00).docx". The volume's root ("") becomes
// "Restored 2026-11-27 10.00". The nth attempt adds ", n".
func restoredName(name string, dir bool, at time.Time, n int) string {
	stamp := at.Format("2006-01-02 15.04")
	if n > 1 {
		stamp += fmt.Sprintf(", %d", n)
	}
	if name == "" {
		return "Restored " + stamp
	}
	ext := path.Ext(name)
	if dir || ext == name || len(ext) > 10 {
		ext = ""
	}
	tag := " (restored " + stamp + ")"
	base := strings.TrimSuffix(name, ext)
	if room := 255 - len(ext) - len(tag); len(base) > room {
		base = base[:max(room, 1)]
		for len(base) > 1 && !utf8.ValidString(base) {
			base = base[:len(base)-1]
		}
	}
	return base + tag + ext
}

// ---- The schedule --------------------------------------------------------------

// ScheduleReport is what one run of the snapshot schedule did.
type ScheduleReport struct {
	Taken, Deleted int
}

// period is one of a policy's periods: how many to keep, and the key that
// tells periods apart.
type period struct {
	keep int
	key  func(time.Time) string
}

func periods(p Policy) []period {
	return []period{
		{p.Hourly, func(t time.Time) string { return t.Format("2006-01-02 15") }},
		{p.Daily, func(t time.Time) string { return t.Format("2006-01-02") }},
		{p.Weekly, func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprintf("%d-W%02d", y, w) }},
		{p.Monthly, func(t time.Time) string { return t.Format("2006-01") }},
	}
}

// due reports whether the schedule should take a snapshot now: when the
// finest period it keeps has none yet. autos are newest first.
func due(p Policy, autos []Snapshot, now time.Time, loc *time.Location) bool {
	for _, per := range periods(p) {
		if per.keep > 0 {
			return len(autos) == 0 || per.key(autos[0].Created.In(loc)) != per.key(now.In(loc))
		}
	}
	return false
}

// retain returns the automatic snapshots a policy keeps: for each period,
// the newest snapshot in each of the last keep periods that have one; and
// the newest snapshot always. autos are newest first.
func retain(p Policy, autos []Snapshot, loc *time.Location) map[int64]bool {
	keep := map[int64]bool{}
	if len(autos) > 0 {
		keep[autos[0].ID] = true
	}
	for _, per := range periods(p) {
		last, kept := "", 0
		for _, s := range autos {
			if kept >= per.keep {
				break
			}
			if k := per.key(s.Created.In(loc)); k != last {
				last, kept = k, kept+1
				keep[s.ID] = true
			}
		}
	}
	return keep
}

// RunSchedule takes each volume's automatic snapshot when one is due, and
// deletes the automatic snapshots its policy no longer keeps; a locked one
// waits until its lock runs out. Snapshots taken by hand are never deleted
// here, and a volume whose schedule is off keeps what it has. Run it every
// few minutes; a run that finds nothing due does nothing.
func (f *FS) RunSchedule(ctx context.Context) (ScheduleReport, error) {
	var r ScheduleReport
	vols, err := f.meta.Volumes(ctx)
	if err != nil {
		return r, err
	}
	var errs []error
	for _, v := range vols {
		if err := f.schedule(ctx, v, &r); err != nil {
			errs = append(errs, fmt.Errorf("vfs: snapshot schedule of %s: %w", v.Name, err))
		}
	}
	return r, errors.Join(errs...)
}

func (f *FS) schedule(ctx context.Context, v meta.Volume, r *ScheduleReport) error {
	p, now, loc := v.Policy, f.opts.Now(), f.opts.TimeZone
	if p.Hourly+p.Daily+p.Weekly+p.Monthly == 0 {
		return nil
	}
	all, err := f.snapshots(ctx, v.ID)
	if err != nil {
		return err
	}
	autos := slices.DeleteFunc(all, func(s Snapshot) bool { return !s.Auto })
	if due(p, autos, now, loc) {
		s, err := f.take(ctx, v, "", true)
		if err != nil {
			return err
		}
		r.Taken++
		autos = append([]Snapshot{s}, autos...)
	}
	keep := retain(p, autos, loc)
	for _, s := range autos {
		if keep[s.ID] || s.LockedUntil.After(now) {
			continue
		}
		if err := f.meta.DeleteSnapshot(ctx, s.ID); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return mapErr(err)
		}
		r.Deleted++
	}
	return nil
}
