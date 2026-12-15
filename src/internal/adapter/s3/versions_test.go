package s3

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs/acl"
)

func setVersioning(c *s3.Client, bucket string, status types.BucketVersioningStatus) error {
	_, err := c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
		VersioningConfiguration: &types.VersioningConfiguration{Status: status}})
	return err
}

func getVersion(t *testing.T, c *s3.Client, bucket, key, id string) (string, *s3.GetObjectOutput, error) {
	t.Helper()
	out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), VersionId: aws.String(id)})
	if err != nil {
		return "", out, err
	}
	defer out.Body.Close()
	b, err := io.ReadAll(out.Body)
	return string(b), out, err
}

func deleteVersion(c *s3.Client, bucket, key, id string) (*s3.DeleteObjectOutput, error) {
	in := &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}
	if id != "" {
		in.VersionId = aws.String(id)
	}
	return c.DeleteObject(ctx, in)
}

// listed is ListObjectVersions as lines, all pages: "key id" for a
// version, "key id marker" for a delete marker, a "*" after the latest.
func listed(t *testing.T, c *s3.Client, bucket, prefix, delimiter string, max int32) ([]string, []string) {
	t.Helper()
	var lines, prefixes []string
	in := &s3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix)}
	if delimiter != "" {
		in.Delimiter = aws.String(delimiter)
	}
	if max > 0 {
		in.MaxKeys = aws.Int32(max)
	}
	for range 100 {
		out, err := c.ListObjectVersions(ctx, in)
		if err != nil {
			t.Fatalf("list versions: %v", err)
		}
		type line struct {
			key, text string
			order     int
		}
		var page []line
		// The XML lists versions and markers apart; one key's are in order
		// of the ids each list gives, so they are merged by their order of
		// the whole listing as the walk made it.
		for _, v := range out.Versions {
			s := *v.Key + " " + *v.VersionId
			if aws.ToBool(v.IsLatest) {
				s += " *"
			}
			page = append(page, line{key: *v.Key, text: s})
		}
		for _, m := range out.DeleteMarkers {
			s := *m.Key + " " + *m.VersionId + " marker"
			if aws.ToBool(m.IsLatest) {
				s += " *"
			}
			page = append(page, line{key: *m.Key, text: s})
		}
		for _, l := range page {
			lines = append(lines, l.text)
		}
		for _, p := range out.CommonPrefixes {
			prefixes = append(prefixes, *p.Prefix)
		}
		if !aws.ToBool(out.IsTruncated) {
			return lines, prefixes
		}
		in.KeyMarker, in.VersionIdMarker = out.NextKeyMarker, out.NextVersionIdMarker
	}
	t.Fatal("the listing never ended")
	return nil, nil
}

// TestVersioning: a bucket with versioning on keeps what S3 writes and
// deletes replace, with ids; old versions read, head, copy and carry
// tags; deleting versions puts the one before back.
func TestVersioning(t *testing.T) {
	e := start(t, false)
	a, b := e.alice(), e.bob()

	vs, err := a.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("docs")})
	if err != nil || vs.Status != "" {
		t.Fatalf("before = %+v, %v", vs, err)
	}
	want(t, "bob turns it on", setVersioning(b, "docs", types.BucketVersioningStatusEnabled), "AccessDenied")
	want(t, "alice turns it on for pub", setVersioning(a, "pub", types.BucketVersioningStatusEnabled), "AccessDenied")
	want(t, "alice turns it on", setVersioning(a, "docs", types.BucketVersioningStatusEnabled), "ok")
	if vs, err := a.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("docs")}); err != nil || vs.Status != types.BucketVersioningStatusEnabled {
		t.Fatalf("after = %+v, %v", vs, err)
	}

	// Writes keep what they replace, each with an id.
	p1, err := put(t, a, "docs", "a.txt", "one")
	if err != nil {
		t.Fatal(err)
	}
	p2, err := put(t, a, "docs", "a.txt", "two!")
	if err != nil {
		t.Fatal(err)
	}
	v1, v2 := aws.ToString(p1.VersionId), aws.ToString(p2.VersionId)
	if v1 == "" || v1 == "null" || v2 == "" || v2 == v1 {
		t.Fatalf("version ids %q, %q", v1, v2)
	}
	blocks := e.store.Len()
	if body, g, err := get(t, a, "docs", "a.txt"); err != nil || body != "two!" || aws.ToString(g.VersionId) != v2 {
		t.Errorf("current = %q, %+v, %v", body, g, err)
	}
	if body, g, err := getVersion(t, a, "docs", "a.txt", v1); err != nil || body != "one" || aws.ToString(g.VersionId) != v1 {
		t.Errorf("v1 = %q, %v", body, err)
	}
	// Bob reads docs: its versions too.
	if body, _, err := getVersion(t, b, "docs", "a.txt", v1); err != nil || body != "one" {
		t.Errorf("bob reads v1 = %q, %v", body, err)
	}
	h, err := a.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("docs"), Key: aws.String("a.txt"), VersionId: aws.String(v1)})
	if err != nil || aws.ToInt64(h.ContentLength) != 3 || aws.ToString(h.VersionId) != v1 {
		t.Errorf("head v1 = %+v, %v", h, err)
	}
	_, _, err = getVersion(t, a, "docs", "a.txt", "no-such-id")
	want(t, "a version that isn't", err, "NoSuchVersion")

	// A copy of an old version; then a multipart upload over it.
	c, err := a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("docs"), Key: aws.String("b.txt"), CopySource: aws.String("docs/a.txt?versionId=" + v1)})
	if err != nil || aws.ToString(c.CopySourceVersionId) != v1 || aws.ToString(c.VersionId) == "" {
		t.Fatalf("copy of v1 = %+v, %v", c, err)
	}
	if body, _, err := get(t, a, "docs", "b.txt"); err != nil || body != "one" {
		t.Errorf("the copy = %q, %v", body, err)
	}
	if n := e.store.Len() - blocks; n != 0 {
		t.Errorf("versions and copies stored %d blocks", n)
	}
	mu, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("b.txt")})
	if err != nil {
		t.Fatal(err)
	}
	part, err := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("docs"), Key: aws.String("b.txt"), UploadId: mu.UploadId,
		PartNumber: aws.Int32(1), Body: strings.NewReader("parts")})
	if err != nil {
		t.Fatal(err)
	}
	done, err := a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("docs"), Key: aws.String("b.txt"), UploadId: mu.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{ETag: part.ETag, PartNumber: aws.Int32(1)}}}})
	if err != nil || aws.ToString(done.VersionId) == "" || aws.ToString(done.VersionId) == aws.ToString(c.VersionId) {
		t.Fatalf("multipart = %+v, %v", done, err)
	}
	if body, _, err := getVersion(t, a, "docs", "b.txt", aws.ToString(c.VersionId)); err != nil || body != "one" {
		t.Errorf("the copy, kept = %q, %v", body, err)
	}

	// Tags on an old version are its own.
	_, err = a.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String("a.txt"), VersionId: aws.String(v1),
		Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("old"), Value: aws.String("yes")}}}})
	want(t, "tag v1", err, "ok")
	tg, err := a.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String("a.txt"), VersionId: aws.String(v1)})
	if err != nil || len(tg.TagSet) != 1 || aws.ToString(tg.TagSet[0].Key) != "old" {
		t.Errorf("v1's tags = %+v, %v", tg, err)
	}
	if tg, err := a.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String("a.txt")}); err != nil || len(tg.TagSet) != 0 {
		t.Errorf("the current one's tags = %+v, %v", tg, err)
	}

	// A delete keeps the object and adds a delete marker.
	d, err := deleteVersion(a, "docs", "a.txt", "")
	m1 := aws.ToString(d.VersionId)
	if err != nil || !aws.ToBool(d.DeleteMarker) || m1 == "" || m1 == v2 {
		t.Fatalf("delete = %+v, %v", d, err)
	}
	_, _, err = get(t, a, "docs", "a.txt")
	want(t, "get after the delete", err, "NoSuchKey")
	_, g, err := getVersion(t, a, "docs", "a.txt", m1)
	want(t, "get the delete marker", err, "MethodNotAllowed")
	if g != nil && !aws.ToBool(g.DeleteMarker) {
		t.Errorf("the marker's answer = %+v", g)
	}
	if body, _, err := getVersion(t, a, "docs", "a.txt", v2); err != nil || body != "two!" {
		t.Errorf("v2 after the delete = %q, %v", body, err)
	}
	if es, _ := e.vol.List(adminCtx, "/docs"); slices.ContainsFunc(es, func(e vfs.Entry) bool { return e.Name == "a.txt" }) {
		t.Error("the file stayed")
	}
	lines, _ := listed(t, a, "docs", "a.txt", "", 0)
	wantLines := []string{"a.txt " + v2, "a.txt " + v1, "a.txt " + m1 + " marker *"}
	if !slices.Equal(lines, wantLines) {
		t.Errorf("versions = %q\nwant %q", lines, wantLines)
	}

	// Deleting the marker brings the object back; deleting the current
	// version puts the one before it back.
	d, err = deleteVersion(a, "docs", "a.txt", m1)
	if err != nil || !aws.ToBool(d.DeleteMarker) || aws.ToString(d.VersionId) != m1 {
		t.Fatalf("delete the marker = %+v, %v", d, err)
	}
	if body, g, err := get(t, a, "docs", "a.txt"); err != nil || body != "two!" || aws.ToString(g.VersionId) != v2 {
		t.Errorf("restored = %q, %v", body, err)
	}
	want(t, "bob deletes v2", func() error { _, err := deleteVersion(b, "docs", "a.txt", v2); return err }(), "AccessDenied")
	if _, err := deleteVersion(a, "docs", "a.txt", v2); err != nil {
		t.Fatal(err)
	}
	if body, g, err := get(t, a, "docs", "a.txt"); err != nil || body != "one" || aws.ToString(g.VersionId) != v1 {
		t.Errorf("after deleting v2 = %q, %v", body, err)
	}
	if tg, err := a.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("docs"), Key: aws.String("a.txt")}); err != nil || len(tg.TagSet) != 1 {
		t.Errorf("v1, current again, kept its tags: %+v, %v", tg, err)
	}
	if lines, _ := listed(t, a, "docs", "a.txt", "", 0); !slices.Equal(lines, []string{"a.txt " + v1 + " *"}) {
		t.Errorf("versions after = %q", lines)
	}
	// Deleting what isn't there succeeds, as in S3.
	if _, err := deleteVersion(a, "docs", "a.txt", "no-such-id"); err != nil {
		t.Errorf("delete a version that isn't: %v", err)
	}

	// Many at once: a marker for one, a version of another.
	out, err := a.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("docs"), Delete: &types.Delete{Objects: []types.ObjectIdentifier{
		{Key: aws.String("a.txt")}, {Key: aws.String("b.txt"), VersionId: c.VersionId}}}})
	if err != nil || len(out.Deleted) != 2 || !aws.ToBool(out.Deleted[0].DeleteMarker) || aws.ToString(out.Deleted[0].DeleteMarkerVersionId) == "" ||
		aws.ToString(out.Deleted[1].VersionId) != aws.ToString(c.VersionId) {
		t.Errorf("delete objects = %+v, %v", out, err)
	}
	if _, _, err := getVersion(t, a, "docs", "b.txt", aws.ToString(c.VersionId)); code(err) != "NoSuchVersion" {
		t.Errorf("the copy's version after delete objects: %v", err)
	}
}

// adminCtx reads the volume as the server.
var adminCtx = vfs.WithActor(ctx, vfs.System)

// TestVersioningSuspended: suspended, a write is the null version and
// replaces the null one; versions with ids stay; a delete's marker is the
// null version. A change over another protocol makes the null version.
func TestVersioningSuspended(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	want(t, "suspend", setVersioning(a, "docs", types.BucketVersioningStatusSuspended), "ok")
	for _, body := range []string{"x", "y"} {
		p, err := put(t, a, "docs", "c.txt", body)
		if err != nil || aws.ToString(p.VersionId) != "null" {
			t.Fatalf("put %s = %+v, %v", body, p, err)
		}
	}
	if lines, _ := listed(t, a, "docs", "c.txt", "", 0); !slices.Equal(lines, []string{"c.txt null *"}) {
		t.Errorf("suspended versions = %q", lines)
	}

	want(t, "turn on", setVersioning(a, "docs", types.BucketVersioningStatusEnabled), "ok")
	p, _ := put(t, a, "docs", "c.txt", "z")
	vz := aws.ToString(p.VersionId)
	if lines, _ := listed(t, a, "docs", "c.txt", "", 0); !slices.Equal(lines, []string{"c.txt " + vz + " *", "c.txt null"}) {
		t.Errorf("on again = %q", lines)
	}
	if body, _, err := getVersion(t, a, "docs", "c.txt", "null"); err != nil || body != "y" {
		t.Errorf("the null version = %q, %v", body, err)
	}

	// Another protocol changes the file in place: it is the null version
	// now, and the null one kept before is gone from view.
	if err := e.vol.WriteFile(vfs.WithActor(ctx, vfs.Actor{User: aliceID}), "/docs/c.txt", []byte("smb"), 0o644); err != nil {
		t.Fatal(err)
	}
	if lines, _ := listed(t, a, "docs", "c.txt", "", 0); !slices.Equal(lines, []string{"c.txt null *"}) {
		t.Errorf("after a change over SMB = %q", lines)
	}
	p, _ = put(t, a, "docs", "c.txt", "s3 again")
	if lines, _ := listed(t, a, "docs", "c.txt", "", 0); !slices.Equal(lines, []string{"c.txt " + aws.ToString(p.VersionId) + " *", "c.txt null"}) {
		t.Errorf("after an S3 write = %q", lines)
	}
	if body, _, err := getVersion(t, a, "docs", "c.txt", "null"); err != nil || body != "smb" {
		t.Errorf("the null version kept = %q, %v", body, err)
	}

	// Suspended again: the write keeps the version with an id; the delete
	// is the null version, a marker.
	want(t, "suspend again", setVersioning(a, "docs", types.BucketVersioningStatusSuspended), "ok")
	put(t, a, "docs", "c.txt", "last")
	d, err := deleteVersion(a, "docs", "c.txt", "")
	if err != nil || !aws.ToBool(d.DeleteMarker) || aws.ToString(d.VersionId) != "null" {
		t.Fatalf("suspended delete = %+v, %v", d, err)
	}
	lines, _ := listed(t, a, "docs", "c.txt", "", 0)
	if !slices.Equal(lines, []string{"c.txt " + aws.ToString(p.VersionId), "c.txt null marker *"}) {
		t.Errorf("suspended, deleted = %q", lines)
	}
}

// TestListObjectVersions: keys only versions have left, a name that was a
// file and is a folder, prefixes, delimiters and pages.
func TestListObjectVersions(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	put(t, a, "docs", "old.txt", "before versioning")
	want(t, "turn on", setVersioning(a, "docs", types.BucketVersioningStatusEnabled), "ok")
	var ids []string
	for i := range 3 {
		p, err := put(t, a, "docs", "x", fmt.Sprint(i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, aws.ToString(p.VersionId))
	}
	d, _ := deleteVersion(a, "docs", "x", "")
	put(t, a, "docs", "x/y", "in a folder")
	put(t, a, "docs", "sub/z", "z")
	put(t, a, "docs", "sub/z", "z2")
	if _, err := a.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("docs"), Key: aws.String("made/"), Body: bytes.NewReader(nil)}); err != nil {
		t.Fatal(err)
	}

	all, _ := listed(t, a, "docs", "", "", 0)
	sub := []string{}
	for _, l := range all {
		if strings.HasPrefix(l, "sub/z ") {
			sub = append(sub, l)
		}
	}
	want := []string{"made/ null *", "old.txt null *",
		"x " + ids[2], "x " + ids[1], "x " + ids[0], "x " + aws.ToString(d.VersionId) + " marker *"}
	got := slices.DeleteFunc(slices.Clone(all), func(l string) bool { return strings.HasPrefix(l, "sub/z ") || strings.HasPrefix(l, "x/y ") })
	if !slices.Equal(got, want) || len(sub) != 2 || !slices.ContainsFunc(all, func(l string) bool { return strings.HasPrefix(l, "x/y ") }) {
		t.Errorf("all versions = %q", all)
	}
	// One at a time, the same.
	if paged, _ := listed(t, a, "docs", "", "", 1); !slices.Equal(sortedLines(paged), sortedLines(all)) {
		t.Errorf("paged = %q\nwhole %q", paged, all)
	}
	if paged, _ := listed(t, a, "docs", "", "", 2); !slices.Equal(sortedLines(paged), sortedLines(all)) {
		t.Errorf("paged by two = %q", paged)
	}
	// A delimiter: the file x and the folder x/ apart.
	top, prefixes := listed(t, a, "docs", "", "/", 0)
	if !slices.Equal(prefixes, []string{"made/", "sub/", "x/"}) || len(top) != 5 {
		t.Errorf("top = %q, prefixes %q", top, prefixes)
	}
	if in, _ := listed(t, a, "docs", "sub/", "/", 0); len(in) != 2 || !strings.HasSuffix(in[0], " *") {
		t.Errorf("in sub/ = %q", in)
	}
}

func sortedLines(l []string) []string {
	out := slices.Clone(l)
	slices.Sort(out)
	return out
}

// TestVersionRights: a version keeps its file's rights; and a bucket with
// versions kept can't be deleted until they are.
func TestVersionRights(t *testing.T) {
	e := start(t, false)
	a, b := e.alice(), e.bob()
	want(t, "turn on", setVersioning(a, "docs", types.BucketVersioningStatusEnabled), "ok")
	p, _ := put(t, a, "docs", "secret.txt", "for alice")
	asAlice := vfs.WithActor(ctx, vfs.Actor{User: aliceID})
	if err := e.vol.SetACL(asAlice, "/docs/secret.txt", &acl.ACL{Entries: []acl.Entry{{Kind: acl.User, ID: aliceID, Mask: acl.All}}}); err != nil {
		t.Fatal(err)
	}
	put(t, a, "docs", "secret.txt", "for everyone")
	if _, _, err := getVersion(t, b, "docs", "secret.txt", aws.ToString(p.VersionId)); code(err) != "AccessDenied" {
		t.Errorf("bob reads alice's old version: %v", err)
	}
	if body, _, err := getVersion(t, a, "docs", "secret.txt", aws.ToString(p.VersionId)); err != nil || body != "for alice" {
		t.Errorf("alice reads it = %q, %v", body, err)
	}

	want(t, "make vers", func() error {
		_, err := a.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("vers")})
		return err
	}(), "ok")
	want(t, "turn on in vers", setVersioning(a, "vers", types.BucketVersioningStatusEnabled), "ok")
	put(t, a, "vers", "f", "1")
	put(t, a, "vers", "f", "2")
	deleteVersion(a, "vers", "f", "")
	dropBucket := func() error {
		_, err := a.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("vers")})
		return err
	}
	want(t, "delete vers with versions", dropBucket(), "BucketNotEmpty")
	out, err := a.ListObjectVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String("vers")})
	if err != nil {
		t.Fatal(err)
	}
	var ids []types.ObjectIdentifier
	for _, v := range out.Versions {
		ids = append(ids, types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
	}
	for _, m := range out.DeleteMarkers {
		ids = append(ids, types.ObjectIdentifier{Key: m.Key, VersionId: m.VersionId})
	}
	if len(ids) != 3 {
		t.Fatalf("vers holds %+v", ids)
	}
	if _, err := a.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("vers"), Delete: &types.Delete{Objects: ids}}); err != nil {
		t.Fatal(err)
	}
	want(t, "delete vers, emptied", dropBucket(), "ok")
}
