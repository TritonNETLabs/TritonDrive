package s3

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

func putLifecycle(c *s3.Client, bucket string, rules ...types.LifecycleRule) error {
	_, err := c.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{Bucket: aws.String(bucket),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: rules}})
	return err
}

func under(prefix string) *types.LifecycleRuleFilter {
	return &types.LifecycleRuleFilter{Prefix: aws.String(prefix)}
}

func expireAfter(days int32) *types.LifecycleExpiration {
	return &types.LifecycleExpiration{Days: aws.Int32(days)}
}

func enabled(id string, f *types.LifecycleRuleFilter) types.LifecycleRule {
	return types.LifecycleRule{ID: aws.String(id), Status: types.ExpirationStatusEnabled, Filter: f}
}

// objectKeys lists a bucket's keys, sorted.
func objectKeys(t *testing.T, c *s3.Client, bucket string) []string {
	t.Helper()
	out, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatalf("list %s: %v", bucket, err)
	}
	var ks []string
	for _, o := range out.Contents {
		ks = append(ks, *o.Key)
	}
	slices.Sort(ks)
	return ks
}

// TestLifecycleRules: a bucket's maker sets, reads and removes its
// lifecycle rules, which are checked as S3 checks them; others can't set
// them, and rules that move objects are refused (ADR-0075).
func TestLifecycleRules(t *testing.T) {
	e := start(t, false)
	a, b := e.alice(), e.bob()
	if _, err := a.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("logs")}); err != nil {
		t.Fatal(err)
	}
	_, err := a.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("logs")})
	want(t, "read before", err, "NoSuchLifecycleConfiguration")

	old := enabled("old", under("tmp/"))
	old.Expiration = expireAfter(30)
	versions := types.LifecycleRule{Status: types.ExpirationStatusDisabled, Filter: &types.LifecycleRuleFilter{And: &types.LifecycleRuleAndOperator{
		Prefix: aws.String("data/"), Tags: []types.Tag{{Key: aws.String("kind"), Value: aws.String("scratch")}}, ObjectSizeGreaterThan: aws.Int64(10)}},
		NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(7), NewerNoncurrentVersions: aws.Int32(2)}}
	uploads := types.LifecycleRule{ID: aws.String("uploads"), Status: types.ExpirationStatusEnabled, Prefix: aws.String("")}
	uploads.AbortIncompleteMultipartUpload = &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(3)}
	dated := enabled("dated", &types.LifecycleRuleFilter{})
	dated.Expiration = &types.LifecycleExpiration{Date: aws.Time(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))}
	want(t, "bob sets docs' rules", putLifecycle(b, "docs", old), "AccessDenied")
	want(t, "alice sets them", putLifecycle(a, "logs", old, versions, uploads, dated), "ok")
	got, err := a.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("logs")})
	if err != nil || len(got.Rules) != 4 {
		t.Fatalf("read = %+v, %v", got, err)
	}
	r := got.Rules
	if *r[0].ID != "old" || r[0].Status != types.ExpirationStatusEnabled || *r[0].Filter.Prefix != "tmp/" || *r[0].Expiration.Days != 30 {
		t.Errorf("rule 1 = %+v", r[0])
	}
	if aws.ToString(r[1].ID) == "" || r[1].Status != types.ExpirationStatusDisabled || *r[1].Filter.And.Prefix != "data/" ||
		*r[1].Filter.And.Tags[0].Value != "scratch" || *r[1].Filter.And.ObjectSizeGreaterThan != 10 ||
		*r[1].NoncurrentVersionExpiration.NoncurrentDays != 7 || *r[1].NoncurrentVersionExpiration.NewerNoncurrentVersions != 2 {
		t.Errorf("rule 2 (given an ID) = %+v", r[1])
	}
	if r[2].Prefix != nil || r[2].Filter == nil || aws.ToString(r[2].Filter.Prefix) != "" || *r[2].AbortIncompleteMultipartUpload.DaysAfterInitiation != 3 {
		t.Errorf("rule 3 (its prefix a filter now) = %+v", r[2])
	}
	if !aws.ToTime(r[3].Expiration.Date).Equal(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("rule 4 = %+v", r[3].Expiration)
	}

	refused := func(what string, code string, change func(r *types.LifecycleRule)) {
		t.Helper()
		r := enabled("r", under(""))
		r.Expiration = expireAfter(1)
		change(&r)
		want(t, what, putLifecycle(a, "logs", r), code)
	}
	refused("a transition", "InvalidRequest", func(r *types.LifecycleRule) {
		r.Transitions = []types.Transition{{Days: aws.Int32(30), StorageClass: types.TransitionStorageClassGlacier}}
	})
	refused("no action", "InvalidRequest", func(r *types.LifecycleRule) { r.Expiration = nil })
	refused("no days", "InvalidArgument", func(r *types.LifecycleRule) { r.Expiration.Days = aws.Int32(0) })
	refused("days and a date", "MalformedXML", func(r *types.LifecycleRule) {
		r.Expiration.Date = aws.Time(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	})
	refused("a date at noon", "InvalidArgument", func(r *types.LifecycleRule) {
		r.Expiration = &types.LifecycleExpiration{Date: aws.Time(time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC))}
	})
	refused("a prefix and a filter", "MalformedXML", func(r *types.LifecycleRule) { r.Prefix = aws.String("x/") })
	refused("a status S3 hasn't", "MalformedXML", func(r *types.LifecycleRule) { r.Status = "Paused" })
	refused("two conditions without And", "MalformedXML", func(r *types.LifecycleRule) { r.Filter.ObjectSizeLessThan = aws.Int64(5) })
	refused("sizes the wrong way", "InvalidArgument", func(r *types.LifecycleRule) {
		r.Filter = &types.LifecycleRuleFilter{And: &types.LifecycleRuleAndOperator{ObjectSizeGreaterThan: aws.Int64(9), ObjectSizeLessThan: aws.Int64(5)}}
	})
	refused("markers by tag", "InvalidRequest", func(r *types.LifecycleRule) {
		r.Filter = &types.LifecycleRuleFilter{Tag: &types.Tag{Key: aws.String("k"), Value: aws.String("v")}}
		r.Expiration = &types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)}
	})
	refused("uploads by tag", "InvalidRequest", func(r *types.LifecycleRule) {
		r.Filter = &types.LifecycleRuleFilter{Tag: &types.Tag{Key: aws.String("k"), Value: aws.String("v")}}
		r.AbortIncompleteMultipartUpload = &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(1)}
	})
	refused("too many newer versions", "InvalidArgument", func(r *types.LifecycleRule) {
		r.NoncurrentVersionExpiration = &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(1), NewerNoncurrentVersions: aws.Int32(101)}
	})
	want(t, "two rules of one ID", putLifecycle(a, "logs", old, old), "InvalidArgument")
	if got, _ := a.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("logs")}); got == nil || len(got.Rules) != 4 {
		t.Errorf("the refusals changed the rules: %+v", got)
	}

	_, err = b.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: aws.String("docs")})
	want(t, "bob removes docs' rules", err, "AccessDenied")
	_, err = a.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: aws.String("logs")})
	want(t, "alice removes them", err, "ok")
	_, err = a.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("logs")})
	want(t, "read after", err, "NoSuchLifecycleConfiguration")
	_, err = a.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("nope")})
	want(t, "a bucket that isn't", err, "NoSuchBucket")
}

// TestLifecycleExpires: once a day, rules delete the objects they match
// whose days are up -- by prefix, tag and size -- and clear unfinished
// uploads; disabled rules do nothing, nor do rules not yet due; a file
// copied in with an old time waits its days from when it came (ADR-0075).
func TestLifecycleExpires(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	if _, err := a.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("tmp")}); err != nil {
		t.Fatal(err)
	}
	for _, o := range []struct{ key, body, tags string }{
		{"logs/a.txt", "a", ""}, {"logs/deep/b.txt", "b", ""}, {"data/c.txt", "c", "keep=no"}, {"data/d.txt", "d", "keep=yes"},
		{"big/small", "12", ""}, {"big/large", "123456789", ""}, {"other.txt", "o", ""},
	} {
		if _, err := put(t, a, "tmp", o.key, o.body, func(in *s3.PutObjectInput) {
			if o.tags != "" {
				in.Tagging = aws.String(o.tags)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	sys := vfs.WithActor(ctx, vfs.System)
	if err := e.vol.WriteFile(sys, "buckets/tmp/logs/copied.txt", []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.vol.Chtimes(sys, "buckets/tmp/logs/copied.txt", time.Now().AddDate(-1, 0, 0))
	up, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("tmp"), Key: aws.String("logs/up.bin")})
	if err != nil {
		t.Fatal(err)
	}

	logs := enabled("logs", under("logs/"))
	logs.Expiration = expireAfter(2)
	logs.AbortIncompleteMultipartUpload = &types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(2)}
	tagged := enabled("tagged", &types.LifecycleRuleFilter{And: &types.LifecycleRuleAndOperator{Prefix: aws.String("data/"),
		Tags: []types.Tag{{Key: aws.String("keep"), Value: aws.String("no")}}}})
	tagged.Expiration = expireAfter(2)
	sized := enabled("sized", &types.LifecycleRuleFilter{And: &types.LifecycleRuleAndOperator{Prefix: aws.String("big/"), ObjectSizeGreaterThan: aws.Int64(5)}})
	sized.Expiration = expireAfter(2)
	off := types.LifecycleRule{ID: aws.String("off"), Status: types.ExpirationStatusDisabled, Filter: under(""), Expiration: expireAfter(1)}
	if err := putLifecycle(a, "tmp", logs, tagged, sized, off); err != nil {
		t.Fatal(err)
	}
	be := &Backend{dir: e.dir, base: ctx}
	all := []string{"big/large", "big/small", "data/c.txt", "data/d.txt", "logs/a.txt", "logs/copied.txt", "logs/deep/b.txt", "other.txt"}

	if err := be.Expire(ctx, time.Now().Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := objectKeys(t, a, "tmp"); !slices.Equal(got, all) {
		t.Errorf("a day on (the copied file a year old): %v", got)
	}
	if r := e.dir.lastRun("tmp"); r.Any() {
		t.Errorf("a day on, the rules did %+v", r)
	}

	if err := be.Expire(ctx, time.Now().Add(72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := objectKeys(t, a, "tmp"); !slices.Equal(got, []string{"big/small", "data/d.txt", "other.txt"}) {
		t.Errorf("three days on: %v", got)
	}
	if r := e.dir.lastRun("tmp"); r != (adapter.LifecycleReport{Expired: 5, Uploads: 1}) {
		t.Errorf("three days on, the rules did %+v", r)
	}
	if _, err := a.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("tmp"), Key: aws.String("logs/up.bin"), UploadId: up.UploadId}); code(err) != "NoSuchUpload" {
		t.Errorf("the upload: %v", err)
	}
	if _, err := e.vol.Stat(sys, "buckets/tmp/logs/deep"); err == nil {
		t.Error("the emptied folder stayed")
	}
}

// TestLifecycleVersions: in a bucket that keeps versions, expiring an
// object adds a delete marker; earlier versions go their days after they
// were replaced, the newest few kept; a delete marker all a key has left
// goes; versions Object Lock keeps stay (ADR-0075).
func TestLifecycleVersions(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	_, err := a.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("kept"), ObjectLockEnabledForBucket: aws.Bool(true)})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, body := range []string{"one", "two", "three", "four"} {
		p, err := put(t, a, "kept", "a.txt", body)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, aws.ToString(p.VersionId))
	}
	if _, err := put(t, a, "kept", "locked.txt", "1", lockedFor(types.ObjectLockModeGovernance, time.Now().Add(365*24*time.Hour))); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"2", "3"} {
		if _, err := put(t, a, "kept", "locked.txt", body); err != nil {
			t.Fatal(err)
		}
	}
	gone, err := put(t, a, "kept", "gone.txt", "g")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := deleteVersion(a, "kept", "gone.txt", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := deleteVersion(a, "kept", "gone.txt", aws.ToString(gone.VersionId)); err != nil {
		t.Fatal(err)
	}

	versions := enabled("versions", under(""))
	versions.NoncurrentVersionExpiration = &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(1), NewerNoncurrentVersions: aws.Int32(1)}
	markers := enabled("markers", under("gone"))
	markers.Expiration = &types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)}
	if err := putLifecycle(a, "kept", versions, markers); err != nil {
		t.Fatal(err)
	}
	be := &Backend{dir: e.dir, base: ctx}
	if err := be.Expire(ctx, time.Now().Add(72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	lines, _ := listed(t, a, "kept", "", "", 0)
	if want := []string{"a.txt " + ids[3] + " *", "a.txt " + ids[2]}; !slices.Equal(lines[:min(2, len(lines))], want) || len(lines) != 5 {
		t.Errorf("versions = %v; want %v and locked.txt's three, the oldest locked", lines, want)
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "gone.txt") {
			t.Errorf("the lone delete marker stayed: %v", lines)
		}
	}
	if r := e.dir.lastRun("kept"); r != (adapter.LifecycleReport{Versions: 2, Markers: 1}) {
		t.Errorf("the rules did %+v", r)
	}

	// Expiring the current object keeps it, under a delete marker.
	current := enabled("current", under("a.txt"))
	current.Expiration = expireAfter(1)
	if err := putLifecycle(a, "kept", current); err != nil {
		t.Fatal(err)
	}
	if err := be.Expire(ctx, time.Now().Add(72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := get(t, a, "kept", "a.txt"); code(err) != "NoSuchKey" {
		t.Errorf("the expired object: %v", err)
	}
	if body, _, err := getVersion(t, a, "kept", "a.txt", ids[3]); err != nil || body != "four" {
		t.Errorf("its version = %q, %v", body, err)
	}
	if r := e.dir.lastRun("kept"); r != (adapter.LifecycleReport{Expired: 1}) {
		t.Errorf("the rules did %+v", r)
	}
}
