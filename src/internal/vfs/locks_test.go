package vfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"
)

// Locks across protocols (ADR-0028).

var (
	viaSMB    = WithActor(ctx, Actor{System: true, Protocol: "smb"})
	viaWebDAV = WithActor(ctx, Actor{System: true, Protocol: "webdav"})
	viaSFTP   = WithActor(ctx, Actor{System: true, Protocol: "sftp"})
	viaNone   = WithActor(ctx, Actor{System: true})
)

func smbOwner(id uint64) LockOwner { return LockOwner{Protocol: "smb", ID: id} }

func lockOn(t *testing.T, v *Volume, p string) int64 {
	t.Helper()
	if err := v.WriteFile(sysCtx, p, pattern(1000, 1), 0o644); err != nil {
		t.Fatal(err)
	}
	e, err := v.Stat(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	return e.ID
}

func refused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrLockConflict) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("%s: %v, want ErrLockConflict", what, err)
	}
}

func readAt(v *Volume, c context.Context, p string, off, n int64) error {
	f, err := v.Open(c, p)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.ReadAtContext(c, make([]byte, n), off)
	if err == io.EOF {
		err = nil
	}
	return err
}

func writeAt(v *Volume, c context.Context, p string, off, n int64) error {
	f, err := v.OpenFile(c, p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteAtContext(c, make([]byte, n), off); err != nil {
		f.Abort()
		return err
	}
	return f.Close()
}

func TestLockConflicts(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/a")
	lk := func(owner uint64, kind LockKind, start, end int64) error {
		return v.Lock(ctx, id, Lock{Owner: smbOwner(owner), Kind: kind, Start: start, End: end}, false)
	}
	ok(t, "1 shared 0-9", lk(1, SharedLock, 0, 9))
	ok(t, "2 shared 5-14", lk(2, SharedLock, 5, 14))
	refused(t, "3 exclusive 9-9", lk(3, ExclusiveLock, 9, 9))
	ok(t, "3 exclusive 15-20", lk(3, ExclusiveLock, 15, 20))
	refused(t, "1 shared 20-30", lk(1, SharedLock, 20, 30))
	// An owner's own locks give way: 1 turns 0-9 exclusive only where
	// nobody else shares it.
	refused(t, "1 exclusive 0-9 over 2's shared", lk(1, ExclusiveLock, 0, 9))
	ok(t, "1 exclusive 0-4", lk(1, ExclusiveLock, 0, 4))
	refused(t, "2 shared 4-4", lk(2, SharedLock, 4, 4))
	// Unlocking the middle of a lock splits it.
	v.Unlock(id, smbOwner(3), 17, 18)
	ok(t, "4 exclusive 17-18", lk(4, ExclusiveLock, 17, 18))
	refused(t, "4 exclusive 16-16", lk(4, ExclusiveLock, 16, 16))
	refused(t, "4 exclusive 19-19", lk(4, ExclusiveLock, 19, 19))
	// A shared lock over the owner's own exclusive one turns it shared.
	ok(t, "5 exclusive 30-39", lk(5, ExclusiveLock, 30, 39))
	refused(t, "6 shared 35-35", lk(6, SharedLock, 35, 35))
	ok(t, "5 shared 30-39", lk(5, SharedLock, 30, 39))
	ok(t, "6 shared 35-35 once 5 shares", lk(6, SharedLock, 35, 35))
	// A WebDAV lock conflicts with every other lock, and they with it.
	dav := Lock{Owner: LockOwner{Protocol: "webdav", ID: 1}, Kind: WriteLock, Start: 0, End: MaxOffset}
	refused(t, "WebDAV lock over SMB locks", v.Lock(ctx, id, dav, false))
	for _, o := range []uint64{1, 2, 3, 4, 5, 6} {
		v.Unlock(id, smbOwner(o), 0, MaxOffset)
	}
	ok(t, "WebDAV lock alone", v.Lock(ctx, id, dav, false))
	refused(t, "shared lock under a WebDAV lock", lk(1, SharedLock, 500, 500))
	if err := lk(1, SharedLock, 5, 4); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("end before start: %v", err)
	}
}

func TestLocksBindOtherProtocols(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/a")
	ok(t, "exclusive 100-199", v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: ExclusiveLock, Start: 100, End: 199}, false))
	ok(t, "shared 300-399", v.Lock(ctx, id, Lock{Owner: smbOwner(2), Kind: SharedLock, Start: 300, End: 399}, false))
	for _, c := range []struct {
		name string
		ctx  context.Context
	}{{"WebDAV", viaWebDAV}, {"SFTP", viaSFTP}, {"no protocol", viaNone}} {
		refused(t, c.name+" reads an exclusive range", readAt(v, c.ctx, "/a", 150, 10))
		refused(t, c.name+" reads across it", readAt(v, c.ctx, "/a", 0, 101))
		ok(t, c.name+" reads up to it", readAt(v, c.ctx, "/a", 0, 100))
		ok(t, c.name+" reads a shared range", readAt(v, c.ctx, "/a", 300, 100))
		refused(t, c.name+" writes an exclusive range", writeAt(v, c.ctx, "/a", 199, 1))
		refused(t, c.name+" writes a shared range", writeAt(v, c.ctx, "/a", 350, 1))
		ok(t, c.name+" writes elsewhere", writeAt(v, c.ctx, "/a", 200, 100))
		refused(t, c.name+" truncates", v.Truncate(c.ctx, "/a", 350))
		refused(t, c.name+" opens truncating", func() error {
			_, err := v.OpenFile(c.ctx, "/a", os.O_WRONLY|os.O_TRUNC, 0)
			return err
		}())
		refused(t, c.name+" removes", v.Remove(c.ctx, "/a"))
		refused(t, c.name+" renames", v.Rename(c.ctx, "/a", "/b"))
	}
	// Reads past the end stop at it: a lock beyond the end refuses nothing.
	ok(t, "exclusive past the end", v.Lock(ctx, id, Lock{Owner: smbOwner(3), Kind: ExclusiveLock, Start: 5000, End: MaxOffset}, false))
	ok(t, "read to the end", readAt(v, viaWebDAV, "/a", 900, 4096))
	refused(t, "write growing into it", writeAt(v, viaWebDAV, "/a", 4999, 2))
	ok(t, "growing short of it", v.Truncate(viaWebDAV, "/a", 4999))
	refused(t, "growing into it", v.Truncate(viaWebDAV, "/a", 5001))
	// The lock's own protocol is not refused: its server decides.
	ok(t, "SMB reads", readAt(v, viaSMB, "/a", 150, 10))
	ok(t, "SMB writes", writeAt(v, viaSMB, "/a", 150, 10))
	// A WebDAV lock lets others read, not write.
	b := lockOn(t, v, "/b")
	ok(t, "WebDAV lock", v.Lock(ctx, b, Lock{Owner: LockOwner{Protocol: "webdav", ID: 7}, Kind: WriteLock, End: MaxOffset}, false))
	ok(t, "SMB reads a WebDAV-locked file", readAt(v, viaSMB, "/b", 0, 1000))
	refused(t, "SMB writes a WebDAV-locked file", writeAt(v, viaSMB, "/b", 0, 1))
	ok(t, "WebDAV writes its own", writeAt(v, viaWebDAV, "/b", 0, 1))
	refused(t, "SMB renames onto it", v.Rename(viaSMB, "/a", "/b"))
	// Released, the file is free again.
	v.Unlock(b, LockOwner{Protocol: "webdav", ID: 7}, 0, MaxOffset)
	ok(t, "SMB writes once unlocked", writeAt(v, viaSMB, "/b", 0, 1))
}

func TestLocksInFolders(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	ok(t, "mkdir", v.MkdirAll(sysCtx, "/d/e", 0o755))
	id := lockOn(t, v, "/d/e/f")
	lockOn(t, v, "/d/g")
	ok(t, "lock", v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: SharedLock, Start: 0, End: 0}, false))
	refused(t, "remove the folder", v.RemoveAll(viaSFTP, "/d"))
	refused(t, "rename the folder", v.Rename(viaSFTP, "/d", "/x"))
	refused(t, "empty the volume", v.RemoveAll(viaSFTP, "/"))
	ok(t, "remove a file beside it", v.Remove(viaSFTP, "/d/g"))
	ok(t, "SMB renames the folder", v.Rename(viaSMB, "/d", "/x"))
	// Its other names lock with it: a hard link elsewhere.
	ok(t, "link", v.Link(sysCtx, "/x/e/f", "/h"))
	refused(t, "remove the other name", v.Remove(viaSFTP, "/h"))
	v.Unlock(id, smbOwner(1), 0, MaxOffset)
	ok(t, "remove once unlocked", v.RemoveAll(viaSFTP, "/x"))
}

func TestLockExpiry(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/a")
	dav := Lock{Owner: LockOwner{Protocol: "webdav", ID: 1}, Kind: WriteLock, End: MaxOffset, Expires: x.clock.now().Add(time.Minute)}
	ok(t, "lock", v.Lock(ctx, id, dav, false))
	refused(t, "write", writeAt(v, viaSMB, "/a", 0, 1))
	x.clock.advance(time.Minute)
	ok(t, "write once expired", writeAt(v, viaSMB, "/a", 0, 1))
	ok(t, "lock once expired", v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: ExclusiveLock, End: 10}, false))
	if n := x.fs.filelocks.files.Load(); n != 1 {
		t.Fatalf("files with locks = %d, want 1", n)
	}
	v.Unlock(id, smbOwner(1), 0, MaxOffset)
	if n := x.fs.filelocks.files.Load(); n != 0 {
		t.Fatalf("files with locks = %d, want 0", n)
	}
}

func TestLockWait(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/a")
	ok(t, "lock", v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: ExclusiveLock, End: 10}, false))
	got := make(chan error, 1)
	go func() { got <- v.Lock(ctx, id, Lock{Owner: smbOwner(2), Kind: SharedLock, Start: 5, End: 5}, true) }()
	select {
	case err := <-got:
		t.Fatalf("waiting lock returned at once: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	v.Unlock(id, smbOwner(1), 0, 7) // the part it waits for goes
	select {
	case err := <-got:
		ok(t, "waited lock", err)
	case <-time.After(700 * time.Millisecond): // woken, not found by looking again
		t.Fatal("waiting lock not granted")
	}
	// A wait ends with its context.
	c, cancel := context.WithCancel(ctx)
	go func() { got <- v.Lock(c, id, Lock{Owner: smbOwner(3), Kind: ExclusiveLock, Start: 5, End: 5}, true) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait = %v", err)
	}
}

func TestTestLock(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/a")
	ok(t, "exclusive", v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: ExclusiveLock, Start: 0, End: 9}, false))
	ok(t, "shared", v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: SharedLock, Start: 20, End: 29}, false))
	ok(t, "WebDAV", v.Lock(ctx, lockOn(t, v, "/b"), Lock{Owner: LockOwner{Protocol: "webdav", ID: 1}, Kind: WriteLock, End: MaxOffset}, false))
	b, _ := v.Stat(ctx, "/b")
	for _, c := range []struct {
		id   int64
		l    Lock
		want bool
	}{
		{id, Lock{Owner: smbOwner(2), Kind: SharedLock, Start: 9, End: 9}, true},
		{id, Lock{Owner: smbOwner(1), Kind: ExclusiveLock, Start: 0, End: 30}, false}, // its own
		{id, Lock{Owner: smbOwner(2), Kind: SharedLock, Start: 20, End: 20}, false},
		{id, Lock{Owner: smbOwner(2), Kind: ExclusiveLock, Start: 25, End: 40}, true},
		{id, Lock{Owner: smbOwner(2), Kind: ExclusiveLock, Start: 10, End: 19}, false},
		{b.ID, Lock{Owner: smbOwner(2), Kind: SharedLock, Start: 0, End: 0}, false}, // reading is fine
		{b.ID, Lock{Owner: smbOwner(2), Kind: ExclusiveLock, Start: 0, End: 0}, true},
	} {
		if _, got := v.TestLock(c.id, c.l); got != c.want {
			t.Errorf("TestLock(%d, %+v) = %v, want %v", c.id, c.l, got, c.want)
		}
	}
}

func TestSnapshotsIgnoreLocks(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/a")
	s, err := x.fs.TakeSnapshot(ctx, "v", "")
	ok(t, "snapshot", err)
	snap, err := v.Snapshot(ctx, s.ID)
	ok(t, "view", err)
	ok(t, "live lock", v.Lock(ctx, id, Lock{Owner: smbOwner(1), Kind: ExclusiveLock, End: MaxOffset}, false))
	ok(t, "read the snapshot's copy", readAt(snap, viaWebDAV, "/a", 0, 10))
	ok(t, "lock in the snapshot", snap.Lock(ctx, id, Lock{Owner: smbOwner(2), Kind: ExclusiveLock, End: MaxOffset}, false))
	if _, held := snap.TestLock(id, Lock{Owner: smbOwner(2), Kind: ExclusiveLock, End: 0}); held {
		t.Fatal("a snapshot's file shows the live file's lock")
	}
}

func TestLocksConcurrently(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	id := lockOn(t, v, "/a")
	var wg sync.WaitGroup
	var mu sync.Mutex
	held := map[int64]uint64{} // byte -> exclusive owner, checked as they lock
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o := smbOwner(uint64(w + 1))
			r := rand.New(rand.NewSource(int64(w)))
			for range 300 {
				start := r.Int63n(64)
				end := start + r.Int63n(8)
				if err := v.Lock(ctx, id, Lock{Owner: o, Kind: ExclusiveLock, Start: start, End: end}, false); err != nil {
					continue
				}
				mu.Lock()
				for b := start; b <= end; b++ {
					if h, ok := held[b]; ok && h != o.ID {
						t.Errorf("byte %d held by %d and %d", b, h, o.ID)
					}
					held[b] = o.ID
				}
				mu.Unlock()
				readAt(v, viaWebDAV, "/a", start, 1)
				mu.Lock()
				for b := start; b <= end; b++ {
					delete(held, b)
				}
				mu.Unlock()
				v.Unlock(id, o, start, end)
			}
		}()
	}
	wg.Wait()
	if n := x.fs.filelocks.files.Load(); n != 0 {
		t.Fatalf("files with locks = %d after every unlock", n)
	}
}

func TestChanges(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	var mu sync.Mutex
	var got []Change
	stop := x.fs.Watch(func(c Change) {
		mu.Lock()
		got = append(got, c)
		mu.Unlock()
	})
	take := func() []Change {
		mu.Lock()
		defer mu.Unlock()
		out := got
		got = nil
		return out
	}
	expect := func(what string, want ...Change) {
		t.Helper()
		have := take()
		if len(have) != len(want) {
			t.Fatalf("%s: changes %+v, want %+v", what, have, want)
		}
		for i := range want {
			if have[i] != want[i] {
				t.Fatalf("%s: change %d = %+v, want %+v", what, i, have[i], want[i])
			}
		}
	}
	root, _ := v.Stat(ctx, "/")
	ok(t, "mkdir", v.Mkdir(viaWebDAV, "/d", 0o755))
	expect("mkdir", Change{Protocol: "webdav", Dir: root.ID, Name: "d"})
	d, _ := v.Stat(ctx, "/d")
	ok(t, "write", v.WriteFile(viaSFTP, "/d/f", []byte("hello"), 0o644))
	f, _ := v.Stat(ctx, "/d/f")
	expect("create and write", Change{Protocol: "sftp", Dir: d.ID, Name: "f"}, Change{Protocol: "sftp", Inode: f.ID, Content: true})
	ok(t, "chtimes", v.Chtimes(viaSMB, "/d/f", time.Unix(1, 0)))
	expect("chtimes", Change{Protocol: "smb", Inode: f.ID})
	ok(t, "link", v.Link(viaSMB, "/d/f", "/g"))
	expect("link", Change{Protocol: "smb", Dir: root.ID, Name: "g", Inode: f.ID})
	ok(t, "remove one name", v.Remove(viaSMB, "/g"))
	expect("remove one name", Change{Protocol: "smb", Dir: root.ID, Name: "g", Inode: f.ID, Removed: true})
	ok(t, "rename", v.Rename(viaNone, "/d/f", "/h"))
	expect("rename", Change{Dir: root.ID, Name: "h", Inode: f.ID, OldDir: d.ID, OldName: "f"})
	ok(t, "xattr", v.SetXattr(viaNone, "/h", "user.x", []byte("1"), XattrAny))
	expect("xattr", Change{Inode: f.ID})
	ok(t, "remove", v.Remove(viaNone, "/h"))
	expect("remove", Change{Dir: root.ID, Name: "h", Inode: f.ID, Removed: true, Gone: true})
	ok(t, "removeall", v.RemoveAll(viaNone, "/d"))
	expect("removeall", Change{Dir: root.ID, Name: "d", Inode: d.ID, Removed: true, IsDir: true, Gone: true})
	// Refused changes are not told.
	if err := v.Remove(viaNone, "/nothing"); err == nil {
		t.Fatal("removed nothing")
	}
	expect("nothing")
	stop()
	ok(t, "mkdir unwatched", v.Mkdir(viaNone, "/e", 0o755))
	expect("after stop")
}
