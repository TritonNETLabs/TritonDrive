package server

import (
	"errors"
	"io/fs"
	"net/netip"
	"strings"
	"testing"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// TestBuckets (ADR-0072): administrators and the users they allow make
// buckets over S3, in the place set for them, each a new folder open to
// its maker alone; the maker and administrators change a bucket's tags and
// CORS rules and delete it once empty; all of it is in the audit log.
func TestBuckets(t *testing.T) {
	x := newFixture(t)
	s := x.s
	x.admin()
	x.pool(1)
	if _, err := s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	s.CreateUser(ctx, "alice", "alice password", false)
	s.CreateUser(ctx, "bob", "bob password", false)
	s3 := adapter.WithPeer(ctx, adapter.Peer{Addr: netip.MustParseAddr("192.0.2.7"), Protocol: "s3"})
	admin := actingFrom("admin", "192.0.2.1")
	shareOf := func(name string) (Share, bool) {
		t.Helper()
		all, err := s.Shares(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, sh := range all {
			if sh.Name == name {
				return sh, true
			}
		}
		return Share{}, false
	}

	// Until an administrator picks a place, no bucket is made.
	if p, err := s.BucketPlace(ctx); err != nil || p != (BucketPlace{Folder: "/"}) {
		t.Errorf("BucketPlace = %+v, %v", p, err)
	}
	if err := s.MakeBucket(s3, "admin", "photos"); !errors.Is(err, adapter.ErrNoBucketPlace) {
		t.Errorf("no place: %v", err)
	}
	if err := s.MakeBucket(s3, "alice", "photos"); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("alice, not allowed: %v", err)
	}
	if _, err := s.SetBucketPlace(admin, BucketPlace{Volume: "nope", Folder: "x"}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a missing volume: %v", err)
	}
	p, err := s.SetBucketPlace(admin, BucketPlace{Volume: "v", Folder: "s3//buckets/"})
	if err != nil || p != (BucketPlace{Volume: "v", Folder: "/s3/buckets"}) {
		t.Fatalf("SetBucketPlace = %+v, %v", p, err)
	}
	if e := x.latest(); e.Action != "buckets.place" || e.By != "admin" || !strings.Contains(e.Text, "/s3/buckets") {
		t.Errorf("the place's entry: %+v", e)
	}
	if err := s.UpdateUser(admin, "alice", UserUpdate{Buckets: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); !strings.Contains(e.Text, "Let alice make buckets over S3") {
		t.Errorf("the switch's entry: %+v", e)
	}
	us, _ := s.Users(ctx)
	for _, u := range us {
		if (u.Name == "alice") != u.Buckets {
			t.Errorf("%s may make buckets: %v", u.Name, u.Buckets)
		}
	}

	// Alice makes one: hers alone.
	if err := s.MakeBucket(s3, "alice", "photos"); err != nil {
		t.Fatal(err)
	}
	sh, ok := shareOf("photos")
	if !ok || sh.Volume != "v" || sh.Path != "/s3/buckets/photos" || sh.Maker != "alice" || !sh.SMBNoCaching ||
		len(sh.Access) != 1 || sh.Access[0] != (Access{User: "alice", Writable: true}) || len(sh.NFSClients) != 0 {
		t.Errorf("the bucket's share = %+v", sh)
	}
	e := x.latest()
	if e.Action != "bucket.add" || e.By != "alice" || e.Protocol != "s3" || e.Address != "192.0.2.7" {
		t.Errorf("the bucket's entry: %+v", e)
	}
	gs, _ := s.Grants(ctx, "alice")
	g, ok := adapter.Find(gs, "photos")
	if !ok || !g.Writable {
		t.Fatalf("alice's grants = %+v", gs)
	}
	if gs, _ := s.Grants(ctx, "bob"); len(gs) != 0 {
		t.Errorf("bob's grants = %+v", gs)
	}
	vol, _ := s.Volume(ctx, "v")
	sys := vfs.WithActor(ctx, vfs.System)
	if en, err := vol.Stat(sys, "/s3/buckets/photos"); err != nil || en.Owner != int64(g.Actor.User) {
		t.Errorf("the folder = %+v, %v; want alice's", en, err)
	}

	if err := s.MakeBucket(s3, "alice", "photos"); !errors.Is(err, adapter.ErrBucketExists) {
		t.Errorf("again: %v", err)
	}
	if err := s.MakeBucket(s3, "bob", "other"); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("bob: %v", err)
	}
	vol.MkdirAll(sys, "/s3/buckets/taken", 0o755)
	if err := s.MakeBucket(s3, "admin", "taken"); !errors.Is(err, adapter.ErrFolderExists) {
		t.Errorf("a folder that is there: %v", err)
	}
	if _, ok := shareOf("taken"); ok {
		t.Error("a share was made for a folder that was there")
	}
	if err := s.MakeBucket(s3, "admin", "logs"); err != nil {
		t.Errorf("an administrator: %v", err)
	}

	// Settings: the maker's and administrators'.
	if b, err := s.Bucket(ctx, "alice", "photos"); err != nil || !b.Manage || b.Tags != nil || b.CORS != nil {
		t.Errorf("alice's view = %+v, %v", b, err)
	}
	if b, _ := s.Bucket(ctx, "bob", "photos"); b.Manage {
		t.Error("bob may manage alice's bucket")
	}
	if b, _ := s.Bucket(ctx, "admin", "photos"); !b.Manage {
		t.Error("an administrator may not manage alice's bucket")
	}
	if err := s.SetBucketTags(s3, "bob", "photos", map[string]string{"k": "v"}); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("bob tags: %v", err)
	}
	tags := map[string]string{"team": "blue", "env": "test"}
	if err := s.SetBucketTags(s3, "alice", "photos", tags); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Action != "bucket.tags" || len(e.Changes) != 1 || e.Changes[0].To != "env=test, team=blue" {
		t.Errorf("the tags' entry: %+v", e)
	}
	before := len(x.audit(AuditQuery{}))
	s.SetBucketTags(s3, "alice", "photos", map[string]string{"env": "test", "team": "blue"})
	if n := len(x.audit(AuditQuery{})); n != before {
		t.Errorf("the same tags again made %d entries", n-before)
	}
	if b, _ := s.Bucket(ctx, "alice", "photos"); len(b.Tags) != 2 || b.Tags["team"] != "blue" {
		t.Errorf("tags = %v", b.Tags)
	}
	if err := s.SetBucketCORS(s3, "alice", "photos", make([]byte, 64<<10+1)); !errors.Is(err, ErrInvalid) {
		t.Errorf("too many rules: %v", err)
	}
	cors := []byte("<CORSConfiguration><CORSRule><AllowedOrigin>*</AllowedOrigin><AllowedMethod>GET</AllowedMethod></CORSRule></CORSConfiguration>")
	if c, err := s.BucketCORS(ctx, "photos"); err != nil || c != nil {
		t.Errorf("no rules yet: %q, %v", c, err)
	}
	if err := s.SetBucketCORS(s3, "admin", "photos", cors); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Action != "bucket.cors" || e.By != "admin" || len(e.Changes) != 1 || e.Changes[0].To != "1 rule" {
		t.Errorf("the rules' entry: %+v", e)
	}
	if c, err := s.BucketCORS(ctx, "photos"); err != nil || string(c) != string(cors) {
		t.Errorf("the rules: %q, %v", c, err)
	}
	s.SetBucketCORS(s3, "alice", "photos", nil)
	if c, _ := s.BucketCORS(ctx, "photos"); c != nil {
		t.Errorf("the rules, removed: %q", c)
	}
	if c, err := s.BucketCORS(ctx, "nothing"); err != nil || c != nil {
		t.Errorf("no bucket: %q, %v", c, err)
	}
	// An administrator changing the share keeps what S3 set.
	s.SetBucketTags(s3, "alice", "photos", tags)
	if _, err := s.UpdateShare(admin, "photos", ShareRequest{Name: "photos", Volume: "v", Path: "/s3/buckets/photos",
		Access: []Access{{User: "alice", Writable: true}, {User: "bob"}}}); err != nil {
		t.Fatal(err)
	}
	if b, _ := s.Bucket(ctx, "alice", "photos"); !b.Manage || len(b.Tags) != 2 {
		t.Errorf("after a change here: %+v", b)
	}

	// Deleting: empty only, the maker's or an administrator's.
	if err := vol.WriteFile(sys, "/s3/buckets/photos/cat.jpg", []byte("meow"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteBucket(s3, "alice", "photos"); !errors.Is(err, adapter.ErrBucketNotEmpty) {
		t.Errorf("not empty: %v", err)
	}
	vol.Remove(sys, "/s3/buckets/photos/cat.jpg")
	if err := s.DeleteBucket(s3, "bob", "photos"); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("bob deletes: %v", err)
	}
	if err := s.DeleteBucket(s3, "alice", "photos"); err != nil {
		t.Fatal(err)
	}
	if _, ok := shareOf("photos"); ok {
		t.Error("the share stayed")
	}
	if _, err := vol.Stat(sys, "/s3/buckets/photos"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the folder stayed: %v", err)
	}
	if e := x.latest(); e.Action != "bucket.delete" || e.By != "alice" {
		t.Errorf("the delete's entry: %+v", e)
	}
	// A folder another share uses stays.
	if _, err := s.CreateShare(admin, ShareRequest{Name: "same", Volume: "v", Path: "/s3/buckets/logs", Access: []Access{{User: "bob"}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteBucket(s3, "admin", "logs"); err != nil {
		t.Fatal(err)
	}
	if _, err := vol.Stat(sys, "/s3/buckets/logs"); err != nil {
		t.Errorf("a folder another share uses went: %v", err)
	}
	if e := x.latest(); !strings.Contains(e.Text, "Its folder stays") {
		t.Errorf("the delete's entry: %+v", e)
	}
	if err := s.DeleteBucket(s3, "admin", "same"); err != nil {
		t.Errorf("an administrator deletes a share made here: %v", err)
	}

	// Stopping.
	if err := s.UpdateUser(admin, "alice", UserUpdate{Buckets: ptr(false)}); err != nil {
		t.Fatal(err)
	}
	if err := s.MakeBucket(s3, "alice", "again"); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("alice, stopped: %v", err)
	}
	if _, err := s.SetBucketPlace(admin, BucketPlace{}); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Text != "Stopped buckets being made over S3." {
		t.Errorf("the stop's entry: %+v", e)
	}
	if err := s.MakeBucket(s3, "admin", "again"); !errors.Is(err, adapter.ErrNoBucketPlace) {
		t.Errorf("no place again: %v", err)
	}
}

// TestBucketVersioning (ADR-0073): the maker and administrators turn a
// bucket's versioning on or suspend it, in the audit log; grants and the
// share carry it; a bucket with versions kept isn't deleted.
func TestBucketVersioning(t *testing.T) {
	x := newFixture(t)
	s := x.s
	x.admin()
	x.pool(1)
	if _, err := s.CreateVolume(ctx, "v", "single", 0); err != nil {
		t.Fatal(err)
	}
	s.CreateUser(ctx, "alice", "alice password", false)
	s.CreateUser(ctx, "bob", "bob password", false)
	s3 := adapter.WithPeer(ctx, adapter.Peer{Addr: netip.MustParseAddr("192.0.2.7"), Protocol: "s3"})
	admin := actingFrom("admin", "192.0.2.1")
	if _, err := s.SetBucketPlace(admin, BucketPlace{Volume: "v", Folder: "/b"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateUser(admin, "alice", UserUpdate{Buckets: ptr(true)}); err != nil {
		t.Fatal(err)
	}
	if err := s.MakeBucket(s3, "alice", "kept"); err != nil {
		t.Fatal(err)
	}
	versioning := func(want string) {
		t.Helper()
		if b, err := s.Bucket(ctx, "alice", "kept"); err != nil || b.Versioning != want {
			t.Errorf("bucket = %+v, %v; want %q", b, err, want)
		}
		gs, _ := s.Grants(ctx, "alice")
		if g, ok := adapter.Find(gs, "kept"); !ok || g.Versioning != want {
			t.Errorf("grant = %+v; want %q", g, want)
		}
		all, _ := s.Shares(ctx)
		for _, sh := range all {
			if sh.Name == "kept" && sh.Versioning != want {
				t.Errorf("share = %+v; want %q", sh, want)
			}
		}
	}
	versioning("")

	if err := s.SetBucketVersioning(s3, "bob", "kept", "Enabled"); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("bob: %v", err)
	}
	if err := s.SetBucketVersioning(s3, "alice", "kept", "Off"); err == nil {
		t.Error("a status S3 hasn't")
	}
	if err := s.SetBucketVersioning(s3, "alice", "kept", "Enabled"); err != nil {
		t.Fatal(err)
	}
	versioning("Enabled")
	if e := x.latest(); e.Action != "bucket.versioning" || e.By != "alice" || len(e.Changes) != 1 ||
		e.Changes[0] != (Change{What: "Versioning", From: "Off", To: "On"}) {
		t.Errorf("the entry: %+v", e)
	}
	before := len(x.audit(AuditQuery{}))
	if err := s.SetBucketVersioning(s3, "alice", "kept", "Enabled"); err != nil {
		t.Fatal(err)
	}
	if n := len(x.audit(AuditQuery{})); n != before {
		t.Errorf("the same again made %d entries", n-before)
	}
	if err := s.SetBucketVersioning(s3, "admin", "kept", "Suspended"); err != nil {
		t.Fatal(err)
	}
	versioning("Suspended")
	if e := x.latest(); e.By != "admin" || !strings.Contains(e.Text, "Suspended versioning for bucket kept") {
		t.Errorf("the suspend's entry: %+v", e)
	}

	// A version kept keeps the bucket, empty as its folder is.
	vol, _ := s.Volume(ctx, "v")
	sys := vfs.WithActor(ctx, vfs.System)
	if err := vol.WriteFile(sys, "/b/kept/f", []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := vol.KeepVersion(sys, "/b/kept/f", vfs.VersionsOf("/b/kept/f"), "v1"); err != nil {
		t.Fatal(err)
	}
	vol.Remove(sys, "/b/kept/f")
	if err := s.DeleteBucket(s3, "alice", "kept"); !errors.Is(err, adapter.ErrBucketNotEmpty) {
		t.Errorf("with a version kept: %v", err)
	}
	if err := vol.RemoveVersion(sys, vfs.VersionsOf("/b/kept/f")+"/v1", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteBucket(s3, "alice", "kept"); err != nil {
		t.Errorf("with none: %v", err)
	}
}
