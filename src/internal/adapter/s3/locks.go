package s3

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/versity/versitygw/auth"
	"github.com/versity/versitygw/s3err"
	"github.com/versity/versitygw/s3response"

	"github.com/TritonNETLabs/TritonDrive/src/internal/adapter"
	"github.com/TritonNETLabs/TritonDrive/src/internal/vfs"
)

// ---- Object Lock (ADR-0074) -------------------------------------------------------
//
// A bucket's configuration is kept with its share; an object's retention
// and legal hold are its file's (vfs.Retention), which every protocol
// keeps. versitygw checks them before S3 overwrites and deletes; the
// volume refuses whatever it let through, and every other protocol's
// changes.

// errFolderLock refuses to lock a key ending in "/".
var errFolderLock = s3err.APIError{Code: "InvalidRequest", HTTPStatusCode: http.StatusBadRequest,
	Description: "TritonDrive keeps a key ending in \"/\" as a folder, which can't be locked."}

// lockConfig returns the Object Lock configuration of g's bucket, and
// whether Object Lock is on.
func lockConfig(g adapter.Grant) (auth.BucketLockConfig, bool) {
	var c auth.BucketLockConfig
	if len(g.ObjectLock) == 0 || json.Unmarshal(g.ObjectLock, &c) != nil {
		return auth.BucketLockConfig{}, false
	}
	return c, c.Enabled
}

// lockHeaders returns h with the retention and legal hold a write asked
// for: mode is "" for none.
func lockHeaders(h headers, mode types.ObjectLockMode, until *time.Time, hold types.ObjectLockLegalHoldStatus) headers {
	if mode != "" && until != nil {
		h.LockMode, h.LockUntil = string(mode), until.UTC()
	}
	h.LockHold = hold == types.ObjectLockLegalHoldStatusOn
	return h
}

// retain gives a new object -- the file name of g's upload area -- the
// retention and legal hold its write asked for, or else its bucket's
// default retention, before it is put in place: no protocol sees it
// unretained.
func (b *Backend) retain(g adapter.Grant, area *vfs.Volume, name string, h headers) error {
	sctx := b.server(g)
	mode, until := h.LockMode, h.LockUntil
	if mode == "" {
		if c, ok := lockConfig(g); ok {
			if r := c.DefaultObjectRetention(time.Now()); r != nil && r.RetainUntilDate != nil {
				mode, until = string(r.Mode), *r.RetainUntilDate
			}
		}
	}
	if mode != "" {
		if err := area.SetRetention(sctx, name, mode, until); err != nil {
			return toS3(err)
		}
	}
	if h.LockHold {
		return toS3(area.SetLegalHold(sctx, name, true))
	}
	return nil
}

// lockAnswer is what reads say of an object's retention and legal hold.
func lockAnswer(r vfs.Retention) (mode types.ObjectLockMode, until *time.Time, hold types.ObjectLockLegalHoldStatus) {
	if r.Mode != "" {
		mode, until = types.ObjectLockMode(r.Mode), ptr(r.Until)
	}
	if r.Hold {
		hold = types.ObjectLockLegalHoldStatusOn
	}
	return mode, until, hold
}

// GetObjectLockConfiguration implements backend.Backend. The gateway also
// asks before writes and deletes, so it is answered from the grant.
func (b *Backend) GetObjectLockConfiguration(ctx context.Context, bucket string) ([]byte, error) {
	g, _, err := b.share(ctx, bucket)
	if err != nil {
		return nil, err
	}
	if len(g.ObjectLock) == 0 {
		return nil, s3err.GetAPIError(s3err.ErrObjectLockConfigurationNotFound)
	}
	return g.ObjectLock, nil
}

// PutObjectLockConfiguration implements backend.Backend: the bucket's
// maker and administrators turn Object Lock on, in a bucket that keeps
// versions, and set its default retention. It never goes off again.
func (b *Backend) PutObjectLockConfiguration(ctx context.Context, bucket string, config []byte) error {
	_, user, err := b.shareOf(ctx, bucket)
	if err != nil {
		return err
	}
	return bucketErr(b.dir.SetBucketObjectLock(requester(ctx), user, bucket, config), bucket)
}

// lockTarget finds the version of an object whose retention or legal hold
// a request reads or sets; for a change, in a bucket with Object Lock on.
func (b *Backend) lockTarget(ctx context.Context, bucket, key, id string, change bool) (object, error) {
	g, _, err := b.share(ctx, bucket)
	if err != nil {
		return object{}, err
	}
	if change {
		p, _, err := objectPath(key)
		if err != nil {
			return object{}, err
		}
		if err := writable(g, p); err != nil {
			return object{}, err
		}
		if _, on := lockConfig(g); !on {
			return object{}, s3err.GetAPIError(s3err.ErrMissingObjectLockConfiguration)
		}
	}
	o, err := b.findVersion(ctx, g, key, id)
	if err == nil && o.entry.IsDir && change {
		err = errFolderLock
	}
	return o, err
}

// GetObjectRetention implements backend.Backend.
func (b *Backend) GetObjectRetention(ctx context.Context, bucket, key, id string) (_ []byte, err error) {
	o, err := b.lockTarget(ctx, bucket, key, id, false)
	if err != nil {
		return nil, err
	}
	defer func() { b.report(o.g.Share, "get-retention", err) }()
	r := o.entry.Retention
	if r.Mode == "" {
		if _, on := lockConfig(o.g); !on {
			return nil, s3err.GetAPIError(s3err.ErrMissingObjectLockConfiguration)
		}
		return nil, s3err.GetAPIError(s3err.ErrNoSuchObjectLockConfiguration)
	}
	return json.Marshal(types.ObjectLockRetention{Mode: types.ObjectLockRetentionMode(r.Mode), RetainUntilDate: ptr(r.Until)})
}

// PutObjectRetention implements backend.Backend. The gateway has checked
// the change only lengthens a retention, or lets it be shortened; the
// volume checks again.
func (b *Backend) PutObjectRetention(ctx context.Context, bucket, key, id string, retention []byte) (err error) {
	var in s3response.PutObjectRetentionInput
	if err := json.Unmarshal(retention, &in); err != nil {
		return s3err.GetAPIError(s3err.ErrMalformedXML)
	}
	o, err := b.lockTarget(ctx, bucket, key, id, true)
	if err != nil {
		return err
	}
	defer func() { b.report(o.g.Share, "put-retention", err) }()
	return toS3(o.vol.SetRetention(b.as(o.g), o.vpath, string(in.Mode), in.RetainUntilDate.Time))
}

// GetObjectLegalHold implements backend.Backend.
func (b *Backend) GetObjectLegalHold(ctx context.Context, bucket, key, id string) (_ *bool, err error) {
	o, err := b.lockTarget(ctx, bucket, key, id, false)
	if err != nil {
		return nil, err
	}
	defer func() { b.report(o.g.Share, "get-legal-hold", err) }()
	if _, on := lockConfig(o.g); !on && !o.entry.Retention.Hold {
		return nil, s3err.GetAPIError(s3err.ErrMissingObjectLockConfiguration)
	}
	return ptr(o.entry.Retention.Hold), nil
}

// PutObjectLegalHold implements backend.Backend.
func (b *Backend) PutObjectLegalHold(ctx context.Context, bucket, key, id string, on bool) (err error) {
	o, err := b.lockTarget(ctx, bucket, key, id, true)
	if err != nil {
		return err
	}
	defer func() { b.report(o.g.Share, "put-legal-hold", err) }()
	return toS3(o.vol.SetLegalHold(b.as(o.g), o.vpath, on))
}
