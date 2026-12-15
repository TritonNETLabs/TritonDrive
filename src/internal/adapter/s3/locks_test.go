package s3

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

func lockedFor(mode types.ObjectLockMode, until time.Time) func(*s3.PutObjectInput) {
	return func(in *s3.PutObjectInput) { in.ObjectLockMode, in.ObjectLockRetainUntilDate = mode, aws.Time(until) }
}

func held(in *s3.PutObjectInput) { in.ObjectLockLegalHoldStatus = types.ObjectLockLegalHoldStatusOn }

// retentionOf is an object's retention as HeadObject tells it: "" if none.
func retentionOf(t *testing.T, c *s3.Client, bucket, key, id string) (types.ObjectLockMode, time.Time, types.ObjectLockLegalHoldStatus) {
	t.Helper()
	in := &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}
	if id != "" {
		in.VersionId = aws.String(id)
	}
	h, err := c.HeadObject(ctx, in)
	if err != nil {
		t.Fatalf("head %s: %v", key, err)
	}
	return h.ObjectLockMode, aws.ToTime(h.ObjectLockRetainUntilDate), h.ObjectLockLegalHoldStatus
}

// TestObjectLock: a bucket made with Object Lock keeps versions for good;
// a write's retention or legal hold keeps its version from being deleted
// or changed over S3, while overwriting or deleting the key adds a version
// or a marker, as in S3; a copy isn't locked as its source is.
func TestObjectLock(t *testing.T) {
	e := start(t, false)
	a := e.alice()
	hour := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)

	_, err := a.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("vault"), ObjectLockEnabledForBucket: aws.Bool(true)})
	want(t, "make a bucket with Object Lock", err, "ok")
	if vs, err := a.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("vault")}); err != nil || vs.Status != types.BucketVersioningStatusEnabled {
		t.Fatalf("its versioning = %+v, %v", vs, err)
	}
	if lc, err := a.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String("vault")}); err != nil ||
		lc.ObjectLockConfiguration.ObjectLockEnabled != types.ObjectLockEnabledEnabled {
		t.Fatalf("its Object Lock = %+v, %v", lc, err)
	}
	want(t, "suspend its versioning", setVersioning(a, "vault", types.BucketVersioningStatusSuspended), "InvalidBucketState")

	// A retained version stays; its key can still change.
	p1, err := put(t, a, "vault", "a.txt", "one", lockedFor(types.ObjectLockModeCompliance, hour))
	if err != nil {
		t.Fatal(err)
	}
	v1 := aws.ToString(p1.VersionId)
	if mode, until, _ := retentionOf(t, a, "vault", "a.txt", ""); mode != types.ObjectLockModeCompliance || !until.Equal(hour) {
		t.Errorf("head = %s until %v; want compliance until %v", mode, until, hour)
	}
	r, err := a.GetObjectRetention(ctx, &s3.GetObjectRetentionInput{Bucket: aws.String("vault"), Key: aws.String("a.txt")})
	if err != nil || r.Retention.Mode != types.ObjectLockRetentionModeCompliance || !aws.ToTime(r.Retention.RetainUntilDate).Equal(hour) {
		t.Errorf("retention = %+v, %v", r, err)
	}
	_, err = put(t, a, "vault", "a.txt", "two")
	want(t, "overwrite: a new version", err, "ok")
	_, err = deleteVersion(a, "vault", "a.txt", v1)
	want(t, "delete the retained version", err, "AccessDenied")
	_, err = a.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{Bucket: aws.String("vault"), Key: aws.String("a.txt"), VersionId: aws.String(v1),
		Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeCompliance, RetainUntilDate: aws.Time(hour.Add(-time.Minute))}})
	want(t, "shorten it", err, "AccessDenied")
	_, err = a.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{Bucket: aws.String("vault"), Key: aws.String("a.txt"), VersionId: aws.String(v1),
		Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeCompliance, RetainUntilDate: aws.Time(hour.Add(time.Hour))}})
	want(t, "lengthen it", err, "ok")
	_, err = deleteVersion(a, "vault", "a.txt", "")
	want(t, "delete the key: a marker", err, "ok")
	if body, _, err := getVersion(t, a, "vault", "a.txt", v1); err != nil || body != "one" {
		t.Errorf("the retained version = %q, %v", body, err)
	}
	if mode, until, _ := retentionOf(t, a, "vault", "a.txt", v1); mode != types.ObjectLockModeCompliance || !until.Equal(hour.Add(time.Hour)) {
		t.Errorf("its retention = %s until %v", mode, until)
	}

	// A legal hold, over every protocol.
	sys, asAlice := vfs.WithActor(ctx, vfs.System), vfs.WithActor(ctx, vfs.Actor{User: aliceID})
	_, err = put(t, a, "vault", "held.txt", "keep", held)
	want(t, "put with a legal hold", err, "ok")
	if _, _, hold := retentionOf(t, a, "vault", "held.txt", ""); hold != types.ObjectLockLegalHoldStatusOn {
		t.Errorf("hold = %q", hold)
	}
	for what, err := range map[string]error{
		"delete it over another protocol": e.vol.Remove(asAlice, "buckets/vault/held.txt"),
		"write it over another protocol":  e.vol.WriteFile(asAlice, "buckets/vault/held.txt", []byte("x"), 0o644),
		"delete it as the server":         e.vol.Remove(sys, "buckets/vault/held.txt"),
	} {
		if !errors.Is(err, vfs.ErrRetained) {
			t.Errorf("%s: %v", what, err)
		}
	}
	_, err = a.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{Bucket: aws.String("vault"), Key: aws.String("held.txt"),
		LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOff}})
	want(t, "take the hold off", err, "ok")
	if lh, err := a.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{Bucket: aws.String("vault"), Key: aws.String("held.txt")}); err != nil ||
		lh.LegalHold.Status != types.ObjectLockLegalHoldStatusOff {
		t.Errorf("hold after = %+v, %v", lh, err)
	}
	if err := e.vol.WriteFile(asAlice, "buckets/vault/held.txt", []byte("x"), 0o644); err != nil {
		t.Errorf("write it once released: %v", err)
	}

	// A copy is locked as asked, or as its bucket's default, never as its
	// source.
	_, err = a.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String("pub"), Key: aws.String("copy.txt"), CopySource: aws.String("vault/a.txt?versionId=" + v1)})
	want(t, "copy the retained version", err, "ok")
	if mode, _, _ := retentionOf(t, a, "pub", "copy.txt", ""); mode != "" {
		t.Errorf("the copy is retained: %s", mode)
	}
	_, err = a.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{Bucket: aws.String("pub"), Key: aws.String("copy.txt"),
		Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeGovernance, RetainUntilDate: aws.Time(hour)}})
	want(t, "retain in a bucket without Object Lock", err, "InvalidRequest")
	_, err = put(t, a, "pub", "x.txt", "x", lockedFor(types.ObjectLockModeGovernance, hour))
	want(t, "put retained in a bucket without Object Lock", err, "InvalidRequest")
	_, err = put(t, a, "vault", "dir/", "", held)
	want(t, "lock a folder", err, "InvalidRequest")

	// A multipart upload is locked as its start asked.
	cm, err := a.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("vault"), Key: aws.String("big.bin"),
		ObjectLockMode: types.ObjectLockModeGovernance, ObjectLockRetainUntilDate: aws.Time(hour), ChecksumAlgorithm: types.ChecksumAlgorithmCrc32})
	if err != nil {
		t.Fatal(err)
	}
	up, err := a.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String("vault"), Key: aws.String("big.bin"), UploadId: cm.UploadId,
		PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("part")), ChecksumAlgorithm: types.ChecksumAlgorithmCrc32})
	if err != nil {
		t.Fatal(err)
	}
	_, err = a.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String("vault"), Key: aws.String("big.bin"), UploadId: cm.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: up.ETag, ChecksumCRC32: up.ChecksumCRC32}}}})
	want(t, "complete", err, "ok")
	if mode, until, _ := retentionOf(t, a, "vault", "big.bin", ""); mode != types.ObjectLockModeGovernance || !until.Equal(hour) {
		t.Errorf("the upload's retention = %s until %v", mode, until)
	}
	if err := e.vol.Rename(asAlice, "buckets/vault/big.bin", "buckets/vault/big2.bin"); !errors.Is(err, vfs.ErrRetained) {
		t.Errorf("rename it over another protocol: %v", err)
	}
}

// TestObjectLockDefaults: Object Lock turned on for a bucket that keeps
// versions, by those who manage it; new objects get its default
// retention; governance can't be shortened over S3, whose bypass is an
// administrator's in TritonDrive alone.
func TestObjectLockDefaults(t *testing.T) {
	e := start(t, false)
	a, b := e.alice(), e.bob()
	day := &types.ObjectLockConfiguration{ObjectLockEnabled: types.ObjectLockEnabledEnabled,
		Rule: &types.ObjectLockRule{DefaultRetention: &types.DefaultRetention{Mode: types.ObjectLockRetentionModeGovernance, Days: aws.Int32(1)}}}
	lock := func(c *s3.Client, cfg *types.ObjectLockConfiguration) error {
		_, err := c.PutObjectLockConfiguration(ctx, &s3.PutObjectLockConfigurationInput{Bucket: aws.String("docs"), ObjectLockConfiguration: cfg})
		return err
	}
	want(t, "turn it on without versioning", lock(a, day), "InvalidBucketState")
	want(t, "turn on versioning", setVersioning(a, "docs", types.BucketVersioningStatusEnabled), "ok")
	want(t, "bob turns it on", lock(b, day), "AccessDenied")
	want(t, "turn it on", lock(a, day), "ok")
	lc, err := a.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String("docs")})
	if err != nil || lc.ObjectLockConfiguration.Rule == nil || aws.ToInt32(lc.ObjectLockConfiguration.Rule.DefaultRetention.Days) != 1 {
		t.Fatalf("configuration = %+v, %v", lc, err)
	}

	before := time.Now()
	p, err := put(t, a, "docs", "d.txt", "d")
	if err != nil {
		t.Fatal(err)
	}
	mode, until, _ := retentionOf(t, a, "docs", "d.txt", "")
	if mode != types.ObjectLockModeGovernance || until.Before(before.Add(23*time.Hour)) || until.After(time.Now().Add(25*time.Hour)) {
		t.Errorf("default retention = %s until %v", mode, until)
	}
	shorter := &types.ObjectLockRetention{Mode: types.ObjectLockRetentionModeGovernance, RetainUntilDate: aws.Time(until.Add(-time.Hour))}
	_, err = a.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{Bucket: aws.String("docs"), Key: aws.String("d.txt"), Retention: shorter})
	want(t, "shorten governance", err, "AccessDenied")
	_, err = a.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{Bucket: aws.String("docs"), Key: aws.String("d.txt"), Retention: shorter,
		BypassGovernanceRetention: aws.Bool(true)})
	want(t, "shorten governance with the bypass", err, "AccessDenied")
	_, err = deleteVersion(a, "docs", "d.txt", aws.ToString(p.VersionId))
	want(t, "delete the version", err, "AccessDenied")
	_, err = a.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("docs"), Delete: &types.Delete{
		Objects: []types.ObjectIdentifier{{Key: aws.String("d.txt"), VersionId: p.VersionId}}}})
	want(t, "delete it among others", err, "ok") // refused in the answer
	if body, _, err := getVersion(t, a, "docs", "d.txt", aws.ToString(p.VersionId)); err != nil || body != "d" {
		t.Errorf("the version after the deletes = %q, %v", body, err)
	}

	// Its versioning stays on, and it can't be turned off.
	want(t, "suspend versioning", setVersioning(a, "docs", types.BucketVersioningStatusSuspended), "InvalidBucketState")
	want(t, "drop the default", lock(a, &types.ObjectLockConfiguration{ObjectLockEnabled: types.ObjectLockEnabledEnabled}), "ok")
	if _, err := put(t, a, "docs", "e.txt", "e"); err != nil {
		t.Fatal(err)
	}
	if mode, _, _ := retentionOf(t, a, "docs", "e.txt", ""); mode != "" {
		t.Errorf("with no default: %s", mode)
	}
	if strings.Contains(code(lock(a, &types.ObjectLockConfiguration{})), "ok") {
		t.Error("Object Lock turned off")
	}
}
