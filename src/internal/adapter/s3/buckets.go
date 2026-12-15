package s3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/versity/versitygw/auth"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3err"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
)

// Buckets made and deleted over S3, and their tags and CORS rules
// (ADR-0072). The Directory keeps them with the shares and decides who may
// change them; this file turns its answers into S3's.

// bucketNames is S3's strict rule: 3 to 63 lowercase letters, digits,
// dots and hyphens, starting and ending with a letter or a digit.
var (
	bucketNames = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	ipLike      = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$`)
)

// validBucketName says whether a new bucket may have a name.
func validBucketName(n string) bool {
	return bucketNames.MatchString(n) && !ipLike.MatchString(n) && !strings.Contains(n, "..") &&
		!strings.HasPrefix(n, "xn--") && !strings.HasPrefix(n, "sthree-") &&
		!strings.HasSuffix(n, "-s3alias") && !strings.HasSuffix(n, "--ol-s3")
}

// bucketTagsMax is S3's limit on a bucket's tags.
const bucketTagsMax = 50

var (
	errNoPlace = s3err.APIError{Code: "AccessDenied", HTTPStatusCode: http.StatusForbidden,
		Description: "Buckets can't be made yet: an administrator chooses where they go, in TritonDrive's Settings, under S3 buckets."}
	errBucketACL = s3err.APIError{Code: "InvalidArgument", HTTPStatusCode: http.StatusBadRequest,
		Description: "TritonDrive buckets have no ACLs: who may use a bucket is set in TritonDrive."}
	errBucketTags = s3err.APIError{Code: "InvalidTag", HTTPStatusCode: http.StatusBadRequest,
		Description: "A bucket has at most 50 tags: keys of 1 to 128 characters, values of up to 256."}
	errCORSSize = s3err.APIError{Code: "EntityTooLarge", HTTPStatusCode: http.StatusBadRequest,
		Description: "A bucket's CORS rules are at most 64 KiB."}
)

// corsMax caps a bucket's CORS rules.
const corsMax = 64 << 10

// errFolderThere refuses a bucket whose folder is already there.
func errFolderThere(name string) error {
	return s3err.APIError{Code: "BucketAlreadyExists", HTTPStatusCode: http.StatusConflict,
		Description: "A folder named " + name + " is already where new buckets go. Choose another name."}
}

// bucketErr turns the Directory's bucket errors into S3's.
func bucketErr(err error, bucket string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, adapter.ErrDenied):
		return denied()
	case errors.Is(err, adapter.ErrNoBucketPlace):
		return errNoPlace
	case errors.Is(err, adapter.ErrBucketExists):
		return s3err.GetAPIError(s3err.ErrBucketAlreadyExists)
	case errors.Is(err, adapter.ErrFolderExists):
		return errFolderThere(bucket)
	case errors.Is(err, adapter.ErrBucketNotEmpty):
		return s3err.GetBucketErr(s3err.ErrBucketNotEmpty, bucket)
	case errors.Is(err, adapter.ErrVersioningOff):
		return s3err.GetAPIError(s3err.ErrObjectLockConfigurationNotAllowed)
	case errors.Is(err, adapter.ErrObjectLockOn):
		return s3err.GetAPIError(s3err.ErrSuspendedVersioningNotAllowed)
	}
	return toS3(err)
}

// requester returns ctx carrying the S3 client's address, for the audit
// log (ADR-0059). The gateway's request context knows it.
func requester(ctx context.Context) context.Context {
	p := adapter.Peer{Protocol: Protocol}
	if rc, ok := ctx.(interface{ RemoteIP() net.IP }); ok {
		if a, ok := netip.AddrFromSlice(rc.RemoteIP()); ok {
			p.Addr = a.Unmap()
		}
	}
	return adapter.WithPeer(ctx, p)
}

// shareOf is a request's bucket, one of the caller's shares, and the
// caller's user name.
func (b *Backend) shareOf(ctx context.Context, bucket string) (adapter.Grant, string, error) {
	g, _, err := b.share(ctx, bucket)
	if err != nil {
		return g, "", err
	}
	_, user, err := b.caller(ctx)
	return g, user, err
}

// CreateBucket implements backend.Backend: a new share, made by the
// Directory where buckets go, for the caller alone. versitygw has checked
// the region and the ACL's form.
func (b *Backend) CreateBucket(ctx context.Context, in *s3.CreateBucketInput, acl []byte) error {
	name := str(in.Bucket)
	_, user, err := b.caller(ctx)
	if err != nil {
		return err
	}
	if !validBucketName(name) {
		return s3err.GetBucketErr(s3err.ErrInvalidBucketName, name)
	}
	var a auth.ACL
	if len(acl) > 0 && json.Unmarshal(acl, &a) == nil {
		for _, g := range a.Grantees {
			if g.Access != a.Owner {
				return errBucketACL
			}
		}
	}
	var tags map[string]string
	if c := in.CreateBucketConfiguration; c != nil && len(c.Tags) > 0 {
		tags = map[string]string{}
		for _, t := range c.Tags {
			tags[str(t.Key)] = str(t.Value)
		}
		if !validBucketTags(tags) || len(tags) != len(c.Tags) {
			return errBucketTags
		}
	}
	rctx := requester(ctx)
	lock := in.ObjectLockEnabledForBucket != nil && *in.ObjectLockEnabledForBucket
	err = b.dir.MakeBucket(rctx, user, name, lock)
	if errors.Is(err, adapter.ErrBucketExists) {
		if _, _, mine := b.share(ctx, name); mine == nil {
			return s3err.GetAPIError(s3err.ErrBucketAlreadyOwnedByYou)
		}
	}
	if err != nil {
		return bucketErr(err, name)
	}
	b.report(name, "create-bucket", nil)
	if len(tags) > 0 {
		return bucketErr(b.dir.SetBucketTags(rctx, user, name, tags), name)
	}
	return nil
}

func validBucketTags(tags map[string]string) bool {
	if len(tags) > bucketTagsMax {
		return false
	}
	for k, v := range tags {
		if n := utf8.RuneCountInString(k); n == 0 || n > 128 || utf8.RuneCountInString(v) > 256 {
			return false
		}
	}
	return true
}

// DeleteBucket implements backend.Backend: its maker or an administrator
// deletes an empty bucket, and its unfinished uploads go with it.
func (b *Backend) DeleteBucket(ctx context.Context, bucket string) (err error) {
	g, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return err
	}
	defer func() { b.report(g.Share, "delete-bucket", err) }()
	if err := b.dir.DeleteBucket(requester(ctx), user, bucket); err != nil {
		return bucketErr(err, bucket)
	}
	b.clearUploads(g)
	return nil
}

// clearUploads removes a deleted bucket's multipart uploads.
func (b *Backend) clearUploads(g adapter.Grant) {
	sctx := b.server(g)
	area, err := g.Volume.Uploads(sctx)
	if err != nil {
		return
	}
	es, err := area.List(sctx, "/")
	if err != nil {
		return
	}
	for _, e := range es {
		if !e.IsDir || !strings.HasPrefix(e.Name, uploadDir("")) {
			continue
		}
		data, err := area.ReadFile(sctx, e.Name+"/upload.json")
		var rec uploadRecord
		if err != nil || json.Unmarshal(data, &rec) != nil || rec.Share != g.ID {
			continue
		}
		b.finishStage(sctx, strings.TrimPrefix(e.Name, uploadDir("")), true)
		area.RemoveAll(sctx, e.Name)
	}
}

// ---- Bucket tags ------------------------------------------------------------------

// GetBucketTagging implements backend.Backend.
func (b *Backend) GetBucketTagging(ctx context.Context, bucket string) (map[string]string, error) {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return nil, err
	}
	bk, err := b.dir.Bucket(ctx, user, bucket)
	if err != nil {
		return nil, bucketErr(err, bucket)
	}
	if len(bk.Tags) == 0 {
		return nil, s3err.GetBucketErr(s3err.ErrBucketTaggingNotFound, bucket)
	}
	return bk.Tags, nil
}

// PutBucketTagging implements backend.Backend. versitygw has checked the
// tags.
func (b *Backend) PutBucketTagging(ctx context.Context, bucket string, tags map[string]string) error {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return err
	}
	if !validBucketTags(tags) {
		return errBucketTags
	}
	return bucketErr(b.dir.SetBucketTags(requester(ctx), user, bucket, tags), bucket)
}

// DeleteBucketTagging implements backend.Backend.
func (b *Backend) DeleteBucketTagging(ctx context.Context, bucket string) error {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return err
	}
	return bucketErr(b.dir.SetBucketTags(requester(ctx), user, bucket, nil), bucket)
}

// ---- CORS -------------------------------------------------------------------------

// GetBucketCors implements backend.Backend. versitygw asks for every
// request that carries an Origin header, signed or not: a browser's
// preflight carries no signature, so its rules are answered for anyone.
// A signed request is answered for the bucket's users.
func (b *Backend) GetBucketCors(ctx context.Context, bucket string) ([]byte, error) {
	var cors []byte
	if acct, ok := ctx.Value(string(utils.ContextKeyAccount)).(auth.Account); !ok || acct.Access == "" {
		var err error
		if cors, err = b.dir.BucketCORS(ctx, bucket); err != nil {
			return nil, err
		}
	} else {
		_, user, err := b.shareOf(ctx, bucket)
		if err != nil {
			return nil, err
		}
		bk, err := b.dir.Bucket(ctx, user, bucket)
		if err != nil {
			return nil, bucketErr(err, bucket)
		}
		cors = bk.CORS
	}
	if len(cors) == 0 {
		return nil, s3err.GetBucketErr(s3err.ErrNoSuchCORSConfiguration, bucket)
	}
	return cors, nil
}

// PutBucketCors implements backend.Backend. versitygw has checked the
// rules; they are kept as sent. The bytes are the request's buffer, which
// the next request reuses, so the Directory gets a copy.
func (b *Backend) PutBucketCors(ctx context.Context, bucket string, cors []byte) error {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return err
	}
	if len(cors) > corsMax {
		return errCORSSize
	}
	return bucketErr(b.dir.SetBucketCORS(requester(ctx), user, bucket, bytes.Clone(cors)), bucket)
}

// DeleteBucketCors implements backend.Backend.
func (b *Backend) DeleteBucketCors(ctx context.Context, bucket string) error {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return err
	}
	return bucketErr(b.dir.SetBucketCORS(requester(ctx), user, bucket, nil), bucket)
}
