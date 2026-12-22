package scenarios

import (
	"bytes"
	"context"
	"maps"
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

// Buckets made over S3, their tags and their CORS rules (ADR-0072), with
// the AWS CLI and rclone. Each scenario makes its own users, with keys of
// their own, and its own buckets, in a folder of the bench volume apart
// from its shares, and removes them at its end.

// bucketFolder is where the scenarios' buckets go in the bench volume.
const bucketFolder = "/made-over-s3"

// placeBuckets has buckets made over S3 go in the bench volume, until the
// scenario ends.
func placeBuckets(r *runner.Run) {
	r.T.Helper()
	placeBucketsOn(r, r.B.Creds.Volume)
}

// placeBucketsOn is placeBuckets for a volume of the scenario's own.
func placeBucketsOn(r *runner.Run, volume string) {
	r.T.Helper()
	if err := r.B.SetBucketPlace(r.Ctx, runner.BucketPlace{Volume: volume, Folder: bucketFolder}); err != nil {
		r.Fatalf("choosing where buckets go: %v", err)
	}
	r.T.Cleanup(func() { r.B.SetBucketPlace(context.Background(), runner.BucketPlace{}) })
}

// s3User adds a user with an S3 key for the scenario.
func s3User(r *runner.Run, name string) *runner.Bench {
	r.T.Helper()
	u, err := r.B.S3User(r.T, name)
	if err != nil {
		r.Fatalf("adding %s, with an S3 key: %v", name, err)
	}
	return u
}

// dropShare removes a share when the scenario ends, if it is still there.
func dropShare(r *runner.Run, name string) {
	r.T.Cleanup(func() { r.B.API(context.Background(), "DELETE", "/api/shares/"+name, nil, nil) })
}

// wantS3 checks the S3 error a call ended with: "" for none.
func wantS3(r *runner.Run, what string, err error, code string) {
	r.T.Helper()
	if got := runner.S3Code(err); got != code {
		if got == "" {
			got = "it worked"
		}
		if code == "" {
			code = "it to work"
		}
		r.Errorf("%s: %s, want %s", what, got, code)
	}
}

// TestSmokeS3BucketsMade: nobody makes a bucket over S3 until an
// administrator picks a volume for them, and then only a user the
// administrator lets. The AWS CLI and rclone each make one: a share on a
// new folder there, its maker's alone. A name that is taken is refused,
// whoever has it, and so is a folder already there, whose file stays. Only
// the maker deletes a bucket, only empty, and its folder goes with it; a
// share made on the Shares page isn't its user's to delete. The activity
// log says who made and deleted it.
func TestSmokeS3BucketsMade(t *testing.T) {
	r := bench.Start(t, "smoke", "s3", "buckets made")
	ctx := r.Ctx
	const byAWS, byRclone, taken, shared = "made-by-aws", "made-by-rclone", "made-taken", "made-on-the-page"
	since := "&since=" + url.QueryEscape(time.Now().UTC().Add(-time.Second).Format(time.RFC3339))
	maker, other := s3User(r, "bucket-maker"), s3User(r, "bucket-other")
	for _, n := range []string{byAWS, byRclone, taken, shared} {
		dropShare(r, n)
	}
	files := r.B.VolumeFiles()
	mb := func(u *runner.Bench, name string) error {
		_, err := u.AWS(ctx, t, "s3", "mb", "s3://"+name)
		return err
	}
	rb := func(u *runner.Bench, name string) error {
		_, err := u.AWS(ctx, t, "s3", "rb", "s3://"+name)
		return err
	}
	buckets := func(who string, u *runner.Bench, want ...string) {
		t.Helper()
		got, err := u.Buckets(ctx, t)
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) {
			r.Errorf("%s's buckets: %q %v, want %q", who, got, err, want)
		}
	}
	isShare := func(name string, want bool) runner.BucketShare {
		t.Helper()
		sh, ok, err := r.B.BucketShare(ctx, name)
		if err != nil {
			r.Fatalf("listing the shares: %v", err)
		}
		if ok != want {
			r.Errorf("a share %s: %v, want %v", name, ok, want)
		}
		return sh
	}
	folder := func(name string) error {
		return r.B.API(ctx, "GET", "/api/files/"+url.PathEscape(r.B.Creds.Volume)+"?path="+url.QueryEscape(path.Join(bucketFolder, name)), nil, nil)
	}

	// No volume picked: refused, even for a user who may, and the error
	// says what is missing.
	if p, err := r.B.BucketPlace(ctx); err != nil || p.Volume != "" {
		r.Fatalf("buckets go to %+v (%v) before an administrator chooses, want nowhere", p, err)
	}
	if err := r.B.LetMakeBuckets(ctx, maker.Creds.User, true); err != nil {
		r.Fatalf("letting %s make buckets: %v", maker.Creds.User, err)
	}
	err := mb(maker, byAWS)
	wantS3(r, "making a bucket with no volume picked", err, "AccessDenied")
	if err != nil && !strings.Contains(err.Error(), "an administrator chooses where they go") {
		r.Errorf("the refusal doesn't say that an administrator chooses where buckets go: %v", err)
	}
	isShare(byAWS, false)

	// Picked: a user who may makes one, another user doesn't.
	placeBuckets(r)
	wantS3(r, "making a bucket as a user who may not", mb(other, byAWS), "AccessDenied")
	isShare(byAWS, false)
	r.Measure("aws s3 mb", 0, 0, func() (runner.Ops, error) { return nil, mb(maker, byAWS) })
	r.Measure("rclone mkdir", 0, 0, func() (runner.Ops, error) {
		_, err := maker.S3RcloneRun(ctx, "mkdir", "td:"+byRclone)
		return nil, err
	})
	for _, n := range []string{byAWS, byRclone} {
		sh := isShare(n, true)
		if sh.Maker != maker.Creds.User || sh.Volume != r.B.Creds.Volume || sh.Path != path.Join(bucketFolder, n) ||
			len(sh.Access) != 1 || sh.Access[0].User != maker.Creds.User || !sh.Access[0].Writable {
			r.Errorf("the bucket's share: %+v, want %s in %s, made by %s and theirs alone to write", sh, n, bucketFolder, maker.Creds.User)
		}
	}
	buckets("the maker", maker, byAWS, byRclone)
	buckets("another user", other)

	// It holds files, which are where the bucket is in the volume.
	data := random(1 << 20)
	src := r.LocalFile("photo.bin", data)
	if _, err := maker.AWS(ctx, t, "s3", "cp", "--no-progress", src, "s3://"+byAWS+"/photo.bin"); err != nil {
		r.Fatalf("writing to the new bucket: %v", err)
	}
	r.Res.Files, r.Res.Bytes = 1, int64(len(data))
	if got, err := files.Get(ctx, path.Join(bucketFolder, byAWS, "photo.bin")); err != nil || !bytes.Equal(got, data) {
		r.Errorf("the file in the web app: %d bytes %v, want the %d written", len(got), err, len(data))
	}
	_, err = other.AWS(ctx, t, "s3api", "list-objects-v2", "--bucket", byAWS)
	wantS3(r, "listing another user's bucket", err, "NoSuchBucket")

	// Names that are taken, or not names.
	create := func(u *runner.Bench, name string) error {
		_, err := u.AWS(ctx, t, "s3api", "create-bucket", "--bucket", name)
		return err
	}
	if err := r.B.LetMakeBuckets(ctx, other.Creds.User, true); err != nil {
		r.Fatalf("letting %s make buckets: %v", other.Creds.User, err)
	}
	wantS3(r, "making a bucket again", create(maker, byAWS), "BucketAlreadyOwnedByYou")
	wantS3(r, "making a bucket of another user's name", create(other, byAWS), "BucketAlreadyExists")
	wantS3(r, "making a bucket of the bench share's name", create(other, r.B.Creds.Share), "BucketAlreadyExists")
	keep := path.Join(bucketFolder, taken, "keep.txt")
	if err := files.Mkdir(ctx, path.Dir(keep)); err != nil {
		r.Fatalf("making a folder where buckets go: %v", err)
	}
	if _, err := files.Put(ctx, keep, []byte("not theirs\n"), "fail"); err != nil {
		r.Fatalf("writing a file where buckets go: %v", err)
	}
	wantS3(r, "making a bucket of a folder that is there", create(other, taken), "BucketAlreadyExists")
	isShare(taken, false)
	if got, err := files.Get(ctx, keep); err != nil || string(got) != "not theirs\n" {
		r.Errorf("the folder's file: %q %v, want it as it was", got, err)
	}
	wantS3(r, "making a bucket named made_up", create(maker, "made_up"), "InvalidBucketName")
	isShare("made_up", false)

	// A share made on the Shares page: its user writes to it, and doesn't
	// delete it.
	onPage := path.Join(bucketFolder, shared)
	if err := files.Mkdir(ctx, onPage); err != nil {
		r.Fatalf("making the share's folder: %v", err)
	}
	if err := r.B.API(ctx, "POST", "/api/shares", map[string]any{"name": shared, "volume": r.B.Creds.Volume, "path": onPage,
		"access": []map[string]any{{"user": maker.Creds.User, "writable": true}}}, nil); err != nil {
		r.Fatalf("making a share: %v", err)
	}
	wantS3(r, "deleting a share made on the Shares page", rb(maker, shared), "AccessDenied")
	isShare(shared, true)

	// Deleting: only the maker, and only empty.
	wantS3(r, "deleting another user's bucket", rb(other, byAWS), "NoSuchBucket")
	wantS3(r, "deleting a bucket with a file in it", rb(maker, byAWS), "BucketNotEmpty")
	isShare(byAWS, true)
	back := filepath.Join(r.Dir("back"), "photo.bin")
	if _, err := maker.AWS(ctx, t, "s3", "cp", "--no-progress", "s3://"+byAWS+"/photo.bin", back); err != nil {
		r.Fatalf("reading the file after the refusals: %v", err)
	}
	if got, err := os.ReadFile(back); err != nil || !bytes.Equal(got, data) {
		r.Errorf("the file after the refusals: %d bytes %v, want the %d written", len(got), err, len(data))
	}
	if _, err := maker.AWS(ctx, t, "s3", "rm", "s3://"+byAWS+"/photo.bin"); err != nil {
		r.Fatalf("deleting the file: %v", err)
	}
	wantS3(r, "deleting the empty bucket", rb(maker, byAWS), "")
	if _, err := maker.S3RcloneRun(ctx, "rmdir", "td:"+byRclone); err != nil {
		r.Errorf("rclone rmdir: %v", err)
	}
	for _, n := range []string{byAWS, byRclone} {
		isShare(n, false)
		if err := folder(n); !answered(err, http.StatusNotFound, "") {
			r.Errorf("the folder of %s after it was deleted: %v, want 404", n, err)
		}
	}
	buckets("the maker", maker, shared)

	// No longer allowed.
	if err := r.B.LetMakeBuckets(ctx, maker.Creds.User, false); err != nil {
		r.Fatalf("no longer letting %s make buckets: %v", maker.Creds.User, err)
	}
	wantS3(r, "making a bucket once no longer allowed", mb(maker, byAWS), "AccessDenied")

	log, err := r.B.Audit(ctx, "area=shares&by="+maker.Creds.User+since)
	if err != nil {
		r.Fatalf("reading the activity log: %v", err)
	}
	got := texts(log)
	for _, want := range []string{
		"Made bucket " + byAWS + " over S3, on volume " + r.B.Creds.Volume + ".",
		"Made bucket " + byRclone + " over S3, on volume " + r.B.Creds.Volume + ".",
		"Deleted bucket " + byAWS + " over S3.", "Deleted bucket " + byRclone + " over S3.",
	} {
		i := slices.Index(got, want)
		if i < 0 {
			r.Errorf("the activity log lacks %q: it has %q", want, got)
		} else if log[i].Protocol != "s3" || log[i].Address == "" {
			r.Errorf("the entry %q is over %q from %q, want over s3 from the client's address", want, log[i].Protocol, log[i].Address)
		}
	}
}

// TestSmokeS3TagsAndCORS: tags given with an object, or a multipart
// upload, are read back, counted, replaced and deleted; a copy keeps them
// or takes its own; a change over WebDAV keeps them, and an S3 write
// doesn't. A bucket's tags and CORS rules are its maker's to change, not
// another writer's, and stay when an administrator changes who may use
// the bucket. A web page's preflight is answered as the rules say --
// refused with none, for another page and for another method -- and the
// page reads a presigned address.
func TestSmokeS3TagsAndCORS(t *testing.T) {
	r := bench.Start(t, "smoke", "s3", "tags and CORS")
	ctx := r.Ctx
	const bucket = "tagged-site"
	maker, writer, reader := s3User(r, "tag-maker"), s3User(r, "tag-writer"), s3User(r, "tag-reader")
	dropShare(r, bucket)
	placeBuckets(r)
	if err := r.B.LetMakeBuckets(ctx, maker.Creds.User, true); err != nil {
		r.Fatalf("letting %s make buckets: %v", maker.Creds.User, err)
	}
	if _, err := maker.AWS(ctx, t, "s3", "mb", "s3://"+bucket); err != nil {
		r.Fatalf("making the bucket: %v", err)
	}
	access := func(who ...map[string]any) {
		t.Helper()
		err := r.B.API(ctx, "PUT", "/api/shares/"+bucket, map[string]any{"volume": r.B.Creds.Volume, "path": path.Join(bucketFolder, bucket),
			"access": who, "smb_no_caching": true}, nil)
		if err != nil {
			r.Fatalf("changing who may use the bucket: %v", err)
		}
	}
	may := func(u *runner.Bench, write bool) map[string]any {
		return map[string]any{"user": u.Creds.User, "writable": write}
	}
	access(may(maker, true), may(writer, true), may(reader, false))

	// call runs an s3api command on the bucket.
	call := func(u *runner.Bench, args ...string) error {
		_, err := u.AWS(ctx, t, append([]string{"s3api", args[0], "--bucket", bucket}, args[1:]...)...)
		return err
	}
	// tags reads the bucket's tags, or an object's with --key.
	tags := func(u *runner.Bench, what ...string) (map[string]string, error) {
		var out struct {
			TagSet []struct{ Key, Value string }
		}
		cmd := "get-bucket-tagging"
		if len(what) > 0 {
			cmd = "get-object-tagging"
		}
		if err := u.AWSJSON(ctx, t, &out, append([]string{cmd, "--bucket", bucket}, what...)...); err != nil {
			return nil, err
		}
		m := map[string]string{}
		for _, tg := range out.TagSet {
			m[tg.Key] = tg.Value
		}
		return m, nil
	}
	wantTags := func(when string, want map[string]string, what ...string) {
		t.Helper()
		if got, err := tags(maker, what...); err != nil || !maps.Equal(got, want) {
			r.Errorf("the tags %s: %v %v, want %v", when, got, err, want)
		}
	}
	const key = "report.txt"
	text := []byte("the first report\n")
	body := r.LocalFile("report.txt", text)

	// An object's tags.
	if err := call(maker, "put-object", "--key", key, "--body", body, "--tagging", "year=2026&kind=report"); err != nil {
		r.Fatalf("writing an object with tags: %v", err)
	}
	wantTags("written with an object", map[string]string{"year": "2026", "kind": "report"}, "--key", key)
	var head struct{ TagCount int }
	out := filepath.Join(r.Dir("out"), key)
	if err := reader.AWSJSON(ctx, t, &head, "get-object", "--bucket", bucket, "--key", key, out); err != nil || head.TagCount != 2 {
		r.Errorf("reading the object: %d tags counted, %v, want 2", head.TagCount, err)
	}
	if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, text) {
		r.Errorf("the object read back: %q %v, want %q", got, err, text)
	}
	_, err := tags(reader, "--key", key)
	wantS3(r, "a read-only user reading an object's tags", err, "AccessDenied")
	final := "TagSet=[{Key=status,Value=final}]"
	wantS3(r, "a read-only user changing an object's tags", call(reader, "put-object-tagging", "--key", key, "--tagging", final), "AccessDenied")
	wantTags("after that", map[string]string{"year": "2026", "kind": "report"}, "--key", key)
	wantS3(r, "another writer changing an object's tags", call(writer, "put-object-tagging", "--key", key, "--tagging", final), "")
	status := map[string]string{"status": "final"}
	wantTags("replaced", status, "--key", key)
	wantS3(r, "tagging an object that isn't there", call(maker, "put-object-tagging", "--key", "missing.txt", "--tagging", final), "NoSuchKey")

	// Copies.
	from := bucket + "/" + key
	wantS3(r, "copying", call(maker, "copy-object", "--key", "copy.txt", "--copy-source", from), "")
	wantTags("of a copy", status, "--key", "copy.txt")
	wantS3(r, "copying with other tags", call(maker, "copy-object", "--key", "copy-2.txt", "--copy-source", from,
		"--tagging-directive", "REPLACE", "--tagging", "copied=yes"), "")
	wantTags("of a copy with its own", map[string]string{"copied": "yes"}, "--key", "copy-2.txt")

	// Changed over WebDAV, and then over S3.
	if code, err := maker.OnShare(bucket).DAVPut(ctx, key, []byte("changed over WebDAV\n"), ""); err != nil || code/100 != 2 {
		r.Fatalf("changing the object over WebDAV: %d %v", code, err)
	}
	wantTags("after a change over WebDAV", status, "--key", key)
	wantS3(r, "writing the object again", call(maker, "put-object", "--key", key, "--body", body), "")
	wantTags("after an S3 write", map[string]string{}, "--key", key)

	// A multipart upload's, and deleting them.
	var up struct{ UploadId string }
	var part struct{ ETag string }
	if err := maker.AWSJSON(ctx, t, &up, "create-multipart-upload", "--bucket", bucket, "--key", "parts.txt", "--tagging", "parts=1"); err != nil {
		r.Fatalf("starting a multipart upload: %v", err)
	}
	if err := maker.AWSJSON(ctx, t, &part, "upload-part", "--bucket", bucket, "--key", "parts.txt", "--upload-id", up.UploadId,
		"--part-number", "1", "--body", body); err != nil {
		r.Fatalf("sending its part: %v", err)
	}
	wantS3(r, "completing the multipart upload", call(maker, "complete-multipart-upload", "--key", "parts.txt", "--upload-id", up.UploadId,
		"--multipart-upload", `{"Parts":[{"PartNumber":1,"ETag":`+part.ETag+`}]}`), "")
	wantTags("of a multipart upload", map[string]string{"parts": "1"}, "--key", "parts.txt")
	wantS3(r, "deleting an object's tags", call(maker, "delete-object-tagging", "--key", "parts.txt"), "")
	wantTags("deleted", map[string]string{}, "--key", "parts.txt")

	// The bucket's tags: its maker's to change, any writer's to read.
	_, err = tags(maker)
	wantS3(r, "a new bucket's tags", err, "NoSuchTagSet")
	wantS3(r, "the maker tagging the bucket", call(maker, "put-bucket-tagging", "--tagging", "TagSet=[{Key=env,Value=test},{Key=team,Value=web}]"), "")
	site := map[string]string{"env": "test", "team": "web"}
	wantTags("of the bucket", site)
	if got, err := tags(writer); err != nil || !maps.Equal(got, site) {
		r.Errorf("the bucket's tags as another writer reads them: %v %v, want %v", got, err, site)
	}
	wantS3(r, "another writer tagging the bucket", call(writer, "put-bucket-tagging", "--tagging", final), "AccessDenied")
	wantS3(r, "another writer deleting the bucket's tags", call(writer, "delete-bucket-tagging"), "AccessDenied")
	wantTags("of the bucket after that", site)

	// A web page: refused until the bucket's rules let it.
	page, stranger := r.B.Page("https://app.example"), r.B.Page("https://other.example")
	refused := func(when string, p runner.Page, method string) {
		t.Helper()
		code, h, err := p.Preflight(ctx, bucket, key, method)
		if err != nil || code != http.StatusForbidden || h.Get("Access-Control-Allow-Origin") != "" {
			r.Errorf("a preflight %s: %d, allowing %q, %v, want 403", when, code, h.Get("Access-Control-Allow-Origin"), err)
		}
	}
	allowed := func(when string) {
		t.Helper()
		code, h, err := page.Preflight(ctx, bucket, key, "PUT", "content-type")
		if err != nil || code != http.StatusOK || h.Get("Access-Control-Allow-Origin") != page.Origin ||
			!strings.Contains(h.Get("Access-Control-Allow-Methods"), "PUT") || !strings.Contains(strings.ToLower(h.Get("Access-Control-Allow-Headers")), "content-type") {
			r.Errorf("a preflight %s: %d %v %v, want 200, letting %s PUT with a content type", when, code, h, err, page.Origin)
		}
	}
	const rules = `{"CORSRules":[{"AllowedOrigins":["https://app.example"],"AllowedMethods":["GET","PUT"],"AllowedHeaders":["content-type"],"MaxAgeSeconds":60}]}`
	refused("with no rules", page, "PUT")
	wantS3(r, "another writer setting CORS rules", call(writer, "put-bucket-cors", "--cors-configuration", rules), "AccessDenied")
	refused("after another writer's try", page, "PUT")
	wantS3(r, "the maker setting CORS rules", call(maker, "put-bucket-cors", "--cors-configuration", rules), "")
	allowed("once the rules are set")
	refused("from another page", stranger, "PUT")
	refused("for a method the rules leave out", page, "DELETE")
	signed, err := maker.AWS(ctx, t, "s3", "presign", "s3://"+from, "--expires-in", "300")
	if err != nil {
		r.Fatalf("presigning an address: %v", err)
	}
	if code, h, got, err := page.Get(ctx, signed); err != nil || code != http.StatusOK || !bytes.Equal(got, text) || h.Get("Access-Control-Allow-Origin") != page.Origin {
		r.Errorf("the page reading a presigned address: %d %q, allowing %q, %v, want the object, for %s", code, got, h.Get("Access-Control-Allow-Origin"), err, page.Origin)
	}
	if code, h, _, err := stranger.Get(ctx, signed); err != nil || h.Get("Access-Control-Allow-Origin") != "" {
		r.Errorf("another page reading it: %d, allowing %q, %v, want it not allowed", code, h.Get("Access-Control-Allow-Origin"), err)
	}

	// An administrator's change on the Shares page keeps what S3 set.
	access(may(maker, true), may(writer, true))
	wantTags("of the bucket after a change on the Shares page", site)
	allowed("after a change on the Shares page")

	wantS3(r, "deleting the CORS rules", call(maker, "delete-bucket-cors"), "")
	refused("once the rules are gone", page, "PUT")
	wantS3(r, "deleting the bucket's tags", call(maker, "delete-bucket-tagging"), "")
	_, err = tags(maker)
	wantS3(r, "the bucket's tags once deleted", err, "NoSuchTagSet")
	r.Res.Files, r.Res.Bytes = 1, int64(len(text))
}
