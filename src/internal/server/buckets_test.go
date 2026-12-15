package server

import (
	"errors"
	"io/fs"
	"net/netip"
	"strings"
	"testing"
	"time"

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
	if err := s.MakeBucket(s3, "admin", "photos", false); !errors.Is(err, adapter.ErrNoBucketPlace) {
		t.Errorf("no place: %v", err)
	}
	if err := s.MakeBucket(s3, "alice", "photos", false); !errors.Is(err, adapter.ErrDenied) {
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
	if err := s.MakeBucket(s3, "alice", "photos", false); err != nil {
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

	if err := s.MakeBucket(s3, "alice", "photos", false); !errors.Is(err, adapter.ErrBucketExists) {
		t.Errorf("again: %v", err)
	}
	if err := s.MakeBucket(s3, "bob", "other", false); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("bob: %v", err)
	}
	vol.MkdirAll(sys, "/s3/buckets/taken", 0o755)
	if err := s.MakeBucket(s3, "admin", "taken", false); !errors.Is(err, adapter.ErrFolderExists) {
		t.Errorf("a folder that is there: %v", err)
	}
	if _, ok := shareOf("taken"); ok {
		t.Error("a share was made for a folder that was there")
	}
	if err := s.MakeBucket(s3, "admin", "logs", false); err != nil {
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
	if err := s.MakeBucket(s3, "alice", "again", false); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("alice, stopped: %v", err)
	}
	if _, err := s.SetBucketPlace(admin, BucketPlace{}); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Text != "Stopped buckets being made over S3." {
		t.Errorf("the stop's entry: %+v", e)
	}
	if err := s.MakeBucket(s3, "admin", "again", false); !errors.Is(err, adapter.ErrNoBucketPlace) {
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
	if err := s.MakeBucket(s3, "alice", "kept", false); err != nil {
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

// TestBucketObjectLock (ADR-0074): a bucket made with Object Lock keeps
// versions for good; Object Lock is turned on only where versions are
// kept; files locked in compliance mode keep their bucket and volume; an
// administrator lifts governance-mode locks, and all of it is in the audit
// log.
func TestBucketObjectLock(t *testing.T) {
	x := newFixture(t)
	s := x.s
	x.admin()
	x.pool(1)
	for _, v := range []string{"v", "w"} {
		if _, err := s.CreateVolume(ctx, v, "single", 0); err != nil {
			t.Fatal(err)
		}
	}
	s.CreateUser(ctx, "alice", "alice password", false)
	s3 := adapter.WithPeer(ctx, adapter.Peer{Addr: netip.MustParseAddr("192.0.2.7"), Protocol: "s3"})
	admin := actingFrom("admin", "192.0.2.1")
	if _, err := s.SetBucketPlace(admin, BucketPlace{Volume: "v", Folder: "/b"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateUser(admin, "alice", UserUpdate{Buckets: ptr(true)}); err != nil {
		t.Fatal(err)
	}

	if err := s.MakeBucket(s3, "alice", "vault", true); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Action != "bucket.add" || !strings.Contains(e.Text, "with Object Lock") {
		t.Errorf("the entry: %+v", e)
	}
	if b, err := s.Bucket(ctx, "alice", "vault"); err != nil || b.Versioning != "Enabled" || string(b.ObjectLock) != `{"Enabled":true}` {
		t.Errorf("bucket = %+v, %v", b, err)
	}
	gs, _ := s.Grants(ctx, "alice")
	if g, ok := adapter.Find(gs, "vault"); !ok || len(g.ObjectLock) == 0 {
		t.Errorf("grant = %+v", g)
	}
	if err := s.SetBucketVersioning(s3, "alice", "vault", "Suspended"); !errors.Is(err, adapter.ErrObjectLockOn) {
		t.Errorf("suspend its versioning: %v", err)
	}

	// Object Lock for a bucket made without: once it keeps versions.
	if err := s.MakeBucket(s3, "alice", "later", false); err != nil {
		t.Fatal(err)
	}
	month := []byte(`{"Enabled":true,"DefaultRetention":{"Mode":"COMPLIANCE","Days":30}}`)
	if err := s.SetBucketObjectLock(s3, "alice", "later", month); !errors.Is(err, adapter.ErrVersioningOff) {
		t.Errorf("without versioning: %v", err)
	}
	if err := s.SetBucketVersioning(s3, "alice", "later", "Enabled"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBucketObjectLock(s3, "alice", "later", month); err != nil {
		t.Fatal(err)
	}
	e := x.latest()
	if e.Action != "bucket.object-lock" || len(e.Changes) != 2 || e.Changes[1] != (Change{What: "Default retention", From: "none", To: "30 days, compliance"}) {
		t.Errorf("the entry: %+v", e)
	}
	all, _ := s.Shares(ctx)
	for _, sh := range all {
		if sh.Name == "later" && (sh.ObjectLock == nil || *sh.ObjectLock != (ObjectLock{Mode: "COMPLIANCE", Days: 30})) {
			t.Errorf("share = %+v", sh.ObjectLock)
		}
		if sh.Name == "vault" && (sh.ObjectLock == nil || *sh.ObjectLock != (ObjectLock{})) {
			t.Errorf("vault's = %+v", sh.ObjectLock)
		}
	}
	if err := s.SetBucketObjectLock(s3, "alice", "later", []byte(`{}`)); !errors.Is(err, ErrInvalid) {
		t.Errorf("turn it off: %v", err)
	}

	// A governance lock: lifted by an administrator.
	vol, _ := s.Volume(ctx, "v")
	sys := vfs.WithActor(ctx, vfs.System)
	day := time.Now().Add(24 * time.Hour)
	for _, f := range []string{"/b/vault/g1", "/b/vault/g2"} {
		vol.WriteFile(sys, f, []byte("1"), 0o644)
		if err := vol.SetRetention(sys, f, vfs.Governance, day); err != nil {
			t.Fatal(err)
		}
	}
	if err := vol.Remove(sys, "/b/vault/g1"); !errors.Is(err, vfs.ErrRetained) {
		t.Errorf("delete before the lift: %v", err)
	}
	if _, err := s.LiftGovernance(admin, "later"); err != nil {
		t.Errorf("lift with none: %v", err)
	}
	if n, err := s.LiftGovernance(admin, "vault"); err != nil || n != 2 {
		t.Errorf("lift = %d, %v", n, err)
	}
	if e := x.latest(); e.Action != "bucket.lift-governance" || e.By != "admin" || !strings.Contains(e.Text, "2 files in bucket vault") {
		t.Errorf("the lift's entry: %+v", e)
	}
	if err := vol.Remove(sys, "/b/vault/g1"); err != nil {
		t.Errorf("delete after the lift: %v", err)
	}
	if _, err := s.CreateShare(admin, ShareRequest{Name: "plain", Volume: "v", Path: "/b", Access: []Access{{User: "alice"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LiftGovernance(admin, "plain"); !errors.Is(err, ErrInvalid) {
		t.Errorf("lift in a share without Object Lock: %v", err)
	}

	// A compliance lock keeps its bucket where it is, and its volume.
	if _, err := s.UpdateShare(admin, "vault", ShareRequest{Volume: "v", Path: "/b/vault", Access: []Access{{User: "alice", Writable: true}}}); err != nil {
		t.Errorf("change who may use it: %v", err)
	}
	vol.WriteFile(sys, "/b/vault/c", []byte("1"), 0o644)
	if err := vol.SetRetention(sys, "/b/vault/c", vfs.Compliance, day); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateShare(admin, "vault", ShareRequest{Volume: "v", Path: "/b", Access: []Access{{User: "alice"}}}); !errors.Is(err, ErrConflict) ||
		!strings.Contains(err.Error(), "locked in compliance mode until") {
		t.Errorf("move it: %v", err)
	}
	if err := s.DeleteShare(admin, "vault"); !errors.Is(err, ErrConflict) {
		t.Errorf("delete it: %v", err)
	}
	if n, err := s.LiftGovernance(admin, "vault"); err != nil || n != 0 {
		t.Errorf("lift compliance = %d, %v", n, err)
	}
	if err := s.DeleteShare(admin, "plain"); err != nil {
		t.Errorf("delete a share without Object Lock: %v", err)
	}
	other, _ := s.Volume(ctx, "w")
	other.WriteFile(sys, "/kept", []byte("1"), 0o644)
	other.SetRetention(sys, "/kept", vfs.Compliance, day)
	if err := s.DeleteVolume(admin, "w"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "volume w holds files") {
		t.Errorf("delete a volume holding a locked file: %v", err)
	}
}

// TestBucketLifecycle (ADR-0075): a bucket's maker and administrators set
// its lifecycle rules; the share list counts them; the S3 gateway gets
// every bucket's, with a grant to apply them; what they did, and their
// changes, are in the audit log.
func TestBucketLifecycle(t *testing.T) {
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
	if err := s.MakeBucket(s3, "alice", "logs", false); err != nil {
		t.Fatal(err)
	}
	if ls, err := s.Lifecycles(ctx); err != nil || len(ls) != 0 {
		t.Errorf("before = %+v, %v", ls, err)
	}
	two := []byte(`{"rules":[{"id":"a","status":"Enabled"},{"id":"b","status":"Disabled"}]}`)
	if err := s.SetBucketLifecycle(s3, "bob", "logs", two); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("bob: %v", err)
	}
	if err := s.SetBucketLifecycle(s3, "alice", "logs", two); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Action != "bucket.lifecycle" || e.By != "alice" || len(e.Changes) != 1 ||
		e.Changes[0] != (Change{What: "Lifecycle rules", From: "none", To: "2 rules"}) {
		t.Errorf("the entry: %+v", e)
	}
	before := len(x.audit(AuditQuery{}))
	if err := s.SetBucketLifecycle(s3, "alice", "logs", two); err != nil {
		t.Fatal(err)
	}
	if n := len(x.audit(AuditQuery{})); n != before {
		t.Errorf("the same again made %d entries", n-before)
	}
	if b, err := s.Bucket(ctx, "alice", "logs"); err != nil || string(b.Lifecycle) != string(two) {
		t.Errorf("bucket = %+v, %v", b, err)
	}
	all, _ := s.Shares(ctx)
	if len(all) != 1 || all[0].LifecycleRules != 2 {
		t.Errorf("shares = %+v", all)
	}
	ls, err := s.Lifecycles(ctx)
	if err != nil || len(ls) != 1 || ls[0].Grant.Share != "logs" || ls[0].Grant.Root != "/b/logs" || !ls[0].Grant.Actor.System ||
		!ls[0].Grant.Writable || ls[0].Grant.Volume == nil || string(ls[0].Rules) != string(two) {
		t.Fatalf("lifecycles = %+v, %v", ls, err)
	}

	before = len(x.audit(AuditQuery{}))
	s.LifecycleRan(ctx, "logs", adapter.LifecycleReport{})
	if n := len(x.audit(AuditQuery{})); n != before {
		t.Error("rules that did nothing made an entry")
	}
	s.LifecycleRan(ctx, "logs", adapter.LifecycleReport{Expired: 3, Versions: 1, Uploads: 2})
	if e := x.latest(); e.Action != "bucket.lifecycle-run" || e.By != "" ||
		e.Text != "The lifecycle rules of bucket logs deleted 3 files, deleted 1 earlier version and cleared 2 unfinished uploads." {
		t.Errorf("the run's entry: %+v", e)
	}

	if err := s.SetBucketLifecycle(admin, "admin", "logs", nil); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.By != "admin" || !strings.Contains(e.Text, "Removed the lifecycle rules of bucket logs") ||
		e.Changes[0] != (Change{What: "Lifecycle rules", From: "2 rules", To: "none"}) {
		t.Errorf("the removal's entry: %+v", e)
	}
	if ls, _ := s.Lifecycles(ctx); len(ls) != 0 {
		t.Errorf("after = %+v", ls)
	}
}

// TestBucketPolicy (ADR-0076): a bucket's maker and administrators set its
// policy; one that lets anyone read needs public buckets on, and reads as
// whoever set it; the switch and every change are in the audit log; the
// share list says which shares have one.
func TestBucketPolicy(t *testing.T) {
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
	if err := s.MakeBucket(s3, "alice", "site", false); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.UserExists(ctx, "alice"); !ok || err != nil {
		t.Errorf("alice exists: %v, %v", ok, err)
	}
	if ok, err := s.UserExists(ctx, "mallory"); ok || err != nil {
		t.Errorf("mallory exists: %v, %v", ok, err)
	}

	closed := []byte(`{"Statement":[{"Effect":"Deny"}]}`)
	if err := s.SetBucketPolicy(s3, "bob", "site", closed, false); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("bob: %v", err)
	}
	if err := s.SetBucketPolicy(s3, "alice", "site", closed, false); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Action != "bucket.policy" || e.By != "alice" || e.Text != "Set the policy of bucket site." || len(e.Changes) != 1 ||
		e.Changes[0] != (Change{What: "Bucket policy", From: "none", To: "set"}) {
		t.Errorf("the entry: %+v", e)
	}
	before := len(x.audit(AuditQuery{}))
	if err := s.SetBucketPolicy(s3, "alice", "site", closed, false); err != nil {
		t.Fatal(err)
	}
	if n := len(x.audit(AuditQuery{})); n != before {
		t.Errorf("the same again made %d entries", n-before)
	}
	if doc, err := s.BucketPolicy(ctx, "site"); err != nil || string(doc) != string(closed) {
		t.Errorf("policy = %s, %v", doc, err)
	}
	if doc, err := s.BucketPolicy(ctx, "nope"); err != nil || doc != nil {
		t.Errorf("no bucket's policy = %s, %v", doc, err)
	}
	if _, err := s.PublicReader(ctx, "site"); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("reader of a closed bucket: %v", err)
	}

	open := []byte(`{"Statement":[{"Effect":"Allow","Principal":"*"}]}`)
	if err := s.SetBucketPolicy(s3, "alice", "site", open, true); !errors.Is(err, adapter.ErrPublicOff) {
		t.Errorf("public while off: %v", err)
	}
	if on, _ := s.PublicBucketsOn(ctx); on {
		t.Error("public buckets start on")
	}
	if err := s.SetPublicBucketsOn(admin, true); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Action != "buckets.public-on" || e.By != "admin" {
		t.Errorf("the switch's entry: %+v", e)
	}
	if err := s.SetBucketPolicy(s3, "alice", "site", open, true); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); !strings.Contains(e.Text, "anyone can read it over S3, without a key, with alice's access") || len(e.Changes) != 2 ||
		e.Changes[0] != (Change{What: "Bucket policy"}) || e.Changes[1] != (Change{What: "Read without a key", From: "no", To: "yes"}) {
		t.Errorf("the public entry: %+v", e)
	}
	if r, err := s.PublicReader(ctx, "site"); r != "alice" || err != nil {
		t.Errorf("reader = %q, %v", r, err)
	}
	all, _ := s.Shares(ctx)
	if len(all) != 1 || !all[0].Policy || !all[0].Public {
		t.Errorf("shares = %+v", all)
	}

	// The same policy, set by an administrator: reads act as them now.
	if err := s.SetBucketPolicy(admin, "admin", "site", open, true); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); len(e.Changes) != 1 || e.Changes[0] != (Change{What: "Public reads act as", From: "alice", To: "admin"}) {
		t.Errorf("the administrator's entry: %+v", e)
	}
	if err := s.SetPublicBucketsOn(admin, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PublicReader(ctx, "site"); !errors.Is(err, adapter.ErrDenied) {
		t.Errorf("reader once off: %v", err)
	}
	if doc, _ := s.BucketPolicy(ctx, "site"); string(doc) != string(open) {
		t.Errorf("policy once off = %s", doc)
	}

	if err := s.SetBucketPolicy(s3, "alice", "site", nil, false); err != nil {
		t.Fatal(err)
	}
	if e := x.latest(); e.Text != "Removed the policy of bucket site." || len(e.Changes) != 2 ||
		e.Changes[0] != (Change{What: "Bucket policy", From: "set", To: "none"}) {
		t.Errorf("the removal's entry: %+v", e)
	}
	if doc, _ := s.BucketPolicy(ctx, "site"); doc != nil {
		t.Errorf("policy after = %s", doc)
	}
	all, _ = s.Shares(ctx)
	if all[0].Policy || all[0].Public {
		t.Errorf("shares after = %+v", all)
	}
}
