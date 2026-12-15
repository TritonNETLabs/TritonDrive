package vfs

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

// retained checks err is a retention's refusal: a permission error to
// every protocol.
func retained(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, ErrRetained) || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("%s: %v; want ErrRetained", what, err)
	}
}

// TestRetentionKeepsAFile: a retained file can't be written, truncated,
// touched, renamed, replaced, trashed or deleted, by anyone, the System
// actor included; it can be read, linked and given other permissions and
// attributes, and its folder renamed. Copies of it aren't retained. Once
// the retention ends, it is a file like any other.
func TestRetentionKeepsAFile(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(asAdmin, "d", 0o777)
	data := pattern(300, 1)
	ok(t, "a file", v.WriteFile(asAlice, "d/a.txt", data, 0o644))
	s, err := x.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}
	until := x.clock.now().Add(24 * time.Hour)
	ok(t, "retain", v.SetRetention(asAlice, "d/a.txt", Compliance, until))
	if e, err := v.Stat(asAlice, "d/a.txt"); err != nil || e.Retention != (Retention{Mode: Compliance, Until: until}) {
		t.Fatalf("the entry = %+v, %v", e, err)
	}
	s2, err := x.fs.TakeSnapshot(ctx, "v", "")
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		what string
		err  error
	}{
		{"write", v.WriteFile(asAlice, "d/a.txt", []byte("x"), 0o644)},
		{"open to write", func() error { _, err := v.OpenFile(asAlice, "d/a.txt", os.O_RDWR, 0); return err }()},
		{"open to append", func() error { _, err := v.OpenFile(asAlice, "d/a.txt", os.O_WRONLY|os.O_APPEND, 0); return err }()},
		{"truncate", v.Truncate(asAlice, "d/a.txt", 0)},
		{"touch", v.Chtimes(asAlice, "d/a.txt", x.clock.now())},
		{"delete", v.Remove(asAlice, "d/a.txt")},
		{"delete as the System actor", v.Remove(asAdmin, "d/a.txt")},
		{"delete its folder", v.RemoveAll(asAdmin, "d")},
		{"empty the volume", v.RemoveAll(asAdmin, "/")},
		{"rename", v.Rename(asAlice, "d/a.txt", "d/b.txt")},
		{"trash", func() error { _, err := v.Trash(asAlice, "d/a.txt", "alice"); return err }()},
		{"trash its folder", func() error { _, err := v.Trash(asAlice, "d", "alice"); return err }()},
		{"restore over it", func() error { _, err := v.Restore(asAdmin, s.ID, "d/a.txt", true); return err }()},
		{"restore over its folder", func() error { _, err := v.Restore(asAdmin, s.ID, "d", true); return err }()},
		{"restore the volume", func() error { _, err := v.Restore(asAdmin, s.ID, "/", true); return err }()},
	} {
		retained(t, c.what, c.err)
	}
	ok(t, "another file", v.WriteFile(asAlice, "d/b.txt", []byte("b"), 0o644))
	retained(t, "rename over it", v.Rename(asAlice, "d/b.txt", "d/a.txt"))
	area, err := v.Uploads(asAdmin)
	if err != nil {
		t.Fatal(err)
	}
	ok(t, "an upload", area.WriteFile(asAdmin, "up", []byte("new"), 0o600))
	retained(t, "put an upload in its place", v.Place(asAlice, "up", "d/a.txt", false))
	if b := mustRead(t, v, "d/a.txt"); !bytes.Equal(b, data) {
		t.Fatal("the retained file changed")
	}

	// What it allows.
	if b, err := v.ReadFile(asAlice, "d/a.txt"); err != nil || !bytes.Equal(b, data) {
		t.Errorf("read = %v", err)
	}
	ok(t, "chmod", v.Chmod(asAlice, "d/a.txt", 0o600))
	ok(t, "set an ACL", v.SetACL(asAlice, "d/a.txt", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0)}}))
	ok(t, "set an attribute", v.SetXattr(asAlice, "d/a.txt", "user.tag", []byte("blue"), XattrAny))
	ok(t, "link", v.Link(asAlice, "d/a.txt", "d/link.txt"))
	retained(t, "delete its other name", v.Remove(asAlice, "d/link.txt"))
	ok(t, "rename its folder", v.Rename(asAdmin, "d", "e"))
	if _, err := v.GetXattr(asAlice, "e/a.txt", retentionXattr); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("the retention's attribute read over a protocol: %v", err)
	}
	if names, _ := v.ListXattrs(asAlice, "e/a.txt"); len(names) != 1 {
		t.Errorf("attributes = %v", names)
	}

	// Copies aren't retained.
	cp, err := v.Copy(asAlice, "e/a.txt", "/")
	if err != nil {
		t.Fatal(err)
	}
	restored, err := v.Restore(asAdmin, s2.ID, "d/a.txt", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{cp, restored} {
		if e, err := v.Stat(asAdmin, p); err != nil || e.Retention != (Retention{}) {
			t.Errorf("%s = %+v, %v", p, e, err)
		}
		ok(t, "delete the copy "+p, v.Remove(asAdmin, p))
	}

	// The retention ends.
	x.clock.advance(25 * time.Hour)
	ok(t, "write once it ended", v.WriteFile(asAlice, "e/a.txt", []byte("x"), 0o644))
	ok(t, "delete the link", v.Remove(asAlice, "e/link.txt"))
	ok(t, "delete once it ended", v.Remove(asAlice, "e/a.txt"))
}

// TestRetentionRules: compliance can only be lengthened; governance only
// shortened, ended or changed with the bypass; a legal hold keeps the file
// whatever its retention, until taken off. Setting either takes the right
// to write the file, and a file.
func TestRetentionRules(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	ok(t, "a file", v.WriteFile(asAlice, "a", []byte("a"), 0o644))
	ok(t, "its ACL", v.SetACL(asAlice, "a", &acl.ACL{Entries: []acl.Entry{allowE(acl.User, aliceID, acl.All, 0), allowE(acl.User, bobID, acl.ReadData, 0)}}))
	now := x.clock.now()
	day, week := now.Add(24*time.Hour), now.Add(7*24*time.Hour)
	bypass := WithGovernanceBypass(asAlice)

	if err := v.SetRetention(asBob, "a", Governance, day); !errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrRetained) {
		t.Errorf("bob, who may only read, retained it: %v", err)
	}
	if err := v.SetRetention(asAlice, "a", "FOREVER", day); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("an unknown mode: %v", err)
	}
	v.MkdirAll(asAlice, "d", 0o777)
	if err := v.SetRetention(asAlice, "d", Governance, day); !errors.Is(err, fs.ErrInvalid) {
		t.Errorf("a folder retained: %v", err)
	}

	ok(t, "governance", v.SetRetention(asAlice, "a", Governance, week))
	retained(t, "shorten governance", v.SetRetention(asAlice, "a", Governance, day))
	retained(t, "end governance", v.SetRetention(asAlice, "a", "", time.Time{}))
	ok(t, "lengthen governance", v.SetRetention(asAlice, "a", Governance, week.Add(time.Hour)))
	ok(t, "shorten it with the bypass", v.SetRetention(bypass, "a", Governance, day))
	ok(t, "end it with the bypass", v.SetRetention(bypass, "a", "", time.Time{}))
	if e, _ := v.Stat(asAlice, "a"); e.Retention != (Retention{}) {
		t.Errorf("ended: %+v", e.Retention)
	}
	ok(t, "write after", v.WriteFile(asAlice, "a", []byte("b"), 0o644))

	ok(t, "compliance", v.SetRetention(asAlice, "a", Compliance, day))
	retained(t, "shorten compliance", v.SetRetention(bypass, "a", Compliance, now.Add(time.Hour)))
	retained(t, "compliance to governance", v.SetRetention(bypass, "a", Governance, week))
	retained(t, "end compliance", v.SetRetention(bypass, "a", "", time.Time{}))
	ok(t, "lengthen compliance", v.SetRetention(asAlice, "a", Compliance, week))

	// A legal hold outlasts the retention.
	ok(t, "hold", v.SetLegalHold(asAlice, "a", true))
	x.clock.advance(8 * 24 * time.Hour)
	if e, _ := v.Stat(asAlice, "a"); !e.Retention.Hold || !e.Retention.Active(x.clock.now()) {
		t.Errorf("held = %+v", e.Retention)
	}
	retained(t, "delete while held", v.Remove(asAlice, "a"))
	ok(t, "a retention ended may be set again", v.SetRetention(asAlice, "a", Governance, x.clock.now().Add(time.Hour)))
	ok(t, "release", v.SetLegalHold(asAlice, "a", false))
	retained(t, "delete while governed", v.Remove(asAlice, "a"))
	x.clock.advance(2 * time.Hour)
	ok(t, "delete once both ended", v.Remove(asAlice, "a"))
}

// TestRetentionStopsOpenHandles: a handle open before a retention began
// writes no more, whether it commits or logs its writes; what was logged
// before stays.
func TestRetentionStopsOpenHandles(t *testing.T) {
	x := newFixture(t, withLog(t))
	v := x.volume("v", 0)
	want := pattern(1920, 1)
	ok(t, "a file", v.WriteFile(ctx, "f", want, 0o644))
	small, err := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	big, err := v.OpenFile(ctx, "f", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer big.Abort()
	writeSync(t, small, []byte("hello"), 200) // logged
	copy(want[200:], "hello")

	ok(t, "retain", v.SetRetention(ctx, "f", Governance, x.clock.now().Add(time.Hour)))
	if st := x.logStats(); st.Pending != 0 {
		t.Errorf("what was logged before isn't merged: %+v", st)
	}
	if _, err := small.WriteAt([]byte("later"), 400); err != nil {
		t.Fatal(err)
	}
	retained(t, "a logged write after", small.Sync())
	// Whole blocks commit as they fill, or at the sync.
	if _, err = big.WriteAt(pattern(1920, 2), 0); err == nil {
		err = big.Sync()
	}
	retained(t, "a commit after", err)
	x.fs.MergeLogged(ctx)
	if b := mustRead(t, v, "f"); !bytes.Equal(b, want) {
		t.Fatal("the retained file changed")
	}
}

// TestRetainedVersions: a version kept of a retained file is retained, and
// lets S3 put another file in the file's place or delete it; it can't be
// removed while it lasts, but undoing the keep it came from may, the file
// being as it was. RetainedUntil finds the latest compliance retention of
// a folder's files and of their versions, and nothing else.
func TestRetainedVersions(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(asAdmin, "d/e", 0o777)
	ok(t, "a file", v.WriteFile(asAlice, "d/a.txt", []byte("a"), 0o644))
	ok(t, "another", v.WriteFile(asAlice, "d/e/b.txt", []byte("b"), 0o644))
	ok(t, "one outside", v.WriteFile(asAlice, "c.txt", []byte("c"), 0o644))
	now := x.clock.now()
	day, week, year := now.Add(24*time.Hour), now.Add(7*24*time.Hour), now.Add(365*24*time.Hour)
	ok(t, "retain", v.SetRetention(asAlice, "d/a.txt", Compliance, day))
	ok(t, "retain the other", v.SetRetention(asAlice, "d/e/b.txt", Governance, year))
	ok(t, "retain the one outside", v.SetRetention(asAlice, "c.txt", Compliance, year))
	if until, err := v.RetainedUntil(ctx, "d"); err != nil || !until.Equal(day) {
		t.Errorf("RetainedUntil(d) = %v, %v; want %v", until, err, day)
	}

	dir := VersionsOf("d/a.txt")
	ok(t, "keep", v.KeepVersion(asAdmin, "d/a.txt", dir, "v1"))
	ok(t, "undo the keep", v.UndoKeep(asAdmin, dir+"/v1", "d/a.txt"))
	ok(t, "keep again", v.KeepVersion(asAdmin, "d/a.txt", dir, "v2"))
	area, _ := v.Versions(asAdmin)
	if e, err := area.Stat(asAdmin, dir+"/v2"); err != nil || e.Retention.Mode != Compliance {
		t.Fatalf("the version = %+v, %v", e, err)
	}
	ok(t, "lengthen the file's", v.SetRetention(asAdmin, "d/a.txt", Compliance, week))
	retained(t, "delete the version", v.RemoveVersion(asAdmin, dir+"/v2", "d/a.txt"))
	retained(t, "delete the file", v.Remove(asAlice, "d/a.txt"))
	ok(t, "delete it, kept as a version", v.Remove(WithVersionKept(asAlice), "d/a.txt"))
	retained(t, "undo the keep once the file is gone", v.UndoKeep(asAdmin, dir+"/v2", "d/a.txt"))
	if until, err := v.RetainedUntil(ctx, "d"); err != nil || !until.Equal(day) {
		t.Errorf("RetainedUntil(d) with the file gone = %v, %v; want %v", until, err, day)
	}
	if until, err := v.RetainedUntil(ctx, "/"); err != nil || !until.Equal(year) {
		t.Errorf("RetainedUntil(/) = %v, %v; want %v", until, err, year)
	}
	x.clock.advance(2 * 24 * time.Hour)
	ok(t, "delete the version once its retention ended", v.RemoveVersion(asAdmin, dir+"/v2", "d/a.txt"))
	if until, err := v.RetainedUntil(ctx, "d"); err != nil || !until.IsZero() {
		t.Errorf("RetainedUntil(d) at the end = %v, %v", until, err)
	}

	// A file of the upload area is no one's yet.
	up, _ := v.Uploads(asAdmin)
	ok(t, "an upload", up.WriteFile(asAdmin, "u", []byte("u"), 0o600))
	ok(t, "retain it", up.SetRetention(asAdmin, "u", Compliance, week))
	ok(t, "place it", v.Place(asAlice, "u", "d/u.txt", true))
	retained(t, "delete it placed", v.Remove(asAlice, "d/u.txt"))
	ok(t, "another upload", up.WriteFile(asAdmin, "w", []byte("w"), 0o600))
	ok(t, "retain it too", up.SetRetention(asAdmin, "w", Compliance, week))
	ok(t, "drop it unplaced", up.Remove(asAdmin, "w"))
}

// TestEndGovernance: an administrator ends the governance retentions of a
// folder's files and of their kept versions, and no others; legal holds
// and compliance stay.
func TestEndGovernance(t *testing.T) {
	x := newFixture(t)
	v := x.volume("v", 0)
	v.MkdirAll(asAdmin, "d/e", 0o777)
	week := x.clock.now().Add(7 * 24 * time.Hour)
	for _, f := range []struct {
		p, mode string
		hold    bool
	}{{"d/a", Governance, false}, {"d/e/b", Compliance, false}, {"d/c", Governance, true}, {"out", Governance, false}} {
		ok(t, "write "+f.p, v.WriteFile(asAlice, f.p, []byte(f.p), 0o644))
		ok(t, "retain "+f.p, v.SetRetention(asAlice, f.p, f.mode, week))
		ok(t, "hold "+f.p, v.SetLegalHold(asAlice, f.p, f.hold))
	}
	ok(t, "keep a version", v.KeepVersion(asAdmin, "d/a", VersionsOf("d/a"), "v1"))

	n, err := v.EndGovernance(asAdmin, "d")
	if err != nil || n != 3 {
		t.Fatalf("EndGovernance = %d, %v; want the file, its version and the held one", n, err)
	}
	ok(t, "delete the version", v.RemoveVersion(asAdmin, VersionsOf("d/a")+"/v1", "d/a"))
	ok(t, "delete the file", v.Remove(asAlice, "d/a"))
	retained(t, "delete the held one", v.Remove(asAlice, "d/c"))
	retained(t, "delete the one in compliance", v.Remove(asAlice, "d/e/b"))
	retained(t, "delete the one outside", v.Remove(asAlice, "out"))
	if n, err := v.EndGovernance(asAdmin, "d"); err != nil || n != 0 {
		t.Errorf("again = %d, %v", n, err)
	}
}

// TestRetainedInALockedVolume: a locked private volume's compliance
// retentions are still seen, so it can't be deleted from under them
// (ADR-0074), and a volume with none can be.
func TestRetainedInALockedVolume(t *testing.T) {
	x := newFixture(t)
	v := x.privateVolume("private", volumeKey(1))
	until := x.clock.now().Add(24 * time.Hour)
	ok(t, "mkdir", v.MkdirAll(asAdmin, "d", 0o777))
	ok(t, "write", v.WriteFile(asAdmin, "d/a", []byte("a"), 0o644))
	ok(t, "retain", v.SetRetention(asAdmin, "d/a", Compliance, until))
	ok(t, "lock", x.fs.LockVolume(ctx, "private"))
	got, err := v.RetainedUntil(asAdmin, "/")
	if err != nil || !got.Equal(until.UTC()) {
		t.Errorf("RetainedUntil of the locked volume = %v, %v; want %v", got, err, until)
	}
	if got, err := v.RetainedUntil(asAdmin, "d/nothing"); err != nil || !got.IsZero() {
		t.Errorf("of nothing = %v, %v", got, err)
	}
}
