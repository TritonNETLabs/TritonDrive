package scenarios

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TritonNETLabs/TritonDrive/test/e2e/runner"
)

// S3 versioning (ADR-0073) and Object Lock (ADR-0074), with the AWS CLI,
// and what they mean for the same files over the other protocols.

// s3Bucket is a scenario's bucket, made by a user of its own.
type s3Bucket struct {
	r    *runner.Run
	name string
	u    *runner.Bench // its maker, on the bucket's share
}

// newBucket makes a bucket over S3 as a new user, who may use it over
// every protocol, NFS from the bench network included.
func newBucket(r *runner.Run, name, maker string, create ...string) s3Bucket {
	r.T.Helper()
	return newBucketOn(r, r.B.Creds.Volume, name, maker, create...)
}

// newBucketOn is newBucket on a volume of the scenario's own.
func newBucketOn(r *runner.Run, volume, name, maker string, create ...string) s3Bucket {
	r.T.Helper()
	u := s3User(r, maker)
	if err := u.NewSMBPassword(r.Ctx); err != nil {
		r.Fatalf("making %s an SMB password: %v", maker, err)
	}
	dropShare(r, name)
	placeBucketsOn(r, volume)
	if err := r.B.LetMakeBuckets(r.Ctx, maker, true); err != nil {
		r.Fatalf("letting %s make buckets: %v", maker, err)
	}
	b := s3Bucket{r: r, name: name, u: u.OnShare(name)}
	if err := b.run("create-bucket", create...); err != nil {
		r.Fatalf("making the bucket: %v", err)
	}
	if err := r.B.API(r.Ctx, "PUT", "/api/shares/"+name, map[string]any{"volume": volume, "path": path.Join(bucketFolder, name),
		"smb_no_caching": true, "access": []map[string]any{{"user": maker, "writable": true}},
		"nfs_clients": []map[string]any{{"network": r.B.Subnet, "writable": true, "user": maker}}}, nil); err != nil {
		r.Fatalf("letting NFS clients use the bucket: %v", err)
	}
	return b
}

// run runs an s3api command on the bucket.
func (b s3Bucket) run(cmd string, args ...string) error {
	_, err := b.u.AWS(b.r.Ctx, b.r.T, append([]string{"s3api", cmd, "--bucket", b.name}, args...)...)
	return err
}

// ask is run, with the answer in out.
func (b s3Bucket) ask(out any, cmd string, args ...string) error {
	return b.u.AWSJSON(b.r.Ctx, b.r.T, out, append([]string{cmd, "--bucket", b.name}, args...)...)
}

// put writes an object, and returns its version's id.
func (b s3Bucket) put(key string, data []byte, args ...string) string {
	b.r.T.Helper()
	var out struct{ VersionId string }
	if err := b.ask(&out, "put-object", append([]string{"--key", key, "--body", b.r.LocalFile("body", data)}, args...)...); err != nil {
		b.r.Fatalf("writing %s: %v", key, err)
	}
	b.r.Res.Files++
	b.r.Res.Bytes += int64(len(data))
	return out.VersionId
}

// wantObject checks what an object reads as; args may name a version.
func (b s3Bucket) wantObject(when, key string, want []byte, args ...string) {
	b.r.T.Helper()
	file := filepath.Join(b.r.T.TempDir(), "object")
	err := b.run("get-object", append(append([]string{"--key", key}, args...), file)...)
	got, _ := os.ReadFile(file)
	if err != nil || !bytes.Equal(got, want) {
		b.r.Errorf("%s %s over S3: %d bytes %v, want the %d written", key, when, len(got), err, len(want))
	}
}

// versions lists the ids of a key's versions, the newest first, with "*"
// after the latest, and its delete markers' the same way.
func (b s3Bucket) versions(key string) (versions, markers []string) {
	b.r.T.Helper()
	type version struct {
		Key, VersionId string
		IsLatest       bool
	}
	var out struct{ Versions, DeleteMarkers []version }
	if err := b.ask(&out, "list-object-versions", "--prefix", key); err != nil {
		b.r.Fatalf("listing the versions of %s: %v", key, err)
	}
	ids := func(vs []version) (ids []string) {
		for _, v := range vs {
			if v.IsLatest {
				v.VersionId += "*"
			}
			ids = append(ids, v.VersionId)
		}
		return ids
	}
	return ids(out.Versions), ids(out.DeleteMarkers)
}

func (b s3Bucket) wantVersions(when, key string, versions, markers []string) {
	b.r.T.Helper()
	if v, m := b.versions(key); !slices.Equal(v, versions) || !slices.Equal(m, markers) {
		b.r.Errorf("the versions of %s %s: %q and markers %q, want %q and %q", key, when, v, m, versions, markers)
	}
}

// TestSmokeS3Versioning: a bucket's maker turns its versioning on. An
// object written over keeps the version before it; deleted, it leaves a
// delete marker, and is gone from the web app too. Its versions are listed
// and an old one reads right. Deleting the marker brings the object back,
// and copying an old version over it restores that one. A change over
// WebDAV or SMB is made in place and keeps no version, and the older ones
// stay as they were. The bucket can't be deleted while it keeps versions.
func TestSmokeS3Versioning(t *testing.T) {
	r := bench.Start(t, "smoke", "s3", "versioning")
	ctx := r.Ctx
	const key = "plan.txt"
	b := newBucket(r, "versioned", "version-maker")
	files := r.B.VolumeFiles()
	inVolume := path.Join(bucketFolder, b.name, key)

	var state struct{ Status string }
	if err := b.ask(&state, "get-bucket-versioning"); err != nil || state.Status != "" {
		r.Errorf("a new bucket's versioning: %q %v, want never turned on", state.Status, err)
	}
	if err := b.run("put-bucket-versioning", "--versioning-configuration", "Status=Enabled"); err != nil {
		r.Fatalf("turning versioning on: %v", err)
	}
	if err := b.ask(&state, "get-bucket-versioning"); err != nil || state.Status != "Enabled" {
		r.Errorf("the bucket's versioning: %q %v, want Enabled", state.Status, err)
	}

	// Written over, and deleted.
	one, two := random(300<<10), random(200<<10)
	v1 := b.put(key, one)
	v2 := b.put(key, two)
	if v1 == "" || v2 == "" || v1 == v2 || v1 == "null" || v2 == "null" {
		r.Fatalf("the versions' ids: %q and %q, want two of their own", v1, v2)
	}
	b.wantObject("written over", key, two)
	b.wantVersions("written over", key, []string{v2 + "*", v1}, nil)
	var gone struct {
		DeleteMarker bool
		VersionId    string
	}
	if err := b.ask(&gone, "delete-object", "--key", key); err != nil || !gone.DeleteMarker || gone.VersionId == "" {
		r.Fatalf("deleting the object: %+v %v, want a delete marker", gone, err)
	}
	wantS3(r, "reading the deleted object", b.run("get-object", "--key", key, filepath.Join(r.Dir("gone"), key)), "NoSuchKey")
	if _, err := files.Get(ctx, inVolume); !answered(err, http.StatusNotFound, "") {
		r.Errorf("the deleted object in the web app: %v, want 404", err)
	}
	b.wantVersions("deleted", key, []string{v2, v1}, []string{gone.VersionId + "*"})
	b.wantObject("deleted, its first version", key, one, "--version-id", v1)

	// Brought back, and then the first version restored.
	if err := b.run("delete-object", "--key", key, "--version-id", gone.VersionId); err != nil {
		r.Fatalf("deleting the delete marker: %v", err)
	}
	b.wantObject("brought back", key, two)
	if got, err := files.Get(ctx, inVolume); err != nil || !bytes.Equal(got, two) {
		r.Errorf("the object brought back, in the web app: %d bytes %v, want the %d written", len(got), err, len(two))
	}
	if err := b.run("copy-object", "--key", key, "--copy-source", b.name+"/"+key+"?versionId="+v1); err != nil {
		r.Fatalf("copying the first version over the object: %v", err)
	}
	b.wantObject("restored to its first version", key, one)
	if v, m := b.versions(key); len(v) != 3 || !slices.Equal(v[1:], []string{v2, v1}) || len(m) != 0 {
		r.Fatalf("the versions once restored: %q and markers %q, want a new one, %s and %s", v, m, v2, v1)
	}

	// Changed over other protocols: in place, with no version kept.
	smb, err := r.B.MountedHand(ctx, t, b.u.SMBKernel(t))
	if err != nil {
		r.Fatalf("mounting the bucket's share over SMB: %v", err)
	}
	var last []byte
	for _, h := range []runner.Hand{b.u.WebDAVHand(), smb} {
		last = random(100 << 10)
		if err := h.Write(ctx, key, last); err != nil {
			r.Fatalf("changing the object over %s: %v", h.Name, err)
		}
		b.wantObject("changed over "+h.Name, key, last)
		b.wantVersions("changed over "+h.Name, key, []string{"null*", v2, v1}, nil)
	}
	b.wantObject("changed over other protocols, its first version", key, one, "--version-id", v1)
	b.wantObject("changed over other protocols, its second version", key, two, "--version-id", v2)
	three := random(50 << 10)
	v3 := b.put(key, three)
	b.wantVersions("written over S3 again", key, []string{v3 + "*", "null", v2, v1}, nil)
	b.wantObject("written over S3 again, as SMB left it", key, last, "--version-id", "null")

	// The bucket goes once its versions have.
	if err := b.run("delete-object", "--key", key); err != nil {
		r.Fatalf("deleting the object: %v", err)
	}
	wantS3(r, "deleting the bucket while it keeps versions", b.run("delete-bucket"), "BucketNotEmpty")
	_, markers := b.versions(key)
	if len(markers) != 1 {
		r.Fatalf("the delete markers: %q, want one", markers)
	}
	for _, id := range []string{v1, v2, "null", v3, markers[0][:len(markers[0])-1]} {
		wantS3(r, "deleting version "+id, b.run("delete-object", "--key", key, "--version-id", id), "")
	}
	b.wantVersions("with every version deleted", key, nil, nil)
	wantS3(r, "deleting the empty bucket", b.run("delete-bucket"), "")
}

// TestSmokeS3ObjectLock: a bucket is made with Object Lock; one file in it
// has a retention, another a legal hold. Over SMB, NFS 4.2, NFS 3, WebDAV,
// SFTP and the web app -- as the share's user and as an administrator --
// both read right, and neither can be written, renamed or deleted, nor the
// folder of one deleted, while a file beside them with no lock can. Over
// S3 a locked version isn't deleted, and writing its key adds a version. A
// file whose hold is released changes again, and one whose retention ends
// can be deleted.
func TestSmokeS3ObjectLock(t *testing.T) {
	r := bench.Start(t, "smoke", "s3", "object lock")
	ctx := r.Ctx
	const kept, held, short = "backups/kept.bin", "held.bin", "short.bin"
	b := newBucket(r, "locked-files", "lock-maker", "--object-lock-enabled-for-bucket")
	t.Cleanup(func() { // the locks go, and then the files
		ctx := context.Background()
		b.u.AWS(ctx, t, "s3api", "put-object-legal-hold", "--bucket", b.name, "--key", held, "--legal-hold", "Status=OFF")
		r.B.API(ctx, "POST", "/api/shares/"+b.name+"/lift-governance", nil, nil)
		r.B.VolumeFiles().Remove(ctx, path.Join(bucketFolder, b.name))
	})
	until := func(d time.Duration) (time.Time, []string) {
		at := time.Now().UTC().Add(d).Truncate(time.Second)
		return at, []string{"--object-lock-mode", "GOVERNANCE", "--object-lock-retain-until-date", at.Format(time.RFC3339)}
	}

	locked := map[string][]byte{kept: random(300 << 10), held: random(200 << 10)}
	_, hour := until(time.Hour)
	first := b.put(kept, locked[kept], hour...)
	b.put(held, locked[held], "--object-lock-legal-hold-status", "ON")

	// The hands that try.
	u, err := r.B.SignIn(ctx, b.u.Creds.User, b.u.Creds.Password)
	if err != nil {
		r.Fatalf("signing the bucket's maker in: %s", b.u.Redact(err.Error()))
	}
	hands := []runner.Hand{b.u.WebDAVHand(), b.u.SFTPHand(t), u.ShareFiles(b.name).Hand("webapp user")}
	for _, c := range []runner.Client{b.u.SMBKernel(t), b.u.NFSKernel(t, "4.2"), b.u.NFSKernel(t, "3")} {
		h, err := r.B.MountedHand(ctx, t, c)
		if err != nil {
			r.Fatalf("mounting the bucket's share over %s: %v", c.Label(), err)
		}
		hands = append(hands, h)
	}
	unchanged := func(after string) {
		t.Helper()
		for p, data := range locked {
			if got, err := r.B.VolumeFiles().Get(ctx, path.Join(bucketFolder, b.name, p)); err != nil || !bytes.Equal(got, data) {
				r.Errorf("%s after %s: %d bytes %v, want the %d locked", p, after, len(got), err, len(data))
			}
		}
	}
	for i, h := range hands {
		refused := func(what string, err error) {
			t.Helper()
			if err == nil {
				r.Errorf("%s over %s: it worked, want it refused", what, h.Name)
			} else if !h.Refused(err) {
				r.Errorf("%s over %s: %v, want it refused as not permitted", what, h.Name, err)
			}
		}
		for p, data := range locked {
			if got, err := h.Read(ctx, p); err != nil || !bytes.Equal(got, data) {
				r.Errorf("reading %s over %s: %d bytes %v, want the %d written", p, h.Name, len(got), err, len(data))
			}
			refused("writing "+p, h.Write(ctx, p, []byte("ransom\n")))
			refused("renaming "+p, h.Rename(ctx, p, p+".renamed"))
			refused("deleting "+p, h.Remove(ctx, p))
		}
		unchanged(h.Name)

		// The same changes to a file with no lock.
		free := "free-" + string(rune('a'+i)) + ".txt"
		b.put(free, []byte("free\n"))
		if err := h.Write(ctx, free, []byte("changed\n")); err != nil {
			r.Errorf("writing a file with no lock over %s: %v", h.Name, err)
		}
		b.wantObject("changed over "+h.Name, free, []byte("changed\n"))
		if err := h.Rename(ctx, free, "moved-"+free); err != nil {
			r.Errorf("renaming a file with no lock over %s: %v", h.Name, err)
		} else if err := h.Remove(ctx, "moved-"+free); err != nil {
			r.Errorf("deleting a file with no lock over %s: %v", h.Name, err)
		}
	}

	// An administrator is refused too, and so is the folder.
	in := path.Join(bucketFolder, b.name)
	admin := r.B.VolumeFiles().Hand("webapp administrator")
	for what, err := range map[string]error{
		"writing it":    admin.Write(ctx, path.Join(in, kept), []byte("ransom\n")),
		"renaming it":   admin.Rename(ctx, path.Join(in, kept), path.Join(in, "backups/renamed.bin")),
		"deleting it":   admin.Remove(ctx, path.Join(in, kept)),
		"its folder":    admin.Remove(ctx, path.Join(in, path.Dir(kept))),
		"the bucket's":  admin.Remove(ctx, in),
		"the held file": admin.Remove(ctx, path.Join(in, held)),
	} {
		if !admin.Refused(err) {
			r.Errorf("an administrator changing a locked file (%s): %v, want 403 retained", what, err)
		}
	}
	unchanged("an administrator")

	// Over S3: the version stays, whatever happens to its key.
	wantS3(r, "deleting the locked version", b.run("delete-object", "--key", kept, "--version-id", first), "AccessDenied")
	next := b.put(kept, []byte("the next backup\n"))
	b.wantVersions("written over", kept, []string{next + "*", first}, nil)
	b.wantObject("written over, the locked version", kept, locked[kept], "--version-id", first)
	wantS3(r, "deleting the locked version once written over", b.run("delete-object", "--key", kept, "--version-id", first), "AccessDenied")

	// Released, and ended.
	dav := hands[0]
	if err := b.run("put-object-legal-hold", "--key", held, "--legal-hold", "Status=OFF"); err != nil {
		r.Fatalf("releasing the legal hold: %v", err)
	}
	if err := dav.Write(ctx, held, []byte("released\n")); err != nil {
		r.Errorf("writing the file once its hold was released: %v", err)
	}
	b.wantObject("once its hold was released", held, []byte("released\n"))
	end, soon := until(10 * time.Second)
	b.put(short, []byte("for ten seconds\n"), soon...)
	if err := dav.Remove(ctx, short); !dav.Refused(err) {
		r.Errorf("deleting a file before its retention ends: %v, want it refused", err)
	}
	time.Sleep(time.Until(end.Add(time.Second)))
	if err := dav.Remove(ctx, short); err != nil {
		r.Errorf("deleting a file whose retention ended: %v", err)
	}
	if _, err := r.B.VolumeFiles().Get(ctx, path.Join(in, short)); !answered(err, http.StatusNotFound, "") {
		r.Errorf("the file after it was deleted: %v, want 404", err)
	}

	// An administrator lifts what is left of the governance retentions.
	var lifted struct{ Lifted int }
	if err := r.B.API(ctx, "POST", "/api/shares/"+url.PathEscape(b.name)+"/lift-governance", nil, &lifted); err != nil || lifted.Lifted != 1 {
		r.Errorf("lifting the governance retentions: %d %v, want 1", lifted.Lifted, err)
	}
	wantS3(r, "deleting the version once lifted", b.run("delete-object", "--key", kept, "--version-id", first), "")
}

// TestSmokeS3ObjectLockAdmin: what an administrator can do about locks, on
// a volume of the scenario's own. Governance: over S3 nobody ends or
// shortens a retention, S3's bypass header or not, and one lengthens; only
// an administrator lifts a bucket's, and legal holds stay. A snapshot is
// restored beside a locked file but never over it, its folder or its
// volume. Compliance: an administrator lifts, shortens and changes
// nothing, and can't delete the bucket or have it lead elsewhere. The
// locked file's folder moved out of the bucket, the bucket goes, but not
// the volume -- until the retention ends. A legal hold doesn't keep it.
func TestSmokeS3ObjectLockAdmin(t *testing.T) {
	r := bench.Start(t, "smoke", "s3", "object lock, as an administrator")
	ctx := r.Ctx
	const volume, governed, held, kept = "lock-vault", "governed/file.bin", "held.bin", "archive/kept.bin"
	const lasts = 45 * time.Second // the compliance retention: nobody can end it, so the scenario waits it out
	if err := r.B.API(ctx, "POST", "/api/volumes", map[string]any{"name": volume, "profile": profile}, nil); err != nil {
		r.Fatalf("making the volume: %v", err)
	}
	var ends time.Time
	t.Cleanup(func() {
		time.Sleep(time.Until(ends.Add(time.Second)))
		r.B.DropVolume(context.Background(), volume)
	})
	b := newBucketOn(r, volume, "vault-bucket", "vault-maker", "--object-lock-enabled-for-bucket")
	files := r.B.OnVolume(volume).VolumeFiles()
	admin := files.Hand("webapp administrator")
	in := func(p string) string { return path.Join(bucketFolder, b.name, p) }
	at := func(d time.Duration) string { return time.Now().UTC().Add(d).Format(time.RFC3339) }
	retain := func(key, mode, until string) error {
		return b.run("put-object-retention", "--key", key, "--retention", "Mode="+mode+",RetainUntilDate="+until)
	}
	retained := func(what string, err error) {
		t.Helper()
		if !admin.Refused(err) {
			r.Errorf("%s: %v, want 403 retained", what, err)
		}
	}
	reads := func(when, p string, want []byte) {
		t.Helper()
		if got, err := files.Get(ctx, p); err != nil || !bytes.Equal(got, want) {
			r.Errorf("%s %s: %d bytes %v, want the %d locked", p, when, len(got), err, len(want))
		}
	}
	lift := func(want int) {
		t.Helper()
		var out struct{ Lifted int }
		if err := r.B.API(ctx, "POST", "/api/shares/"+b.name+"/lift-governance", nil, &out); err != nil || out.Lifted != want {
			r.Errorf("lifting the governance retentions: %d %v, want %d", out.Lifted, err, want)
		}
	}
	snapshot := func() int64 {
		t.Helper()
		var s struct{ ID int64 }
		if err := r.B.API(ctx, "POST", "/api/volumes/"+volume+"/snapshots", map[string]string{"name": "locked"}, &s); err != nil {
			r.Fatalf("taking a snapshot: %v", err)
		}
		return s.ID
	}
	restore := func(id int64, p string, over bool) (string, error) {
		var out struct{ Path string }
		err := r.B.API(ctx, "POST", "/api/files/"+volume+"/restore", map[string]any{"snapshot": id, "path": p, "replace": over}, &out)
		return out.Path, err
	}

	// Governance, and a legal hold.
	data := map[string][]byte{governed: random(200 << 10), held: random(100 << 10), kept: random(300 << 10)}
	version := b.put(governed, data[governed], "--object-lock-mode", "GOVERNANCE", "--object-lock-retain-until-date", at(time.Hour))
	b.put(held, data[held], "--object-lock-legal-hold-status", "ON")
	wantS3(r, "deleting the version with the bypass header", b.run("delete-object", "--key", governed, "--version-id", version, "--bypass-governance-retention"), "AccessDenied")
	wantS3(r, "shortening the governance retention", retain(governed, "GOVERNANCE", at(time.Minute)), "AccessDenied")
	wantS3(r, "lengthening the governance retention", retain(governed, "GOVERNANCE", at(2*time.Hour)), "")
	u, err := r.B.SignIn(ctx, b.u.Creds.User, b.u.Creds.Password)
	if err != nil {
		r.Fatalf("signing the bucket's maker in: %s", b.u.Redact(err.Error()))
	}
	if err := u.API(ctx, "POST", "/api/shares/"+b.name+"/lift-governance", nil, nil); !answered(err, http.StatusForbidden, "admin_only") {
		r.Errorf("the bucket's maker lifting its governance retentions: %v, want 403 admin_only", err)
	}

	id := snapshot()
	for what, p := range map[string]string{"the locked file": in(governed), "its folder": in(path.Dir(governed)), "its volume": "/"} {
		_, err := restore(id, p, true)
		retained("restoring a snapshot over "+what, err)
	}
	reads("after the snapshot wasn't restored", in(governed), data[governed])
	copied, err := restore(id, in(governed), false)
	if err != nil {
		r.Fatalf("restoring the locked file beside itself: %v", err)
	}
	reads("restored as a copy", copied, data[governed])
	if err := admin.Remove(ctx, copied); err != nil {
		r.Errorf("deleting the copy, which has no lock: %v", err)
	}

	lift(1)
	if err := admin.Write(ctx, in(governed), []byte("lifted\n")); err != nil {
		r.Errorf("writing the file once its retention was lifted: %v", err)
	}
	retained("deleting the held file once the governance retentions were lifted", admin.Remove(ctx, in(held)))

	// Compliance.
	ends = time.Now().Add(lasts).Truncate(time.Second)
	until := ends.UTC().Format(time.RFC3339)
	version = b.put(kept, data[kept], "--object-lock-mode", "COMPLIANCE", "--object-lock-retain-until-date", until)
	lift(0)
	wantS3(r, "shortening the compliance retention", retain(kept, "COMPLIANCE", at(5*time.Second)), "AccessDenied")
	wantS3(r, "making the compliance retention governance", retain(kept, "GOVERNANCE", at(time.Hour)), "AccessDenied")
	wantS3(r, "deleting the version kept in compliance mode", b.run("delete-object", "--key", kept, "--version-id", version, "--bypass-governance-retention"), "AccessDenied")
	retained("an administrator deleting the file", admin.Remove(ctx, in(kept)))
	_, err = restore(snapshot(), in(path.Dir(kept)), true)
	retained("restoring a snapshot over the file's folder", err)

	locked := func(what string, err error) {
		t.Helper()
		if !answered(err, http.StatusConflict, "conflict") || !strings.Contains(err.Error(), "locked in compliance mode until "+ends.UTC().Format("2 January 2006")) {
			r.Errorf("%s: %v, want 409 conflict, saying until when files are locked in compliance mode", what, err)
		}
	}
	locked("deleting the bucket", r.B.API(ctx, "DELETE", "/api/shares/"+b.name, nil, nil))
	locked("having the bucket lead to another folder", r.B.API(ctx, "PUT", "/api/shares/"+b.name, map[string]any{"volume": volume, "path": "/elsewhere",
		"access": []map[string]any{{"user": b.u.Creds.User, "writable": true}}}, nil))
	b.wantObject("after the bucket wasn't deleted", kept, data[kept])

	// Its folder may move, and takes the lock along.
	if err := admin.Rename(ctx, in(path.Dir(kept)), "/moved"); err != nil {
		r.Fatalf("moving the locked file's folder out of the bucket: %v", err)
	}
	if err := r.B.API(ctx, "DELETE", "/api/shares/"+b.name, nil, nil); err != nil {
		r.Fatalf("deleting the bucket once the file kept in compliance mode had left it: %v", err)
	}
	retained("deleting the file once moved", admin.Remove(ctx, "/moved/kept.bin"))
	locked("deleting the volume", r.B.API(ctx, "DELETE", "/api/volumes/"+volume, nil, nil))
	reads("once moved", "/moved/kept.bin", data[kept])
	if !time.Now().Before(ends) {
		r.Fatalf("the compliance retention of %s ended before the checks did", lasts)
	}

	// Ended: the volume goes, with the held file in it.
	time.Sleep(time.Until(ends.Add(time.Second)))
	if err := r.B.API(ctx, "DELETE", "/api/volumes/"+volume, nil, nil); err != nil {
		r.Errorf("deleting the volume once the compliance retention ended: %v", err)
	}
}
