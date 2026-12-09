package s3

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/auth"
	"github.com/versity/versitygw/backend"
	"github.com/versity/versitygw/s3api/utils"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/keylock"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// Protocol names S3 to other protocols' locks (ADR-0028) and in metrics.
const Protocol = "s3"

// Owner owns a read-only share's ACL: an account nobody holds.
const Owner = "tritondrive"

// Backend is the gateway's storage: the shares, as buckets.
type Backend struct {
	backend.BackendUnsupported

	dir     adapter.S3Directory
	observe adapter.Observer
	// base is what the volume's work runs under: the gateway's life, not a
	// request's, whose context the gateway reuses once it has answered.
	base context.Context
	// paths serialises S3's writes to one file, so conditions checked
	// before a write hold when it lands.
	paths keylock.Map[string]
	// stages are multipart uploads' staging files, open across parts
	// (ADR-0035).
	stages stages
}

var _ backend.Backend = (*Backend)(nil)

// String implements backend.Backend.
func (b *Backend) String() string { return "TritonDrive" }

// caller is the user a request was signed for.
func (b *Backend) caller(ctx context.Context) (auth.Account, string, error) {
	acct, ok := ctx.Value(string(utils.ContextKeyAccount)).(auth.Account)
	if !ok || acct.Access == "" {
		return auth.Account{}, "", denied()
	}
	user, _, err := b.dir.S3Key(ctx, acct.Access)
	if errors.Is(err, adapter.ErrDenied) {
		return auth.Account{}, "", denied()
	}
	return acct, user, err
}

// share is a request's bucket: one of the caller's shares.
func (b *Backend) share(ctx context.Context, bucket string) (adapter.Grant, auth.Account, error) {
	acct, user, err := b.caller(ctx)
	if err != nil {
		return adapter.Grant{}, acct, err
	}
	grants, err := b.dir.Grants(ctx, user)
	if err != nil {
		return adapter.Grant{}, acct, err
	}
	g, ok := adapter.Find(adapter.Through(grants, Protocol), bucket)
	if !ok {
		return adapter.Grant{}, acct, s3err.GetAPIError(s3err.ErrNoSuchBucket)
	}
	return g, acct, nil
}

// as is the context the volume's work for g runs under: acting as its user.
func (b *Backend) as(g adapter.Grant) context.Context { return g.Context(b.base) }

// server is the context of the server's own work in the upload area,
// owned by g's user.
func (b *Backend) server(g adapter.Grant) context.Context {
	return vfs.WithActor(b.base, vfs.Actor{User: g.Actor.User, Groups: g.Actor.Groups, System: true, Protocol: Protocol})
}

// report tells the observer about a request on a share.
func (b *Backend) report(share, op string, err error) {
	if b.observe == nil {
		return
	}
	outcome := adapter.OutcomeOK
	var ae s3err.APIError
	switch {
	case err == nil:
	case errors.As(err, &ae) && (ae.HTTPStatusCode == http.StatusForbidden || ae.HTTPStatusCode == http.StatusUnauthorized):
		outcome = adapter.OutcomeDenied
	case errors.As(err, &ae) && ae.HTTPStatusCode == http.StatusNotFound:
		outcome = adapter.OutcomeNotFound
	case errors.As(err, &ae) && ae.HTTPStatusCode < 500:
		outcome = adapter.OutcomeOK // the request was answered as asked
	default:
		outcome = adapter.OutcomeError
	}
	b.observe.ShareRequest(share, Protocol, op, outcome)
}

func denied() error { return s3err.GetAPIError(s3err.ErrAccessDenied) }

// errLocked answers a request another protocol's lock is in the way of
// (ADR-0028).
var errLocked = s3err.APIError{Code: "OperationAborted", HTTPStatusCode: http.StatusConflict,
	Description: "Another client has this file locked. Try again later."}

// errKeyName answers a key a file system cannot hold.
var errKeyName = s3err.APIError{Code: "InvalidArgument", HTTPStatusCode: http.StatusBadRequest,
	Description: "TritonDrive keeps objects as files: a key cannot have empty, \".\" or \"..\" parts, or parts over 255 bytes."}

// toS3 turns the volume's errors into S3's.
func toS3(err error) error {
	var ae s3err.APIError
	switch {
	case err == nil, errors.As(err, &ae):
		return err
	case errors.Is(err, vfs.ErrLockConflict):
		return errLocked
	case errors.Is(err, fs.ErrPermission), errors.Is(err, vfs.ErrReadOnly):
		return denied()
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, vfs.ErrLinkOutside):
		return s3err.GetAPIError(s3err.ErrNoSuchKey)
	case errors.Is(err, vfs.ErrNotDir):
		return s3err.GetAPIError(s3err.ErrObjectParentIsFile)
	case errors.Is(err, vfs.ErrIsDir):
		return s3err.GetAPIError(s3err.ErrExistingObjectIsDirectory)
	case errors.Is(err, vfs.ErrNoSpace):
		return s3err.GetAPIError(s3err.ErrQuotaExceeded)
	case errors.Is(err, fs.ErrInvalid):
		return errKeyName
	}
	return err
}

// objectPath is where a key lives in its share: "photos/a.jpg" is
// "/photos/a.jpg". A key ending in "/" is a folder.
func objectPath(key string) (p string, folder bool, err error) {
	if len(key) > 1024 {
		return "", false, s3err.GetKeyTooLongErr(int64(len(key)), 1024)
	}
	folder = strings.HasSuffix(key, "/")
	trimmed := strings.TrimSuffix(key, "/")
	if trimmed == "" || !utf8.ValidString(key) || strings.ContainsRune(key, 0) {
		return "", false, errKeyName
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == "" || part == "." || part == ".." || len(part) > 255 {
			return "", false, errKeyName
		}
	}
	return "/" + trimmed, folder, nil
}

// keyOf is the key of a path in a share; folder adds the "/".
func keyOf(p string, folder bool) string {
	k := strings.TrimPrefix(p, "/")
	if folder {
		k += "/"
	}
	return k
}

func newID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ---- Buckets ----------------------------------------------------------------------

// ListBuckets implements backend.Backend: the caller's shares.
func (b *Backend) ListBuckets(ctx context.Context, in s3response.ListBucketsInput) (s3response.ListAllMyBucketsResult, error) {
	_, user, err := b.caller(ctx)
	if err != nil {
		return s3response.ListAllMyBucketsResult{}, err
	}
	grants, err := b.dir.Grants(ctx, user)
	if err != nil {
		return s3response.ListAllMyBucketsResult{}, err
	}
	out := s3response.ListAllMyBucketsResult{Owner: s3response.CanonicalUser{ID: in.Owner}, Prefix: in.Prefix}
	sort.Slice(grants, func(i, j int) bool { return grants[i].Share < grants[j].Share })
	for _, g := range grants {
		if !strings.HasPrefix(g.Share, in.Prefix) || (in.ContinuationToken != "" && g.Share <= in.ContinuationToken) {
			continue
		}
		if in.MaxBuckets > 0 && int32(len(out.Buckets.Bucket)) == in.MaxBuckets {
			out.ContinuationToken = out.Buckets.Bucket[len(out.Buckets.Bucket)-1].Name
			break
		}
		out.Buckets.Bucket = append(out.Buckets.Bucket, s3response.ListAllMyBucketsEntry{Name: g.Share, CreationDate: time.Unix(0, 0).UTC()})
	}
	return out, nil
}

// HeadBucket implements backend.Backend.
func (b *Backend) HeadBucket(ctx context.Context, in *s3.HeadBucketInput) (*s3.HeadBucketOutput, error) {
	if _, _, err := b.share(ctx, str(in.Bucket)); err != nil {
		return nil, err
	}
	return &s3.HeadBucketOutput{}, nil
}

// GetBucketAcl implements backend.Backend. The gateway checks it before
// every operation on the bucket, so it is made for the caller from their
// grant. A writable share's is the caller's own: the gateway lets only a
// bucket's owner list and abort multipart uploads, and what an owner may
// do beyond objects -- policies, ACLs, deleting the bucket -- this backend
// refuses anyway. A read-only share's grants the caller read.
func (b *Backend) GetBucketAcl(ctx context.Context, in *s3.GetBucketAclInput) ([]byte, error) {
	g, acct, err := b.share(ctx, str(in.Bucket))
	if err != nil {
		return nil, err
	}
	acl := auth.ACL{Owner: Owner, Grantees: []auth.Grantee{{Permission: auth.PermissionRead, Access: acct.Access, Type: types.TypeCanonicalUser}}}
	if g.Writable {
		acl.Owner = acct.Access
		acl.Grantees = append(acl.Grantees, auth.Grantee{Permission: auth.PermissionWrite, Access: acct.Access, Type: types.TypeCanonicalUser})
	}
	return json.Marshal(acl)
}

// GetBucketPolicy implements backend.Backend: shares have none.
func (b *Backend) GetBucketPolicy(context.Context, string) ([]byte, error) {
	return nil, s3err.GetAPIError(s3err.ErrNoSuchBucketPolicy)
}

// GetObjectLockConfiguration implements backend.Backend: shares have none.
func (b *Backend) GetObjectLockConfiguration(context.Context, string) ([]byte, error) {
	return nil, s3err.GetAPIError(s3err.ErrObjectLockConfigurationNotFound)
}

// GetBucketVersioning implements backend.Backend: never on; snapshots keep
// earlier versions.
func (b *Backend) GetBucketVersioning(ctx context.Context, bucket string) (s3response.GetBucketVersioningOutput, error) {
	if _, _, err := b.share(ctx, bucket); err != nil {
		return s3response.GetBucketVersioningOutput{}, err
	}
	return s3response.GetBucketVersioningOutput{}, nil
}

// GetBucketCors implements backend.Backend: shares have none.
func (b *Backend) GetBucketCors(context.Context, string) ([]byte, error) {
	return nil, s3err.GetAPIError(s3err.ErrNoSuchCORSConfiguration)
}

// GetBucketWebsite implements backend.Backend: shares have none.
func (b *Backend) GetBucketWebsite(context.Context, string) ([]byte, error) {
	return nil, s3err.GetAPIError(s3err.ErrNoSuchWebsiteConfiguration)
}

// GetBucketTagging implements backend.Backend: shares have no tags.
func (b *Backend) GetBucketTagging(context.Context, string) (map[string]string, error) {
	return nil, s3err.GetAPIError(s3err.ErrBucketTaggingNotFound)
}

// CreateBucket implements backend.Backend: shares are made by
// administrators.
func (b *Backend) CreateBucket(context.Context, *s3.CreateBucketInput, []byte) error {
	return denied()
}

// DeleteBucket implements backend.Backend: shares are deleted by
// administrators.
func (b *Backend) DeleteBucket(context.Context, string) error { return denied() }
