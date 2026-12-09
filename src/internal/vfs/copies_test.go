package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/meta"
)

// Copies in a volume (ADR-0062).

func used(t *testing.T, v *Volume) int64 {
	t.Helper()
	in, err := v.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return in.Used
}

func TestCopy(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(ctx, "docs/sub", 0o755)
	v.WriteFile(ctx, "docs/report.pdf", pattern(300, 1), 0o640)
	v.WriteFile(ctx, "docs/sub/n", pattern(20, 2), 0o644)
	if err := v.Symlink(ctx, "../report.pdf", "docs/sub/l"); err != nil {
		t.Fatal(err)
	}
	if err := v.SetXattr(ctx, "docs/report.pdf", "user.tag", []byte("blue"), XattrAny); err != nil {
		t.Fatal(err)
	}
	orig, _ := v.Stat(ctx, "docs/report.pdf")
	x.clock.advance(time.Hour)
	puts, before := x.store.putCount(), used(t, v)

	// A file beside itself, numbered; then again.
	got, err := v.Copy(ctx, "docs/report.pdf", "docs")
	if err != nil || got != "/docs/report (2).pdf" {
		t.Fatalf("Copy = %q, %v", got, err)
	}
	if again, err := v.Copy(ctx, "/docs/report.pdf", "/docs/"); err != nil || again != "/docs/report (3).pdf" {
		t.Fatalf("second Copy = %q, %v", again, err)
	}
	if !bytes.Equal(mustRead(t, v, got), pattern(300, 1)) {
		t.Fatal("the copy's content")
	}
	e, _ := v.Stat(ctx, got)
	if e.ID == orig.ID || e.Mode != 0o640 || !e.ModTime.Equal(orig.ModTime) {
		t.Errorf("copy = %+v; original %+v", e, orig)
	}
	if b, err := v.GetXattr(ctx, got, "user.tag"); err != nil || string(b) != "blue" {
		t.Errorf("the copy's attribute = %q, %v", b, err)
	}
	if u := used(t, v); u != before+600 {
		t.Errorf("used %d after two copies of 300 bytes; was %d", u, before)
	}

	// A folder, everything below it included.
	if got, err := v.Copy(ctx, "docs", "/"); err != nil || got != "/docs (2)" {
		t.Fatalf("Copy folder = %q, %v", got, err)
	}
	if !bytes.Equal(mustRead(t, v, "docs (2)/sub/n"), pattern(20, 2)) || !bytes.Equal(mustRead(t, v, "docs (2)/report (3).pdf"), pattern(300, 1)) {
		t.Fatal("the folder copy's content")
	}
	if l, err := v.Readlink(ctx, "docs (2)/sub/l"); err != nil || l != "../report.pdf" {
		t.Errorf("the copied link = %q, %v", l, err)
	}
	if n := x.store.putCount() - puts; n != 0 {
		t.Fatalf("copies stored %d blocks; they should share the originals'", n)
	}

	// The copy is a file of its own.
	v.WriteFile(ctx, got, []byte("changed"), 0o644)
	if !bytes.Equal(mustRead(t, v, "docs/report.pdf"), pattern(300, 1)) {
		t.Fatal("changing the copy changed the original")
	}

	for name, c := range map[string]struct {
		from, into string
		want       error
	}{
		"into itself":      {"docs", "docs", fs.ErrInvalid},
		"below itself":     {"docs", "docs/sub", fs.ErrInvalid},
		"the root":         {"/", "docs", fs.ErrInvalid},
		"into a file":      {"docs/sub/n", "docs/report.pdf", ErrNotDir},
		"nothing there":    {"nope", "docs", fs.ErrNotExist},
		"no folder there":  {"docs/sub/n", "nope", fs.ErrNotExist},
		"into the uploads": {"docs/sub/n", UploadArea, fs.ErrNotExist},
	} {
		if _, err := v.Copy(ctx, c.from, c.into); !errors.Is(err, c.want) {
			t.Errorf("%s: %v; want %v", name, err, c.want)
		}
	}
	if ls, _ := v.List(ctx, "docs/sub"); len(ls) != 2 {
		t.Errorf("a failed copy left %v", entryNames(ls))
	}
}

func TestCopyRespectsQuota(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 250)
	v.WriteFile(ctx, "f", pattern(200, 1), 0o644)
	if _, err := v.Copy(ctx, "f", "/"); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("a copy over the quota: %v", err)
	}
	if _, err := v.Stat(ctx, "f (2)"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a copy over the quota left %v", err)
	}
}

// TestCopyRights: reading everything copied, adding to the folder; the
// copies belong to whoever copies, with what the folder passes down.
func TestCopyRights(t *testing.T) {
	v := staffFolder(t)
	ok(t, "a subfolder", v.MkdirAll(asAlice, "d/x", 0o755))
	ok(t, "a file in it", v.WriteFile(asAlice, "d/x/y", []byte("y"), 0o644))
	ok(t, "e", v.Mkdir(asAdmin, "e", 0o755))
	ok(t, "e's group", v.Chown(asAdmin, "e", 0, 777))
	ok(t, "e's ACL", v.SetACL(asAdmin, "e", &acl.ACL{Entries: []acl.Entry{allowE(acl.Everyone, 0, acl.All, tree)}}))

	// Staff read d but may not add to it.
	_, err := v.Copy(asBob, "d/a.txt", "d")
	denied(t, "bob copies into d", err)
	// Carol may add to e but not read d.
	_, err = v.Copy(asCarol, "d/a.txt", "e")
	denied(t, "carol copies from d", err)

	got, err := v.Copy(asBob, "d", "e")
	if err != nil || got != "/e/d" {
		t.Fatalf("bob copies d = %q, %v", got, err)
	}
	ok(t, "a file bob makes", v.WriteFile(asBob, "e/fresh", nil, 0o644))
	fresh, _ := v.Permissions(asBob, "e/fresh")
	for _, p := range []string{"e/d/a.txt", "e/d/x/y"} {
		perm, err := v.Permissions(asBob, p)
		if err != nil || perm.Owner != bobID || perm.Group != 777 || perm.ACL == nil || fmt.Sprint(perm.ACL.Entries) != fmt.Sprint(fresh.ACL.Entries) {
			t.Errorf("%s = %+v, %v; a file bob makes there has %+v", p, perm, err, fresh)
		}
	}

	// One entry bob may not read keeps the whole folder from being copied.
	ok(t, "secret", v.WriteFile(asAlice, "d/x/secret", []byte("s"), 0o600))
	ok(t, "secret's ACL", v.SetACL(asAlice, "d/x/secret", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}}))
	_, err = v.Copy(asBob, "d", "e")
	denied(t, "bob copies d with a secret", err)
	if _, err := v.Stat(asAdmin, "e/d (2)"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused copy left %v", err)
	}
}

// TestCopyFromSnapshot: an administrator's restore into a folder of their
// choice, keeping the snapshot's owners.
func TestCopyFromSnapshot(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.WriteFile(asAlice, "f", pattern(100, 1), 0o644)
	s, _ := x.fs.TakeSnapshot(ctx, "v", "")
	v.WriteFile(ctx, "f", pattern(100, 2), 0o644)
	v.Mkdir(ctx, "old", 0o755)
	view, err := v.Snapshot(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	puts := x.store.putCount()
	_, err = view.Copy(asAlice, "f", "old")
	denied(t, "a user copies out of a snapshot", err)
	got, err := view.Copy(asAdmin, "f", "old")
	if err != nil || got != "/old/f" {
		t.Fatalf("Copy out of a snapshot = %q, %v", got, err)
	}
	if !bytes.Equal(mustRead(t, v, got), pattern(100, 1)) || !bytes.Equal(mustRead(t, v, "f"), pattern(100, 2)) {
		t.Fatal("the copy, or the live file")
	}
	if p, _ := v.Permissions(asAdmin, got); p.Owner != aliceID {
		t.Errorf("the copy's owner = %d; want the snapshot's, %d", p.Owner, aliceID)
	}
	if again, err := view.Copy(asAdmin, "f", "old"); err != nil || again != "/old/f (2)" {
		t.Errorf("a second copy = %q, %v", again, err)
	}
	if x.store.putCount() != puts {
		t.Error("a copy out of a snapshot stored blocks")
	}
}

// TestCopySettlesTheWriteLog: what the write log holds is in the copy.
func TestCopySettlesTheWriteLog(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	want := pattern(1920, 1)
	v.WriteFile(ctx, "f", want, 0o644)
	w, err := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	writeSync(t, w, []byte("hello"), 200)
	copy(want[200:], "hello")
	if st := x.logStats(); st.Pending == 0 {
		t.Fatal("nothing logged")
	}
	if _, err := v.Copy(ctx, "f", "/"); err != nil {
		t.Fatal(err)
	}
	x.mustRead(v, "f (2)", want)
}

// TestAdopt: a copy over WebDAV or S3 shares the source's blocks.
func TestAdopt(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	a := pattern(1000, 1)
	v.WriteFile(ctx, "a", a, 0o644)
	v.WriteFile(ctx, "c", pattern(500, 2), 0o644)
	puts := x.store.putCount()
	adopt := func(dst, src *File) (int64, bool, error) {
		t.Helper()
		defer dst.Close()
		defer src.Close()
		return dst.Adopt(ctx, src)
	}
	open := func(v *Volume, p string, flag int) *File {
		t.Helper()
		f, err := v.OpenFile(ctx, p, flag, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	// A new file, and a file emptied as it was opened.
	if n, done, err := adopt(open(v, "b", os.O_RDWR|os.O_CREATE|os.O_TRUNC), open(v, "a", os.O_RDONLY)); n != 1000 || !done || err != nil {
		t.Fatalf("Adopt into a new file = %d, %v, %v", n, done, err)
	}
	if n, done, err := adopt(open(v, "c", os.O_WRONLY|os.O_TRUNC), open(v, "a", os.O_RDONLY)); n != 1000 || !done || err != nil {
		t.Fatalf("Adopt into an emptied file = %d, %v, %v", n, done, err)
	}
	if !bytes.Equal(mustRead(t, v, "b"), a) || !bytes.Equal(mustRead(t, v, "c"), a) {
		t.Fatal("adopted content")
	}
	if u := used(t, v); u != 3000 {
		t.Errorf("used = %d, want 3000", u)
	}
	if n := x.store.putCount() - puts; n != 0 {
		t.Fatalf("adopting stored %d blocks", n)
	}
	v.WriteFile(ctx, "b", []byte("b's own"), 0o644)
	if !bytes.Equal(mustRead(t, v, "a"), a) || !bytes.Equal(mustRead(t, v, "c"), a) {
		t.Fatal("changing a copy changed the others")
	}

	// From a snapshot's view of the volume.
	s, _ := x.fs.TakeSnapshot(ctx, "v", "")
	v.WriteFile(ctx, "a", []byte("new"), 0o644)
	view, _ := v.Snapshot(ctx, s.ID)
	if _, done, err := adopt(open(v, "d", os.O_RDWR|os.O_CREATE), open(view, "a", os.O_RDONLY)); !done || err != nil {
		t.Fatalf("Adopt from a snapshot = %v, %v", done, err)
	}
	if !bytes.Equal(mustRead(t, v, "d"), a) {
		t.Fatal("adopted from a snapshot")
	}

	// Otherwise nothing happens, and the caller copies the bytes.
	w := x.volume("w", 0)
	written := open(v, "e", os.O_RDWR|os.O_CREATE)
	written.Write([]byte("x"))
	changed := open(v, "c", os.O_RDWR)
	changed.WriteAt([]byte("y"), 0)
	for name, c := range map[string]struct{ dst, src *File }{
		"another volume":       {open(w, "f", os.O_RDWR|os.O_CREATE), open(v, "a", os.O_RDONLY)},
		"a written file":       {written, open(v, "a", os.O_RDONLY)},
		"a changed source":     {open(v, "g", os.O_RDWR|os.O_CREATE), changed},
		"an empty source":      {open(v, "h", os.O_RDWR|os.O_CREATE), open(v, "g", os.O_RDONLY|os.O_CREATE)},
		"a read-only handle":   {open(v, "b", os.O_RDONLY), open(v, "a", os.O_RDONLY)},
		"a source read before": {open(v, "i", os.O_RDWR|os.O_CREATE), func() *File { f := open(v, "a", os.O_RDONLY); f.Read(make([]byte, 1)); return f }()},
	} {
		if n, done, err := adopt(c.dst, c.src); done || err != nil || n != 0 {
			t.Errorf("%s: %d, %v, %v", name, n, done, err)
		}
	}
}

func TestAdoptRespectsQuota(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 1500)
	v.WriteFile(ctx, "a", pattern(1000, 1), 0o644)
	src, _ := v.Open(ctx, "a")
	defer src.Close()
	dst, _ := v.Create(ctx, "b")
	defer dst.Close()
	if _, done, err := dst.Adopt(ctx, src); !done || !errors.Is(err, ErrNoSpace) {
		t.Fatalf("Adopt over the quota = %v, %v", done, err)
	}
	if e, _ := v.Stat(ctx, "b"); e.Size != 0 {
		t.Errorf("b = %d bytes", e.Size)
	}
}

// TestCopyTo: a copy to another volume writes the data again, and keeps
// modes, times, links and attributes.
func TestCopyTo(t *testing.T) {
	x := newFixture(t)
	v, w := x.volume("v", 0), x.volume("w", 0)
	v.MkdirAll(ctx, "docs/sub", 0o750)
	v.WriteFile(ctx, "docs/report.pdf", pattern(1000, 1), 0o640)
	v.WriteFile(ctx, "docs/sub/empty", nil, 0o600)
	v.Symlink(ctx, "../report.pdf", "docs/sub/l")
	v.SetXattr(ctx, "docs/report.pdf", "user.tag", []byte("blue"), XattrAny)
	if n, err := v.lookup(ctx, "/docs/report.pdf"); err != nil || x.fs.meta.SetXattr(ctx, n.ID, noteXattr, []byte("{}"), meta.XattrAny) != nil {
		t.Fatal("a server's note")
	}
	mt := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	v.Chtimes(ctx, "docs/sub/empty", mt)
	v.Chtimes(ctx, "docs/sub", mt)
	w.Mkdir(ctx, "in", 0o755)

	_, err := v.CopyTo(asAlice, "docs", w, "in", nil)
	denied(t, "a user's copy to another volume", err)
	var p CopyProgress
	got, err := v.CopyTo(asAdmin, "docs", w, "in", &p)
	if err != nil || got != "/in/docs" {
		t.Fatalf("CopyTo = %q, %v", got, err)
	}
	if !bytes.Equal(mustRead(t, w, "in/docs/report.pdf"), pattern(1000, 1)) {
		t.Fatal("the copied file")
	}
	if p.Files.Load() != 2 || p.TotalFiles.Load() != 2 || p.Bytes.Load() != 1000 || p.TotalBytes.Load() != 1000 {
		t.Errorf("progress = %d of %d files, %d of %d bytes", p.Files.Load(), p.TotalFiles.Load(), p.Bytes.Load(), p.TotalBytes.Load())
	}
	for name, want := range map[string]fs.FileMode{"in/docs/report.pdf": 0o640, "in/docs/sub": 0o750 | fs.ModeDir, "in/docs/sub/empty": 0o600} {
		if e, err := w.Stat(ctx, name); err != nil || e.Mode != want {
			t.Errorf("%s = %+v, %v; want mode %v", name, e, err, want)
		}
	}
	for _, name := range []string{"in/docs/sub/empty", "in/docs/sub"} {
		if e, _ := w.Stat(ctx, name); !e.ModTime.Equal(mt) {
			t.Errorf("%s's time = %v, want %v", name, e.ModTime, mt)
		}
	}
	if l, err := w.Readlink(ctx, "in/docs/sub/l"); err != nil || l != "../report.pdf" {
		t.Errorf("the copied link = %q, %v", l, err)
	}
	if b, err := w.GetXattr(ctx, "in/docs/report.pdf", "user.tag"); err != nil || string(b) != "blue" {
		t.Errorf("the copied attribute = %q, %v", b, err)
	}
	if again, err := v.CopyTo(asAdmin, "docs/report.pdf", w, "in/docs", nil); err != nil || again != "/in/docs/report (2).pdf" {
		t.Errorf("a second copy = %q, %v", again, err)
	}
	// Into the same volume, it is Copy.
	if same, err := v.CopyTo(asAdmin, "docs/report.pdf", v, "/", nil); err != nil || same != "/report.pdf" {
		t.Errorf("CopyTo the same volume = %q, %v", same, err)
	}
	// Out of a snapshot.
	s, _ := x.fs.TakeSnapshot(ctx, "v", "")
	v.WriteFile(ctx, "docs/report.pdf", []byte("new"), 0o640)
	view, _ := v.Snapshot(ctx, s.ID)
	if got, err := view.CopyTo(asAdmin, "docs/report.pdf", w, "/", nil); err != nil || !bytes.Equal(mustRead(t, w, got), pattern(1000, 1)) {
		t.Errorf("CopyTo out of a snapshot = %q, %v", got, err)
	}
}

// TestCopyToStops: a copy that cannot finish keeps what it copied, and
// leaves no half file.
func TestCopyToStops(t *testing.T) {
	x := newFixture(t)
	v, w := x.volume("v", 0), x.volume("w", 1500)
	v.Mkdir(ctx, "d", 0o755)
	v.WriteFile(ctx, "d/a", pattern(1000, 1), 0o644)
	v.WriteFile(ctx, "d/b", pattern(1000, 2), 0o644)
	var p CopyProgress
	if _, err := v.CopyTo(asAdmin, "d", w, "/", &p); !errors.Is(err, ErrNoSpace) {
		t.Fatalf("a copy over the quota: %v", err)
	}
	if ls, _ := w.List(ctx, "d"); len(ls) != 1 || ls[0].Name != "a" || ls[0].Size != 1000 {
		t.Errorf("after the copy stopped: %+v", ls)
	}
	if p.Files.Load() != 1 {
		t.Errorf("%d files counted copied", p.Files.Load())
	}

	stopped, cancel := context.WithCancel(asAdmin)
	cancel()
	if _, err := v.CopyTo(stopped, "d", w, "/", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled copy: %v", err)
	}
	if ls, _ := w.List(ctx, "/"); len(ls) != 1 {
		t.Errorf("a cancelled copy left %v", entryNames(ls))
	}
}
