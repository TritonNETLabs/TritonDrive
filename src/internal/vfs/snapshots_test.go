package vfs

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func entryNames(es []Entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Name
	}
	return out
}

// TestSnapshotViews takes a snapshot, changes everything, and reads the
// snapshot back: old contents (through real encryption), old names, old
// tree; the live volume moves on; the snapshot refuses every change.
func TestSnapshotViews(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	a := pattern(3*tBlock+10, 1) // four blocks
	b := pattern(100, 2)
	if err := v.WriteFile(ctx, "a", a, 0o644); err != nil {
		t.Fatal(err)
	}
	v.MkdirAll(ctx, "d", 0o755)
	v.WriteFile(ctx, "d/b", b, 0o600)
	v.WriteFile(ctx, "c", pattern(10, 3), 0o644)
	s, err := x.fs.TakeSnapshot(ctx, "v", "before")
	if err != nil || s.Name != "before" || s.Auto || !s.Created.Equal(x.clock.now()) {
		t.Fatalf("TakeSnapshot = %+v, %v", s, err)
	}

	// Change one block of a, delete b, move c, add e.
	x.clock.advance(time.Minute)
	f, _ := v.OpenFile(ctx, "a", os.O_RDWR, 0)
	if _, err := f.WriteAt(pattern(tBlock, 9), tBlock); err != nil {
		t.Fatal(err)
	}
	f.Close()
	v.Remove(ctx, "d/b")
	v.Rename(ctx, "c", "d/c")
	v.WriteFile(ctx, "e", pattern(5, 4), 0o644)

	snap, err := v.Snapshot(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if info, ok := snap.SnapshotInfo(); !ok || info.ID != s.ID || !snap.ReadOnly() {
		t.Fatalf("SnapshotInfo = %+v, %v", info, ok)
	}
	if !bytes.Equal(mustRead(t, snap, "a"), a) || !bytes.Equal(mustRead(t, snap, "d/b"), b) {
		t.Fatal("the snapshot reads the wrong contents")
	}
	if ls, _ := snap.List(ctx, "/"); !slices.Equal(entryNames(ls), []string{"a", "c", "d"}) {
		t.Fatalf("snapshot root = %v", entryNames(ls))
	}
	if e, err := snap.Stat(ctx, "d/b"); err != nil || e.Mode != 0o600 || e.Size != 100 {
		t.Fatalf("snapshot d/b = %+v, %v", e, err)
	}
	cEntry, _ := snap.Stat(ctx, "c")
	if p, err := snap.PathOf(ctx, cEntry.ID); err != nil || p != "/c" {
		t.Fatalf("PathOf in the snapshot = %q, %v", p, err)
	}
	if p, err := v.PathOf(ctx, cEntry.ID); err != nil || p != "/d/c" {
		t.Fatalf("PathOf now = %q, %v", p, err)
	}
	if _, err := snap.Stat(ctx, "e"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a file made after the snapshot: %v", err)
	}
	if ls, _ := v.List(ctx, "/"); !slices.Equal(entryNames(ls), []string{"a", "d", "e"}) {
		t.Fatalf("live root = %v", entryNames(ls))
	}
	if got := mustRead(t, v, "a"); bytes.Equal(got, a) || !bytes.Equal(got[tBlock:2*tBlock], pattern(tBlock, 9)) {
		t.Fatal("the live file did not change")
	}

	// A snapshot changes nothing.
	for name, err := range map[string]error{
		"write":    snap.WriteFile(ctx, "a", []byte("x"), 0o644),
		"mkdir":    snap.Mkdir(ctx, "z", 0o755),
		"mkdirall": snap.MkdirAll(ctx, "z/y", 0o755),
		"remove":   snap.Remove(ctx, "a"),
		"removeal": snap.RemoveAll(ctx, "d"),
		"rename":   snap.Rename(ctx, "a", "z"),
		"chmod":    snap.Chmod(ctx, "a", 0o600),
		"chtimes":  snap.Chtimes(ctx, "a", time.Now()),
		"truncate": snap.Truncate(ctx, "a", 1),
		"open rw":  func() error { _, err := snap.OpenFile(ctx, "a", os.O_RDWR, 0); return err }(),
		"create":   func() error { _, err := snap.Create(ctx, "new"); return err }(),
		"restore":  func() error { _, err := snap.Restore(sysCtx, s.ID, "a", true); return err }(),
	} {
		if !errors.Is(err, ErrReadOnly) || !errors.Is(err, fs.ErrPermission) {
			t.Errorf("%s on a snapshot: %v", name, err)
		}
	}
	if !bytes.Equal(mustRead(t, snap, "a"), a) {
		t.Fatal("snapshot changed")
	}

	// Only snapshots hold the replaced block and b.
	if held, err := x.fs.SnapshotSpace(ctx, "v"); err != nil || held != tBlock+100 {
		t.Fatalf("SnapshotSpace = %d, %v; want %d", held, err, tBlock+100)
	}
	other := x.volume("w", 0)
	if _, err := other.Snapshot(ctx, s.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("another volume's snapshot: %v", err)
	}
	if list, err := x.fs.Snapshots(ctx, "v"); err != nil || len(list) != 1 || list[0] != s {
		t.Fatalf("Snapshots = %+v, %v", list, err)
	}
}

// TestSnapshotKeepsBlocksUntilDeleted checks the space side end to end:
// purging leaves what a snapshot holds in the pool, and deleting the
// snapshot lets the purge take it.
func TestSnapshotKeepsBlocksUntilDeleted(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	old := pattern(2*tBlock, 5)
	v.WriteFile(ctx, "f", old, 0o644)
	s, _ := x.fs.TakeSnapshot(ctx, "v", "")
	v.WriteFile(ctx, "f", pattern(2*tBlock, 6), 0o644)
	v.Remove(ctx, "f")
	x.clock.advance(2 * time.Hour)
	if _, err := x.fs.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	snap, _ := v.Snapshot(ctx, s.ID)
	if !bytes.Equal(mustRead(t, snap, "f"), old) {
		t.Fatal("purge took blocks a snapshot holds")
	}
	stored := len(x.store.ids())
	if err := x.fs.DeleteSnapshot(ctx, "v", s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := snap.Stat(ctx, "f"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleted snapshot still reads: %v", err)
	}
	x.clock.advance(2 * time.Hour)
	if n, err := x.fs.Purge(ctx); err != nil || n != 2 || len(x.store.ids()) != stored-2 {
		t.Fatalf("purge after deleting the snapshot: %d, %v; %d blocks left of %d", n, err, len(x.store.ids()), stored)
	}
	if err := x.fs.DeleteSnapshot(ctx, "v", s.ID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleting it again: %v", err)
	}
}

// TestSnapshotHoldsCommittedData: writes a handle still buffers are not
// in a snapshot.
func TestSnapshotHoldsCommittedData(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(ctx, "f", pattern(50, 1), 0o644)
	f, _ := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	f.WriteAt(pattern(50, 2), 0)
	s, _ := x.fs.TakeSnapshot(ctx, "v", "")
	f.Close()
	snap, _ := v.Snapshot(ctx, s.ID)
	if !bytes.Equal(mustRead(t, snap, "f"), pattern(50, 1)) || !bytes.Equal(mustRead(t, v, "f"), pattern(50, 2)) {
		t.Fatal("buffered writes leaked into the snapshot, or were lost")
	}
}

func TestRestore(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.TimeZone = time.UTC })
	v := x.volume("v", 0)
	v.MkdirAll(ctx, "docs/sub", 0o755)
	v.WriteFile(ctx, "docs/report.txt", pattern(300, 1), 0o640)
	v.WriteFile(ctx, "docs/sub/n", pattern(20, 2), 0o644)
	v.WriteFile(ctx, "top", pattern(10, 3), 0o644)
	s, _ := x.fs.TakeSnapshot(ctx, "v", "")
	x.clock.advance(time.Minute)

	// Ransomware: everything rewritten, a folder deleted.
	v.WriteFile(ctx, "docs/report.txt", pattern(300, 9), 0o640)
	v.WriteFile(ctx, "top", pattern(10, 9), 0o644)
	v.RemoveAll(ctx, "docs/sub")
	v.WriteFile(ctx, "ransom.txt", []byte("pay"), 0o644)
	puts := x.store.putCount()

	// A copy beside the file, keeping its extension.
	got, err := v.Restore(sysCtx, s.ID, "docs/report.txt", false)
	if err != nil || got != "/docs/report (restored 2026-11-26 12.00).txt" {
		t.Fatalf("Restore copy = %q, %v", got, err)
	}
	if !bytes.Equal(mustRead(t, v, got), pattern(300, 1)) || !bytes.Equal(mustRead(t, v, "docs/report.txt"), pattern(300, 9)) {
		t.Fatal("copy wrong, or the original changed")
	}
	if e, _ := v.Stat(ctx, got); e.Mode != 0o640 {
		t.Fatalf("restored mode = %v", e.Mode)
	}
	if again, err := v.Restore(sysCtx, s.ID, "docs/report.txt", false); err != nil || again != "/docs/report (restored 2026-11-26 12.00, 2).txt" {
		t.Fatalf("second copy = %q, %v", again, err)
	}
	// A deleted folder, back in place, its parents recreated as needed.
	if got, err := v.Restore(sysCtx, s.ID, "docs/sub", true); err != nil || got != "/docs/sub" {
		t.Fatalf("Restore folder = %q, %v", got, err)
	}
	if !bytes.Equal(mustRead(t, v, "docs/sub/n"), pattern(20, 2)) {
		t.Fatal("restored folder content")
	}
	// The whole volume.
	if _, err := v.Restore(sysCtx, s.ID, "/", true); err != nil {
		t.Fatal(err)
	}
	if ls, _ := v.List(ctx, "/"); !slices.Equal(entryNames(ls), []string{"docs", "top"}) {
		t.Fatalf("after restoring the volume: %v", entryNames(ls))
	}
	if ls, _ := v.List(ctx, "docs"); !slices.Equal(entryNames(ls), []string{"report.txt", "sub"}) {
		t.Fatalf("docs after restoring the volume: %v", entryNames(ls))
	}
	if !bytes.Equal(mustRead(t, v, "docs/report.txt"), pattern(300, 1)) || !bytes.Equal(mustRead(t, v, "top"), pattern(10, 3)) {
		t.Fatal("volume restore contents")
	}
	if x.store.putCount() != puts {
		t.Fatalf("restores stored %d blocks; they should reuse the snapshot's", x.store.putCount()-puts)
	}

	// Each replacing restore kept how things were, so it can be undone.
	list, _ := x.fs.Snapshots(ctx, "v")
	if len(list) != 3 || list[0].Name != beforeRestore || !list[0].Auto || list[1].Name != beforeRestore {
		t.Fatalf("snapshots after two replacing restores = %+v", list)
	}
	undo, _ := v.Snapshot(ctx, list[0].ID)
	if !bytes.Equal(mustRead(t, undo, "ransom.txt"), []byte("pay")) {
		t.Fatal("the snapshot before the restore lost the state it replaced")
	}

	// The root as a folder of its own.
	if got, err := v.Restore(sysCtx, s.ID, "/", false); err != nil || got != "/Restored 2026-11-26 12.00" {
		t.Fatalf("Restore root copy = %q, %v", got, err)
	}
	if !bytes.Equal(mustRead(t, v, "Restored 2026-11-26 12.00/docs/sub/n"), pattern(20, 2)) {
		t.Fatal("restored root copy content")
	}

	for name, err := range map[string]error{
		"missing path":     func() error { _, err := v.Restore(sysCtx, s.ID, "nope", false); return err }(),
		"missing snapshot": func() error { _, err := v.Restore(sysCtx, 999, "top", false); return err }(),
	} {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestRestoreRespectsQuota(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 250)
	v.WriteFile(ctx, "f", pattern(200, 1), 0o644)
	s, _ := x.fs.TakeSnapshot(ctx, "v", "")
	if _, err := v.Restore(sysCtx, s.ID, "f", false); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("a copy over the quota: %v", err)
	}
	if _, err := v.Restore(sysCtx, s.ID, "f", true); err != nil {
		t.Fatalf("replacing changes nothing net: %v", err)
	}
}

func TestRestoredName(t *testing.T) {
	at := time.Date(2026, 11, 27, 9, 5, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		dir  bool
		n    int
		want string
	}{
		{"report.docx", false, 1, "report (restored 2026-11-27 09.05).docx"},
		{"photos.2024", true, 1, "photos.2024 (restored 2026-11-27 09.05)"},
		{".bashrc", false, 1, ".bashrc (restored 2026-11-27 09.05)"},
		{"notes", false, 3, "notes (restored 2026-11-27 09.05, 3)"},
		{"", true, 1, "Restored 2026-11-27 09.05"},
		{"", true, 2, "Restored 2026-11-27 09.05, 2"},
	} {
		if got := restoredName(c.name, c.dir, at, c.n); got != c.want {
			t.Errorf("restoredName(%q) = %q, want %q", c.name, got, c.want)
		}
	}
	long := restoredName(strings.Repeat("é", 200)+".txt", false, at, 1)
	if len(long) > 255 || !strings.HasSuffix(long, ").txt") || !utf8Valid(long) {
		t.Fatalf("long name = %d bytes, %q", len(long), long[len(long)-20:])
	}
}

func utf8Valid(s string) bool { return strings.ToValidUTF8(s, "�") == s }

func TestSnapshotLocksAndPolicy(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	for _, bad := range []Policy{{Hourly: -1}, {Daily: maxKeep + 1}, {LockDays: -1}, {LockDays: maxLockDays + 1}} {
		if err := x.fs.SetPolicy(ctx, "v", bad); !errors.Is(err, fs.ErrInvalid) {
			t.Errorf("SetPolicy(%+v): %v", bad, err)
		}
	}
	if err := x.fs.SetPolicy(ctx, "nope", Policy{}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("SetPolicy on a missing volume: %v", err)
	}
	if info, _ := v.Info(ctx); info.Policy != DefaultPolicy {
		t.Fatalf("new volume's policy = %+v", info.Policy)
	}
	if err := x.fs.SetPolicy(ctx, "v", Policy{Daily: 7, LockDays: 2}); err != nil {
		t.Fatal(err)
	}
	s, err := x.fs.TakeSnapshot(ctx, "v", "")
	if err != nil || !s.LockedUntil.Equal(x.clock.now().Add(48*time.Hour)) {
		t.Fatalf("locked snapshot = %+v, %v", s, err)
	}
	// Lowering the setting unlocks nothing already taken.
	x.fs.SetPolicy(ctx, "v", Policy{Daily: 7})
	if err := x.fs.DeleteSnapshot(ctx, "v", s.ID); !errors.Is(err, ErrLocked) {
		t.Fatalf("deleted a locked snapshot: %v", err)
	}
	if err := x.fs.DeleteVolume(ctx, "v"); !errors.Is(err, ErrLocked) {
		t.Fatalf("deleted a volume with a locked snapshot: %v", err)
	}
	x.clock.advance(48 * time.Hour)
	if err := x.fs.DeleteSnapshot(ctx, "v", s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.fs.TakeSnapshot(ctx, "v", strings.Repeat("n", maxSnapName+1)); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("long name: %v", err)
	}
	if _, err := x.fs.TakeSnapshot(ctx, "v", "a\nb"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("control character: %v", err)
	}
	if err := x.fs.DeleteVolume(ctx, "v"); err != nil {
		t.Fatal(err)
	}
}

// TestSchedule runs the schedule every hour for three days and checks what
// it keeps, that it leaves snapshots taken by hand and locked ones alone,
// and that a volume with the schedule off keeps what it has.
func TestSchedule(t *testing.T) {
	x := newFixture(t, func(o *Options) { o.TimeZone = time.UTC })
	x.volume("v", 0)
	x.volume("off", 0)
	x.fs.SetPolicy(ctx, "v", Policy{Hourly: 3, Daily: 2})
	x.fs.SetPolicy(ctx, "off", Policy{})
	manual, _ := x.fs.TakeSnapshot(ctx, "v", "mine")
	offManual, _ := x.fs.TakeSnapshot(ctx, "off", "")

	r, err := x.fs.RunSchedule(ctx)
	if err != nil || r != (ScheduleReport{Taken: 1}) {
		t.Fatalf("first run = %+v, %v", r, err)
	}
	x.clock.advance(30 * time.Minute)
	if r, _ := x.fs.RunSchedule(ctx); r != (ScheduleReport{}) {
		t.Fatalf("a second run in the same hour = %+v", r)
	}
	// 2026-11-26 12:30 onwards, hourly, until 2026-11-29 11:30.
	var locked Snapshot
	for h := 1; h < 72; h++ {
		x.clock.advance(time.Hour)
		if h == 40 { // lock what is taken for a while
			x.fs.SetPolicy(ctx, "v", Policy{Hourly: 3, Daily: 2, LockDays: 1})
		}
		if _, err := x.fs.RunSchedule(ctx); err != nil {
			t.Fatal(err)
		}
		if h == 40 {
			list, _ := x.fs.Snapshots(ctx, "v")
			locked = list[0]
			x.fs.SetPolicy(ctx, "v", Policy{Hourly: 3, Daily: 2})
		}
	}
	list, _ := x.fs.Snapshots(ctx, "v")
	var times []string
	for _, s := range list {
		times = append(times, s.Created.Format("01-02 15"))
	}
	// Hourly: the last three hours; daily: today's newest and yesterday's
	// last; plus the snapshot taken by hand. The locked one ran out.
	want := []string{"11-29 11", "11-29 10", "11-29 09", "11-28 23", "11-26 12"}
	if !slices.Equal(times, want) {
		t.Fatalf("kept %v, want %v", times, want)
	}
	if list[len(list)-1] != manual {
		t.Fatal("the schedule deleted a snapshot taken by hand")
	}
	if !locked.LockedUntil.After(time.Time{}) {
		t.Fatal("no locked snapshot was taken")
	}

	// A lock holds a snapshot past its schedule.
	x.fs.SetPolicy(ctx, "v", Policy{Hourly: 1, LockDays: 1})
	x.clock.advance(time.Hour)
	x.fs.RunSchedule(ctx)
	lockedNow, _ := x.fs.Snapshots(ctx, "v")
	x.fs.SetPolicy(ctx, "v", Policy{Hourly: 1})
	x.clock.advance(time.Hour)
	x.fs.RunSchedule(ctx)
	list, _ = x.fs.Snapshots(ctx, "v")
	if !slices.ContainsFunc(list, func(s Snapshot) bool { return s.ID == lockedNow[0].ID }) {
		t.Fatal("the schedule deleted a locked snapshot")
	}
	x.clock.advance(24 * time.Hour)
	x.fs.RunSchedule(ctx)
	list, _ = x.fs.Snapshots(ctx, "v")
	if slices.ContainsFunc(list, func(s Snapshot) bool { return s.ID == lockedNow[0].ID }) || len(list) != 2 {
		t.Fatalf("after its lock ran out: %+v", list)
	}

	if off, _ := x.fs.Snapshots(ctx, "off"); len(off) != 1 || off[0] != offManual {
		t.Fatalf("a volume with the schedule off: %+v", off)
	}
}

// TestScheduleTimeZone: days start at midnight where the server is.
func TestScheduleTimeZone(t *testing.T) {
	nz := time.FixedZone("NZDT", 13*3600)
	p := Policy{Daily: 5}
	// 10:59 and 11:01 UTC are either side of midnight in NZDT.
	before := Snapshot{ID: 1, Auto: true, Created: time.Date(2026, 11, 26, 10, 59, 0, 0, time.UTC)}
	after := time.Date(2026, 11, 26, 11, 1, 0, 0, time.UTC)
	if !due(p, []Snapshot{before}, after, nz) || due(p, []Snapshot{before}, after, time.UTC) {
		t.Fatal("days begin at the wrong midnight")
	}
	if !due(p, nil, after, time.UTC) || due(Policy{}, nil, after, time.UTC) {
		t.Fatal("due with no snapshots, or with the schedule off")
	}
	a := Snapshot{ID: 2, Auto: true, Created: after}
	if keep := retain(p, []Snapshot{a, before}, nz); !keep[1] || !keep[2] {
		t.Fatalf("NZDT keeps %v; both are newest of their day", keep)
	}
	if keep := retain(p, []Snapshot{a, before}, time.UTC); keep[1] || !keep[2] {
		t.Fatalf("UTC keeps %v; one day, one snapshot", keep)
	}
}
